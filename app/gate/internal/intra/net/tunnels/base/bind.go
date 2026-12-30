package base

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var ErrRoomBindRejected = errors.New("room bind rejected")

type Frame interface {
	xnet.TunnelMessage
	proto.Message
	GetEnvelope() *bindingv1.Envelope
}

type Protocol struct {
	Request  func(xnet.PacketMessage, *bindingv1.Envelope) Frame
	Open     func(context.Context) (grpc.ClientStream, error)
	Hello    func(mod, seq int32, e *bindingv1.Envelope) Frame
	Response func() Frame
}

type binding struct {
	ctx       context.Context
	cancel    context.CancelFunc
	alive     context.Context
	stream    grpc.ClientStream
	envelope  *bindingv1.Envelope
	list      bool
	checkBoot func() bool

	detailOrdinal uint64 // last issued on this Session, protected by Link.prepare
}

func (b *binding) live() bool {
	return b.ctx.Err() == nil && (b.alive == nil || b.alive.Err() == nil)
}

// Only for new bindings. A list reply has no owner token, so check the
// actual boot picked by the stream interceptor, never the reply's BootId.
func (b *binding) eligible() bool {
	return b.checkBoot == nil || b.checkBoot()
}

func (l *Link) canBind(b *binding) bool {
	g := l.routes.Admission
	return (g == nil || g.Ready()) && b.eligible()
}

func (l *Link) commitBinding(b *binding, publish func() error) error {
	commit := func() error {
		if !b.eligible() {
			return admission.ErrClosed
		}
		return publish()
	}
	if g := l.routes.Admission; g != nil {
		return g.Commit(commit)
	}
	return commit()
}

func (b *binding) matches(f Frame) bool {
	e := f.GetEnvelope()
	return b.live() && e != nil && !e.Bind && e.RedirectBoot == "" && e.Session == b.envelope.Session &&
		e.Uid == b.envelope.Uid && tokenOf(e) == tokenOf(b.envelope)
}

func (l *Link) routeSID() int64 {
	if l.tunnelType == tunnels.GuildTunnelType {
		return 0
	}
	if ss := l.Session(); ss != nil && ss.SID() > 0 {
		return ss.SID()
	}
	return 1
}

func (l *Link) bind(mod, seq int32, list bool) (*binding, error) {
	if list {
		return l.connect(mod, seq, true, "")
	}
	ctx, cancel := context.WithTimeout(l.ctx, 6*time.Second)
	defer cancel()
	v, err := l.routes.acquire(ctx, routeKey{color: l.Color(), sid: l.routeSID(), kind: l.Type(), oid: l.OID()})
	if err != nil {
		return nil, err
	}
	defer func() { <-v.gate }()
	b, err := l.connect(mod, seq, false, v.token.boot)
	if err == nil {
		err = l.commitBinding(b, func() error { return l.routes.publish(v, b) })
	}
	if err != nil {
		if b != nil {
			b.cancel()
		}
		l.routes.release(v, nil)
		return nil, err
	}
	context.AfterFunc(b.ctx, func() { l.routes.release(v, b) })
	return b, nil
}

func (l *Link) connect(mod, seq int32, list bool, preferred string) (*binding, error) {
	tried := make(map[string]bool)
	var redirect string
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		a := &routing.Attempt{
			Gate:           l.routes.Admission,
			Preferred:      preferred,
			Redirect:       redirect,
			Tried:          tried,
			CrossServerSID: l.tunnelType == tunnels.GuildTunnelType,
		}
		b, sendAttempted, err := l.handshake(a, mod, seq, list)
		if err != nil {
			if errors.Is(err, admission.ErrClosed) {
				return nil, err
			}
			if l.ctx.Err() != nil {
				return nil, l.ctx.Err()
			}
			if !l.retryableBindError(err, sendAttempted) {
				return nil, err
			}
			last = err
			if a.Selected != "" {
				tried[a.Selected] = true
				if redirect != "" {
					return nil, err
				}
			}
			select {
			case <-l.ctx.Done():
				return nil, l.ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}
		if err := checkBind(b, a.Selected); err != nil {
			b.cancel()
			return nil, err
		}
		if b.envelope.RedirectBoot == "" {
			return b, nil
		}
		b.cancel()
		tried[a.Selected] = true
		redirect = b.envelope.RedirectBoot
		if tried[redirect] {
			return nil, errors.New("binding redirect loop")
		}
		last = errors.New("binding redirect limit")
	}
	return nil, fmt.Errorf("bind tunnel: %w", last)
}

func (l *Link) retryableBindError(err error, sendAttempted bool) bool {
	if errors.Is(err, ErrRoomBindRejected) || errors.Is(err, ErrGuildBindRejected) || errors.Is(err, ErrGuildBindUnavailable) {
		return false
	}
	// Roma may already have replaced the Player session even if SendMsg failed.
	if l.tunnelType == tunnels.PlayerTunnelType && sendAttempted {
		return false
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Unknown, codes.Canceled:
		return true
	default:
		return false
	}
}

// Discovery can arrive before the selected subchannel becomes ready.
// Retry opening this candidate briefly without sending a single frame.
func (l *Link) open(ctx context.Context) (grpc.ClientStream, error) {
	for i := 0; ; i++ {
		if g := l.routes.Admission; g != nil && !g.Ready() {
			return nil, admission.ErrClosed
		}
		stream, err := l.protocol.Open(ctx)
		if err == nil || errors.Is(err, admission.ErrClosed) || i == 5 || status.Code(err) == codes.InvalidArgument {
			return stream, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Limit the handshake, not the lifetime of an established stream.
func (l *Link) handshake(a *routing.Attempt, mod, seq int32, list bool) (*binding, bool, error) {
	if l.tunnelType == tunnels.GuildTunnelType && (mod != GuildMod || !ValidGuildSeq(seq) || list) {
		return nil, false, status.Error(codes.InvalidArgument, "invalid guild bind request")
	}
	ctx, cancel := context.WithCancel(a.Context(l.ctx))
	timer := time.AfterFunc(2*time.Second, cancel)
	session := rand.Text()
	hello := l.protocol.Hello(mod, seq, &bindingv1.Envelope{Bind: true, Uid: l.UID(), Session: session})
	stream, err := l.open(ctx)
	b := &binding{ctx: ctx, cancel: cancel, stream: stream, list: list, alive: a.Alive, checkBoot: a.Eligible}
	// Discovery or a retry may have held Open across the drain boundary.
	if !l.canBind(b) {
		err = admission.ErrClosed
	}
	sendAttempted := err == nil
	if sendAttempted {
		err = stream.SendMsg(hello)
	}
	reply := l.protocol.Response()
	if err == nil {
		err = l.classifyBindRecvErr(stream.RecvMsg(reply), list)
	}
	stopped := timer.Stop()
	if !l.canBind(b) {
		cancel()
		return nil, sendAttempted, admission.ErrClosed
	}
	if !stopped || ctx.Err() != nil {
		cancel()
		return nil, sendAttempted, context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		return nil, sendAttempted, err
	}
	if !l.validBindReply(reply, session, mod, seq) {
		cancel()
		return nil, sendAttempted, status.Error(codes.FailedPrecondition, "invalid bind reply")
	}
	b.envelope = reply.GetEnvelope()
	return b, sendAttempted, nil
}

func (l *Link) classifyBindRecvErr(err error, list bool) error {
	if err == nil {
		return nil
	}
	s := status.Convert(err)
	if l.tunnelType == tunnels.RoomTunnelType && !list {
		// Roma also uses FailedPrecondition for protocol failures. Only
		// its two domain statuses on the bind receive path are recoverable.
		if s.Code() == codes.NotFound && s.Message() == "room not found" ||
			s.Code() == codes.FailedPrecondition && s.Message() == "room closed" {
			return fmt.Errorf("%w: %w", ErrRoomBindRejected, err)
		}
	}
	if l.tunnelType == tunnels.GuildTunnelType {
		if s.Code() == codes.NotFound && s.Message() == GuildBindMissingMessage {
			return fmt.Errorf("%w: %w", ErrGuildBindRejected, err)
		}
		if s.Code() == codes.FailedPrecondition &&
			(s.Message() == GuildBindUnavailableMessage || s.Message() == GuildBindDisabledMessage) {
			return fmt.Errorf("%w: %w", ErrGuildBindUnavailable, err)
		}
	}
	return err
}

func (l *Link) validBindReply(reply Frame, session string, mod, seq int32) bool {
	e := reply.GetEnvelope()
	if e == nil || !e.Bind || e.Session != session || e.Uid != l.UID() || reply.GetObj() != l.OID() ||
		((l.tunnelType == tunnels.PlayerTunnelType || l.tunnelType == tunnels.GuildTunnelType) && e.RedirectBoot != "" && tokenOf(e) != (token{})) ||
		len(reply.GetData()) != 0 || e.CommandId != "" || e.DeadlineMs != 0 || len(e.Digest) != 0 {
		return false
	}
	if l.tunnelType == tunnels.GuildTunnelType {
		return validGuildBindReply(reply, mod, seq)
	}
	return true
}

func validGuildBindReply(reply Frame, mod, seq int32) bool {
	if reply.GetMod() != mod || reply.GetSeq() != seq || reply.GetIndex() != 0 || reply.GetDataVersion() != 0 {
		return false
	}
	if smux, ok := reply.(xnet.SmuxParam); ok {
		if smux.GetConnId() != 0 || smux.GetFragId() != 0 || smux.GetFragCount() != 0 || smux.GetFragIndex() != 0 {
			return false
		}
	}
	return true
}

func checkBind(b *binding, selected string) error {
	e := b.envelope
	if !b.live() {
		return errors.New("boot retired during bind")
	}
	if e.RedirectBoot != "" {
		if b.list {
			return errors.New("unexpected list redirect")
		}
		return nil
	}
	if b.list {
		if tokenOf(e) != (token{}) {
			return errors.New("room list acquired ownership")
		}
		return nil
	}
	if e.Epoch <= 0 || e.BootId == "" || e.ActivationId == "" || (selected != "" && selected != e.BootId) {
		return errors.New("invalid ownership token")
	}
	return nil
}
