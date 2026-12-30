package service

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

const (
	// PublicNoticeMod is the registered client downlink module ID for public announcements.
	PublicNoticeMod = int32(climod.ModuleID_Announcement)
	// PublicNoticeSeq is the registered sequence ID for a single plain-text public announcement.
	PublicNoticeSeq = int32(cliseq.AnnouncementSeq_PublicNotice)
	// MaxPublicNoticeBytes bounds the UTF-8 plain-text announcement payload.
	MaxPublicNoticeBytes = 1024

	defaultBroadcastConnTimeout = 200 * time.Millisecond
	maxBroadcastTotalTimeout    = 5 * time.Second
	maxBroadcastBatches         = 2
	broadcastWorkersPerBatch    = 8
	broadcastSummaryReserve     = 50 * time.Millisecond
	broadcastRoundReserve       = 10 * time.Millisecond
)

var (
	// ErrInvalidBroadcast indicates a malformed broadcast scope or public notice packet.
	ErrInvalidBroadcast = errors.New("invalid public broadcast")
	// ErrBroadcastBusy indicates the service's bounded concurrent broadcast batch slots are full.
	ErrBroadcastBusy = errors.New("public broadcast busy")
)

type guardedPusher interface {
	PushGuarded(context.Context, xnet.Pack, xnet.WriteGuard) error
}

type broadcastTarget struct {
	worker  xnet.Worker
	pusher  guardedPusher
	session xnet.Session
	color   string
	sid     int64
	uid     int64
}

type principalKey struct {
	color string
	uid   int64
}

type principalSlot struct {
	gate chan struct{}
	refs int
}

// principalLocks serializes generation cutover (Connect) and single-connection
// bounded broadcast enqueue per (color, uid) without blocking under Routes.mu
// or Gate.mu. Waiting for the slot shares the caller's context deadline.
type principalLocks struct {
	mu    sync.Mutex
	slots map[principalKey]*principalSlot
}

func (l *principalLocks) acquire(ctx context.Context, key principalKey) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.slots == nil {
		l.slots = make(map[principalKey]*principalSlot)
	}
	slot := l.slots[key]
	if slot == nil {
		slot = &principalSlot{gate: make(chan struct{}, 1)}
		l.slots[key] = slot
	}
	slot.refs++
	l.mu.Unlock()

	releaseRef := func() {
		l.mu.Lock()
		slot.refs--
		if slot.refs == 0 {
			delete(l.slots, key)
		}
		l.mu.Unlock()
	}

	select {
	case slot.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-slot.gate
			releaseRef()
			return nil, err
		}
		return func() {
			<-slot.gate
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

func (s *Service) acquirePrincipal(ctx context.Context, color string, uid int64) (func(), error) {
	return s.principals.acquire(ctx, principalKey{color: color, uid: uid})
}

// ValidBroadcastColor checks the frozen color grammar: ^[a-z][a-z0-9-]{0,31}$.
func ValidBroadcastColor(color string) bool {
	if len(color) == 0 || len(color) > 32 {
		return false
	}
	if color[0] < 'a' || color[0] > 'z' {
		return false
	}
	for i := 1; i < len(color); i++ {
		c := color[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// ParseBroadcastSID parses a canonical positive base-10 int64 server ID.
func ParseBroadcastSID(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	sid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sid <= 0 || strconv.FormatInt(sid, 10) != raw {
		return 0, false
	}
	return sid, true
}

// ValidatePublicNoticePacket enforces the frozen single public announcement packet contract.
func ValidatePublicNoticePacket(mod, seq int32, obj int64, dataVersion uint64, data []byte) error {
	if mod != PublicNoticeMod || seq != PublicNoticeSeq || obj != 0 || dataVersion != 0 {
		return ErrInvalidBroadcast
	}
	if len(data) == 0 || len(data) > MaxPublicNoticeBytes || !utf8.Valid(data) {
		return ErrInvalidBroadcast
	}
	for _, r := range string(data) {
		if unicode.IsControl(r) {
			return ErrInvalidBroadcast
		}
	}
	return nil
}

// EncodePublicNoticePacket validates and projects a public announcement into a client Packet.
func EncodePublicNoticePacket(mod, seq int32, obj int64, dataVersion uint64, data []byte) ([]byte, error) {
	if err := ValidatePublicNoticePacket(mod, seq, obj, dataVersion, data); err != nil {
		return nil, err
	}
	return proto.Marshal(&clipkt.Packet{
		Mod:         mod,
		Seq:         seq,
		Obj:         obj,
		DataVersion: dataVersion,
		Data:        data,
	})
}

// RegisterBroadcastWorker registers an authenticated live transport worker (TCP/WS/KCP) for public broadcasts.
func (s *Service) RegisterBroadcastWorker(w xnet.Worker) error {
	if w == nil {
		return errors.New("broadcast worker is nil")
	}
	pusher, ok := w.(guardedPusher)
	if !ok {
		return errors.New("broadcast worker missing PushGuarded")
	}
	ss := w.Session()
	if ss == nil {
		return errors.New("broadcast worker session is nil")
	}
	if err := s.checkSession(ss); err != nil {
		return err
	}
	target := &broadcastTarget{
		worker:  w,
		pusher:  pusher,
		session: ss,
		color:   ss.Color(),
		sid:     ss.SID(),
		uid:     ss.UID(),
	}
	s.broadcastMu.Lock()
	if err := s.checkSession(ss); err != nil {
		s.broadcastMu.Unlock()
		return err
	}
	if s.broadcastWorkers == nil {
		s.broadcastWorkers = make(map[xnet.Worker]*broadcastTarget)
	}
	s.broadcastWorkers[w] = target
	s.broadcastMu.Unlock()
	return nil
}

// UnregisterBroadcastWorker removes the exact transport worker reference on disconnect.
// Safe to call even if handshake failed before RegisterBroadcastWorker ran.
func (s *Service) UnregisterBroadcastWorker(w xnet.Worker) {
	if w == nil {
		return
	}
	s.broadcastMu.Lock()
	delete(s.broadcastWorkers, w)
	s.broadcastMu.Unlock()
}

func (s *Service) isBroadcastWorkerRegistered(w xnet.Worker) bool {
	s.broadcastMu.RLock()
	_, ok := s.broadcastWorkers[w]
	s.broadcastMu.RUnlock()
	return ok
}

// ActiveBroadcastSessions returns the count of registered active transport sessions
// matching the given color and SID.
func (s *Service) ActiveBroadcastSessions(color string, sid int64) int {
	s.broadcastMu.RLock()
	defer s.broadcastMu.RUnlock()
	count := 0
	for _, target := range s.broadcastWorkers {
		if target.color == color && target.sid == sid && s.checkSession(target.session) == nil {
			count++
		}
	}
	return count
}

func (s *Service) broadcastPerConnTimeout() time.Duration {
	if s.broadcastTimeout > 0 {
		return s.broadcastTimeout
	}
	return defaultBroadcastConnTimeout
}

func (s *Service) broadcastWorkerLimit() int {
	if s.broadcastPoolSize > 0 {
		return s.broadcastPoolSize
	}
	return broadcastWorkersPerBatch
}

func (s *Service) acquireBroadcastBatch() bool {
	for {
		cur := s.broadcastBatches.Load()
		if cur >= maxBroadcastBatches {
			return false
		}
		if s.broadcastBatches.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (s *Service) releaseBroadcastBatch() {
	s.broadcastBatches.Add(-1)
}

func computeBroadcastBudget(
	now, callDeadline time.Time,
	targetCount, workerCount int,
	maxPerConn time.Duration,
) (workDeadline time.Time, perConn time.Duration) {
	remaining := callDeadline.Sub(now)
	if remaining <= 0 {
		return now, 0
	}
	summaryReserve := broadcastSummaryReserve
	if capReserve := remaining / 5; summaryReserve > capReserve {
		summaryReserve = capReserve
	}
	workBudget := remaining - summaryReserve
	workDeadline = callDeadline.Add(-summaryReserve)

	rounds := max((targetCount+workerCount-1)/workerCount, 1)
	roundShare := workBudget / time.Duration(rounds)
	roundSlack := broadcastRoundReserve
	if capSlack := roundShare / 4; roundSlack > capSlack {
		roundSlack = capSlack
	}
	perConn = roundShare - roundSlack
	if perConn > maxPerConn {
		perConn = maxPerConn
	}
	if perConn < time.Millisecond {
		perConn = time.Millisecond
	}
	return workDeadline, perConn
}

type broadcastBatchState struct {
	nextIdx     atomic.Int64
	attempted   atomic.Int64
	queued      atomic.Int64
	failed      atomic.Int64
	drainedLive atomic.Int64
	sawDrain    atomic.Bool
	onOutcome   func(uid int64, outcome enqueueOutcome)
}

func effectiveBroadcastDeadline(ctx context.Context, now time.Time, maxTotal time.Duration) time.Time {
	callDeadline := now.Add(maxTotal)
	if d, ok := ctx.Deadline(); ok && d.Before(callDeadline) {
		return d
	}
	return callDeadline
}

func checkBroadcastTotalDeadline(ctx context.Context, callDeadline, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !now.Before(callDeadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// BroadcastPublicNotice enqueues one validated public announcement packet to all
// currently active transport sessions (TCP/WS/KCP) matching (color, sid) using a bounded worker pool
// per batch (max 2 concurrent batches x 8 workers = 16 workers per Service).
// Each connection uses PushGuarded with a bounded deadline shared between lock
// wait and queue send, serialized with Connect generation cutovers.
func (s *Service) BroadcastPublicNotice(ctx context.Context, color string, sid int64, pack xnet.Pack) (queued, failed int, err error) {
	return s.broadcastPublicNoticeWithOptions(ctx, color, sid, pack, maxBroadcastTotalTimeout, nil)
}

func (s *Service) broadcastPublicNoticeWithMaxTotal(
	ctx context.Context,
	color string,
	sid int64,
	pack xnet.Pack,
	maxTotal time.Duration,
) (queued, failed int, err error) {
	return s.broadcastPublicNoticeWithOptions(ctx, color, sid, pack, maxTotal, nil)
}

func (s *Service) broadcastPublicNoticeWithOptions(
	ctx context.Context,
	color string,
	sid int64,
	pack xnet.Pack,
	maxTotal time.Duration,
	onOutcome func(uid int64, outcome enqueueOutcome),
) (queued, failed int, err error) {
	if !ValidBroadcastColor(color) || sid <= 0 || len(pack) == 0 {
		return 0, 0, ErrInvalidBroadcast
	}
	now := time.Now()
	callDeadline := effectiveBroadcastDeadline(ctx, now, maxTotal)
	if err = checkBroadcastTotalDeadline(ctx, callDeadline, now); err != nil {
		return 0, 0, err
	}
	defer func() {
		if dErr := checkBroadcastTotalDeadline(ctx, callDeadline, time.Now()); dErr != nil {
			queued, failed, err = 0, 0, dErr
		}
	}()

	if g := s.routes.Admission; g != nil && !g.Ready() {
		return 0, 0, admission.ErrClosed
	}
	if err = checkBroadcastTotalDeadline(ctx, callDeadline, time.Now()); err != nil {
		return 0, 0, err
	}
	if !s.acquireBroadcastBatch() {
		return 0, 0, ErrBroadcastBusy
	}
	defer s.releaseBroadcastBatch()

	totalCtx, cancelTotal := context.WithDeadline(ctx, callDeadline)
	defer cancelTotal()

	targets := s.snapshotBroadcastTargets(color, sid)
	if err = checkBroadcastTotalDeadline(ctx, callDeadline, time.Now()); err != nil {
		return 0, 0, err
	}
	if g := s.routes.Admission; g != nil && !g.Ready() {
		return 0, 0, admission.ErrClosed
	}
	workStart := time.Now()
	if err = checkBroadcastTotalDeadline(ctx, callDeadline, workStart); err != nil {
		return 0, 0, err
	}
	if len(targets) == 0 {
		return 0, 0, nil
	}
	if s.broadcastOrder != nil {
		s.broadcastOrder(targets)
	}

	workerCount := min(s.broadcastWorkerLimit(), len(targets))
	workDeadline, perConn := computeBroadcastBudget(workStart, callDeadline, len(targets), workerCount, s.broadcastPerConnTimeout())

	var (
		state = broadcastBatchState{onOutcome: onOutcome}
		wg    sync.WaitGroup
	)
	wg.Add(workerCount)
	for range workerCount {
		go func() {
			defer wg.Done()
			s.runBroadcastWorker(totalCtx, callDeadline, workDeadline, perConn, targets, pack, &state)
		}()
	}
	wg.Wait()

	if err = checkBroadcastTotalDeadline(ctx, callDeadline, time.Now()); err != nil {
		return 0, 0, err
	}
	q := int(state.queued.Load())
	f := int(state.failed.Load())
	dl := int(state.drainedLive.Load())
	if state.attempted.Load() == 0 && (dl > 0 || state.sawDrain.Load() || (s.routes.Admission != nil && !s.routes.Admission.Ready())) {
		return 0, 0, admission.ErrClosed
	}
	return q, f + dl, nil
}

type enqueueOutcome int

const (
	enqueueSkipped enqueueOutcome = iota
	enqueueQueued
	enqueueFailed
	enqueueDrained
)

func (s *Service) recordWorkDeadlineExhausted(
	totalCtx context.Context,
	callDeadline time.Time,
	target *broadcastTarget,
	state *broadcastBatchState,
) bool {
	if !s.isBroadcastWorkerRegistered(target.worker) || s.checkSession(target.session) != nil {
		return false
	}
	if g := s.routes.Admission; g != nil && !g.Ready() {
		if checkBroadcastTotalDeadline(totalCtx, callDeadline, time.Now()) != nil {
			return true
		}
		state.sawDrain.Store(true)
		state.drainedLive.Add(1)
		if state.onOutcome != nil {
			state.onOutcome(target.uid, enqueueDrained)
		}
		return false
	}
	if checkBroadcastTotalDeadline(totalCtx, callDeadline, time.Now()) != nil {
		return true
	}
	state.failed.Add(1)
	if state.onOutcome != nil {
		state.onOutcome(target.uid, enqueueFailed)
	}
	return false
}

func (s *Service) runBroadcastWorker(
	totalCtx context.Context,
	callDeadline time.Time,
	workDeadline time.Time,
	perConn time.Duration,
	targets []*broadcastTarget,
	pack xnet.Pack,
	state *broadcastBatchState,
) {
	for {
		if checkBroadcastTotalDeadline(totalCtx, callDeadline, time.Now()) != nil {
			return
		}
		idx := int(state.nextIdx.Add(1) - 1)
		if idx >= len(targets) {
			return
		}
		target := targets[idx]
		if g := s.routes.Admission; g != nil && !g.Ready() {
			if checkBroadcastTotalDeadline(totalCtx, callDeadline, time.Now()) != nil {
				return
			}
			state.sawDrain.Store(true)
			if s.isBroadcastWorkerRegistered(target.worker) && s.checkSession(target.session) == nil {
				state.drainedLive.Add(1)
				if state.onOutcome != nil {
					state.onOutcome(target.uid, enqueueDrained)
				}
			}
			continue
		}
		now := time.Now()
		if checkBroadcastTotalDeadline(totalCtx, callDeadline, now) != nil {
			return
		}
		if !now.Before(workDeadline) {
			if s.recordWorkDeadlineExhausted(totalCtx, callDeadline, target, state) {
				return
			}
			continue
		}

		outcome := s.enqueueBroadcastTarget(totalCtx, callDeadline, workDeadline, perConn, target, pack, &state.attempted)
		switch outcome {
		case enqueueQueued:
			state.queued.Add(1)
		case enqueueFailed:
			state.failed.Add(1)
		case enqueueDrained:
			state.sawDrain.Store(true)
			state.drainedLive.Add(1)
		case enqueueSkipped:
		}
		if state.onOutcome != nil {
			state.onOutcome(target.uid, outcome)
		}
	}
}

func (s *Service) snapshotBroadcastTargets(color string, sid int64) []*broadcastTarget {
	s.broadcastMu.RLock()
	defer s.broadcastMu.RUnlock()
	if len(s.broadcastWorkers) == 0 {
		return nil
	}
	targets := make([]*broadcastTarget, 0, len(s.broadcastWorkers))
	for _, target := range s.broadcastWorkers {
		if target.color == color && target.sid == sid {
			targets = append(targets, target)
		}
	}
	return targets
}

func (s *Service) enqueueBroadcastTarget(
	totalCtx context.Context,
	callDeadline time.Time,
	workDeadline time.Time,
	perConn time.Duration,
	target *broadcastTarget,
	pack xnet.Pack,
	attempted *atomic.Int64,
) enqueueOutcome {
	connDeadline := time.Now().Add(perConn)
	if connDeadline.After(workDeadline) {
		connDeadline = workDeadline
	}
	connCtx, cancel := context.WithDeadline(totalCtx, connDeadline)
	defer cancel()

	unlock, lockErr := s.acquirePrincipal(connCtx, target.color, target.uid)
	if lockErr != nil {
		if checkBroadcastTotalDeadline(totalCtx, callDeadline, time.Now()) != nil {
			return enqueueSkipped
		}
		if !s.isBroadcastWorkerRegistered(target.worker) || s.checkSession(target.session) != nil {
			return enqueueSkipped
		}
		if g := s.routes.Admission; g != nil && !g.Ready() {
			return enqueueDrained
		}
		return enqueueFailed
	}
	defer unlock()

	if !s.isBroadcastWorkerRegistered(target.worker) || s.checkSession(target.session) != nil {
		return enqueueSkipped
	}
	if g := s.routes.Admission; g != nil && !g.Ready() {
		return enqueueDrained
	}
	if checkBroadcastTotalDeadline(totalCtx, callDeadline, time.Now()) != nil {
		return enqueueSkipped
	}
	if !time.Now().Before(workDeadline) {
		return enqueueFailed
	}

	attempted.Add(1)
	guard := xnet.WriteGuard{
		BeforeWrite: func() bool { return s.checkSession(target.session) == nil },
	}
	if err := target.pusher.PushGuarded(connCtx, pack, guard); err != nil {
		if checkBroadcastTotalDeadline(totalCtx, callDeadline, time.Now()) != nil {
			return enqueueSkipped
		}
		return enqueueFailed
	}
	return enqueueQueued
}
