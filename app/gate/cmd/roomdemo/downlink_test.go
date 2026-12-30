package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	pushv1svc "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

func pushOneDownlink(ctx context.Context, addr, text string) (status string, queued, failed int, err error) {
	return pushOneDownlinkScope(ctx, addr, downlinkTargetColor, downlinkTargetSID, text)
}

func pushOneDownlinkScope(ctx context.Context, addr, color string, sid int64, text string) (status string, queued, failed int, err error) {
	conn, err := grpc.NewClient(
		"passthrough:///"+addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithNoProxy(),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		return "unknown", 0, 0, err
	}
	defer func() { _ = conn.Close() }()

	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	callCtx = metadata.NewOutgoingContext(callCtx, metadata.Pairs(
		pushv1svc.MetadataColor, color,
		pushv1svc.MetadataSID, strconv.FormatInt(sid, 10),
	))

	var tr metadata.MD
	resp, err := pushv1.NewPushServiceClient(conn).Push(callCtx, &pushv1.PushRequest{
		Body: &pushv1.PushBody{
			Mod:         service.PublicNoticeMod,
			Seq:         service.PublicNoticeSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte(text),
		},
	}, grpc.Trailer(&tr))
	if err != nil {
		return "unknown", 0, 0, err
	}
	qVals := tr.Get(pushv1svc.TrailerQueued)
	fVals := tr.Get(pushv1svc.TrailerFailed)
	if len(qVals) != 1 || len(fVals) != 1 || len(tr.Get(pushv1svc.TrailerRejected)) != 0 {
		return "unknown", 0, 0, nil
	}
	q, qErr := strconv.Atoi(qVals[0])
	f, fErr := strconv.Atoi(fVals[0])
	if qErr != nil || fErr != nil || q < 0 || f < 0 {
		return "unknown", 0, 0, nil
	}
	switch {
	case q > 0 && f == 0 && resp.Pushed:
		return "queued", q, f, nil
	case q == 0 && f == 0 && !resp.Pushed:
		return "empty", q, f, nil
	case q > 0 && f > 0 && !resp.Pushed:
		return "partial", q, f, nil
	case q == 0 && f > 0 && !resp.Pushed:
		return "failed", q, f, nil
	default:
		return "unknown", q, f, nil
	}
}

func standaloneLines(out string) []string {
	var lines []string
	for line := range strings.SplitSeq(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

//nolint:paralleltest // runDownlinkTo mutates process-wide profile endpoint
func TestDownlinkDualGatewayEndToEnd(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var calls [][]string
	invoker := func(callCtx context.Context, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		require.Len(t, args, 2)
		gates := strings.Split(args[1], ",")
		require.Len(t, gates, 2)

		switch args[0] {
		case "--downlink":
			s1, q1, f1, err1 := pushOneDownlink(callCtx, gates[0], downlinkNoticeFirst)
			require.NoError(t, err1)
			require.Equal(t, "queued", s1)
			require.Equal(t, 3, q1)
			require.Zero(t, f1)

			s2, q2, f2, err2 := pushOneDownlink(callCtx, gates[1], downlinkNoticeFirst)
			require.NoError(t, err2)
			require.Equal(t, "queued", s2)
			require.Equal(t, 1, q2)
			require.Zero(t, f2)
			return "DOWNLINK_SENT\n", nil
		case "--downlink-partial":
			s1, q1, f1, err1 := pushOneDownlink(callCtx, gates[0], downlinkNoticeSecond)
			require.NoError(t, err1)
			require.Equal(t, "queued", s1)
			require.Equal(t, 2, q1)
			require.Zero(t, f1)

			s2, _, _, err2 := pushOneDownlink(callCtx, gates[1], downlinkNoticeSecond)
			require.Error(t, err2)
			require.Equal(t, "unknown", s2)
			return "DOWNLINK_PARTIAL\n", nil
		case "--downlink-slow":
			s1, q1, f1, err1 := pushOneDownlink(callCtx, gates[0], downlinkNoticeThird)
			require.NoError(t, err1)
			require.Equal(t, "queued", s1)
			require.Equal(t, 3, q1)
			require.Zero(t, f1)

			s2, q2, f2, err2 := pushOneDownlink(callCtx, gates[1], downlinkNoticeThird)
			require.NoError(t, err2)
			require.Equal(t, "partial", s2)
			require.Equal(t, 1, q2)
			require.Equal(t, downlinkSlowWorkerCount, f2)
			return "DOWNLINK_SLOW_PARTIAL\n", nil
		default:
			t.Fatalf("unexpected subcommand %q", args[0])
			return "", nil
		}
	}

	var out bytes.Buffer
	require.NoError(t, runDownlinkTo(ctx, creds, invoker, &out))
	require.Len(t, calls, 3)
	require.Equal(t, "--downlink", calls[0][0])
	require.Equal(t, "--downlink-partial", calls[1][0])
	require.Equal(t, "--downlink-slow", calls[2][0])
	require.Equal(t, []string{downlinkSlowOKLine, downlinkTransportOKLine, downlinkOKLine}, standaloneLines(out.String()))
}

//nolint:paralleltest // startDownlinkGateway uses process-wide security credentials
func TestDownlinkSlowWorkerRegistrationAndCleanup(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	gw, err := startDownlinkGateway(ctx, time.Now().Add(8*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, gw.stop()) }()

	workers, cleanup, err := registerSlowBroadcastWorkers(ctx, gw, creds, downlinkSlowWorkerCount)
	require.NoError(t, err)
	require.Len(t, workers, downlinkSlowWorkerCount)
	require.Equal(t, downlinkSlowWorkerCount, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))

	// PushGuarded must reject missing write guard and otherwise wait on full queue until deadline.
	require.ErrorContains(t, workers[0].PushGuarded(ctx, xnet.Pack{1}, xnet.WriteGuard{}), "missing reply write guard")
	require.Zero(t, workers[0].attempts.Load())

	shortCtx, shortCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer shortCancel()
	err = workers[0].PushGuarded(shortCtx, xnet.Pack{1}, xnet.WriteGuard{BeforeWrite: func() bool { return true }})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), workers[0].attempts.Load())

	cleanup()
	require.Equal(t, 0, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))
}

//nolint:paralleltest // runDownlinkTo mutates process-wide profile endpoint
func TestDownlinkSlowRejectsMissingMarker(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	invoker := func(callCtx context.Context, args ...string) (string, error) {
		require.Len(t, args, 2)
		gates := strings.Split(args[1], ",")
		require.Len(t, gates, 2)
		switch args[0] {
		case "--downlink":
			for _, gAddr := range gates {
				_, _, _, pushErr := pushOneDownlink(callCtx, gAddr, downlinkNoticeFirst)
				require.NoError(t, pushErr)
			}
			return "DOWNLINK_SENT\n", nil
		case "--downlink-partial":
			_, _, _, pushErr := pushOneDownlink(callCtx, gates[0], downlinkNoticeSecond)
			require.NoError(t, pushErr)
			return "DOWNLINK_PARTIAL\n", nil
		case "--downlink-slow":
			return "WRONG_MARKER\n", nil
		default:
			t.Fatalf("unexpected subcommand %q", args[0])
			return "", nil
		}
	}

	var out bytes.Buffer
	err = runDownlinkTo(ctx, creds, invoker, &out)
	require.ErrorContains(t, err, downlinkSlowPartialLine)
	require.False(t, hasStandaloneLine(out.String(), downlinkSlowOKLine))
	require.False(t, hasStandaloneLine(out.String(), downlinkTransportOKLine))
	require.False(t, hasStandaloneLine(out.String(), downlinkOKLine))
}

//nolint:paralleltest // runDownlinkToWithCloser mutates process-wide profile endpoint
func TestDownlinkCloseErrorEmitsNoSuccessMarkers(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	invoker := func(callCtx context.Context, args ...string) (string, error) {
		require.Len(t, args, 2)
		gates := strings.Split(args[1], ",")
		require.Len(t, gates, 2)
		switch args[0] {
		case "--downlink":
			for _, gAddr := range gates {
				_, _, _, pushErr := pushOneDownlink(callCtx, gAddr, downlinkNoticeFirst)
				require.NoError(t, pushErr)
			}
			return "DOWNLINK_SENT\n", nil
		case "--downlink-partial":
			_, _, _, pushErr := pushOneDownlink(callCtx, gates[0], downlinkNoticeSecond)
			require.NoError(t, pushErr)
			return "DOWNLINK_PARTIAL\n", nil
		case "--downlink-slow":
			for _, gAddr := range gates {
				_, _, _, pushErr := pushOneDownlink(callCtx, gAddr, downlinkNoticeThird)
				require.NoError(t, pushErr)
			}
			return "DOWNLINK_SLOW_PARTIAL\n", nil
		default:
			t.Fatalf("unexpected subcommand %q", args[0])
			return "", nil
		}
	}

	wantCloseErr := errors.New("injected transport close failure")
	var out bytes.Buffer
	err = runDownlinkToWithCloser(ctx, creds, invoker, &out, func() error { return wantCloseErr })
	require.ErrorIs(t, err, wantCloseErr)
	require.Empty(t, out.String())
}

func TestDownlinkStartRejectsInvalidDomain(t *testing.T) {
	t.Parallel()
	until := time.Now().Add(5 * time.Second)
	for _, bad := range []gatewayDomain{
		{sid: 0, color: demoColor, zone: demoZone},
		{sid: -2, color: demoColor, zone: demoZone},
		{sid: 1, color: "", zone: demoZone},
		{sid: 1, color: "BLUE", zone: demoZone},
		{sid: 1, color: demoColor, zone: 0},
	} {
		_, err := startDownlinkGatewayForDomain(t.Context(), until, bad)
		require.Error(t, err)
	}
}

//nolint:paralleltest // startDownlinkGatewayForDomain uses process-wide security credentials
func TestDownlinkGatewayDomainIsolationAndMatchingDelivery(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	until := time.Now().Add(8 * time.Second)

	wrongColorDomain := gatewayDomain{sid: downlinkTargetSID, color: downlinkWrongColor, zone: demoZone}
	wrongSIDDomain := gatewayDomain{sid: downlinkWrongSID, color: downlinkTargetColor, zone: demoZone}

	gwWrongColor, err := startDownlinkGatewayForDomain(ctx, until, wrongColorDomain)
	require.NoError(t, err)
	defer func() { require.NoError(t, gwWrongColor.stop()) }()

	gwWrongSID, err := startDownlinkGatewayForDomain(ctx, until, wrongSIDDomain)
	require.NoError(t, err)
	defer func() { require.NoError(t, gwWrongSID.stop()) }()

	tWrongColor, err := creds.issuePositiveTicket(101, wrongColorDomain.sid, wrongColorDomain.color)
	require.NoError(t, err)
	cWrongColor, closeWrongColor, err := dialDownlinkClient(ctx, gwWrongColor.tcpAddr, 101, 0, tWrongColor, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeWrongColor()

	tWrongSID, err := creds.issuePositiveTicket(102, wrongSIDDomain.sid, wrongSIDDomain.color)
	require.NoError(t, err)
	cWrongSID, closeWrongSID, err := dialDownlinkClient(ctx, gwWrongSID.tcpAddr, 102, wrongSIDDomain.sid, tWrongSID, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeWrongSID()

	require.NoError(t, waitBroadcastSession(ctx, gwWrongColor.svc, wrongColorDomain.color, wrongColorDomain.sid))
	require.NoError(t, waitBroadcastSession(ctx, gwWrongSID.svc, wrongSIDDomain.color, wrongSIDDomain.sid))

	// Target ("blue", 1) push must never deliver to ("green", 1) or ("blue", 2) gateways.
	require.NoError(t, verifyWrongScopePush(ctx, gwWrongColor.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst))
	require.NoError(t, verifyWrongScopePush(ctx, gwWrongSID.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst))
	require.NoError(t, cWrongColor.expectNoPacket(ctx, 100*time.Millisecond))
	require.NoError(t, cWrongSID.expectNoPacket(ctx, 100*time.Millisecond))

	// Negative check: verifyWrongScopePush must fail when a push actually delivers to a matching domain.
	require.ErrorContains(t, verifyWrongScopePush(ctx, gwWrongColor.grpcAddr, wrongColorDomain.color, wrongColorDomain.sid, "绿服公告"), "非预期投递")
	require.NoError(t, cWrongColor.readNotice(ctx, "绿服公告"))

	// Matching ("blue", 2) push delivers exclusively to cWrongSID on gwWrongSID.
	status, q, f, err := pushOneDownlinkScope(ctx, gwWrongSID.grpcAddr, wrongSIDDomain.color, wrongSIDDomain.sid, "二服公告")
	require.NoError(t, err)
	require.Equal(t, "queued", status)
	require.Equal(t, 1, q)
	require.Zero(t, f)
	require.NoError(t, cWrongSID.readNotice(ctx, "二服公告"))
}

func TestDownlinkTCPBindRetryOnAddrInUse(t *testing.T) {
	t.Parallel()

	t.Run("retries_eaddrinuse_after_clean_stop_and_succeeds", func(t *testing.T) {
		t.Parallel()
		var attempts, stops int
		var created, stopped []*tcp.Server
		ops := gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return fmt.Sprintf("127.0.0.1:%d", 42000+attempts), nil
			},
			newServer: func(string) (*tcp.Server, error) {
				srv := new(tcp.Server)
				created = append(created, srv)
				return srv, nil
			},
			start: func(context.Context, *tcp.Server) error {
				if attempts < 2 {
					return fmt.Errorf("bind failed: %w", syscall.EADDRINUSE)
				}
				return nil
			},
			stop: func(srv *tcp.Server) error {
				stops++
				stopped = append(stopped, srv)
				return nil
			},
		}

		srv, addr, err := startGatewayWithOps(t.Context(), ops)
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1:42002", addr)
		require.Equal(t, 2, attempts)
		require.Equal(t, 1, stops)
		require.Len(t, created, 2)
		require.Same(t, created[0], stopped[0])
		require.Same(t, created[1], srv)
	})

	t.Run("exhausts_bounded_three_attempts", func(t *testing.T) {
		t.Parallel()
		var attempts, stops int
		ops := gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return fmt.Sprintf("127.0.0.1:%d", 42100+attempts), nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start: func(context.Context, *tcp.Server) error {
				return fmt.Errorf("bind failed: %w", syscall.EADDRINUSE)
			},
			stop: func(*tcp.Server) error {
				stops++
				return nil
			},
		}

		srv, addr, err := startGatewayWithOps(t.Context(), ops)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Equal(t, maxGatewayBindAttempts, attempts)
		require.Equal(t, maxGatewayBindAttempts, stops)
	})

	t.Run("stops_immediately_on_cleanup_failure_or_cancel", func(t *testing.T) {
		t.Parallel()
		cleanupErr := errors.New("stop tcp failed")
		var attempts int
		srv, addr, err := startGatewayWithOps(t.Context(), gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:42201", nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start:     func(context.Context, *tcp.Server) error { return syscall.EADDRINUSE },
			stop:      func(*tcp.Server) error { return cleanupErr },
		})
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.ErrorIs(t, err, cleanupErr)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Equal(t, 1, attempts)

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		var canceledAttempts int
		srv, addr, err = startGatewayWithOps(canceled, gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				canceledAttempts++
				return "127.0.0.1:42202", nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start:     func(context.Context, *tcp.Server) error { return syscall.EADDRINUSE },
			stop:      func(*tcp.Server) error { return nil },
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Zero(t, canceledAttempts)
	})
}

type fakeDeadlineSetter struct {
	last time.Time
	err  error
}

func (f *fakeDeadlineSetter) SetReadDeadline(t time.Time) error {
	f.last = t
	return f.err
}

type fakeCodec struct {
	decode func() (xnet.Pack, func(), error)
}

func (*fakeCodec) Encode(xnet.Pack) error               { return nil }
func (f *fakeCodec) Decode() (xnet.Pack, func(), error) { return f.decode() }

type fakeTimeoutNetErr struct{}

func (fakeTimeoutNetErr) Error() string   { return "i/o timeout" }
func (fakeTimeoutNetErr) Timeout() bool   { return true }
func (fakeTimeoutNetErr) Temporary() bool { return true }

func TestDownlinkExpectNoPacketDeadlineAndErrors(t *testing.T) {
	t.Parallel()

	newClient := func(setter readDeadlineSetter, decode func() (xnet.Pack, func(), error)) *downlinkClient {
		return &downlinkClient{
			roomClient: &roomClient{
				uid:    downlinkWSUID,
				codec:  &fakeCodec{decode: decode},
				cipher: xnet.NewUnCryptor(),
			},
			conn: setter,
		}
	}

	t.Run("accepts_net_timeout_and_os_deadline_exceeded", func(t *testing.T) {
		t.Parallel()
		for _, timeoutErr := range []error{fakeTimeoutNetErr{}, os.ErrDeadlineExceeded} {
			setter := &fakeDeadlineSetter{}
			c := newClient(setter, func() (xnet.Pack, func(), error) { return nil, nil, timeoutErr })
			require.NoError(t, c.expectNoPacket(t.Context(), 50*time.Millisecond))
			require.False(t, setter.last.IsZero())
		}
	})

	t.Run("rejects_ctx_shorter_than_quiet_window", func(t *testing.T) {
		t.Parallel()
		setter := &fakeDeadlineSetter{}
		shortCtx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
		defer cancel()
		c := newClient(setter, func() (xnet.Pack, func(), error) { return nil, nil, os.ErrDeadlineExceeded })
		err := c.expectNoPacket(shortCtx, 250*time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("rejects_canceled_ctx_and_non_timeout_errors", func(t *testing.T) {
		t.Parallel()
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		c := newClient(&fakeDeadlineSetter{}, func() (xnet.Pack, func(), error) { return nil, nil, os.ErrDeadlineExceeded })
		require.ErrorIs(t, c.expectNoPacket(canceled, 50*time.Millisecond), context.Canceled)

		for _, readErr := range []error{io.EOF, net.ErrClosed, errors.New("broken pipe")} {
			cErr := newClient(&fakeDeadlineSetter{}, func() (xnet.Pack, func(), error) { return nil, nil, readErr })
			require.ErrorIs(t, cErr.expectNoPacket(t.Context(), 50*time.Millisecond), readErr)
		}

		for _, readErr := range []error{io.EOF, net.ErrClosed} {
			ctxDuringRead, cancelDuringRead := context.WithCancel(t.Context())
			cErr := newClient(&fakeDeadlineSetter{}, func() (xnet.Pack, func(), error) {
				cancelDuringRead()
				return nil, nil, readErr
			})
			err := cErr.expectNoPacket(ctxDuringRead, 50*time.Millisecond)
			require.ErrorIs(t, err, readErr)
			require.NotErrorIs(t, err, context.Canceled)
		}

		ctxTimeoutCancel, cancelTimeoutRead := context.WithCancel(t.Context())
		cTimeout := newClient(&fakeDeadlineSetter{}, func() (xnet.Pack, func(), error) {
			cancelTimeoutRead()
			return nil, nil, os.ErrDeadlineExceeded
		})
		require.ErrorIs(t, cTimeout.expectNoPacket(ctxTimeoutCancel, 50*time.Millisecond), context.Canceled)

		require.Error(t, c.expectNoPacket(t.Context(), 0))
	})

	t.Run("rejects_unexpected_packet", func(t *testing.T) {
		t.Parallel()
		raw, err := proto.Marshal(&pkt.Packet{
			Mod:  service.PublicNoticeMod,
			Seq:  service.PublicNoticeSeq,
			Data: []byte("unexpected"),
		})
		require.NoError(t, err)
		c := newClient(&fakeDeadlineSetter{}, func() (xnet.Pack, func(), error) { return raw, func() {}, nil })
		require.ErrorContains(t, c.expectNoPacket(t.Context(), 50*time.Millisecond), "收到非预期下行包")
	})
}

func TestDownlinkTopologyReverseCleanupOrder(t *testing.T) {
	t.Parallel()

	t.Run("orders_closers_server_stop_finalize_and_cancel", func(t *testing.T) {
		t.Parallel()
		var order []string
		var finalizeCalls int
		topo := &downlinkTopology{
			gw1: &downlinkGateway{
				withdraw: func() { order = append(order, "gw1.stop") },
			},
			cKCP: &downlinkClient{
				roomClient: &roomClient{uid: downlinkKCPUID},
				closeTransport: func() error {
					finalizeCalls++
					order = append(order, "cKCP.finalize")
					return nil
				},
			},
			cancelClients: func() { order = append(order, "cancelClients") },
		}
		topo.closers = append(topo.closers, func() { order = append(order, "c1") })
		topo.setWSClient(nil, func() { order = append(order, "cWS1") })
		topo.closers = append(topo.closers, func() { order = append(order, "cKCP") })

		// Disconnecting WS1 invokes its closer exactly once before topology close.
		require.NoError(t, topo.disconnectWS())
		require.Equal(t, []string{"cWS1"}, order)

		// Reconnected WS2 closes first, then KCP/c1 closers, then server stop,
		// then synchronous cKCP transport finalization, and finally cancelClients.
		topo.setWSClient(nil, func() { order = append(order, "cWS2") })
		require.NoError(t, topo.close())
		require.Equal(t, []string{"cWS1", "cWS2", "cKCP", "c1", "gw1.stop", "cKCP.finalize", "cancelClients"}, order)
		require.Equal(t, 1, finalizeCalls)

		// Second close must be idempotent.
		require.NoError(t, topo.close())
		require.Equal(t, 1, finalizeCalls)
		require.Equal(t, []string{"cWS1", "cWS2", "cKCP", "c1", "gw1.stop", "cKCP.finalize", "cancelClients"}, order)
	})

	t.Run("propagates_finalize_error_without_swallowing", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("kcp session close failed")
		var canceled bool
		topo := &downlinkTopology{
			cKCP: &downlinkClient{
				roomClient:     &roomClient{uid: downlinkKCPUID},
				closeTransport: func() error { return wantErr },
			},
			cancelClients: func() { canceled = true },
		}
		err := topo.close()
		require.ErrorIs(t, err, wantErr)
		require.ErrorContains(t, err, "释放客户端底层传输(uid=202)失败")
		require.True(t, canceled)
	})

	t.Run("disconnect_ws_preserves_first_close_error_and_close_continues_all_cleanup", func(t *testing.T) {
		t.Parallel()
		var order []string
		var ws1Calls, tcpCalls, kcpStreamCalls, kcpSessCalls int
		wantWS1Err := errors.New("ws1 close control frame write failed")

		closeTCP, finalizeTCP := newConnCloser(t.Context(), func() error {
			tcpCalls++
			order = append(order, "c1.close")
			return nil
		})
		closeWS1, finalizeWS1 := newConnCloser(t.Context(), func() error {
			ws1Calls++
			order = append(order, "cWS1.close")
			return wantWS1Err
		})
		closeKCP, finalizeKCP := newKCPTransportCloser(t.Context(), func() error {
			kcpStreamCalls++
			order = append(order, "cKCP.stream")
			return nil
		}, func() error {
			kcpSessCalls++
			order = append(order, "cKCP.session")
			return nil
		})

		topo := &downlinkTopology{
			gw1: &downlinkGateway{
				withdraw: func() { order = append(order, "gw1.stop") },
			},
			c1: &downlinkClient{
				roomClient:     &roomClient{uid: 17},
				closeTransport: finalizeTCP,
			},
			cKCP: &downlinkClient{
				roomClient:     &roomClient{uid: downlinkKCPUID},
				closeTransport: finalizeKCP,
			},
			cancelClients: func() { order = append(order, "cancelClients") },
		}
		topo.closers = append(topo.closers, closeTCP)
		topo.setWSClient(&downlinkClient{
			roomClient:     &roomClient{uid: downlinkWSUID},
			closeTransport: finalizeWS1,
		}, closeWS1)
		topo.closers = append(topo.closers, closeKCP)

		err := topo.disconnectWS()
		require.ErrorIs(t, err, wantWS1Err)
		require.ErrorContains(t, err, "释放客户端底层传输(uid=201)失败")
		require.Equal(t, 1, ws1Calls)
		require.Nil(t, topo.cWS)

		// Repeating disconnectWS after clearing cWS is a safe no-op.
		require.NoError(t, topo.disconnectWS())
		require.Equal(t, 1, ws1Calls)

		// Remaining reverse cleanup still executes completely without double-closing WS1.
		require.NoError(t, topo.close())
		require.Equal(t, 1, ws1Calls)
		require.Equal(t, 1, tcpCalls)
		require.Equal(t, 1, kcpStreamCalls)
		require.Equal(t, 1, kcpSessCalls)
		require.Equal(t, []string{"cWS1.close", "cKCP.stream", "c1.close", "gw1.stop", "cKCP.session", "cancelClients"}, order)
	})

	t.Run("close_joins_ws_tcp_and_kcp_errors_without_aborting_cleanup", func(t *testing.T) {
		t.Parallel()
		var order []string
		wantTCPErr := errors.New("tcp conn close failed")
		wantWSErr := errors.New("ws2 conn close failed")
		wantKCPStreamErr := errors.New("kcp stream close failed")
		wantKCPSessErr := errors.New("kcp session close failed")

		closeTCP, finalizeTCP := newConnCloser(t.Context(), func() error {
			order = append(order, "c1.close")
			return wantTCPErr
		})
		closeWS, finalizeWS := newConnCloser(t.Context(), func() error {
			order = append(order, "cWS.close")
			return wantWSErr
		})
		closeKCP, finalizeKCP := newKCPTransportCloser(t.Context(), func() error {
			order = append(order, "cKCP.stream")
			return wantKCPStreamErr
		}, func() error {
			order = append(order, "cKCP.session")
			return wantKCPSessErr
		})

		topo := &downlinkTopology{
			gw1: &downlinkGateway{
				withdraw: func() { order = append(order, "gw1.stop") },
			},
			c1: &downlinkClient{
				roomClient:     &roomClient{uid: 17},
				closeTransport: finalizeTCP,
			},
			cKCP: &downlinkClient{
				roomClient:     &roomClient{uid: downlinkKCPUID},
				closeTransport: finalizeKCP,
			},
			cancelClients: func() { order = append(order, "cancelClients") },
		}
		topo.closers = append(topo.closers, closeTCP)
		topo.closers = append(topo.closers, closeKCP)
		topo.setWSClient(&downlinkClient{
			roomClient:     &roomClient{uid: downlinkWSUID},
			closeTransport: finalizeWS,
		}, closeWS)

		err := topo.close()
		require.ErrorIs(t, err, wantWSErr)
		require.ErrorIs(t, err, wantTCPErr)
		require.ErrorIs(t, err, wantKCPStreamErr)
		require.ErrorIs(t, err, wantKCPSessErr)
		require.Equal(t, []string{"cWS.close", "cKCP.stream", "c1.close", "gw1.stop", "cKCP.session", "cancelClients"}, order)
	})
}

func TestDownlinkClientCloseErrorAfterSessionDrainedEmitsNoSuccessMarkers(t *testing.T) {
	t.Parallel()
	creds, err := testCredentials()
	require.NoError(t, err)

	newTestGateway := func(t *testing.T, tag string, workerCount int, onStop func()) (*downlinkGateway, []*slowQueueWorker, func()) {
		t.Helper()
		g, withdraw := probe.NewLoopbackGate("", tag, time.Now().Add(5*time.Second))
		domain := gatewayDomain{sid: downlinkTargetSID, color: downlinkTargetColor, zone: demoZone}
		rt := &router.RouteTable{RouteTable: new(offlineDirectory)}
		svc, svcErr := newDomainGatewayService(slog.New(slog.DiscardHandler), domain, rt, nil, nil, g, false)
		require.NoError(t, svcErr)
		gw := &downlinkGateway{
			domain: domain,
			svc:    svc,
			withdraw: func() {
				if onStop != nil {
					onStop()
				}
				withdraw()
			},
		}
		workers, cleanupWorkers, regErr := registerSlowBroadcastWorkers(t.Context(), gw, creds, workerCount)
		require.NoError(t, regErr)
		require.Equal(t, workerCount, svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))
		return gw, workers, func() {
			cleanupWorkers()
			withdraw()
		}
	}

	t.Run("final_ws_and_tcp_close_errors_after_sessions_drop_to_zero", func(t *testing.T) {
		t.Parallel()
		var order []string
		gw, workers, cleanupAll := newTestGateway(t, "close-err-drained-final", 2, func() {
			order = append(order, "gw1.stop")
		})
		defer cleanupAll()

		wantTCPErr := errors.New("tcp socket close failed after peer disconnect")
		wantWSErr := errors.New("ws close control frame write timeout after peer disconnect")

		closeTCP, finalizeTCP := newConnCloser(t.Context(), func() error {
			order = append(order, "c1.close")
			gw.svc.UnregisterBroadcastWorker(workers[0])
			return wantTCPErr
		})
		closeWS, finalizeWS := newConnCloser(t.Context(), func() error {
			order = append(order, "cWS.close")
			gw.svc.UnregisterBroadcastWorker(workers[1])
			return wantWSErr
		})

		topo := &downlinkTopology{
			gw1:          gw,
			drainTimeout: 200 * time.Millisecond,
			c1: &downlinkClient{
				roomClient:     &roomClient{uid: 17},
				closeTransport: finalizeTCP,
			},
			closers:       []func(){closeTCP},
			cancelClients: func() { order = append(order, "cancelClients") },
		}
		topo.setWSClient(&downlinkClient{
			roomClient:     &roomClient{uid: downlinkWSUID},
			closeTransport: finalizeWS,
		}, closeWS)

		var out bytes.Buffer
		finishErr := finishDownlink(t.Context(), topo, &out, nil)
		require.Zero(t, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))
		require.ErrorIs(t, finishErr, wantWSErr)
		require.ErrorIs(t, finishErr, wantTCPErr)
		require.NotErrorIs(t, finishErr, context.DeadlineExceeded)
		require.Equal(t, []string{"cWS.close", "c1.close", "gw1.stop", "cancelClients"}, order)
		require.Empty(t, out.String())
		require.False(t, hasStandaloneLine(out.String(), downlinkSlowOKLine))
		require.False(t, hasStandaloneLine(out.String(), downlinkTransportOKLine))
		require.False(t, hasStandaloneLine(out.String(), downlinkOKLine))
	})

	t.Run("step1_disconnect_ws_error_after_session_count_drops_emits_no_success_markers", func(t *testing.T) {
		t.Parallel()
		var order []string
		gw, workers, cleanupAll := newTestGateway(t, "close-err-drained-step1", 3, func() {
			order = append(order, "gw1.stop")
		})
		defer cleanupAll()

		wantWS1Err := errors.New("step1 ws close socket failure after unregister")
		closeTCP, finalizeTCP := newConnCloser(t.Context(), func() error {
			order = append(order, "c1.close")
			gw.svc.UnregisterBroadcastWorker(workers[0])
			return nil
		})
		closeWS1, finalizeWS1 := newConnCloser(t.Context(), func() error {
			order = append(order, "cWS1.close")
			gw.svc.UnregisterBroadcastWorker(workers[1])
			return wantWS1Err
		})
		closeKCP, finalizeKCP := newKCPTransportCloser(t.Context(), func() error {
			order = append(order, "cKCP.stream")
			gw.svc.UnregisterBroadcastWorker(workers[2])
			return nil
		}, func() error {
			order = append(order, "cKCP.session")
			return nil
		})

		topo := &downlinkTopology{
			gw1:          gw,
			drainTimeout: 200 * time.Millisecond,
			c1: &downlinkClient{
				roomClient:     &roomClient{uid: 17},
				closeTransport: finalizeTCP,
			},
			cKCP: &downlinkClient{
				roomClient:     &roomClient{uid: downlinkKCPUID},
				closeTransport: finalizeKCP,
			},
			closers:       []func(){closeTCP},
			cancelClients: func() { order = append(order, "cancelClients") },
		}
		topo.setWSClient(&downlinkClient{
			roomClient:     &roomClient{uid: downlinkWSUID},
			closeTransport: finalizeWS1,
		}, closeWS1)
		topo.closers = append(topo.closers, closeKCP)

		var out bytes.Buffer
		runErr := func() (err error) {
			defer func() { err = errors.Join(err, topo.close()) }()
			if dErr := topo.disconnectWS(); dErr != nil {
				return fmt.Errorf("步骤 1 关闭旧 WS 客户端失败: %w", dErr)
			}
			return finishDownlink(t.Context(), topo, &out, nil)
		}()

		require.Zero(t, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))
		require.ErrorIs(t, runErr, wantWS1Err)
		require.NotErrorIs(t, runErr, context.DeadlineExceeded)
		require.Equal(t, []string{"cWS1.close", "cKCP.stream", "c1.close", "gw1.stop", "cKCP.session", "cancelClients"}, order)
		require.Empty(t, out.String())
	})

	t.Run("real_wsconn_close_error_after_session_drained_emits_no_success_markers", func(t *testing.T) {
		t.Parallel()
		var order []string
		gw, workers, cleanupAll := newTestGateway(t, "real-wsconn-close-err-drained", 1, func() {
			order = append(order, "gw1.stop")
		})
		defer cleanupAll()

		cliWS, _, cleanupPair := makeRealPipeWebSocketPair(t)
		defer cleanupPair()

		// Without a peer reading from net.Pipe, the real WebSocketConn.Close() hits its control-frame
		// write timeout while the server session count has already dropped 1 -> 0.
		gw.svc.UnregisterBroadcastWorker(workers[0])
		require.Zero(t, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))

		closeWS, finalizeWS := newConnCloser(t.Context(), cliWS.Close)
		topo := &downlinkTopology{
			gw1:           gw,
			drainTimeout:  200 * time.Millisecond,
			cancelClients: func() { order = append(order, "cancelClients") },
		}
		topo.setWSClient(&downlinkClient{
			roomClient:     &roomClient{uid: downlinkWSUID},
			conn:           cliWS,
			closeTransport: finalizeWS,
		}, closeWS)

		var out bytes.Buffer
		finishErr := finishDownlink(t.Context(), topo, &out, nil)
		require.Error(t, finishErr)
		require.ErrorContains(t, finishErr, "释放客户端底层传输(uid=201)失败")
		require.ErrorContains(t, finishErr, "write close message failed")
		require.NotErrorIs(t, finishErr, context.DeadlineExceeded)
		require.Equal(t, []string{"gw1.stop", "cancelClients"}, order)
		require.Empty(t, out.String())
	})
}

//nolint:paralleltest // uses process-wide security credentials via testCredentials
func TestDownlinkTopologyDrainTimeoutContinuesCleanup(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	g, withdraw := probe.NewLoopbackGate("", "drain-timeout", time.Now().Add(5*time.Second))
	defer withdraw()
	domain := gatewayDomain{sid: downlinkTargetSID, color: downlinkTargetColor, zone: demoZone}
	rt := &router.RouteTable{RouteTable: new(offlineDirectory)}
	svc, err := newDomainGatewayService(slog.New(slog.DiscardHandler), domain, rt, nil, nil, g, false)
	require.NoError(t, err)

	var order []string
	gw := &downlinkGateway{
		domain:   domain,
		svc:      svc,
		withdraw: func() { order = append(order, "gw1.stop") },
	}
	_, cleanupWorker, err := registerSlowBroadcastWorkers(t.Context(), gw, creds, 1)
	require.NoError(t, err)
	defer cleanupWorker()

	wantFinalizeErr := errors.New("kcp transport finalize failed")
	topo := &downlinkTopology{
		gw1:          gw,
		drainTimeout: 25 * time.Millisecond,
		cKCP: &downlinkClient{
			roomClient: &roomClient{uid: downlinkKCPUID},
			closeTransport: func() error {
				order = append(order, "cKCP.finalize")
				return wantFinalizeErr
			},
		},
		closers:       []func(){func() { order = append(order, "cKCP.stream") }},
		cancelClients: func() { order = append(order, "cancelClients") },
	}
	closeErr := topo.close()
	require.ErrorIs(t, closeErr, context.DeadlineExceeded)
	require.ErrorIs(t, closeErr, wantFinalizeErr)
	require.ErrorContains(t, closeErr, "广播会话归零失败")
	require.ErrorContains(t, closeErr, "当前 1")
	require.ErrorContains(t, closeErr, "释放客户端底层传输(uid=202)失败")
	require.Equal(t, []string{"cKCP.stream", "gw1.stop", "cKCP.finalize", "cancelClients"}, order)
}

type funcWriter struct {
	write func([]byte) (int, error)
}

func (w funcWriter) Write(p []byte) (int, error) {
	return w.write(p)
}

func TestWriteDownlinkSuccessMarkersCancellationAndErrors(t *testing.T) {
	t.Parallel()

	wantPayload := downlinkSlowOKLine + "\n" + downlinkTransportOKLine + "\n" + downlinkOKLine + "\n"

	t.Run("writes_all_three_markers_in_single_write", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		var writes int
		w := funcWriter{write: func(p []byte) (int, error) {
			writes++
			return buf.Write(p)
		}}
		require.NoError(t, writeDownlinkSuccessMarkers(t.Context(), w))
		require.Equal(t, 1, writes)
		require.Equal(t, wantPayload, buf.String())
	})

	t.Run("canceled_before_write_emits_nothing", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var buf bytes.Buffer
		var writes int
		w := funcWriter{write: func(p []byte) (int, error) {
			writes++
			return buf.Write(p)
		}}
		err := writeDownlinkSuccessMarkers(ctx, w)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, writes)
		require.Empty(t, buf.String())
	})

	t.Run("canceled_during_write_still_succeeds_after_full_write", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var buf bytes.Buffer
		var writes int
		w := funcWriter{write: func(p []byte) (int, error) {
			writes++
			n, err := buf.Write(p)
			cancel()
			return n, err
		}}
		require.NoError(t, writeDownlinkSuccessMarkers(ctx, w))
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Equal(t, 1, writes)
		require.Equal(t, wantPayload, buf.String())
	})

	t.Run("short_write_and_physical_write_errors_reported", func(t *testing.T) {
		t.Parallel()
		shortWriter := funcWriter{write: func(p []byte) (int, error) {
			return len(p) - 1, nil
		}}
		require.ErrorIs(t, writeDownlinkSuccessMarkers(t.Context(), shortWriter), io.ErrShortWrite)

		wantErr := errors.New("broken stdout pipe")
		failWriter := funcWriter{write: func(p []byte) (int, error) {
			return 5, wantErr
		}}
		require.ErrorIs(t, writeDownlinkSuccessMarkers(t.Context(), failWriter), wantErr)

		require.Error(t, writeDownlinkSuccessMarkers(t.Context(), nil))
	})
}
