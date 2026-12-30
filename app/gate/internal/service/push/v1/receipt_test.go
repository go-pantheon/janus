package v1

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type stubBroadcaster struct {
	fn func(ctx context.Context, color string, sid int64, pack xnet.Pack) (int, int, error)
}

func (b stubBroadcaster) BroadcastPublicNotice(ctx context.Context, color string, sid int64, pack xnet.Pack) (int, int, error) {
	return b.fn(ctx, color, sid, pack)
}

func TestPushServiceResultTrailers(t *testing.T) {
	t.Parallel()

	g := admission.New()
	until := time.Now().Add(10 * time.Second)
	for _, check := range []admission.Check{
		admission.Registration, admission.Player, admission.Room, admission.Publication,
	} {
		g.ReportUntil(check, until, nil)
	}

	var (
		qOut         int
		fOut         int
		errOut       error
		invalidCalls atomic.Int32
	)
	ps, err := newPushServiceWithBroadcaster(
		slog.New(slog.DiscardHandler),
		stubBroadcaster{fn: func(_ context.Context, color string, sid int64, pack xnet.Pack) (int, int, error) {
			if color != "blue" || sid != 1 || len(pack) == 0 {
				invalidCalls.Add(1)
			}
			return qOut, fOut, errOut
		}},
		g,
		[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
	)
	require.NoError(t, err)

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	pushv1.RegisterPushServiceServer(srv, ps)
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve grpc: %v", err)
		}
	}()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(
		"passthrough:///"+lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithNoProxy(),
		grpc.WithDisableRetry(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	client := pushv1.NewPushServiceClient(conn)
	ctx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs(
		MetadataColor, "blue",
		MetadataSID, "1",
	))
	req := &pushv1.PushRequest{
		Body: &pushv1.PushBody{
			Mod:         service.PublicNoticeMod,
			Seq:         service.PublicNoticeSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte("公告一"),
		},
	}

	for _, tc := range []struct {
		name       string
		q, f       int
		wantPushed bool
		wantQ      string
		wantF      string
	}{
		{name: "queued", q: 2, f: 0, wantPushed: true, wantQ: "2", wantF: "0"},
		{name: "empty", q: 0, f: 0, wantPushed: false, wantQ: "0", wantF: "0"},
		{name: "partial", q: 1, f: 1, wantPushed: false, wantQ: "1", wantF: "1"},
		{name: "failed", q: 0, f: 2, wantPushed: false, wantQ: "0", wantF: "2"},
	} {
		qOut, fOut, errOut = tc.q, tc.f, nil
		var tr metadata.MD
		resp, callErr := client.Push(ctx, req, grpc.Trailer(&tr))
		require.NoError(t, callErr, tc.name)
		require.NotNil(t, resp, tc.name)
		require.Equal(t, tc.wantPushed, resp.Pushed, tc.name)
		require.Equal(t, []string{tc.wantQ}, tr.Get(TrailerQueued), tc.name)
		require.Equal(t, []string{tc.wantF}, tr.Get(TrailerFailed), tc.name)
		require.Empty(t, tr.Get(TrailerRejected), tc.name)
	}

	// Drain error before enqueue returns Unavailable with no trailers.
	qOut, fOut, errOut = 0, 0, admission.ErrClosed
	var tr metadata.MD
	resp, err := client.Push(ctx, req, grpc.Trailer(&tr))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, resp)
	require.Empty(t, tr.Get(TrailerRejected))
	require.Empty(t, tr.Get(TrailerQueued))
	require.Empty(t, tr.Get(TrailerFailed))

	// Batch concurrency limit returns Unavailable with no trailers.
	qOut, fOut, errOut = 0, 0, service.ErrBroadcastBusy
	tr = nil
	resp, err = client.Push(ctx, req, grpc.Trailer(&tr))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, resp)
	require.Empty(t, tr.Get(TrailerRejected))
	require.Empty(t, tr.Get(TrailerQueued))
	require.Empty(t, tr.Get(TrailerFailed))

	// Real deadline/cancel returns DeadlineExceeded/Canceled (unknown, no trailers).
	for _, tc := range []struct {
		name     string
		err      error
		wantCode codes.Code
	}{
		{name: "deadline", err: context.DeadlineExceeded, wantCode: codes.DeadlineExceeded},
		{name: "canceled", err: context.Canceled, wantCode: codes.Canceled},
	} {
		qOut, fOut, errOut = 0, 0, tc.err
		tr = nil
		resp, callErr := client.Push(ctx, req, grpc.Trailer(&tr))
		require.Equal(t, tc.wantCode, status.Code(callErr), tc.name)
		require.Nil(t, resp, tc.name)
		require.Empty(t, tr.Get(TrailerRejected), tc.name)
		require.Empty(t, tr.Get(TrailerQueued), tc.name)
		require.Empty(t, tr.Get(TrailerFailed), tc.name)
	}
	require.Zero(t, invalidCalls.Load())
}

type captureTrailerStream struct {
	mu      sync.Mutex
	trailer metadata.MD
}

func (s *captureTrailerStream) Method() string               { return "/gate.service.push.v1.PushService/Push" }
func (s *captureTrailerStream) SetHeader(metadata.MD) error  { return nil }
func (s *captureTrailerStream) SendHeader(metadata.MD) error { return nil }
func (s *captureTrailerStream) SetTrailer(md metadata.MD) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trailer = metadata.Join(s.trailer, md)
	return nil
}

func (s *captureTrailerStream) snapshot() metadata.MD {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trailer.Copy()
}

func newReadyTestGate(t *testing.T) *admission.Gate {
	t.Helper()
	g := admission.New()
	until := time.Now().Add(time.Minute)
	for _, check := range []admission.Check{
		admission.Registration, admission.Player, admission.Room, admission.Publication,
	} {
		g.ReportUntil(check, until, nil)
	}
	return g
}

func holdPushGateLock(t *testing.T, g *admission.Gate, until time.Time) func() {
	t.Helper()
	locked := make(chan struct{})
	releaseCh := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	release := func() {
		once.Do(func() {
			close(releaseCh)
			<-done
		})
	}
	t.Cleanup(release)
	go func() {
		defer close(done)
		g.ReportUntil(admission.Publication, until, func() {
			close(locked)
			<-releaseCh
		})
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting to hold push gate lock")
	}
	return release
}

func newIncomingPushCtx(parent context.Context, stream *captureTrailerStream) context.Context {
	ctx := peer.NewContext(parent, &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 41001}})
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(
		MetadataColor, "blue",
		MetadataSID, "1",
	))
	return grpc.NewContextWithServerTransportStream(ctx, stream)
}

func TestPushServiceUpstreamContextAndGateReadyBoundary(t *testing.T) {
	t.Parallel()

	req := &pushv1.PushRequest{
		Body: &pushv1.PushBody{
			Mod:  service.PublicNoticeMod,
			Seq:  service.PublicNoticeSeq,
			Data: []byte("边界校验"),
		},
	}

	t.Run("pre-call Ready block cancel overlaps Drain returns Canceled without trailer", func(t *testing.T) {
		t.Parallel()
		g := newReadyTestGate(t)
		_, drainErr := g.Drain(g.ID())
		require.NoError(t, drainErr)
		releaseGate := holdPushGateLock(t, g, time.Now().Add(time.Minute))

		var broadcastCalls atomic.Int32
		ps, err := newPushServiceWithBroadcaster(
			slog.New(slog.DiscardHandler),
			stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
				broadcastCalls.Add(1)
				return 1, 0, nil
			}},
			g,
			[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
		)
		require.NoError(t, err)

		stream := &captureTrailerStream{}
		ctx, cancel := context.WithCancel(newIncomingPushCtx(t.Context(), stream))
		started := make(chan struct{})
		errCh := make(chan error, 1)
		go func() {
			close(started)
			_, callErr := ps.Push(ctx, req)
			errCh <- callErr
		}()
		<-started
		cancel()
		releaseGate()

		select {
		case callErr := <-errCh:
			require.Equal(t, codes.Canceled, status.Code(callErr))
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Push after cancel")
		}
		require.Zero(t, broadcastCalls.Load())
		require.Empty(t, stream.snapshot())
	})

	t.Run("pre-call Ready block expires while ready returns DeadlineExceeded without calling broadcast", func(t *testing.T) {
		t.Parallel()
		g := newReadyTestGate(t)
		releaseGate := holdPushGateLock(t, g, time.Now().Add(time.Minute))

		var broadcastCalls atomic.Int32
		ps, err := newPushServiceWithBroadcaster(
			slog.New(slog.DiscardHandler),
			stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
				broadcastCalls.Add(1)
				return 1, 0, nil
			}},
			g,
			[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
		)
		require.NoError(t, err)

		stream := &captureTrailerStream{}
		ctx, cancel := context.WithTimeout(newIncomingPushCtx(t.Context(), stream), 40*time.Millisecond)
		defer cancel()
		started := make(chan struct{})
		errCh := make(chan error, 1)
		go func() {
			close(started)
			_, callErr := ps.Push(ctx, req)
			errCh <- callErr
		}()
		<-started
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upstream deadline")
		}
		releaseGate()

		select {
		case callErr := <-errCh:
			require.Equal(t, codes.DeadlineExceeded, status.Code(callErr))
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Push after deadline")
		}
		require.Zero(t, broadcastCalls.Load())
		require.Empty(t, stream.snapshot())
	})

	t.Run("pre-call Ready false within deadline returns Unavailable contrast", func(t *testing.T) {
		t.Parallel()
		g := newReadyTestGate(t)
		_, drainErr := g.Drain(g.ID())
		require.NoError(t, drainErr)

		var broadcastCalls atomic.Int32
		ps, err := newPushServiceWithBroadcaster(
			slog.New(slog.DiscardHandler),
			stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
				broadcastCalls.Add(1)
				return 1, 0, nil
			}},
			g,
			[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
		)
		require.NoError(t, err)

		stream := &captureTrailerStream{}
		resp, callErr := ps.Push(newIncomingPushCtx(t.Context(), stream), req)
		require.Equal(t, codes.Unavailable, status.Code(callErr))
		require.Nil(t, resp)
		require.Zero(t, broadcastCalls.Load())
		require.Empty(t, stream.snapshot())
	})

	t.Run("upstream cancel beats business error mapping and prevents trailers", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			q, f int
			err  error
		}{
			{name: "ErrClosed", err: admission.ErrClosed},
			{name: "OK receipt", q: 1, f: 0, err: nil},
		} {
			g := newReadyTestGate(t)
			stream := &captureTrailerStream{}
			ctx, cancel := context.WithCancel(newIncomingPushCtx(t.Context(), stream))
			ps, err := newPushServiceWithBroadcaster(
				slog.New(slog.DiscardHandler),
				stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
					cancel()
					return tc.q, tc.f, tc.err
				}},
				g,
				[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
			)
			require.NoError(t, err)

			resp, callErr := ps.Push(ctx, req)
			require.Equal(t, codes.Canceled, status.Code(callErr), tc.name)
			require.Nil(t, resp, tc.name)
			require.Empty(t, stream.snapshot(), tc.name)
		}
	})
}

type laggingDeadlineCtx struct {
	context.Context
	deadline atomic.Pointer[time.Time]
}

func newLaggingDeadlineCtx(parent context.Context, deadline time.Time) *laggingDeadlineCtx {
	c := &laggingDeadlineCtx{Context: parent}
	d := deadline
	c.deadline.Store(&d)
	return c
}

func (c *laggingDeadlineCtx) setDeadline(deadline time.Time) {
	d := deadline
	c.deadline.Store(&d)
}

func (c *laggingDeadlineCtx) Deadline() (time.Time, bool) {
	return *c.deadline.Load(), true
}

func (c *laggingDeadlineCtx) Err() error { return c.Context.Err() }

func waitTimerElapsed(t *testing.T, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.Context().Done():
		t.Fatal("test context canceled while waiting for timer")
	}
}

func TestPushServiceAbsoluteDeadlineBeforeTimerCancel(t *testing.T) {
	t.Parallel()

	req := &pushv1.PushRequest{
		Body: &pushv1.PushBody{
			Mod:  service.PublicNoticeMod,
			Seq:  service.PublicNoticeSeq,
			Data: []byte("绝对期限裁决"),
		},
	}

	t.Run("helper checks ctx.Err before absolute deadline", func(t *testing.T) {
		t.Parallel()
		now := time.Now()
		canceledParent, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, checkPushUpstreamContext(newLaggingDeadlineCtx(canceledParent, now.Add(-time.Second)), now), context.Canceled)
		require.ErrorIs(t, checkPushUpstreamContext(newLaggingDeadlineCtx(t.Context(), now), now), context.DeadlineExceeded)
		require.ErrorIs(t, checkPushUpstreamContext(newLaggingDeadlineCtx(t.Context(), now.Add(-time.Millisecond)), now), context.DeadlineExceeded)
		require.NoError(t, checkPushUpstreamContext(newLaggingDeadlineCtx(t.Context(), now.Add(time.Second)), now))
	})

	t.Run("entry already past deadline with nil Err returns DeadlineExceeded without Ready or broadcast", func(t *testing.T) {
		t.Parallel()
		g := newReadyTestGate(t)
		_, drainErr := g.Drain(g.ID())
		require.NoError(t, drainErr)

		var broadcastCalls atomic.Int32
		ps, err := newPushServiceWithBroadcaster(
			slog.New(slog.DiscardHandler),
			stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
				broadcastCalls.Add(1)
				return 1, 0, nil
			}},
			g,
			[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
		)
		require.NoError(t, err)

		stream := &captureTrailerStream{}
		ctx := newLaggingDeadlineCtx(newIncomingPushCtx(t.Context(), stream), time.Now().Add(-time.Millisecond))
		require.NoError(t, ctx.Err())

		resp, callErr := ps.Push(ctx, req)
		require.Equal(t, codes.DeadlineExceeded, status.Code(callErr))
		require.Nil(t, resp)
		require.Zero(t, broadcastCalls.Load())
		require.Empty(t, stream.snapshot())
	})

	for _, drained := range []bool{true, false} {
		name := "Gate.Ready block past deadline with nil Err while ready"
		if drained {
			name = "Gate.Ready block past deadline with nil Err while drained"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newReadyTestGate(t)
			if drained {
				_, drainErr := g.Drain(g.ID())
				require.NoError(t, drainErr)
			}
			releaseGate := holdPushGateLock(t, g, time.Now().Add(time.Minute))

			var broadcastCalls atomic.Int32
			ps, err := newPushServiceWithBroadcaster(
				slog.New(slog.DiscardHandler),
				stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
					broadcastCalls.Add(1)
					return 1, 0, nil
				}},
				g,
				[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
			)
			require.NoError(t, err)

			stream := &captureTrailerStream{}
			// Deadline is live on entry so Push enters s.gate.Ready() and blocks on g.mu,
			// then expires before releaseGate() while ctx.Err() remains nil.
			ctx := newLaggingDeadlineCtx(newIncomingPushCtx(t.Context(), stream), time.Now().Add(35*time.Millisecond))
			started := make(chan struct{})
			errCh := make(chan error, 1)
			go func() {
				close(started)
				_, callErr := ps.Push(ctx, req)
				errCh <- callErr
			}()
			<-started
			waitTimerElapsed(t, 55*time.Millisecond)
			require.NoError(t, ctx.Err(), "timer cancel notification has not fired")
			releaseGate()

			select {
			case callErr := <-errCh:
				require.Equal(t, codes.DeadlineExceeded, status.Code(callErr))
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Push after Gate.Ready release")
			}
			require.Zero(t, broadcastCalls.Load())
			require.Empty(t, stream.snapshot())
		})
	}

	t.Run("post-broadcast deadline elapsed with nil Err beats ErrClosed and prevents OK trailers", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			q, f int
			err  error
		}{
			{name: "ErrClosed", err: admission.ErrClosed},
			{name: "ErrBroadcastBusy", err: service.ErrBroadcastBusy},
			{name: "OK receipt", q: 2, f: 0, err: nil},
		} {
			g := newReadyTestGate(t)
			stream := &captureTrailerStream{}
			ctx := newLaggingDeadlineCtx(newIncomingPushCtx(t.Context(), stream), time.Now().Add(time.Minute))
			ps, err := newPushServiceWithBroadcaster(
				slog.New(slog.DiscardHandler),
				stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
					ctx.setDeadline(time.Now().Add(-time.Millisecond))
					return tc.q, tc.f, tc.err
				}},
				g,
				[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
			)
			require.NoError(t, err)

			resp, callErr := ps.Push(ctx, req)
			require.NoError(t, ctx.Err(), tc.name)
			require.Equal(t, codes.DeadlineExceeded, status.Code(callErr), tc.name)
			require.Nil(t, resp, tc.name)
			require.Empty(t, stream.snapshot(), tc.name)
		}
	})

	t.Run("adjacent contrasts with future deadline preserve Unavailable and OK trailers", func(t *testing.T) {
		t.Parallel()
		gReady := newReadyTestGate(t)
		streamOK := &captureTrailerStream{}
		ctxOK := newLaggingDeadlineCtx(newIncomingPushCtx(t.Context(), streamOK), time.Now().Add(time.Minute))
		psOK, err := newPushServiceWithBroadcaster(
			slog.New(slog.DiscardHandler),
			stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
				return 1, 0, nil
			}},
			gReady,
			[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
		)
		require.NoError(t, err)
		resp, callErr := psOK.Push(ctxOK, req)
		require.NoError(t, callErr)
		require.NotNil(t, resp)
		require.True(t, resp.Pushed)
		require.Equal(t, []string{"1"}, streamOK.snapshot().Get(TrailerQueued))
		require.Equal(t, []string{"0"}, streamOK.snapshot().Get(TrailerFailed))

		gDrained := newReadyTestGate(t)
		_, drainErr := gDrained.Drain(gDrained.ID())
		require.NoError(t, drainErr)
		streamDrained := &captureTrailerStream{}
		ctxDrained := newLaggingDeadlineCtx(newIncomingPushCtx(t.Context(), streamDrained), time.Now().Add(time.Minute))
		var broadcastCalls atomic.Int32
		psDrained, err := newPushServiceWithBroadcaster(
			slog.New(slog.DiscardHandler),
			stubBroadcaster{fn: func(_ context.Context, _ string, _ int64, _ xnet.Pack) (int, int, error) {
				broadcastCalls.Add(1)
				return 1, 0, nil
			}},
			gDrained,
			[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
		)
		require.NoError(t, err)
		resp, callErr = psDrained.Push(ctxDrained, req)
		require.Equal(t, codes.Unavailable, status.Code(callErr))
		require.Nil(t, resp)
		require.Zero(t, broadcastCalls.Load())
		require.Empty(t, streamDrained.snapshot())
	})
}
