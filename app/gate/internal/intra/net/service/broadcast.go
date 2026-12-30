package service

import (
	"context"
	"errors"
	"strconv"
	"sync"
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
)

var (
	// ErrInvalidBroadcast indicates a malformed broadcast scope or public notice packet.
	ErrInvalidBroadcast = errors.New("invalid public broadcast")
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

// RegisterBroadcastWorker registers an authenticated live TCP worker for public broadcasts.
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

// UnregisterBroadcastWorker removes the exact TCP worker reference on disconnect.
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

// ActiveBroadcastSessions returns the count of registered active TCP sessions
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

// BroadcastPublicNotice enqueues one validated public announcement packet to all
// currently active TCP sessions matching (color, sid). Each connection uses
// PushGuarded with a bounded deadline shared between lock wait and queue send,
// serialized with Connect generation cutovers.
func (s *Service) BroadcastPublicNotice(ctx context.Context, color string, sid int64, pack xnet.Pack) (queued, failed int, err error) {
	if !ValidBroadcastColor(color) || sid <= 0 || len(pack) == 0 {
		return 0, 0, ErrInvalidBroadcast
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if g := s.routes.Admission; g != nil && !g.Ready() {
		return 0, 0, admission.ErrClosed
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxBroadcastTotalTimeout)
		defer cancel()
	}

	targets := s.snapshotBroadcastTargets(color, sid)
	if len(targets) == 0 {
		return 0, 0, nil
	}

	perConn := s.broadcastPerConnTimeout()
	for _, target := range targets {
		if g := s.routes.Admission; g != nil && !g.Ready() {
			if queued == 0 && failed == 0 {
				return 0, 0, admission.ErrClosed
			}
			if s.checkSession(target.session) == nil {
				failed++
			}
			continue
		}
		if ctx.Err() != nil {
			if s.checkSession(target.session) == nil {
				failed++
			}
			continue
		}

		res, closedBeforeAny := s.enqueueBroadcastTarget(ctx, perConn, target, pack, queued == 0 && failed == 0)
		if closedBeforeAny {
			return 0, 0, admission.ErrClosed
		}
		switch res {
		case enqueueQueued:
			queued++
		case enqueueFailed:
			failed++
		case enqueueSkipped:
		}
	}
	return queued, failed, nil
}

type enqueueOutcome int

const (
	enqueueSkipped enqueueOutcome = iota
	enqueueQueued
	enqueueFailed
)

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
	ctx context.Context,
	perConn time.Duration,
	target *broadcastTarget,
	pack xnet.Pack,
	noneAttempted bool,
) (enqueueOutcome, bool) {
	connCtx, cancel := context.WithTimeout(ctx, perConn)
	defer cancel()

	unlock, lockErr := s.acquirePrincipal(connCtx, target.color, target.uid)
	if lockErr != nil {
		if s.checkSession(target.session) == nil {
			return enqueueFailed, false
		}
		return enqueueSkipped, false
	}
	defer unlock()

	if !s.isBroadcastWorkerRegistered(target.worker) || s.checkSession(target.session) != nil {
		return enqueueSkipped, false
	}
	if g := s.routes.Admission; g != nil && !g.Ready() {
		if noneAttempted {
			return enqueueSkipped, true
		}
		return enqueueFailed, false
	}

	guard := xnet.WriteGuard{
		BeforeWrite: func() bool { return s.checkSession(target.session) == nil },
	}
	if err := target.pusher.PushGuarded(connCtx, pack, guard); err != nil {
		return enqueueFailed, false
	}
	return enqueueQueued, false
}
