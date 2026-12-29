package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	pushservice "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	push "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const (
	pushLogTestObj         int64 = 9174201
	pushLogTestObjStr            = "9174201"
	pushLogPayloadMarker         = "push-payload-marker-9174201"
	pushLogReasonMarker          = "PUSH_REASON_MARKER_9174201"
	pushLogErrMsgMarker          = "push-errmsg-marker-9174201"
	pushLogErrCauseMarker        = "push-cause-marker-9174201"
	pushLogMetaMarker            = "push-meta-marker-9174201"
	pushLogPanicMarker           = "push-panic-marker-9174201"
	pushLogOpMarker              = "push-op-marker-9174201"
	pushLogUnimplDetail          = "method Push not implemented"
	pushLogUnavailableText       = "gateway unavailable"
)

type stubPushService struct {
	push.UnimplementedPushServiceServer
	fn func(context.Context, *push.PushRequest) (*push.PushResponse, error)
}

func (s stubPushService) Push(ctx context.Context, req *push.PushRequest) (*push.PushResponse, error) {
	return s.fn(ctx, req)
}

type expectedPushLog struct {
	level          string
	msg            string
	component      string
	operation      string
	code           int64
	requireLatency bool
}

func parseJSONLogRecords(raw string) ([]map[string]any, error) {
	var records []map[string]any
	scanner := bufio.NewScanner(strings.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, fmt.Errorf("invalid json log line %q: %w", line, err)
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func validatePushLogs(raw string, want expectedPushLog, forbidden []string) error {
	records, err := parseJSONLogRecords(raw)
	if err != nil {
		return err
	}
	if len(records) != 1 {
		return fmt.Errorf("got %d log records, want 1: %s", len(records), raw)
	}
	for _, marker := range forbidden {
		if marker != "" && strings.Contains(raw, marker) {
			return fmt.Errorf("log leaked forbidden marker %q: %s", marker, raw)
		}
	}

	rec := records[0]
	allowedKeys := map[string]struct{}{
		"time":      {},
		"level":     {},
		"msg":       {},
		"kind":      {},
		"component": {},
		"operation": {},
		"code":      {},
	}
	if want.requireLatency {
		allowedKeys["latency"] = struct{}{}
	}
	for k := range rec {
		if _, ok := allowedKeys[k]; !ok {
			return fmt.Errorf("log contained disallowed key %q: %s", k, raw)
		}
	}

	if got, _ := rec["level"].(string); got != want.level {
		return fmt.Errorf("level = %q, want %q", got, want.level)
	}
	if got, _ := rec["msg"].(string); got != want.msg {
		return fmt.Errorf("msg = %q, want %q", got, want.msg)
	}
	if got, _ := rec["kind"].(string); got != "server" {
		return fmt.Errorf("kind = %q, want %q", got, "server")
	}
	if got, _ := rec["component"].(string); got != want.component {
		return fmt.Errorf("component = %q, want %q", got, want.component)
	}
	if got, _ := rec["operation"].(string); got != want.operation {
		return fmt.Errorf("operation = %q, want %q", got, want.operation)
	}
	codeNum, ok := rec["code"].(float64)
	if !ok || int64(codeNum) != want.code {
		return fmt.Errorf("code = %v, want %d", rec["code"], want.code)
	}
	if want.requireLatency {
		lat, ok := rec["latency"].(float64)
		if !ok || lat < 0 {
			return fmt.Errorf("latency = %v, want non-negative number", rec["latency"])
		}
	}
	return nil
}

func pushLogForbiddenMarkers() []string {
	return []string{
		pushLogTestObjStr,
		pushLogPayloadMarker,
		base64.StdEncoding.EncodeToString([]byte(pushLogPayloadMarker)),
		pushLogReasonMarker,
		pushLogErrMsgMarker,
		pushLogErrCauseMarker,
		pushLogMetaMarker,
		pushLogPanicMarker,
		pushLogOpMarker,
		pushLogUnimplDetail,
		pushLogUnavailableText,
		"goroutine",
		".go:",
	}
}

func newTestPushRequest() *push.PushRequest {
	return &push.PushRequest{
		Body: &push.PushBody{
			Obj:  pushLogTestObj,
			Mod:  77,
			Seq:  88,
			Data: []byte(pushLogPayloadMarker),
		},
	}
}

func newTestPushHTTPBody() string {
	encoded := base64.StdEncoding.EncodeToString([]byte(pushLogPayloadMarker))
	return fmt.Sprintf(`{"body":{"obj":"%d","mod":77,"seq":88,"data":"%s"}}`, pushLogTestObj, encoded)
}

func startBufconnPushGRPC(t *testing.T, logger *slog.Logger, svc push.PushServiceServer) (push.PushServiceClient, func()) {
	t.Helper()
	g := active()
	s := NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{}}, logger, svc, g)
	t.Cleanup(func() { require.NoError(t, s.Stop(context.Background())) })

	lis := bufconn.Listen(1 << 20)
	go func() {
		if err := s.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve Push: %v", err)
		}
	}()

	conn, err := grpc.NewClient("passthrough:///gate-push-log",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	drain := func() {
		_, drainErr := g.Drain(g.ID())
		require.NoError(t, drainErr)
	}
	return push.NewPushServiceClient(conn), drain
}

func TestStandalonePushHTTPLogSummary(t *testing.T) {
	t.Parallel()
	forbidden := pushLogForbiddenMarkers()

	t.Run("real unimplemented", func(t *testing.T) {
		t.Parallel()
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		s := NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, logger, pushservice.NewPushService(logger, nil), active())

		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", strings.NewReader(newTestPushHTTPBody()))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)

		require.Equal(t, http.StatusNotImplemented, w.Code)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "ERROR",
			msg:            "server request",
			component:      "http",
			operation:      push.OperationPushServicePush,
			code:           http.StatusNotImplemented,
			requireLatency: true,
		}, forbidden))
	})

	t.Run("ok business error panic and recovery", func(t *testing.T) {
		t.Parallel()
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))

		mode := "ok"
		svc := stubPushService{
			fn: func(context.Context, *push.PushRequest) (*push.PushResponse, error) {
				switch mode {
				case "ok":
					return &push.PushResponse{}, nil
				case "err":
					return nil, kerrors.Forbidden(pushLogReasonMarker, pushLogErrMsgMarker).
						WithMetadata(map[string]string{"k": pushLogMetaMarker}).
						WithCause(errors.New(pushLogErrCauseMarker))
				case "panic":
					panic(pushLogPanicMarker)
				default:
					return nil, errors.New("unexpected mode")
				}
			},
		}
		s := NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, logger, svc, active())

		doPost := func() *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", strings.NewReader(newTestPushHTTPBody()))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			return w
		}

		// 1. Normal success.
		logs.Reset()
		mode = "ok"
		w := doPost()
		require.Equal(t, http.StatusOK, w.Code)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "INFO",
			msg:            "server request",
			component:      "http",
			operation:      push.OperationPushServicePush,
			code:           http.StatusOK,
			requireLatency: true,
		}, forbidden))

		// 2. Business error / rejection.
		logs.Reset()
		mode = "err"
		w = doPost()
		require.Equal(t, http.StatusForbidden, w.Code)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "ERROR",
			msg:            "server request",
			component:      "http",
			operation:      push.OperationPushServicePush,
			code:           http.StatusForbidden,
			requireLatency: true,
		}, forbidden))

		// 3. Panic recovered with identifiable summary and zero leak.
		logs.Reset()
		mode = "panic"
		w = doPost()
		require.Equal(t, http.StatusInternalServerError, w.Code)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "ERROR",
			msg:            "panic recovered",
			component:      "http",
			operation:      push.OperationPushServicePush,
			code:           http.StatusInternalServerError,
			requireLatency: false,
		}, forbidden))

		// 4. Subsequent normal call still succeeds after panic recovery.
		logs.Reset()
		mode = "ok"
		w = doPost()
		require.Equal(t, http.StatusOK, w.Code)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "INFO",
			msg:            "server request",
			component:      "http",
			operation:      push.OperationPushServicePush,
			code:           http.StatusOK,
			requireLatency: true,
		}, forbidden))
	})
}

func TestStandalonePushGRPCLogSummary(t *testing.T) {
	t.Parallel()
	forbidden := pushLogForbiddenMarkers()

	t.Run("real unimplemented", func(t *testing.T) {
		t.Parallel()
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		client, _ := startBufconnPushGRPC(t, logger, pushservice.NewPushService(logger, nil))

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		reply, err := client.Push(ctx, newTestPushRequest())
		require.Equal(t, codes.Unimplemented, status.Code(err))
		require.Nil(t, reply)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "ERROR",
			msg:            "server request",
			component:      "grpc",
			operation:      push.OperationPushServicePush,
			code:           http.StatusNotImplemented,
			requireLatency: true,
		}, forbidden))
	})

	t.Run("ok business error panic recovery and drain", func(t *testing.T) {
		t.Parallel()
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))

		mode := "ok"
		svc := stubPushService{
			fn: func(context.Context, *push.PushRequest) (*push.PushResponse, error) {
				switch mode {
				case "ok":
					return &push.PushResponse{}, nil
				case "err":
					return nil, kerrors.Forbidden(pushLogReasonMarker, pushLogErrMsgMarker).
						WithMetadata(map[string]string{"k": pushLogMetaMarker}).
						WithCause(errors.New(pushLogErrCauseMarker))
				case "panic":
					panic(pushLogPanicMarker)
				default:
					return nil, errors.New("unexpected mode")
				}
			},
		}
		client, drain := startBufconnPushGRPC(t, logger, svc)

		call := func() (*push.PushResponse, error) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			return client.Push(ctx, newTestPushRequest())
		}

		// 1. Normal success.
		logs.Reset()
		mode = "ok"
		reply, err := call()
		require.NoError(t, err)
		require.NotNil(t, reply)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "INFO",
			msg:            "server request",
			component:      "grpc",
			operation:      push.OperationPushServicePush,
			code:           http.StatusOK,
			requireLatency: true,
		}, forbidden))

		// 2. Business error / rejection.
		logs.Reset()
		mode = "err"
		reply, err = call()
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		require.Nil(t, reply)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "ERROR",
			msg:            "server request",
			component:      "grpc",
			operation:      push.OperationPushServicePush,
			code:           http.StatusForbidden,
			requireLatency: true,
		}, forbidden))

		// 3. Panic recovered with identifiable summary and zero leak.
		logs.Reset()
		mode = "panic"
		reply, err = call()
		require.Equal(t, codes.Internal, status.Code(err))
		require.Nil(t, reply)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "ERROR",
			msg:            "panic recovered",
			component:      "grpc",
			operation:      push.OperationPushServicePush,
			code:           http.StatusInternalServerError,
			requireLatency: false,
		}, forbidden))

		// 4. Subsequent normal call still succeeds after panic recovery.
		logs.Reset()
		mode = "ok"
		reply, err = call()
		require.NoError(t, err)
		require.NotNil(t, reply)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "INFO",
			msg:            "server request",
			component:      "grpc",
			operation:      push.OperationPushServicePush,
			code:           http.StatusOK,
			requireLatency: true,
		}, forbidden))

		// 5. Admission draining rejects with Unavailable and logs summary only.
		logs.Reset()
		drain()
		reply, err = call()
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Nil(t, reply)
		require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
			level:          "ERROR",
			msg:            "server request",
			component:      "grpc",
			operation:      push.OperationPushServicePush,
			code:           http.StatusServiceUnavailable,
			requireLatency: true,
		}, forbidden))
	})
}

type pushLogTransporter struct {
	kind transport.Kind
	op   string
}

func (p pushLogTransporter) Kind() transport.Kind          { return p.kind }
func (pushLogTransporter) Endpoint() string                { return "" }
func (p pushLogTransporter) Operation() string             { return p.op }
func (pushLogTransporter) RequestHeader() transport.Header { return emptyHeader{} }
func (pushLogTransporter) ReplyHeader() transport.Header   { return emptyHeader{} }

func TestPushMiddlewareFailureControls(t *testing.T) {
	t.Parallel()
	forbidden := pushLogForbiddenMarkers()

	for _, tc := range []struct {
		name      string
		kind      transport.Kind
		component string
	}{
		{name: "http", kind: transport.KindHTTP, component: "http"},
		{name: "grpc", kind: transport.KindGRPC, component: "grpc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := transport.NewServerContext(t.Context(), pushLogTransporter{
				kind: tc.kind,
				op:   push.OperationPushServicePush,
			})
			req := newTestPushRequest()

			okHandler := func(context.Context, any) (any, error) {
				return &push.PushResponse{}, nil
			}
			errHandler := func(context.Context, any) (any, error) {
				return nil, kerrors.Forbidden(pushLogReasonMarker, pushLogErrMsgMarker).
					WithMetadata(map[string]string{"k": pushLogMetaMarker}).
					WithCause(errors.New(pushLogErrCauseMarker))
			}
			panicHandler := func(context.Context, any) (any, error) {
				panic(pushLogPanicMarker)
			}

			wantOK := expectedPushLog{
				level:          "INFO",
				msg:            "server request",
				component:      tc.component,
				operation:      push.OperationPushServicePush,
				code:           http.StatusOK,
				requireLatency: true,
			}
			wantErr := expectedPushLog{
				level:          "ERROR",
				msg:            "server request",
				component:      tc.component,
				operation:      push.OperationPushServicePush,
				code:           http.StatusForbidden,
				requireLatency: true,
			}
			wantPanic := expectedPushLog{
				level:          "ERROR",
				msg:            "panic recovered",
				component:      tc.component,
				operation:      push.OperationPushServicePush,
				code:           http.StatusInternalServerError,
				requireLatency: false,
			}

			// 1. Protected real middleware chain passes all three and preserves SLI metrics.
			var logs bytes.Buffer
			rawLogger := slog.New(slog.NewJSONHandler(&logs, nil))
			reg := prometheus.NewRegistry()
			rec := slimetric.NewRecorder(reg)

			var protected middleware.Middleware
			if tc.kind == transport.KindHTTP {
				protected = httpMiddlewareChain(rawLogger, rec)
			} else {
				protected = middleware.Chain(grpcMiddlewareList(rawLogger, rec)...)
			}

			logs.Reset()
			_, err := protected(okHandler)(ctx, req)
			require.NoError(t, err)
			require.NoError(t, validatePushLogs(logs.String(), wantOK, forbidden))

			logs.Reset()
			_, err = protected(errHandler)(ctx, req)
			require.Error(t, err)
			require.NoError(t, validatePushLogs(logs.String(), wantErr, forbidden))

			logs.Reset()
			_, err = protected(panicHandler)(ctx, req)
			require.Error(t, err)
			require.NoError(t, validatePushLogs(logs.String(), wantPanic, forbidden))

			require.Equal(t, float64(1), gatherSum(t, reg, "pantheon_service_requests_total", map[string]string{"op": "push", "outcome": "ok"}))
			require.Equal(t, float64(1), gatherSum(t, reg, "pantheon_service_requests_total", map[string]string{"op": "push", "outcome": "rejected"}))
			require.Equal(t, float64(1), gatherSum(t, reg, "pantheon_service_errors_total", map[string]string{"op": "push", "error_class": "internal"}))

			// 2. Removing request protection ONLY leaks on ok/err, while recovery remains protected.
			unprotectedReq := middleware.Chain(pushMiddlewareList(rec, rawLogger, newPushRecoveryLogger(rawLogger))...)

			logs.Reset()
			_, err = unprotectedReq(okHandler)(ctx, req)
			require.NoError(t, err)
			require.Error(t, validatePushLogs(logs.String(), wantOK, forbidden))

			logs.Reset()
			_, err = unprotectedReq(errHandler)(ctx, req)
			require.Error(t, err)
			require.Error(t, validatePushLogs(logs.String(), wantErr, forbidden))

			logs.Reset()
			_, err = unprotectedReq(panicHandler)(ctx, req)
			require.Error(t, err)
			require.NoError(t, validatePushLogs(logs.String(), wantPanic, forbidden))

			// 3. Removing recovery protection ONLY leaks on panic, while request logging remains protected.
			unprotectedRec := middleware.Chain(pushMiddlewareList(rec, newPushRequestLogger(rawLogger), rawLogger)...)

			logs.Reset()
			_, err = unprotectedRec(okHandler)(ctx, req)
			require.NoError(t, err)
			require.NoError(t, validatePushLogs(logs.String(), wantOK, forbidden))

			logs.Reset()
			_, err = unprotectedRec(errHandler)(ctx, req)
			require.Error(t, err)
			require.NoError(t, validatePushLogs(logs.String(), wantErr, forbidden))

			logs.Reset()
			_, err = unprotectedRec(panicHandler)(ctx, req)
			require.Error(t, err)
			require.Error(t, validatePushLogs(logs.String(), wantPanic, forbidden))

			// 4. Reusing request-only filter for recovery drops summary fields and must fail.
			bareRec := middleware.Chain(pushMiddlewareList(rec, newPushRequestLogger(rawLogger), newPushRequestLogger(rawLogger))...)
			logs.Reset()
			_, err = bareRec(panicHandler)(ctx, req)
			require.Error(t, err)
			require.Error(t, validatePushLogs(logs.String(), wantPanic, forbidden))

			// 5. Silencing logs must fail validation.
			discardLogger := slog.New(slog.DiscardHandler)
			silenced := middleware.Chain(pushMiddlewareList(rec, discardLogger, discardLogger)...)
			logs.Reset()
			_, err = silenced(okHandler)(ctx, req)
			require.NoError(t, err)
			require.Error(t, validatePushLogs(logs.String(), wantOK, forbidden))
		})
	}
}

func TestPushLogUnknownOperationAndNilLogger(t *testing.T) {
	t.Parallel()
	forbidden := pushLogForbiddenMarkers()

	for _, tc := range []struct {
		name      string
		kind      transport.Kind
		component string
	}{
		{name: "http", kind: transport.KindHTTP, component: "http"},
		{name: "grpc", kind: transport.KindGRPC, component: "grpc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			rec := slimetric.NewRecorder(prometheus.NewRegistry())

			var chain middleware.Middleware
			if tc.kind == transport.KindHTTP {
				chain = httpMiddlewareChain(logger, rec)
			} else {
				chain = middleware.Chain(grpcMiddlewareList(logger, rec)...)
			}

			ctx := transport.NewServerContext(t.Context(), pushLogTransporter{
				kind: tc.kind,
				op:   "/evil.Service/" + pushLogOpMarker,
			})

			logs.Reset()
			_, err := chain(func(context.Context, any) (any, error) {
				return &push.PushResponse{}, nil
			})(ctx, newTestPushRequest())
			require.NoError(t, err)
			require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
				level:          "INFO",
				msg:            "server request",
				component:      tc.component,
				operation:      pushLogUnknown,
				code:           http.StatusOK,
				requireLatency: true,
			}, forbidden))

			logs.Reset()
			_, err = chain(func(context.Context, any) (any, error) {
				panic(pushLogPanicMarker)
			})(ctx, newTestPushRequest())
			require.Error(t, err)
			require.NoError(t, validatePushLogs(logs.String(), expectedPushLog{
				level:          "ERROR",
				msg:            "panic recovered",
				component:      tc.component,
				operation:      pushLogUnknown,
				code:           http.StatusInternalServerError,
				requireLatency: false,
			}, forbidden))
		})
	}

	t.Run("nil logger safety", func(t *testing.T) {
		t.Parallel()
		s := NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, nil, pushservice.NewPushService(nil, nil), active())
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", strings.NewReader(newTestPushHTTPBody()))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		require.Equal(t, http.StatusNotImplemented, w.Code)

		g := NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{}}, nil, pushservice.NewPushService(nil, nil), active())
		require.NotNil(t, g)
	})
}
