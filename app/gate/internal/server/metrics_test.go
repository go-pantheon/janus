package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	push "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func gatherSum(t *testing.T, reg *prometheus.Registry, family string, want map[string]string) float64 {
	t.Helper()
	fams, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range fams {
		if f.GetName() != family {
			continue
		}
		var sum float64
		for _, m := range f.GetMetric() {
			ok := true
			got := make(map[string]string, len(m.GetLabel()))
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			for k, v := range want {
				if got[k] != v {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			if f.GetType() == dto.MetricType_HISTOGRAM {
				sum += float64(m.GetHistogram().GetSampleCount())
			} else {
				sum += m.GetCounter().GetValue()
			}
		}
		return sum
	}
	return 0
}

func TestAdmissionFiltersRecordAdmissionClosed(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := slimetric.NewRecorder(reg)
	g := active()
	_, err := g.Drain(g.ID())
	require.NoError(t, err)

	h := httpFilterWithRecorder(g, rec)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)

	_, err = unaryWithRecorder(g, rec)(
		t.Context(), nil,
		&grpc.UnaryServerInfo{FullMethod: push.PushService_Push_FullMethodName},
		func(context.Context, any) (any, error) { return nil, nil },
	)
	require.Equal(t, codes.Unavailable, status.Code(err))

	require.Equal(t, float64(2), gatherSum(t, reg, "pantheon_service_requests_total", map[string]string{"op": "other", "outcome": "rejected"}))
	require.Equal(t, float64(2), gatherSum(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "admission_closed"}))
	require.Equal(t, float64(2), gatherSum(t, reg, "pantheon_service_request_duration_seconds", map[string]string{"op": "other"}))
}

type emptyHeader struct{}

func (emptyHeader) Get(string) string      { return "" }
func (emptyHeader) Set(string, string)     {}
func (emptyHeader) Add(string, string)     {}
func (emptyHeader) Keys() []string         { return nil }
func (emptyHeader) Values(string) []string { return nil }

type testServerTransporter struct{ op string }

func (testServerTransporter) Kind() transport.Kind            { return transport.KindGRPC }
func (testServerTransporter) Endpoint() string                { return "" }
func (s testServerTransporter) Operation() string             { return s.op }
func (testServerTransporter) RequestHeader() transport.Header { return emptyHeader{} }
func (testServerTransporter) ReplyHeader() transport.Header   { return emptyHeader{} }

func TestControlPlaneCombinedChainPanic503AndAdmission(t *testing.T) {
	t.Parallel()
	reg := prometheus.NewRegistry()
	rec := slimetric.NewRecorder(reg)
	logger := slog.New(slog.DiscardHandler)
	g := active()
	ctxPush := transport.NewServerContext(t.Context(), testServerTransporter{op: push.OperationPushServicePush})

	// 1. Real HTTP middleware chain: panic caught by recovery.Recovery -> recorded as error/internal (not dropped).
	httpChain := httpMiddlewareChain(logger, rec)
	_, err := httpChain(func(context.Context, any) (any, error) {
		panic("http control panic")
	})(ctxPush, nil)
	require.Error(t, err)

	// 2. Real HTTP middleware chain: 503 after admission -> recorded as error/unavailable (NOT admission_closed).
	_, err = httpChain(func(context.Context, any) (any, error) {
		return nil, kerrors.ServiceUnavailable("DOWN", "backend unavailable")
	})(ctxPush, nil)
	require.Error(t, err)

	// 3. Real gRPC middleware chain: panic + codes.Unavailable + ok.
	grpcChain := middleware.Chain(grpcMiddlewareList(logger, rec)...)
	_, err = grpcChain(func(context.Context, any) (any, error) {
		panic("grpc control panic")
	})(ctxPush, nil)
	require.Error(t, err)

	_, err = grpcChain(func(context.Context, any) (any, error) {
		return nil, status.Error(codes.Unavailable, "downstream unavailable")
	})(ctxPush, nil)
	require.Error(t, err)

	_, err = grpcChain(func(context.Context, any) (any, error) {
		return "ok", nil
	})(ctxPush, nil)
	require.NoError(t, err)

	// 4. Draining admission filter blocks before middleware -> admission_closed.
	_, err = g.Drain(g.ID())
	require.NoError(t, err)
	h := httpFilterWithRecorder(g, rec)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)

	require.Equal(t, float64(1), gatherSum(t, reg, "pantheon_service_requests_total", map[string]string{"op": "push", "outcome": "ok"}))
	require.Equal(t, float64(2), gatherSum(t, reg, "pantheon_service_errors_total", map[string]string{"op": "push", "error_class": "internal"}))
	require.Equal(t, float64(2), gatherSum(t, reg, "pantheon_service_errors_total", map[string]string{"op": "push", "error_class": "unavailable"}))
	require.Equal(t, float64(1), gatherSum(t, reg, "pantheon_service_rejections_total", map[string]string{"reason": "admission_closed"}))
	require.Equal(t, float64(6), gatherSum(t, reg, "pantheon_service_requests_total", nil))
	require.Equal(t, float64(6), gatherSum(t, reg, "pantheon_service_request_duration_seconds", nil))
}
