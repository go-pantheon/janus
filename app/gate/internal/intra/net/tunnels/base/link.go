package base

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	"google.golang.org/protobuf/proto"
)

const lifetime = 15 * time.Second

// Keep a warm stream for one command lifetime. Roma starts its own idle
// countdown only after the last gateway stream has unbound.
const roomIdle = lifetime

type Link struct {
	pushIndex int32
	*BaseTunnel
	ctx      context.Context
	cancel   context.CancelFunc
	routes   *Routes
	protocol Protocol

	// The worker prepares requests before the asynchronous Fabrica queue.
	// The send and receive loops each run on their own goroutine.
	prepare          sync.Mutex
	mu               sync.Mutex
	current          *binding
	ready            chan struct{}
	drained          chan struct{}
	sending          int
	partial          string
	detached         bool
	idle             *time.Timer
	idleAt           time.Time
	queued           int
	flushed          chan struct{}
	received         Frame
	pending          map[string]command
	outstanding      int // admitted commands not yet transferred to a write guard
	stopped          bool
	receivedBusiness bool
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

func (l *Link) detachable() bool {
	return l.tunnelType == tunnels.RoomTunnelType || l.tunnelType == tunnels.GuildTunnelType
}

// Idle reports a detached or terminated Room/Guild link for eviction by the same worker
// between requests. A first bind or a mode switch is not an idle link.
func (l *Link) Idle() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.detachable() && (l.ctx.Err() != nil || l.detached && l.current == nil && l.empty())
}

// OID 1 is shared by the read-only list and room 1 in Fabrica. Finish
// outstanding replies before changing modes, then use a fresh stream.
func (l *Link) ensure(mod, seq int32, list bool) (*binding, error) {
	l.mu.Lock()
	l.detached = false
	prev := l.current
	if prev != nil && prev.list == list {
		l.mu.Unlock()
		if !prev.live() {
			return nil, errors.New("retired tunnel")
		}
		return prev, nil
	}
	if prev != nil {
		timer := time.NewTimer(lifetime)
		defer timer.Stop()
		for !l.empty() {
			l.drained = make(chan struct{})
			drained := l.drained
			l.mu.Unlock()
			select {
			case <-prev.ctx.Done():
				return nil, prev.ctx.Err()
			case <-timer.C:
				return nil, errors.New("room switch timed out")
			case <-drained:
			}
			l.mu.Lock()
		}
		// A denied list/detail switch must not discard the original binding.
		if g := l.routes.Admission; g != nil && !g.Ready() {
			l.mu.Unlock()
			return nil, admission.ErrClosed
		}
		// Detach under the same lock as acceptance. A late RecvMsg cannot
		// enqueue an old push or cancel the replacement during its handshake.
		l.unbind()
	}
	l.mu.Unlock()
	if err := l.ctx.Err(); err != nil {
		return nil, err
	}
	b, err := l.bind(mod, seq, list)
	if err != nil {
		return nil, err
	}
	return l.install(b)
}

func (l *Link) install(b *binding) (*binding, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// List binds have no route-table publication. Recheck after both locks.
	err := l.commitBinding(b, func() error {
		if !b.live() {
			return errors.New("retired tunnel")
		}
		l.current = b
		l.pushIndex = 0
		close(l.ready)
		return nil
	})
	if err != nil {
		b.cancel()
		return nil, err
	}
	return b, nil
}

// Called with mu held. A continuation fragment leaves pending before SendMsg
// returns, and may be the last outstanding work after an early error reply.
func (l *Link) empty() bool {
	return len(l.pending) == 0 && l.sending == 0 && l.received == nil && l.queued == 0
}

func (l *Link) unbind() {
	b := l.current
	l.current = nil
	l.ready = make(chan struct{})
	l.partial = ""
	if l.idle != nil {
		l.idle.Stop()
		l.idle = nil
	}
	b.cancel()
}

func (l *Link) progress(b *binding) {
	if !l.detachable() || l.current != b {
		return
	}
	if l.empty() {
		if l.drained != nil {
			close(l.drained)
			l.drained = nil
		}
	} else if !l.incomplete() {
		return
	}
	l.idleAt = time.Now().Add(roomIdle)
	if l.idle == nil {
		l.idle = time.AfterFunc(roomIdle, func() { l.expire(b) })
	}
}

// A missing final fragment cannot produce a reply after the first fragment's
// deadline. Never expire a complete request, an unsent frame or a queued reply.
func (l *Link) incomplete() bool {
	return l.partial != "" && len(l.pending) == 1 && l.pending[l.partial].sent &&
		l.sending == 0 && l.received == nil && l.queued == 0
}

func (l *Link) expire(b *binding) {
	// Serialize with the entire interval from choosing a binding to recording
	// the issued command. The receive loop can still drain during a switch.
	l.prepare.Lock()
	defer l.prepare.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current != b || l.idle == nil || !b.live() {
		return
	}
	if delay := time.Until(l.idleAt); delay > 0 {
		l.idle.Reset(delay)
		return
	}
	l.idle = nil
	if l.incomplete() {
		delete(l.pending, l.partial)
		if l.routes.Admission != nil {
			l.outstanding--
			l.routes.Admission.Abandon(1)
		}
	}
	if l.empty() {
		l.unbind()
		l.detached = true
	}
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
		if errors.Is(err, admission.ErrClosed) {
			l.parkRoomOnAdmissionClosed()
		} else {
			l.cancel()
		}
		return &Rejected{TunnelMessage: p, Err: err}
	}
	return msg
}

func (l *Link) parkRoomOnAdmissionClosed() {
	if !l.detachable() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped || l.ctx.Err() != nil || !l.empty() || l.outstanding != 0 || l.partial != "" {
		return
	}
	if l.current == nil {
		l.detached = true
		return
	}
	if l.idle == nil {
		l.progress(l.current)
	}
}

func isHeartbeat(mod, seq int32) bool {
	return mod == int32(climod.ModuleID_System) && seq == int32(cliseq.SystemSeq_Heartbeat)
}

func Heartbeat(p xnet.PacketMessage) bool {
	return isHeartbeat(p.GetMod(), p.GetSeq()) && p.GetFragId() == 0 && p.GetFragCount() == 0 && p.GetFragIndex() == 0
}

func (l *Link) validateIssuePacket(p xnet.PacketMessage) error {
	if f, ok := p.(Frame); ok && f.GetEnvelope() != nil {
		return errors.New("cannot reissue a tunnel envelope")
	}
	if p.GetObj() != l.OID() {
		return errors.New("wrong tunnel object")
	}
	if l.tunnelType != tunnels.GuildTunnelType && p.GetMod() == GuildMod {
		return errors.New("guild packet cannot use non-guild tunnel")
	}
	if p.GetMod() == int32(climod.ModuleID_User) && p.GetSeq() == int32(cliseq.UserSeq_CrossServerProfile) {
		return errors.New("cross-server profile cannot use tunnel")
	}
	if l.tunnelType == tunnels.GuildTunnelType {
		if p.GetMod() != GuildMod || !ValidGuildSeq(p.GetSeq()) ||
			p.GetDataVersion() != 0 || p.GetFragId() != 0 || p.GetFragCount() != 0 || p.GetFragIndex() != 0 {
			return errors.New("invalid guild tunnel request")
		}
		if l.Session().UID() <= 0 || l.Session().SID() <= 0 {
			return errors.New("guild requires positive session uid and sid")
		}
		return ValidateGuildRequestData(p.GetSeq(), p.GetData())
	}
	return nil
}

func (l *Link) issue(p xnet.PacketMessage) (Frame, error) {
	if err := l.validateIssuePacket(p); err != nil {
		return nil, err
	}
	if g := l.routes.Admission; g != nil && !Heartbeat(p) {
		if !g.Serving() || isHeartbeat(p.GetMod(), p.GetSeq()) {
			return nil, admission.ErrClosed
		}
	}
	list := l.tunnelType == tunnels.RoomTunnelType && p.GetSeq() == int32(cliseq.RoomSeq_RoomList)
	if list && l.OID() != 1 {
		return nil, errors.New("wrong room list object")
	}
	if l.tunnelType == tunnels.RoomTunnelType && p.GetFragIndex() != 0 {
		l.mu.Lock()
		orphan := l.current == nil || l.current.list != list || l.partial == ""
		l.mu.Unlock()
		if orphan {
			return nil, errors.New("room fragment without its original stream")
		}
	}
	b, err := l.ensure(p.GetMod(), p.GetSeq(), list)
	if err != nil {
		return nil, err
	}
	id, err := l.commandID(b, p)
	if err != nil {
		return nil, err
	}
	t := b.envelope
	e := &bindingv1.Envelope{Uid: t.Uid, Session: t.Session, Epoch: t.Epoch, BootId: t.BootId, ActivationId: t.ActivationId,
		CommandId: id, DeadlineMs: time.Now().Add(lifetime).UnixMilli()}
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
	if err := l.admit(p); err != nil {
		return nil, err
	}
	if l.tunnelType == tunnels.RoomTunnelType && p.GetFragCount() > 1 {
		if p.GetFragIndex() == 0 {
			l.partial = e.CommandId
		} else if p.GetFragIndex() == p.GetFragCount()-1 {
			l.partial = ""
		}
	}
	l.pending[e.CommandId] = identity(msg)
	return msg, nil
}

// Count one business command through its reply, including a fragmented
// request. Further fragments still pass the per-packet drain boundary.
func (l *Link) admit(p xnet.PacketMessage) error {
	if l.stopped {
		return context.Canceled
	}
	g := l.routes.Admission
	if g == nil || Heartbeat(p) {
		return nil
	}
	if l.tunnelType == tunnels.RoomTunnelType && p.GetFragIndex() != 0 {
		if !g.Serving() {
			return admission.ErrClosed
		}
		return nil
	}
	if !g.EnterBound() {
		return admission.ErrClosed
	}
	l.outstanding++
	return nil
}

// Called under prepare. A frame inside a fragmented request cannot start
// an ordered read, even if it omits its fragment fields.
func (l *Link) commandID(b *binding, p xnet.PacketMessage) (string, error) {
	if l.tunnelType != tunnels.RoomTunnelType || b.list || l.partial != "" ||
		p.GetMod() != int32(climod.ModuleID_Room) || p.GetSeq() != int32(cliseq.RoomSeq_RoomDetail) ||
		p.GetFragId() != 0 || p.GetFragCount() != 0 || p.GetFragIndex() != 0 {
		return rand.Text(), nil
	}
	if b.detailOrdinal == math.MaxUint64 {
		return "", errors.New("room detail ordinal exhausted")
	}
	b.detailOrdinal++
	return "rd1:" + b.envelope.Session + ":" + strconv.FormatUint(b.detailOrdinal, 10), nil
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
	l.sending++
	l.mu.Unlock()
	err := b.stream.SendMsg(f)
	l.mu.Lock()
	l.sending--
	if err != nil {
		l.cancel()
	} else {
		l.progress(b)
	}
	l.mu.Unlock()
	return err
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
	for {
		l.mu.Lock()
		b, ready := l.current, l.ready
		l.mu.Unlock()
		if b == nil {
			select {
			case <-l.ctx.Done():
				return nil, l.ctx.Err()
			case <-ready:
				continue
			}
		}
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
		if err != nil {
			l.cancel()
			l.mu.Unlock()
			return nil, err
		}
		l.received = out
		l.mu.Unlock()
		return out, nil
	}
}

func (l *Link) accept(out Frame) bool {
	id := out.GetEnvelope().CommandId
	if id == "" {
		if l.current.list || !isPush(out, l.tunnelType) || out.GetIndex() <= 0 || out.GetIndex()-1 != l.pushIndex {
			return false
		}
		if l.tunnelType == tunnels.GuildTunnelType && !acceptGuildPush(out) {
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
	if l.tunnelType == tunnels.GuildTunnelType {
		if got.mod != GuildMod || got.mod != c.mod || got.seq != c.seq || out.GetDataVersion() != 0 {
			return false
		}
		if smux, ok := out.(xnet.SmuxParam); ok {
			if smux.GetFragId() != 0 || smux.GetFragCount() != 0 || smux.GetFragIndex() != 0 {
				return false
			}
		}
		if err := ValidateGuildReplyDataForSeq(c.seq, out.GetData()); err != nil {
			return false
		}
		l.receivedBusiness = true
		delete(l.pending, id)
		return true
	}
	systemError := got.mod == int32(climod.ModuleID_System) && got.seq == int32(cliseq.SystemSeq_ServerUnexpectedErr)
	if !systemError && (c.mod != got.mod || c.seq != got.seq) {
		return false
	}
	l.receivedBusiness = !isHeartbeat(c.mod, c.seq)
	delete(l.pending, id)
	return true
}

// A synchronous consumer cannot report transport completion. The gateway
// must use the guarded path for admitted traffic.
func (l *Link) TunnelMsgToPack(ctx context.Context, msg xnet.TunnelMessage) (xnet.Pack, error) {
	pack, guard, err := l.TunnelMsgToGuardedPack(ctx, msg)
	if err != nil {
		return nil, err
	}
	if !guard.BeforeWrite() {
		err = errors.New("retired tunnel reply")
	} else if l.routes.Admission != nil {
		err = errors.New("gateway requires a guarded writer")
	}
	guard.AfterWrite(err)
	if err != nil {
		return nil, err
	}
	return pack, nil
}

func (l *Link) TunnelMsgToGuardedPack(ctx context.Context, msg xnet.TunnelMessage) (xnet.Pack, xnet.WriteGuard, error) {
	pack, err := l.BaseTunnel.TunnelMsgToPack(ctx, msg)
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.current
	if err != nil || ctx.Err() != nil || l.stopped || b == nil || l.received == nil || msg != l.received || !b.matches(l.received) {
		l.cancel()
		return nil, xnet.WriteGuard{}, errors.Join(errors.New("response no longer deliverable"), err, ctx.Err())
	}
	// Transfer ownership under the same lock as OnStop. Once handed off,
	// only this guard may settle the gate count, even after the link stops.
	g := l.routes.Admission
	business := l.receivedBusiness && g != nil
	if business {
		l.outstanding--
	}
	l.queued++
	l.receivedBusiness = false
	l.received = nil
	done := false
	return pack, xnet.WriteGuard{
		Retired: b.ctx.Done(),
		BeforeWrite: func() bool {
			l.mu.Lock()
			defer l.mu.Unlock()
			return !done && !l.stopped && l.current == b && b.live()
		},
		AfterWrite: func(err error) {
			l.mu.Lock()
			defer l.mu.Unlock()
			if done {
				return
			}
			done = true
			l.queued--
			if business {
				if err != nil {
					g.Abandon(1)
				} else {
					g.Leave()
				}
			}
			if l.queued == 0 && l.flushed != nil {
				close(l.flushed)
				l.flushed = nil
			}
			if !l.stopped {
				l.progress(b)
			}
		},
	}, nil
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

func acceptGuildPush(out Frame) bool {
	if out.GetDataVersion() != 0 {
		return false
	}
	if smux, ok := out.(xnet.SmuxParam); ok {
		if smux.GetFragId() != 0 || smux.GetFragCount() != 0 || smux.GetFragIndex() != 0 {
			return false
		}
	}
	return ValidateGuildReplyDataForSeq(out.GetSeq(), out.GetData()) == nil
}

func isPush(out Frame, kind tunnels.TunnelType) bool {
	if kind == tunnels.GuildTunnelType {
		return out.GetMod() == GuildMod && out.GetSeq() == GuildV2SeqPostMessage && out.GetDataVersion() == 0
	}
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
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = true
	if l.outstanding > 0 {
		l.routes.Admission.Abandon(l.outstanding)
		l.outstanding = 0
	}
	if l.idle != nil {
		l.idle.Stop()
		l.idle = nil
	}
	return nil
}
