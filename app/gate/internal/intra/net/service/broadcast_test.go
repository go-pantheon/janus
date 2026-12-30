package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type fakeBroadcastWorker struct {
	xnet.Worker
	wid     uint64
	session xnet.Session
	pushFn  func(context.Context, xnet.Pack, xnet.WriteGuard) error
}

func (w *fakeBroadcastWorker) Push(ctx context.Context, pack xnet.Pack) error {
	return w.PushGuarded(ctx, pack, xnet.WriteGuard{})
}

func (w *fakeBroadcastWorker) PushGuarded(ctx context.Context, pack xnet.Pack, guard xnet.WriteGuard) error {
	if w.pushFn != nil {
		return w.pushFn(ctx, pack, guard)
	}
	return nil
}

func (w *fakeBroadcastWorker) WID() uint64           { return w.wid }
func (w *fakeBroadcastWorker) Session() xnet.Session { return w.session }

var _ xnet.Worker = (*fakeBroadcastWorker)(nil)

func newReadyGate(t *testing.T) *admission.Gate {
	t.Helper()
	g := admission.New()
	until := time.Now().Add(10 * time.Second)
	for _, check := range []admission.Check{
		admission.Registration, admission.Player, admission.Room, admission.Publication,
	} {
		g.ReportUntil(check, until, nil)
	}
	require.True(t, g.Ready())
	return g
}

func connectBroadcastWorker(
	t *testing.T,
	svc *Service,
	wid uint64,
	uid int64,
	color string,
	sid int64,
	pushFn func(context.Context, xnet.Pack, xnet.WriteGuard) error,
) *fakeBroadcastWorker {
	t.Helper()
	workerCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	baseSession := xnet.NewSession(uid, color, 1, xnet.WithSID(sid))
	ss := svc.routes.Authenticated(workerCtx, baseSession)
	require.NoError(t, svc.OnConnected(workerCtx, ss))
	w := &fakeBroadcastWorker{wid: wid, session: ss, pushFn: pushFn}
	require.NoError(t, svc.RegisterBroadcastWorker(w))
	return w
}

func TestBroadcastValidation(t *testing.T) {
	t.Parallel()

	for _, okColor := range []string{"a", "blue", "prod-blue-1", "a0123456789012345678901234567890"} {
		require.True(t, ValidBroadcastColor(okColor), okColor)
	}
	for _, badColor := range []string{
		"", "Blue", "1blue", "-blue", "blue_1", "blue ", " blue",
		"a01234567890123456789012345678901",
	} {
		require.False(t, ValidBroadcastColor(badColor), badColor)
	}

	for raw, want := range map[string]int64{"1": 1, "42": 42, "9223372036854775807": 9223372036854775807} {
		got, ok := ParseBroadcastSID(raw)
		require.True(t, ok, raw)
		require.Equal(t, want, got)
	}
	for _, badSID := range []string{"", "0", "-1", "+1", "01", " 1", "1 ", "9223372036854775808", "abc"} {
		_, ok := ParseBroadcastSID(badSID)
		require.False(t, ok, badSID)
	}

	require.Equal(t, int32(7), PublicNoticeMod)
	require.Equal(t, int32(climod.ModuleID_Announcement), PublicNoticeMod)
	require.Equal(t, int32(1), PublicNoticeSeq)
	require.Equal(t, int32(cliseq.AnnouncementSeq_PublicNotice), PublicNoticeSeq)

	raw, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("公告一"))
	require.NoError(t, err)
	var p clipkt.Packet
	require.NoError(t, proto.Unmarshal(raw, &p))
	require.Equal(t, PublicNoticeMod, p.Mod)
	require.Equal(t, PublicNoticeSeq, p.Seq)
	require.Zero(t, p.Obj)
	require.Zero(t, p.DataVersion)
	require.Zero(t, p.Index)
	require.Equal(t, "公告一", string(p.Data))

	// Exact 1024-byte UTF-8 boundary succeeds; 1025 fails.
	require.NoError(t, ValidatePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte(strings.Repeat("a", MaxPublicNoticeBytes))))
	require.ErrorIs(t, ValidatePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte(strings.Repeat("a", MaxPublicNoticeBytes+1))), ErrInvalidBroadcast)

	// Reject wrong header fields, empty payload, invalid UTF-8, and control chars.
	require.ErrorIs(t, ValidatePublicNoticePacket(6, 1, 0, 0, []byte("hi")), ErrInvalidBroadcast)
	require.ErrorIs(t, ValidatePublicNoticePacket(7, 2, 0, 0, []byte("hi")), ErrInvalidBroadcast)
	require.ErrorIs(t, ValidatePublicNoticePacket(7, 1, 17, 0, []byte("hi")), ErrInvalidBroadcast)
	require.ErrorIs(t, ValidatePublicNoticePacket(7, 1, 0, 1, []byte("hi")), ErrInvalidBroadcast)
	require.ErrorIs(t, ValidatePublicNoticePacket(7, 1, 0, 0, nil), ErrInvalidBroadcast)
	require.ErrorIs(t, ValidatePublicNoticePacket(7, 1, 0, 0, []byte{0xff, 0xfe}), ErrInvalidBroadcast)
	for _, ctrl := range []string{"a\nb", "a\rb", "a\tb", "a\x00b", "a\x7fb", "a\u0085b"} {
		require.ErrorIs(t, ValidatePublicNoticePacket(7, 1, 0, 0, []byte(ctrl)), ErrInvalidBroadcast, "%q", ctrl)
	}
}

func TestBroadcastGenerationCutoverAndSafeUnregister(t *testing.T) {
	t.Parallel()

	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("公告一"))
	require.NoError(t, err)

	var (
		mu          sync.Mutex
		oldGuard    xnet.WriteGuard
		oldEnqueued atomic.Int32
		newEnqueued atomic.Int32
		inPush      = make(chan struct{})
		releasePush = make(chan struct{})
	)

	w1 := connectBroadcastWorker(t, svc, 1, 17, "blue", 1, func(_ context.Context, _ xnet.Pack, guard xnet.WriteGuard) error {
		mu.Lock()
		oldGuard = guard
		mu.Unlock()
		if oldEnqueued.Add(1) == 1 {
			close(inPush)
			<-releasePush
		}
		return nil
	})

	// Run broadcast concurrently with Connect cutover to generation 2 (same color + uid).
	broadcastDone := make(chan error, 1)
	go func() {
		q, f, bErr := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
		if bErr != nil || q != 1 || f != 0 {
			broadcastDone <- errors.New("unexpected first broadcast result")
			return
		}
		broadcastDone <- nil
	}()

	<-inPush

	// Start generation-2 Connect while generation-1 push holds the per-principal lock.
	gen2Ctx, cancelGen2 := context.WithCancel(t.Context())
	t.Cleanup(cancelGen2)
	ss2 := svc.routes.Authenticated(gen2Ctx, xnet.NewSession(17, "blue", 1, xnet.WithSID(1)))
	connectDone := make(chan error, 1)
	go func() {
		connectDone <- svc.OnConnected(gen2Ctx, ss2)
	}()

	// Connect must wait for the in-progress single-connection enqueue to finish, then cut over.
	select {
	case err := <-connectDone:
		t.Fatalf("Connect completed before in-progress enqueue released lock: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(releasePush)
	require.NoError(t, <-broadcastDone)
	require.NoError(t, <-connectDone)

	// Already-enqueued guard on old generation now fails BeforeWrite because gen 1 is retired.
	mu.Lock()
	guardBeforeWrite := oldGuard.BeforeWrite
	mu.Unlock()
	require.NotNil(t, guardBeforeWrite)
	require.False(t, guardBeforeWrite())

	// Even before old worker disconnects, old reference MUST NEVER receive a new enqueue.
	q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 0, q)
	require.Equal(t, 0, f)
	require.Equal(t, int32(1), oldEnqueued.Load())

	// Register gen-2 worker, then run late afterDisconnect for gen-1 worker.
	w2 := &fakeBroadcastWorker{
		wid:     2,
		session: ss2,
		pushFn: func(_ context.Context, _ xnet.Pack, guard xnet.WriteGuard) error {
			require.NotNil(t, guard.BeforeWrite)
			require.True(t, guard.BeforeWrite())
			newEnqueued.Add(1)
			return nil
		},
	}
	require.NoError(t, svc.RegisterBroadcastWorker(w2))
	svc.UnregisterBroadcastWorker(w1)

	// Gen-1 unregister must NOT evict gen-2 worker.
	require.Equal(t, 1, svc.ActiveBroadcastSessions("blue", 1))
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 1, q)
	require.Equal(t, 0, f)
	require.Equal(t, int32(1), oldEnqueued.Load())
	require.Equal(t, int32(1), newEnqueued.Load())
}

func TestBroadcastQueueFullLockWaitAndPartial(t *testing.T) {
	t.Parallel()

	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	svc.broadcastTimeout = 40 * time.Millisecond
	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("公告二"))
	require.NoError(t, err)

	// Worker 1 simulates a full sendChan that blocks until ctx expires.
	connectBroadcastWorker(t, svc, 1, 17, "blue", 1, func(ctx context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
		<-ctx.Done()
		return ctx.Err()
	})

	// Only full worker -> failed (q=0, f=1), bounded by per-conn timeout.
	start := time.Now()
	q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 0, q)
	require.Equal(t, 1, f)
	require.Less(t, time.Since(start), time.Second)

	// Add healthy worker 2 (same color + sid) and non-matching workers -> partial (q=1, f=1).
	var okCount atomic.Int32
	connectBroadcastWorker(t, svc, 2, 82, "blue", 1, func(_ context.Context, _ xnet.Pack, guard xnet.WriteGuard) error {
		require.True(t, guard.BeforeWrite())
		okCount.Add(1)
		return nil
	})
	connectBroadcastWorker(t, svc, 3, 99, "green", 1, func(context.Context, xnet.Pack, xnet.WriteGuard) error {
		t.Error("wrong color worker must not receive broadcast")
		return nil
	})
	connectBroadcastWorker(t, svc, 4, 100, "blue", 2, func(context.Context, xnet.Pack, xnet.WriteGuard) error {
		t.Error("wrong SID worker must not receive broadcast")
		return nil
	})

	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 1, q)
	require.Equal(t, 1, f)
	require.Equal(t, int32(1), okCount.Load())

	// Lock wait and enqueue share the caller's bounded deadline:
	// hold principal (blue, 82) lock and verify broadcast times out promptly as failed.
	unlock, err := svc.acquirePrincipal(t.Context(), "blue", 82)
	require.NoError(t, err)
	defer unlock()

	shortCtx, cancel := context.WithTimeout(t.Context(), 35*time.Millisecond)
	defer cancel()
	start = time.Now()
	q, f, err = svc.BroadcastPublicNotice(shortCtx, "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 0, q)
	require.Equal(t, 2, f)
	require.Less(t, time.Since(start), time.Second)
}

func TestBroadcastDrainRejection(t *testing.T) {
	t.Parallel()

	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("排空测试"))
	require.NoError(t, err)

	var enqueued atomic.Int32
	for _, uid := range []int64{17, 82} {
		connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			enqueued.Add(1)
			// Trigger drain during the first worker's enqueue: first stays queued, second must be rejected as failed.
			_, _ = g.Drain(g.ID())
			return nil
		})
	}

	q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 1, q)
	require.Equal(t, 1, f)
	require.Equal(t, int32(1), enqueued.Load())

	// Subsequent broadcast while draining is rejected before enqueue with admission.ErrClosed.
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.ErrorIs(t, err, admission.ErrClosed)
	require.Equal(t, 0, q)
	require.Equal(t, 0, f)
	require.Equal(t, int32(1), enqueued.Load())
}
