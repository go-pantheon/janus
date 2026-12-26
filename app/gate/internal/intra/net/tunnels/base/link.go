package base

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	"google.golang.org/protobuf/proto"
)

const lifetime = 15 * time.Second

type Link struct {
	pushIndex int32
	*BaseTunnel
	ctx      context.Context
	cancel   context.CancelFunc
	routes   *Routes
	protocol Protocol

	// The worker prepares requests before the asynchronous Fabrica queue.
	// The send and receive loops each run on their own goroutine.
	prepare  sync.Mutex
	mu       sync.Mutex
	current  *binding
	ready    chan struct{}
	drained  chan struct{}
	queued   int
	flushed  chan struct{}
	received Frame
	pending  map[string]command
}

type command struct {
	mod, seq, index, conn int32
	sent                  bool
}

func NewLink(ctx context.Context, t *BaseTunnel, routes *Routes, p Protocol) *Link {
	ctx, cancel := context.WithCancel(ctx)
	return &Link{BaseTunnel: t, ctx: ctx, cancel: cancel, protocol: p, routes: routes, ready: make(chan struct{}), pending: make(map[string]command)}
}

func (l *Link) StartPlayer() error {
	_, err := l.ensure(0, 0, false)
	if err != nil {
		l.cancel()
	}
	return err
}

// OID 1 is shared by the read-only list and room 1 in Fabrica. Finish
// outstanding replies before changing modes, then use a fresh stream.
func (l *Link) ensure(mod, seq int32, list bool) (*binding, error) {
	l.mu.Lock()
	prev := l.current
	if prev != nil && prev.list != list && (len(l.pending) != 0 || l.received != nil) {
		l.drained = make(chan struct{})
	}
	drained := l.drained
	l.mu.Unlock()
	if prev != nil && prev.list == list {
		if !prev.live() {
			return nil, errors.New("retired tunnel")
		}
		return prev, nil
	}
	if drained != nil {
		select {
		case <-prev.ctx.Done():
			return nil, prev.ctx.Err()
		case <-time.After(lifetime):
			return nil, errors.New("room switch timed out")
		case <-drained:
		}
	}
	if prev != nil {
		if err := l.waitQueued(prev); err != nil {
			return nil, err
		}
	}
	b, err := l.bind(mod, seq, list)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.current = b
	l.pushIndex = 0
	if prev == nil {
		close(l.ready)
	} else {
		prev.cancel()
	}
	l.mu.Unlock()
	return b, nil
}

// PacketToTunnelMsg cannot return an error in Fabrica. Handle checks this
// result before forwarding, so a failed bind never enters the queue.
type Rejected struct {
	xnet.TunnelMessage
	Err error
}

func (l *Link) PacketToTunnelMsg(p xnet.PacketMessage) xnet.TunnelMessage {
	l.prepare.Lock()
	defer l.prepare.Unlock()
	msg, err := l.issue(p)
	if err != nil {
		l.cancel()
		return &Rejected{TunnelMessage: p, Err: err}
	}
	return msg
}

func (l *Link) issue(p xnet.PacketMessage) (Frame, error) {
	if p.GetObj() != l.OID() {
		return nil, errors.New("wrong tunnel object")
	}
	list := l.tunnelType == tunnels.RoomTunnelType && p.GetSeq() == int32(cliseq.RoomSeq_RoomList)
	if list && l.OID() != 1 {
		return nil, errors.New("wrong room list object")
	}
	b, err := l.ensure(p.GetMod(), p.GetSeq(), list)
	if err != nil {
		return nil, err
	}
	t := b.envelope
	e := &bindingv1.Envelope{Uid: t.Uid, Session: t.Session, Epoch: t.Epoch, BootId: t.BootId, ActivationId: t.ActivationId,
		CommandId: rand.Text(), DeadlineMs: time.Now().Add(lifetime).UnixMilli()}
	msg := l.protocol.Request(p, e)
	// This fresh private frame has no digest until deterministic marshaling finishes.
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(msg)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	e.Digest = digest[:]
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.pending) >= 1024 {
		return nil, errors.New("tunnel response backlog full")
	}
	l.pending[e.CommandId] = identity(msg)
	return msg, nil
}

func identity(m xnet.TunnelMessage) command {
	c := command{mod: m.GetMod(), seq: m.GetSeq(), index: m.GetIndex()}
	if f, ok := m.(xnet.SmuxParam); ok {
		c.conn = f.GetConnId()
	}
	return c
}

func (l *Link) CSHandle(msg xnet.TunnelMessage) error {
	f, ok := msg.(Frame)
	l.mu.Lock()
	b := l.current
	if !ok || b == nil || !b.matches(f) || f.GetObj() != l.OID() || !l.markSent(f) {
		l.mu.Unlock()
		l.cancel()
		return errors.New("unissued or expired tunnel command")
	}
	l.mu.Unlock()
	if err := b.stream.SendMsg(f); err != nil {
		l.cancel()
		return err
	}
	return nil
}

func (l *Link) markSent(f Frame) bool {
	e := f.GetEnvelope()
	if e.CommandId == "" || e.DeadlineMs <= time.Now().UnixMilli() {
		return false
	}
	c, ok := l.pending[e.CommandId]
	if !ok || c != identity(f) {
		return false
	}
	if frag, ok := f.(xnet.SmuxParam); ok && frag.GetFragIndex() != 0 {
		delete(l.pending, e.CommandId)
		return true
	}
	c.sent = true
	l.pending[e.CommandId] = c
	return true
}

func (l *Link) SCHandle() (xnet.TunnelMessage, error) {
	select {
	case <-l.ctx.Done():
		return nil, l.ctx.Err()
	case <-l.ready:
	}
	for {
		l.mu.Lock()
		b := l.current
		l.mu.Unlock()
		out := l.protocol.Response()
		err := b.stream.RecvMsg(out)
		if errors.Is(err, io.EOF) {
			// A clean end of stream must not retire its final queued replies.
			if waitErr := l.waitQueued(b); waitErr != nil {
				err = waitErr
			}
		}
		l.mu.Lock()
		if b != l.current {
			l.mu.Unlock()
			continue
		}
		if err == nil && (!b.matches(out) || out.GetObj() != l.OID() || !l.accept(out)) {
			err = errors.New("unexpected tunnel response")
		}
		if err == nil {
			l.received = out
		}
		l.mu.Unlock()
		if err != nil {
			l.cancel()
			return nil, err
		}
		return out, nil
	}
}

func (l *Link) accept(out Frame) bool {
	id := out.GetEnvelope().CommandId
	if id == "" {
		if l.current.list || !isPush(out, l.tunnelType) || out.GetIndex() <= 0 || out.GetIndex()-1 != l.pushIndex {
			return false
		}
		l.pushIndex = out.GetIndex()
		return true
	}
	c, ok := l.pending[id]
	if !ok || !c.sent {
		return false
	}
	got := identity(out)
	if got.index != c.index || got.conn != c.conn {
		return false
	}
	systemError := got.mod == int32(climod.ModuleID_System) && got.seq == int32(cliseq.SystemSeq_ServerUnexpectedErr)
	if !systemError && (c.mod != got.mod || c.seq != got.seq) {
		return false
	}
	delete(l.pending, id)
	return true
}

// Synchronous callers consume the same guard immediately.
func (l *Link) TunnelMsgToPack(ctx context.Context, msg xnet.TunnelMessage) (xnet.Pack, error) {
	pack, guard, err := l.TunnelMsgToGuardedPack(ctx, msg)
	if err != nil {
		return nil, err
	}
	if !guard.BeforeWrite() {
		return nil, errors.New("retired tunnel reply")
	}
	return pack, nil
}

func (l *Link) TunnelMsgToGuardedPack(ctx context.Context, msg xnet.TunnelMessage) (xnet.Pack, xnet.WriteGuard, error) {
	pack, err := l.BaseTunnel.TunnelMsgToPack(ctx, msg)
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.current
	if err != nil || ctx.Err() != nil || l.received == nil || msg != l.received || !b.matches(l.received) {
		l.cancel()
		return nil, xnet.WriteGuard{}, errors.Join(errors.New("response no longer deliverable"), err, ctx.Err())
	}
	l.queued++
	l.received = nil
	if l.drained != nil && len(l.pending) == 0 {
		close(l.drained)
		l.drained = nil
	}
	return pack, xnet.WriteGuard{Retired: b.ctx.Done(), BeforeWrite: func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.queued--
		if l.queued == 0 && l.flushed != nil {
			close(l.flushed)
			l.flushed = nil
		}
		return l.current == b && b.live()
	}}, nil
}

// Wait only on a voluntary stream change or EOF. Replacement and connection
// cancellation invalidate the captured binding without waiting for a writer.
func (l *Link) waitQueued(b *binding) error {
	l.mu.Lock()
	if l.current != b || l.queued == 0 {
		l.mu.Unlock()
		return nil
	}
	if l.flushed == nil {
		l.flushed = make(chan struct{})
	}
	flushed := l.flushed
	l.mu.Unlock()
	select {
	case <-b.ctx.Done():
		return b.ctx.Err()
	case <-time.After(lifetime):
		return errors.New("tunnel reply queue timed out")
	case <-flushed:
		return nil
	}
}

func isPush(out Frame, kind tunnels.TunnelType) bool {
	seq := out.GetSeq()
	if kind == tunnels.RoomTunnelType {
		return out.GetMod() == int32(climod.ModuleID_Room) && (seq == int32(cliseq.RoomSeq_PushJoinedRoom) || seq == int32(cliseq.RoomSeq_PushRemovedFromRoom))
	}
	switch climod.ModuleID(out.GetMod()) {
	case climod.ModuleID_User:
		return seq == int32(cliseq.UserSeq_PushSyncUser)
	case climod.ModuleID_System:
		return seq == int32(cliseq.SystemSeq_ServerLogout)
	case climod.ModuleID_Storage:
		return seq == int32(cliseq.StorageSeq_PushItemUpdated)
	case climod.ModuleID_Hero:
		return seq == int32(cliseq.HeroSeq_PushHeroUnlock)
	default:
		return false
	}
}

func (l *Link) OnStop(context.Context, error) error {
	l.cancel()
	return nil
}
