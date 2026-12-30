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
	var newGuardOK atomic.Bool
	w2 := &fakeBroadcastWorker{
		wid:     2,
		session: ss2,
		pushFn: func(_ context.Context, _ xnet.Pack, guard xnet.WriteGuard) error {
			if guard.BeforeWrite != nil && guard.BeforeWrite() {
				newGuardOK.Store(true)
			}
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
	require.True(t, newGuardOK.Load())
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
	var (
		okCount          atomic.Int32
		okGuardCount     atomic.Int32
		wrongTargetCalls atomic.Int32
	)
	connectBroadcastWorker(t, svc, 2, 82, "blue", 1, func(_ context.Context, _ xnet.Pack, guard xnet.WriteGuard) error {
		if guard.BeforeWrite != nil && guard.BeforeWrite() {
			okGuardCount.Add(1)
		}
		okCount.Add(1)
		return nil
	})
	connectBroadcastWorker(t, svc, 3, 99, "green", 1, func(context.Context, xnet.Pack, xnet.WriteGuard) error {
		wrongTargetCalls.Add(1)
		return nil
	})
	connectBroadcastWorker(t, svc, 4, 100, "blue", 2, func(context.Context, xnet.Pack, xnet.WriteGuard) error {
		wrongTargetCalls.Add(1)
		return nil
	})

	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 1, q)
	require.Equal(t, 1, f)
	require.Equal(t, int32(1), okCount.Load())
	require.Equal(t, int32(1), okGuardCount.Load())
	require.Zero(t, wrongTargetCalls.Load())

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
	var fastGuardOK atomic.Bool
	connectBroadcastWorker(t, svc, 33, 33, "blue", 1, func(_ context.Context, _ xnet.Pack, guard xnet.WriteGuard) error {
		if guard.BeforeWrite != nil && guard.BeforeWrite() {
			fastGuardOK.Store(true)
		}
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
	require.True(t, fastGuardOK.Load())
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

	t.Run("budget caps caller deadline at 5s and preserves 3s and 500ms budgets", func(t *testing.T) {
		t.Parallel()
		now := time.Now()
		longCtx, cancelLong := context.WithDeadline(t.Context(), now.Add(30*time.Second))
		defer cancelLong()
		require.Equal(t, now.Add(maxBroadcastTotalTimeout), effectiveBroadcastDeadline(longCtx, now, maxBroadcastTotalTimeout))

		threeSecCtx, cancel3s := context.WithDeadline(t.Context(), now.Add(3*time.Second))
		defer cancel3s()
		require.Equal(t, now.Add(3*time.Second), effectiveBroadcastDeadline(threeSecCtx, now, maxBroadcastTotalTimeout))

		shortCtx, cancelShort := context.WithDeadline(t.Context(), now.Add(500*time.Millisecond))
		defer cancelShort()
		require.Equal(t, now.Add(500*time.Millisecond), effectiveBroadcastDeadline(shortCtx, now, maxBroadcastTotalTimeout))

		wdLong, pcLong := computeBroadcastBudget(now, now.Add(maxBroadcastTotalTimeout), 1, 1, defaultBroadcastConnTimeout)
		require.Equal(t, now.Add(maxBroadcastTotalTimeout-broadcastSummaryReserve), wdLong)
		require.Equal(t, defaultBroadcastConnTimeout, pcLong)

		// 3s single-gateway cap: 33 targets (5 rounds) stay capped at 200ms; 129 targets (17 rounds) share 2.95s with per-round slack.
		wd3s, pc3sFew := computeBroadcastBudget(now, now.Add(3*time.Second), 33, 8, defaultBroadcastConnTimeout)
		require.Equal(t, now.Add(3*time.Second-broadcastSummaryReserve), wd3s)
		require.Equal(t, defaultBroadcastConnTimeout, pc3sFew)
		_, pc3sMany := computeBroadcastBudget(now, now.Add(3*time.Second), 129, 8, defaultBroadcastConnTimeout)
		require.Less(t, pc3sMany, defaultBroadcastConnTimeout)
		require.Greater(t, pc3sMany, 140*time.Millisecond)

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

func TestBroadcastContendedPrincipalLockDrainVsReadyAndPostAttempt(t *testing.T) {
	t.Parallel()

	t.Run("F1 second batch waiting on same UID lock times out after Drain returns ErrClosed", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
		svc.broadcastTimeout = 500 * time.Millisecond
		pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("同UID锁排空"))
		require.NoError(t, err)

		var (
			pushCalls   atomic.Int32
			b1InPush    = make(chan struct{})
			releaseB1   = make(chan struct{})
			b1PushOnce  sync.Once
			releaseOnce sync.Once
		)
		closeRelease := func() { releaseOnce.Do(func() { close(releaseB1) }) }
		t.Cleanup(closeRelease)

		connectBroadcastWorker(t, svc, 17, 17, "blue", 1, func(ctx context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			pushCalls.Add(1)
			b1PushOnce.Do(func() { close(b1InPush) })
			select {
			case <-releaseB1:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})

		type res struct {
			q, f int
			err  error
		}
		b1Ch := make(chan res, 1)
		b2Ch := make(chan res, 1)

		// Batch 1 holds principal (blue, 17) inside PushGuarded with a generous per-call deadline.
		go func() {
			q, f, bErr := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
			b1Ch <- res{q: q, f: f, err: bErr}
		}()

		select {
		case <-b1InPush:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for batch 1 to enter PushGuarded")
		}

		// Batch 2 targets the same UID with a short internal per-conn budget (100ms call -> ~60ms perConn).
		b2Ctx, cancelB2 := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancelB2()
		go func() {
			q, f, bErr := svc.BroadcastPublicNotice(b2Ctx, "blue", 1, pack)
			b2Ch <- res{q: q, f: f, err: bErr}
		}()

		// Wait until batch 2 is queued on principal (blue, 17), then trigger Drain while batch 1 keeps holding the lock.
		require.Eventually(t, func() bool {
			svc.principals.mu.Lock()
			defer svc.principals.mu.Unlock()
			slot := svc.principals.slots[principalKey{color: "blue", uid: 17}]
			return slot != nil && slot.refs >= 2
		}, time.Second, time.Millisecond)

		_, err = g.Drain(g.ID())
		require.NoError(t, err)

		// Batch 2 times out waiting on principal lock before b2Ctx expires and never calls PushGuarded -> ErrClosed.
		var r2 res
		select {
		case r2 = <-b2Ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for batch 2")
		}
		require.ErrorIs(t, r2.err, admission.ErrClosed)
		require.Equal(t, 0, r2.q)
		require.Equal(t, 0, r2.f)
		require.Equal(t, int32(1), pushCalls.Load(), "batch 2 must never call PushGuarded")

		// Release batch 1 and confirm it completes cleanly.
		closeRelease()
		var r1 res
		select {
		case r1 = <-b1Ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for batch 1")
		}
		require.NoError(t, r1.err)
		require.Equal(t, 1, r1.q)
		require.Equal(t, 0, r1.f)
	})

	t.Run("F1 contrast without Drain still reports failed on lock wait timeout", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
		svc.broadcastTimeout = 40 * time.Millisecond
		pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("未排空锁超时"))
		require.NoError(t, err)

		var pushCalls atomic.Int32
		connectBroadcastWorker(t, svc, 17, 17, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			pushCalls.Add(1)
			return nil
		})
		unlock, err := svc.acquirePrincipal(t.Context(), "blue", 17)
		require.NoError(t, err)
		defer unlock()

		q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
		require.NoError(t, err)
		require.Equal(t, 0, q)
		require.Equal(t, 1, f)
		require.Zero(t, pushCalls.Load())
	})

	t.Run("F1 contrast after attempted PushGuarded drain preserves exact receipt and skips unregistered", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
		svc.broadcastTimeout = 45 * time.Millisecond
		svc.broadcastOrder = sortTargetsByUID
		pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("已尝试后排空"))
		require.NoError(t, err)

		// Target 1 attempts PushGuarded (succeeds) and triggers Drain while targets 2 (live) and 3 (unregistered) wait on locks.
		var w3 *fakeBroadcastWorker
		connectBroadcastWorker(t, svc, 1, 1, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			// Wait until targets 2 and 3 are queued on their principal locks, unregister target 3, then trigger Drain.
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				svc.principals.mu.Lock()
				s2 := svc.principals.slots[principalKey{color: "blue", uid: 2}]
				s3 := svc.principals.slots[principalKey{color: "blue", uid: 3}]
				ready := s2 != nil && s2.refs >= 2 && s3 != nil && s3.refs >= 2
				svc.principals.mu.Unlock()
				if ready {
					break
				}
				time.Sleep(time.Millisecond)
			}
			svc.UnregisterBroadcastWorker(w3)
			_, _ = g.Drain(g.ID())
			return nil
		})
		connectBroadcastWorker(t, svc, 2, 2, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			return nil
		})
		w3 = connectBroadcastWorker(t, svc, 3, 3, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			return nil
		})

		// Keep locks 2 and 3 held until BroadcastPublicNotice returns so both hit lockErr != nil during Drain.
		unlock2, err := svc.acquirePrincipal(t.Context(), "blue", 2)
		require.NoError(t, err)
		defer unlock2()
		unlock3, err := svc.acquirePrincipal(t.Context(), "blue", 3)
		require.NoError(t, err)
		defer unlock3()

		q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
		require.NoError(t, err)
		require.Equal(t, 1, q, "target 1 enqueued before Drain")
		require.Equal(t, 1, f, "live target 2 counted failed; unregistered target 3 skipped")
	})
}

func TestBroadcastPostSnapshotTotalDeadlineAndEmptyContrast(t *testing.T) {
	t.Parallel()

	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("快照总期限"))
	require.NoError(t, err)

	t.Run("F2 caller 80ms deadline expiring during broadcastMu snapshot returns DeadlineExceeded on empty", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)

		svc.broadcastMu.Lock()
		var unlockOnce sync.Once
		unlock := func() { unlockOnce.Do(svc.broadcastMu.Unlock) }
		t.Cleanup(unlock)

		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()

		type res struct {
			q, f int
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			q, f, bErr := svc.BroadcastPublicNotice(ctx, "blue", 1, pack)
			ch <- res{q: q, f: f, err: bErr}
		}()

		// Confirm the call passed entry ctx.Err() and is waiting on broadcastMu.RLock().
		require.Eventually(t, func() bool {
			return svc.broadcastBatches.Load() == 1
		}, time.Second, time.Millisecond)

		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for 80ms caller deadline")
		}
		unlock()

		var got res
		select {
		case got = <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for BroadcastPublicNotice after snapshot unlock")
		}
		require.ErrorIs(t, got.err, context.DeadlineExceeded)
		require.Equal(t, 0, got.q)
		require.Equal(t, 0, got.f)
	})

	t.Run("F2 internal total cap expiring before 7s RPC deadline during snapshot returns DeadlineExceeded on empty", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)

		svc.broadcastMu.Lock()
		var unlockOnce sync.Once
		unlock := func() { unlockOnce.Do(svc.broadcastMu.Unlock) }
		t.Cleanup(unlock)

		// Caller has a 7s deadline (simulating 7s RPC / 8s client), while internal cap is 80ms.
		rpcCtx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
		defer cancel()

		type res struct {
			q, f int
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			q, f, bErr := svc.broadcastPublicNoticeWithMaxTotal(rpcCtx, "blue", 1, pack, 80*time.Millisecond)
			ch <- res{q: q, f: f, err: bErr}
		}()

		// Confirm the call entered the batch and started its internal deadline before unlocking.
		require.Eventually(t, func() bool {
			return svc.broadcastBatches.Load() == 1
		}, time.Second, time.Millisecond)

		time.Sleep(100 * time.Millisecond)
		unlock()

		var got res
		select {
		case got = <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for internal-capped broadcast")
		}
		require.NoError(t, rpcCtx.Err(), "outer 7s RPC ctx is still live")
		require.ErrorIs(t, got.err, context.DeadlineExceeded)
		require.Equal(t, 0, got.q)
		require.Equal(t, 0, got.f)
	})

	t.Run("F2 timer scheduling delay guard catches expired wall deadline even if ctx.Err is still nil", func(t *testing.T) {
		t.Parallel()
		now := time.Now()
		require.ErrorIs(t, checkBroadcastTotalDeadline(t.Context(), now, now), context.DeadlineExceeded)
		require.ErrorIs(t, checkBroadcastTotalDeadline(t.Context(), now.Add(-time.Millisecond), now), context.DeadlineExceeded)
		require.NoError(t, checkBroadcastTotalDeadline(t.Context(), now.Add(time.Millisecond), now))
	})

	t.Run("F2 normal contrast truly empty snapshot before deadline returns 0 0 nil", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		q, f, err := svc.BroadcastPublicNotice(ctx, "blue", 1, pack)
		require.NoError(t, err)
		require.Equal(t, 0, q)
		require.Equal(t, 0, f)
	})

	t.Run("F3 empty snapshot drained during broadcastMu wait returns ErrClosed before deadline", func(t *testing.T) {
		t.Parallel()
		g := newReadyGate(t)
		svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)

		svc.broadcastMu.Lock()
		var unlockOnce sync.Once
		unlock := func() { unlockOnce.Do(svc.broadcastMu.Unlock) }
		t.Cleanup(unlock)

		type res struct {
			q, f int
			err  error
		}
		ch := make(chan res, 1)
		go func() {
			q, f, bErr := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
			ch <- res{q: q, f: f, err: bErr}
		}()

		require.Eventually(t, func() bool {
			return svc.broadcastBatches.Load() == 1
		}, time.Second, time.Millisecond)

		_, err = g.Drain(g.ID())
		require.NoError(t, err)
		unlock()

		var got res
		select {
		case got = <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for empty drained broadcast")
		}
		require.ErrorIs(t, got.err, admission.ErrClosed)
		require.Equal(t, 0, got.q)
		require.Equal(t, 0, got.f)
	})
}

func waitPrincipalSlotWaiting(t *testing.T, svc *Service, color string, uid int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		svc.principals.mu.Lock()
		defer svc.principals.mu.Unlock()
		slot := svc.principals.slots[principalKey{color: color, uid: uid}]
		return slot != nil && slot.refs >= 2
	}, 2*time.Second, time.Millisecond)
}

func waitF3RoundOneFailedAndNinthWaiting(t *testing.T, svc *Service, color string, round1Failed, round1Drained *atomic.Int32) {
	t.Helper()
	require.Eventually(t, func() bool {
		if round1Failed.Load() != 8 || round1Drained.Load() != 0 {
			return false
		}
		svc.principals.mu.Lock()
		defer svc.principals.mu.Unlock()
		for uid := int64(1); uid <= 8; uid++ {
			slot := svc.principals.slots[principalKey{color: color, uid: uid}]
			if slot == nil || slot.refs != 1 {
				return false
			}
		}
		slot9 := svc.principals.slots[principalKey{color: color, uid: 9}]
		return slot9 != nil && slot9.refs >= 2
	}, 2*time.Second, time.Millisecond)
}

func waitPrincipalSlotCleared(t *testing.T, svc *Service, color string, uid int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		svc.principals.mu.Lock()
		defer svc.principals.mu.Unlock()
		return svc.principals.slots[principalKey{color: color, uid: uid}] == nil
	}, 2*time.Second, time.Millisecond)
}

func holdGateLock(t *testing.T, g *admission.Gate, until time.Time) func() {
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
		t.Fatal("timed out waiting to hold admission gate lock")
	}
	return release
}

func lockPrincipalCleanup(t *testing.T, svc *Service, color string, uid int64) func() {
	t.Helper()
	unlock, err := svc.acquirePrincipal(t.Context(), color, uid)
	require.NoError(t, err)
	var once sync.Once
	rel := func() { once.Do(unlock) }
	t.Cleanup(rel)
	return rel
}

func runF3NineTargetBroadcast(
	t *testing.T,
	pack xnet.Pack,
	target1PushErr error,
	holdTarget1Lock bool,
	triggerDrain bool,
	releaseLastLock bool,
) (q, f int, pushCalls int32, err error) {
	t.Helper()
	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	svc.broadcastTimeout = 80 * time.Millisecond
	svc.broadcastOrder = sortTargetsByUID

	var (
		calls         atomic.Int32
		round1Failed  atomic.Int32
		round1Drained atomic.Int32
		w9            *fakeBroadcastWorker
	)
	for uid := int64(1); uid <= 9; uid++ {
		targetUID := uid
		w := connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			calls.Add(1)
			if targetUID == 1 && target1PushErr != nil {
				return target1PushErr
			}
			return nil
		})
		if uid == 9 {
			w9 = w
		}
	}

	startUID := int64(2)
	if holdTarget1Lock {
		startUID = 1
	}
	var unlock9 func()
	for uid := startUID; uid <= 9; uid++ {
		rel := lockPrincipalCleanup(t, svc, "blue", uid)
		if uid == 9 {
			unlock9 = rel
		}
	}

	type res struct {
		q, f int
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		bq, bf, bErr := svc.broadcastPublicNoticeWithOptions(
			t.Context(),
			"blue",
			1,
			pack,
			maxBroadcastTotalTimeout,
			func(uid int64, outcome enqueueOutcome) {
				if uid >= 1 && uid <= 8 {
					switch outcome {
					case enqueueFailed:
						round1Failed.Add(1)
					case enqueueDrained:
						round1Drained.Add(1)
					}
				}
			},
		)
		ch <- res{q: bq, f: bf, err: bErr}
	}()

	if holdTarget1Lock {
		waitF3RoundOneFailedAndNinthWaiting(t, svc, "blue", &round1Failed, &round1Drained)
		require.Equal(t, int32(8), round1Failed.Load())
		require.Zero(t, round1Drained.Load())
	} else {
		require.Eventually(t, func() bool { return calls.Load() == 1 }, 2*time.Second, time.Millisecond)
		waitPrincipalSlotWaiting(t, svc, "blue", 9)
	}
	if triggerDrain {
		_, drainErr := g.Drain(g.ID())
		require.NoError(t, drainErr)
	}
	svc.UnregisterBroadcastWorker(w9)
	if releaseLastLock {
		unlock9()
	}

	select {
	case got := <-ch:
		return got.q, got.f, calls.Load(), got.err
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for F3 nine-target broadcast")
		return 0, 0, 0, nil
	}
}

func TestBroadcastZeroAttemptDrainWithLastTargetUnregistered(t *testing.T) {
	t.Parallel()

	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("F3零尝试排空"))
	require.NoError(t, err)

	// F3 counterexample: 9 ordered targets (8 workers + 1 in round 2), all 9 locks held.
	// First 8 time out on lock wait; while target 9 waits on its lock, Drain fires and
	// target 9 is unregistered. Both immediate unlock and hold-until-timeout must return ErrClosed.
	t.Run("F3 9 targets drain and unregister last release immediately", func(t *testing.T) {
		t.Parallel()
		q, f, calls, bErr := runF3NineTargetBroadcast(t, pack, nil, true, true, true)
		require.ErrorIs(t, bErr, admission.ErrClosed)
		require.Equal(t, 0, q)
		require.Equal(t, 0, f)
		require.Zero(t, calls)
	})

	t.Run("F3 9 targets drain and unregister last hold until timeout", func(t *testing.T) {
		t.Parallel()
		q, f, calls, bErr := runF3NineTargetBroadcast(t, pack, nil, true, true, false)
		require.ErrorIs(t, bErr, admission.ErrClosed)
		require.Equal(t, 0, q)
		require.Equal(t, 0, f)
		require.Zero(t, calls)
	})

	// Contrast: same 9 targets without Drain; target 9 unregistered while waiting on lock -> failed=8 (target 9 skipped).
	t.Run("F3 contrast without Drain unregistering 9th target reports failed 8", func(t *testing.T) {
		t.Parallel()
		q, f, calls, bErr := runF3NineTargetBroadcast(t, pack, nil, true, false, true)
		require.NoError(t, bErr)
		require.Equal(t, 0, q)
		require.Equal(t, 8, f)
		require.Zero(t, calls)
	})

	// Contrast: after target 1 attempted PushGuarded (even returning failed), Drain + unregister target 9
	// preserves exact post-attempt receipt and does not count unregistered target 9 as failed.
	t.Run("F3 contrast after attempted PushGuarded Drain and unregister preserves exact counts", func(t *testing.T) {
		t.Parallel()
		q, f, calls, bErr := runF3NineTargetBroadcast(t, pack, errors.New("send queue full"), false, true, true)
		require.NoError(t, bErr)
		require.Equal(t, 0, q)
		require.Equal(t, 8, f, "targets 1..8 failed; unregistered target 9 skipped")
		require.Equal(t, int32(1), calls)
	})
}

type broadcastCallResult struct {
	q, f int
	err  error
}

func waitBroadcastResult(t *testing.T, ch <-chan broadcastCallResult) broadcastCallResult {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for broadcast result")
		return broadcastCallResult{}
	}
}

func waitDeadlineElapsed(t *testing.T, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.Context().Done():
		t.Fatal("test context canceled while waiting for deadline")
	}
}

func runPostSnapshotGateReadyBlock(
	t *testing.T,
	pack xnet.Pack,
	maxTotal time.Duration,
	drain, cancelParent, expireInternal bool,
) (broadcastCallResult, context.Context) {
	t.Helper()
	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)

	svc.broadcastMu.Lock()
	var unlockMuOnce sync.Once
	unlockMu := func() { unlockMuOnce.Do(svc.broadcastMu.Unlock) }
	t.Cleanup(unlockMu)

	rpcCtx, cancelRPC := context.WithTimeout(t.Context(), 7*time.Second)
	t.Cleanup(cancelRPC)

	ch := make(chan broadcastCallResult, 1)
	go func() {
		q, f, bErr := svc.broadcastPublicNoticeWithMaxTotal(rpcCtx, "blue", 1, pack, maxTotal)
		ch <- broadcastCallResult{q: q, f: f, err: bErr}
	}()

	require.Eventually(t, func() bool {
		return svc.broadcastBatches.Load() == 1
	}, time.Second, time.Millisecond)

	if drain {
		_, drainErr := g.Drain(g.ID())
		require.NoError(t, drainErr)
	}
	releaseGate := holdGateLock(t, g, time.Now().Add(time.Minute))
	unlockMu()

	if cancelParent {
		cancelRPC()
	}
	if expireInternal {
		waitDeadlineElapsed(t, maxTotal+30*time.Millisecond)
	}
	releaseGate()
	return waitBroadcastResult(t, ch), rpcCtx
}

func runZeroAttemptSummaryGateReadyBlock(
	t *testing.T,
	pack xnet.Pack,
	maxTotal time.Duration,
	drain, cancelParent, expireInternal bool,
) (broadcastCallResult, context.Context) {
	t.Helper()
	g := newReadyGate(t)
	svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
	svc.broadcastTimeout = 40 * time.Millisecond
	svc.broadcastOrder = sortTargetsByUID

	var (
		round1Failed  atomic.Int32
		round1Drained atomic.Int32
		w9            *fakeBroadcastWorker
	)
	for uid := int64(1); uid <= 9; uid++ {
		w := connectBroadcastWorker(t, svc, uint64(uid), uid, "blue", 1, func(_ context.Context, _ xnet.Pack, _ xnet.WriteGuard) error {
			return nil
		})
		if uid == 9 {
			w9 = w
		}
	}
	var unlock9 func()
	for uid := int64(1); uid <= 9; uid++ {
		rel := lockPrincipalCleanup(t, svc, "blue", uid)
		if uid == 9 {
			unlock9 = rel
		}
	}

	rpcCtx, cancelRPC := context.WithTimeout(t.Context(), 7*time.Second)
	t.Cleanup(cancelRPC)

	ch := make(chan broadcastCallResult, 1)
	go func() {
		q, f, bErr := svc.broadcastPublicNoticeWithOptions(
			rpcCtx,
			"blue",
			1,
			pack,
			maxTotal,
			func(uid int64, outcome enqueueOutcome) {
				if uid >= 1 && uid <= 8 {
					switch outcome {
					case enqueueFailed:
						round1Failed.Add(1)
					case enqueueDrained:
						round1Drained.Add(1)
					}
				}
			},
		)
		ch <- broadcastCallResult{q: q, f: f, err: bErr}
	}()

	waitF3RoundOneFailedAndNinthWaiting(t, svc, "blue", &round1Failed, &round1Drained)
	svc.UnregisterBroadcastWorker(w9)
	if drain {
		_, drainErr := g.Drain(g.ID())
		require.NoError(t, drainErr)
	}
	releaseGate := holdGateLock(t, g, time.Now().Add(time.Minute))
	unlock9()
	waitPrincipalSlotCleared(t, svc, "blue", 9)

	if cancelParent {
		cancelRPC()
	}
	if expireInternal {
		waitDeadlineElapsed(t, maxTotal+30*time.Millisecond)
	}
	releaseGate()
	return waitBroadcastResult(t, ch), rpcCtx
}

func TestBroadcastGateReadyBlockUnifiedDeadlineAndCancel(t *testing.T) {
	t.Parallel()

	pack, err := EncodePublicNoticePacket(PublicNoticeMod, PublicNoticeSeq, 0, 0, []byte("F4统一总期限裁决"))
	require.NoError(t, err)

	t.Run("entry Ready block", func(t *testing.T) {
		t.Parallel()

		t.Run("internal cap expires while outer 7s ctx stays live", func(t *testing.T) {
			t.Parallel()
			g := newReadyGate(t)
			svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
			releaseGate := holdGateLock(t, g, time.Now().Add(time.Minute))

			rpcCtx, cancelRPC := context.WithTimeout(t.Context(), 7*time.Second)
			defer cancelRPC()

			started := make(chan struct{})
			ch := make(chan broadcastCallResult, 1)
			go func() {
				close(started)
				q, f, bErr := svc.broadcastPublicNoticeWithMaxTotal(rpcCtx, "blue", 1, pack, 60*time.Millisecond)
				ch <- broadcastCallResult{q: q, f: f, err: bErr}
			}()
			<-started
			waitDeadlineElapsed(t, 90*time.Millisecond)
			releaseGate()

			got := waitBroadcastResult(t, ch)
			require.NoError(t, rpcCtx.Err(), "outer 7s RPC ctx must still be live")
			require.ErrorIs(t, got.err, context.DeadlineExceeded)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)
		})

		t.Run("cancel overlaps Drain returns Canceled over ErrClosed", func(t *testing.T) {
			t.Parallel()
			g := newReadyGate(t)
			svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
			_, drainErr := g.Drain(g.ID())
			require.NoError(t, drainErr)
			releaseGate := holdGateLock(t, g, time.Now().Add(time.Minute))

			ctx, cancel := context.WithCancel(t.Context())
			started := make(chan struct{})
			ch := make(chan broadcastCallResult, 1)
			go func() {
				close(started)
				q, f, bErr := svc.BroadcastPublicNotice(ctx, "blue", 1, pack)
				ch <- broadcastCallResult{q: q, f: f, err: bErr}
			}()
			<-started
			cancel()
			releaseGate()

			got := waitBroadcastResult(t, ch)
			require.ErrorIs(t, got.err, context.Canceled)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)
		})

		t.Run("within deadline normal contrast returns ready empty and drained ErrClosed", func(t *testing.T) {
			t.Parallel()
			g := newReadyGate(t)
			svc := NewGatewayService(slog.New(slog.DiscardHandler), &conf.Label{}, nil, nil, nil, g)
			releaseGate := holdGateLock(t, g, time.Now().Add(time.Minute))
			ch := make(chan broadcastCallResult, 1)
			go func() {
				q, f, bErr := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
				ch <- broadcastCallResult{q: q, f: f, err: bErr}
			}()
			releaseGate()
			got := waitBroadcastResult(t, ch)
			require.NoError(t, got.err)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)

			_, drainErr := g.Drain(g.ID())
			require.NoError(t, drainErr)
			q, f, bErr := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
			require.ErrorIs(t, bErr, admission.ErrClosed)
			require.Equal(t, 0, q)
			require.Equal(t, 0, f)
		})
	})

	t.Run("post-snapshot empty Ready block", func(t *testing.T) {
		t.Parallel()

		t.Run("internal cap expires returns DeadlineExceeded instead of OK 0/0", func(t *testing.T) {
			t.Parallel()
			got, rpcCtx := runPostSnapshotGateReadyBlock(t, pack, 60*time.Millisecond, false, false, true)
			require.NoError(t, rpcCtx.Err())
			require.ErrorIs(t, got.err, context.DeadlineExceeded)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)
		})

		t.Run("cancel overlaps Drain returns Canceled over ErrClosed", func(t *testing.T) {
			t.Parallel()
			got, _ := runPostSnapshotGateReadyBlock(t, pack, maxBroadcastTotalTimeout, true, true, false)
			require.ErrorIs(t, got.err, context.Canceled)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)
		})

		t.Run("within deadline normal contrast returns OK 0/0", func(t *testing.T) {
			t.Parallel()
			got, _ := runPostSnapshotGateReadyBlock(t, pack, maxBroadcastTotalTimeout, false, false, false)
			require.NoError(t, got.err)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)
		})
	})

	t.Run("zero-attempt summary Ready block", func(t *testing.T) {
		t.Parallel()

		t.Run("internal cap expires returns DeadlineExceeded instead of OK 0/8", func(t *testing.T) {
			t.Parallel()
			got, rpcCtx := runZeroAttemptSummaryGateReadyBlock(t, pack, 250*time.Millisecond, false, false, true)
			require.NoError(t, rpcCtx.Err())
			require.ErrorIs(t, got.err, context.DeadlineExceeded)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)
		})

		t.Run("cancel overlaps Drain returns Canceled over ErrClosed", func(t *testing.T) {
			t.Parallel()
			got, _ := runZeroAttemptSummaryGateReadyBlock(t, pack, maxBroadcastTotalTimeout, true, true, false)
			require.ErrorIs(t, got.err, context.Canceled)
			require.Equal(t, 0, got.q)
			require.Equal(t, 0, got.f)
		})

		t.Run("within deadline normal contrast returns OK 0/8", func(t *testing.T) {
			t.Parallel()
			got, _ := runZeroAttemptSummaryGateReadyBlock(t, pack, maxBroadcastTotalTimeout, false, false, false)
			require.NoError(t, got.err)
			require.Equal(t, 0, got.q)
			require.Equal(t, 8, got.f)
		})
	})
}
