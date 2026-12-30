package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"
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

func sortTargetsByUID(targets []*broadcastTarget) {
	slices.SortFunc(targets, func(a, b *broadcastTarget) int {
		if a.uid < b.uid {
			return -1
		}
		if a.uid > b.uid {
			return 1
		}
		return 0
	})
}

func TestBroadcastDrainRejection(t *testing.T) {
	t.Parallel()

	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	svc.broadcastOrder = sortTargetsByUID
	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("排空测试"))
	require.NoError(t, err)

	var (
		enqueued      atomic.Int32
		releaseOnce   sync.Once
		releaseSecond func()
	)
	connectBroadcastWorker(t, svc, 17, 17, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
		enqueued.Add(1)
		// Trigger drain during the first worker's enqueue: first stays queued, second must be rejected as failed.
		_, _ = g.Drain(g.ID())
		releaseSecond()
		return nil
	})
	connectBroadcastWorker(t, svc, 82, 82, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
		enqueued.Add(1)
		return nil
	})

	// Hold uid=82's principal lock after connecting until uid=17 triggers Drain so uid=82
	// must re-check readiness inside principalLocks and reject without calling PushGuarded.
	unlockSecond, err := svc.acquirePrincipal(t.Context(), "blue", 82)
	require.NoError(t, err)
	releaseSecond = func() { releaseOnce.Do(unlockSecond) }
	t.Cleanup(releaseSecond)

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

func TestBroadcastMultiRound32SlowPlus1FastDeterministic(t *testing.T) {
	t.Parallel()

	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	svc.broadcastOrder = sortTargetsByUID
	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("多轮并发测试"))
	require.NoError(t, err)

	var (
		inFlight      atomic.Int32
		peakInFlight  atomic.Int32
		slowExited    atomic.Int32
		fastSucceeded atomic.Int32
	)
	recordPeak := func(cur int32) {
		for {
			prev := peakInFlight.Load()
			if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
				return
			}
		}
	}

	// Deterministic order puts all 32 slow sessions before the 1 fast session (5 rounds x 8 workers).
	for uid := int64(1); uid <= 32; uid++ {
		connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 1, func(ctx context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			recordPeak(inFlight.Add(1))
			defer func() {
				inFlight.Add(-1)
				slowExited.Add(1)
			}()
			<-ctx.Done()
			return ctx.Err()
		})
	}
	connectBroadcastWorker(t, svc, 33, 33, "blue", 1, func(_ context.Context, _ xnet.Pack, guard xnet.WriteGuard) error {
		require.True(t, guard.BeforeWrite())
		fastSucceeded.Add(1)
		return nil
	})

	// Match Janus real 500ms gRPC timeout budget: 32 slow fail on internal budget, 1 fast succeeds before deadline.
	callCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	q, f, err := svc.BroadcastPublicNotice(callCtx, "blue", 1, pack)
	require.NoError(t, err)
	require.NoError(t, callCtx.Err(), "must finish within summary reserve before caller deadline")
	require.Equal(t, 1, q)
	require.Equal(t, 32, f)
	require.Equal(t, int32(1), fastSucceeded.Load())
	require.Zero(t, inFlight.Load(), "all workers must exit before BroadcastPublicNotice returns")
	require.Equal(t, int32(32), slowExited.Load())
	require.LessOrEqual(t, peakInFlight.Load(), int32(broadcastWorkersPerBatch))
	require.Equal(t, int32(broadcastWorkersPerBatch), peakInFlight.Load())
}

func TestBroadcastBatchLimitBusyAndMaxWorkers16(t *testing.T) {
	t.Parallel()

	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("并发批上限"))
	require.NoError(t, err)

	var (
		inFlight      atomic.Int32
		peakInFlight  atomic.Int32
		batch1Started = make(chan struct{})
		batch2Started = make(chan struct{})
		release       = make(chan struct{})
		b1Count       atomic.Int32
		b2Count       atomic.Int32
	)
	recordPeak := func(cur int32) {
		for {
			prev := peakInFlight.Load()
			if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
				return
			}
		}
	}

	// Register 8 workers on sid=1 (batch 1) and 8 workers on sid=2 (batch 2), total 16 distinct principals.
	for uid := int64(1); uid <= 8; uid++ {
		connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 1, func(ctx context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			recordPeak(inFlight.Add(1))
			defer inFlight.Add(-1)
			if b1Count.Add(1) == broadcastWorkersPerBatch {
				close(batch1Started)
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}
	for uid := int64(101); uid <= 108; uid++ {
		connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 2, func(ctx context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			recordPeak(inFlight.Add(1))
			defer inFlight.Add(-1)
			if b2Count.Add(1) == broadcastWorkersPerBatch {
				close(batch2Started)
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}
	connectBroadcastWorker(t, svc, 201, 201, "blue", 3, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
		return nil
	})

	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	type result struct {
		q, f int
		err  error
	}
	res1 := make(chan result, 1)
	res2 := make(chan result, 1)
	go func() {
		q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
		res1 <- result{q: q, f: f, err: err}
	}()
	go func() {
		q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 2, pack)
		res2 <- result{q: q, f: f, err: err}
	}()

	select {
	case <-batch1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for batch 1 workers to start")
	}
	select {
	case <-batch2Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for batch 2 workers to start")
	}
	require.Equal(t, int32(maxBroadcastBatches*broadcastWorkersPerBatch), peakInFlight.Load())

	// 3rd concurrent batch on the same Service must fast-reject with ErrBroadcastBusy.
	q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 3, pack)
	require.ErrorIs(t, err, ErrBroadcastBusy)
	require.Equal(t, 0, q)
	require.Equal(t, 0, f)

	closeRelease()
	var r1, r2 result
	select {
	case r1 = <-res1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for batch 1 completion")
	}
	select {
	case r2 = <-res2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for batch 2 completion")
	}
	require.NoError(t, r1.err)
	require.Equal(t, 8, r1.q)
	require.Equal(t, 0, r1.f)
	require.NoError(t, r2.err)
	require.Equal(t, 8, r2.q)
	require.Equal(t, 0, r2.f)
	require.Zero(t, inFlight.Load())

	// Slot must be released after prior batches exit.
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 3, pack)
	require.NoError(t, err)
	require.Equal(t, 1, q)
	require.Equal(t, 0, f)
}

func TestBroadcastRealDeadlineCancelUnknownAndBudgetCap(t *testing.T) {
	t.Parallel()

	t.Run("budget caps caller deadline at 5s and keeps earlier caller deadline", func(t *testing.T) {
		t.Parallel()
		now := time.Now()
		longCtx, cancelLong := context.WithDeadline(t.Context(), now.Add(30*time.Second))
		defer cancelLong()
		require.Equal(t, now.Add(maxBroadcastTotalTimeout), effectiveBroadcastDeadline(longCtx, now))

		shortCtx, cancelShort := context.WithDeadline(t.Context(), now.Add(500*time.Millisecond))
		defer cancelShort()
		require.Equal(t, now.Add(500*time.Millisecond), effectiveBroadcastDeadline(shortCtx, now))

		wdLong, pcLong := computeBroadcastBudget(now, now.Add(maxBroadcastTotalTimeout), 1, 1, defaultBroadcastConnTimeout)
		require.Equal(t, now.Add(maxBroadcastTotalTimeout-broadcastSummaryReserve), wdLong)
		require.Equal(t, defaultBroadcastConnTimeout, pcLong)

		wdShort, pcShort := computeBroadcastBudget(now, now.Add(500*time.Millisecond), 33, 8, defaultBroadcastConnTimeout)
		require.Equal(t, now.Add(450*time.Millisecond), wdShort)
		require.Less(t, pcShort, 90*time.Millisecond)
		require.Greater(t, pcShort, 50*time.Millisecond)
	})

	t.Run("caller cancel returns Canceled unknown and joins all workers", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
		svc.broadcastOrder = sortTargetsByUID
		pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("取消测试"))
		require.NoError(t, err)

		var (
			inFlight atomic.Int32
			entered  = make(chan struct{})
			once     sync.Once
		)
		// Fast worker succeeds before cancel; slow worker blocks until cancel.
		connectBroadcastWorker(t, svc, 1, 1, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			return nil
		})
		connectBroadcastWorker(t, svc, 2, 2, "blue", 1, func(ctx context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			inFlight.Add(1)
			defer inFlight.Add(-1)
			once.Do(func() { close(entered) })
			<-ctx.Done()
			return ctx.Err()
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		var gotQ, gotF int
		go func() {
			var bErr error
			gotQ, gotF, bErr = svc.BroadcastPublicNotice(ctx, "blue", 1, pack)
			done <- bErr
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for slow worker to enter PushGuarded")
		}
		cancel()
		select {
		case err = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for canceled broadcast to finish")
		}
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, gotQ)
		require.Zero(t, gotF)
		require.Zero(t, inFlight.Load())
	})

	t.Run("real deadline expiration returns DeadlineExceeded unknown even after partial enqueue", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
		svc.broadcastOrder = sortTargetsByUID
		pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("真实截止"))
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()

		var (
			inFlight atomic.Int32
			exited   atomic.Int32
		)
		// Worker 1 succeeds immediately; worker 2 overruns the real call deadline before exiting.
		connectBroadcastWorker(t, svc, 1, 1, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			return nil
		})
		connectBroadcastWorker(t, svc, 2, 2, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			inFlight.Add(1)
			defer func() {
				inFlight.Add(-1)
				exited.Add(1)
			}()
			<-ctx.Done()
			return ctx.Err()
		})

		q, f, err := svc.BroadcastPublicNotice(ctx, "blue", 1, pack)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 0, q)
		require.Equal(t, 0, f)
		require.Zero(t, inFlight.Load(), "must wait for all workers to exit")
		require.Equal(t, int32(1), exited.Load())
	})
}

func TestBroadcastPreAttemptDrainVsMultiRoundMidFanoutDrain(t *testing.T) {
	t.Parallel()

	t.Run("drain before any enqueue under lock returns ErrClosed", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
		pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("尝试前排空"))
		require.NoError(t, err)

		var pushCalls atomic.Int32
		for _, uid := range []int64{1, 2} {
			connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
				pushCalls.Add(1)
				return nil
			})
		}
		unlock1, err := svc.acquirePrincipal(t.Context(), "blue", 1)
		require.NoError(t, err)
		var u1Once sync.Once
		release1 := func() { u1Once.Do(unlock1) }
		t.Cleanup(release1)

		unlock2, err := svc.acquirePrincipal(t.Context(), "blue", 2)
		require.NoError(t, err)
		var u2Once sync.Once
		release2 := func() { u2Once.Do(unlock2) }
		t.Cleanup(release2)

		type res struct {
			q, f int
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			q, f, bErr := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
			ch <- res{q: q, f: f, err: bErr}
		}()

		// Wait until both workers are queued inside acquirePrincipal, then trigger Drain before unlocking.
		require.Eventually(t, func() bool {
			svc.principals.mu.Lock()
			defer svc.principals.mu.Unlock()
			s1 := svc.principals.slots[principalKey{color: "blue", uid: 1}]
			s2 := svc.principals.slots[principalKey{color: "blue", uid: 2}]
			return s1 != nil && s1.refs >= 2 && s2 != nil && s2.refs >= 2
		}, time.Second, time.Millisecond)

		_, err = g.Drain(g.ID())
		require.NoError(t, err)
		release1()
		release2()

		var got res
		select {
		case got = <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for pre-attempt drained broadcast")
		}
		require.ErrorIs(t, got.err, admission.ErrClosed)
		require.Equal(t, 0, got.q)
		require.Equal(t, 0, got.f)
		require.Zero(t, pushCalls.Load())
	})

	t.Run("multi-round drain mid-fanout counts remaining live targets as failed and joins all workers", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
		svc.broadcastOrder = sortTargetsByUID
		pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("多轮排空"))
		require.NoError(t, err)

		var (
			inFlight  atomic.Int32
			pushCalls atomic.Int32
			drainDone = make(chan struct{})
			drainOnce sync.Once
		)
		// 16 targets across 2 rounds: round-1 worker triggers Drain, round-2 live targets must fail without PushGuarded.
		for uid := int64(1); uid <= 16; uid++ {
			targetUID := uid
			connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 1, func(ctx context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
				inFlight.Add(1)
				defer inFlight.Add(-1)
				pushCalls.Add(1)
				if targetUID == 1 {
					drainOnce.Do(func() {
						_, _ = g.Drain(g.ID())
						close(drainDone)
					})
				} else {
					select {
					case <-drainDone:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			})
		}

		q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
		require.NoError(t, err)
		require.Equal(t, 16, q+f)
		require.GreaterOrEqual(t, q, 1)
		require.LessOrEqual(t, q, broadcastWorkersPerBatch)
		require.GreaterOrEqual(t, f, broadcastWorkersPerBatch)
		require.Equal(t, int32(q), pushCalls.Load())
		require.Zero(t, inFlight.Load())
	})
}
