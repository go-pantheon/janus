package player

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type playerClient struct {
	stream *playerStream
	epoch  int64
}

func (c *playerClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (intra.TunnelService_TunnelClient, error) {
	c.stream = &playerStream{ctx: ctx, epoch: c.epoch}
	return c.stream, nil
}

type playerStream struct {
	intra.TunnelService_TunnelClient
	ctx         context.Context
	epoch       int64
	hello, sent *intra.TunnelRequest
	reply       *intra.TunnelResponse
}

func (s *playerStream) SendMsg(msg any) error {
	req := msg.(*intra.TunnelRequest)
	if s.hello == nil {
		s.hello = req
		s.reply = &intra.TunnelResponse{Obj: req.Obj, Envelope: &bindingv1.Envelope{Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session, Epoch: s.epoch, BootId: "boot", ActivationId: "activation"}}
		return nil
	}
	s.sent = req
	s.reply = &intra.TunnelResponse{Obj: req.Obj, Mod: req.Mod, Seq: req.Seq, Index: req.Index, Envelope: &bindingv1.Envelope{Uid: req.Envelope.Uid, Session: req.Envelope.Session, Epoch: s.epoch, BootId: "boot", ActivationId: "activation", CommandId: req.Envelope.CommandId}}
	return nil
}

func (s *playerStream) RecvMsg(msg any) error {
	if s.reply == nil {
		return errors.New("unexpected receive")
	}
	proto.Merge(msg.(*intra.TunnelResponse), s.reply)
	return nil
}

func openPlayer(t testing.TB, c *playerClient, routes *base.Routes) *Tunnel {
	t.Helper()
	l, err := NewTunnel(t.Context(), c, xnet.NewSession(17, "blue", 0), slog.Default(), routes)
	if err != nil {
		t.Fatal(err)
	}
	h := c.stream.hello
	if h == nil || h.Obj != 17 || !h.Envelope.Bind || h.Envelope.Uid != 17 || h.Envelope.Session == "" || h.Mod != 0 || h.Seq != 0 || len(h.Data) != 0 || c.stream.sent != nil {
		t.Fatal("player not bound before first command")
	}
	return l
}

func playerPacket() *pkt.Packet {
	return &pkt.Packet{Mod: int32(mod.ModuleID_User), Seq: 1, Obj: 17, DataVersion: 9, Index: 5, Data: []byte("sample")}
}

func TestPlayerBindingAndPush(t *testing.T) {
	t.Parallel()
	c := &playerClient{epoch: 1}
	l := openPlayer(t, c, new(base.Routes))
	in := l.PacketToTunnelMsg(playerPacket())
	if err := l.CSHandle(in); err != nil {
		t.Fatal(err)
	}
	q := c.stream.sent
	e := q.Envelope
	clone := proto.CloneOf(q)
	clone.Envelope.Digest = nil
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(clone)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if e.Bind || e.Session != c.stream.hello.Envelope.Session || e.CommandId == "" || e.DeadlineMs <= time.Now().UnixMilli() || !bytes.Equal(e.Digest, sum[:]) {
		t.Fatal("incorrectly issued player command")
	}
	reply := c.stream.reply
	c.stream.reply = proto.CloneOf(reply)
	c.stream.reply.Envelope.CommandId = ""
	c.stream.reply.Index = 1
	c.stream.reply.Seq = int32(seq.UserSeq_PushSyncUser)
	push, err := l.SCHandle()
	if err != nil {
		t.Fatal(err)
	}
	pack, err := l.TunnelMsgToPack(t.Context(), push)
	if err != nil {
		t.Fatal(err)
	}
	var packet pkt.Packet
	if err := proto.Unmarshal(pack, &packet); err != nil || packet.Index != 0 {
		t.Fatal("internal push index leaked", err)
	}
	c.stream.reply = reply
	if _, err := l.SCHandle(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SCHandle(); err == nil {
		t.Fatal("duplicate reply delivered")
	}
}

func TestRejectWrongReply(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*intra.TunnelResponse){
		"missing":    func(r *intra.TunnelResponse) { r.Envelope = nil },
		"session":    func(r *intra.TunnelResponse) { r.Envelope.Session = "older" },
		"object":     func(r *intra.TunnelResponse) { r.Obj++ },
		"uid":        func(r *intra.TunnelResponse) { r.Envelope.Uid++ },
		"epoch":      func(r *intra.TunnelResponse) { r.Envelope.Epoch++ },
		"boot":       func(r *intra.TunnelResponse) { r.Envelope.BootId = "other" },
		"activation": func(r *intra.TunnelResponse) { r.Envelope.ActivationId = "other" },
		"command":    func(r *intra.TunnelResponse) { r.Envelope.CommandId = "other" },
		"index":      func(r *intra.TunnelResponse) { r.Index++ },
		"sequence":   func(r *intra.TunnelResponse) { r.Seq++ },
		"fake push":  func(r *intra.TunnelResponse) { r.Envelope.CommandId = ""; r.Index = 0 },
		"redirect":   func(r *intra.TunnelResponse) { r.Envelope.RedirectBoot = "B" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := &playerClient{epoch: 3}
			l := openPlayer(t, c, new(base.Routes))
			if err := l.CSHandle(l.PacketToTunnelMsg(playerPacket())); err != nil {
				t.Fatal(err)
			}
			mutate(c.stream.reply)
			if out, err := l.SCHandle(); err == nil || out != nil || c.stream.ctx.Err() == nil {
				t.Fatal("wrong reply escaped")
			}
		})
	}
}

func TestReconnectRejectsLateRepliesAndStaleBind(t *testing.T) {
	t.Parallel()
	routes := new(base.Routes)
	a, b := &playerClient{epoch: 3}, &playerClient{epoch: 3}
	old := openPlayer(t, a, routes)
	if err := old.CSHandle(old.PacketToTunnelMsg(playerPacket())); err != nil {
		t.Fatal(err)
	}
	current := openPlayer(t, b, routes)
	if a.stream.ctx.Err() == nil || b.stream.hello.Envelope.Session == a.stream.hello.Envelope.Session {
		t.Fatal("old session still active")
	}
	if out, err := old.SCHandle(); err == nil || out != nil {
		t.Fatal("delivered old reply")
	}
	if _, err := NewTunnel(t.Context(), &playerClient{epoch: 2}, xnet.NewSession(17, "blue", 0), slog.Default(), routes); err == nil {
		t.Fatal("accepted older epoch")
	}
	if err := current.CSHandle(current.PacketToTunnelMsg(playerPacket())); err != nil {
		t.Fatal(err)
	}
	if _, err := current.SCHandle(); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkBoundPlayerCommand(b *testing.B) {
	c := &playerClient{epoch: 1}
	l := openPlayer(b, c, new(base.Routes))
	p := playerPacket()
	b.ReportAllocs()
	for b.Loop() {
		if err := l.CSHandle(l.PacketToTunnelMsg(p)); err != nil {
			b.Fatal(err)
		}
		if _, err := l.SCHandle(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRetirementBetweenReceiveAndPack(t *testing.T) {
	t.Parallel()
	routes := new(base.Routes)
	old := openPlayer(t, &playerClient{epoch: 1}, routes)
	if err := old.CSHandle(old.PacketToTunnelMsg(playerPacket())); err != nil {
		t.Fatal(err)
	}
	out, err := old.SCHandle()
	if err != nil {
		t.Fatal(err)
	}
	current := openPlayer(t, &playerClient{epoch: 2}, routes)
	if pack, err := old.TunnelMsgToPack(t.Context(), out); err == nil || pack != nil {
		t.Fatal("packed a retired reply")
	}
	if err := current.CSHandle(current.PacketToTunnelMsg(playerPacket())); err != nil {
		t.Fatal(err)
	}
	next, err := current.SCHandle()
	if err != nil {
		t.Fatal(err)
	}
	if pack, err := current.TunnelMsgToPack(t.Context(), next); err != nil || len(pack) == 0 {
		t.Fatalf("new reply lost: %v", err)
	}
}

func TestPlayerPushOrder(t *testing.T) {
	t.Parallel()
	for _, invalid := range []int32{-1, 0, 1, 3} {
		c := &playerClient{epoch: 1}
		l := openPlayer(t, c, new(base.Routes))
		push := c.stream.reply
		push.Envelope.Bind = false
		push.Mod, push.Seq, push.Index = int32(mod.ModuleID_User), int32(seq.UserSeq_PushSyncUser), 1
		if _, err := l.SCHandle(); err != nil {
			t.Fatal(err)
		}
		push.Index = invalid
		if _, err := l.SCHandle(); err == nil {
			t.Fatalf("accepted out-of-order push %d", invalid)
		}
	}
}
