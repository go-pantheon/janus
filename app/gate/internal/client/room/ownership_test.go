package room

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	tunnel "github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/room"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type testCluster struct {
	owner       atomic.Int64
	unavailable atomic.Int64
	loseReply   atomic.Bool
	binds       [3]atomic.Int64
	sends       [3]atomic.Int64
}

type replica struct {
	intra.UnimplementedTunnelServiceServer
	id      int64
	cluster *testCluster
}

func (r replica) Tunnel(s intra.TunnelService_TunnelServer) error {
	h, err := s.Recv()
	if err != nil {
		return err
	}
	e := h.GetEnvelope()
	if !e.GetBind() || e.Session == "" || e.Uid <= 0 || h.Obj <= 0 || h.Mod != int32(mod.ModuleID_Room) || h.Seq == 0 || len(h.Data) != 0 || e.CommandId != "" || e.Epoch != 0 {
		return status.Error(codes.InvalidArgument, "bad hello")
	}
	r.cluster.binds[r.id].Add(1)
	if r.cluster.unavailable.Load() == r.id+1 {
		return status.Error(codes.Unavailable, "gateway path offline")
	}
	ack := &intra.TunnelResponse{Obj: h.Obj, Envelope: e}
	owner := r.cluster.owner.Load()
	if h.Seq != int32(seq.RoomSeq_RoomList) {
		if r.id != owner {
			e.RedirectBoot = "node-" + strconv.FormatInt(owner, 10)
			return s.Send(ack)
		}
		e.BootId = "node-" + strconv.FormatInt(owner, 10)
		e.Epoch = 2 - owner
		e.ActivationId = "active-" + e.BootId
	}
	if err := s.Send(ack); err != nil {
		return err
	}
	for {
		req, err := s.Recv()
		if err != nil {
			return err
		}
		r.cluster.sends[r.id].Add(1)
		if r.cluster.loseReply.Load() {
			return status.Error(codes.Unavailable, "reply lost")
		}
		if req.Envelope.GetBind() || req.Envelope.GetSession() != e.Session || req.Envelope.GetUid() != e.Uid || req.Obj != h.Obj || req.Envelope.Epoch != e.Epoch || req.Envelope.BootId != e.BootId || req.Envelope.ActivationId != e.ActivationId {
			return status.Error(codes.FailedPrecondition, "wrong binding")
		}
		first := req
		for i := int32(1); i < first.FragCount; i++ {
			req, err = s.Recv()
			if err != nil {
				return err
			}
			r.cluster.sends[r.id].Add(1)
			if req.Envelope.CommandId == first.Envelope.CommandId {
				return status.Error(codes.InvalidArgument, "repeated fragment ID")
			}
		}
		out := &intra.TunnelResponse{Obj: h.Obj, Mod: first.Mod, Seq: first.Seq, Index: first.Index, ConnId: first.ConnId, Envelope: &bindingv1.Envelope{Uid: e.Uid, Session: e.Session, Epoch: e.Epoch, BootId: e.BootId, ActivationId: e.ActivationId, CommandId: first.Envelope.CommandId}}
		if err := s.Send(out); err != nil {
			return err
		}
	}
}

func (c *testCluster) client(t *testing.T) intra.TunnelServiceClient {
	t.Helper()
	d := discoveryWith(t, func(id int64) intra.TunnelServiceServer { return replica{id: id - 1, cluster: c} })
	return dialGateway(t, d)
}

func newRoomLink(t *testing.T, cli intra.TunnelServiceClient, routes *base.Routes, uid, oid int64) *tunnel.Tunnel {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	ctx = metadata.AppendToOutgoingContext(ctx, xcontext.CtxOID, strconv.FormatInt(oid, 10), xcontext.CtxUID, strconv.FormatInt(uid, 10), xcontext.CtxColor, "blue")
	link, err := tunnel.NewTunnel(ctx, oid, cli, xnet.NewSession(uid, "blue", 0), slog.Default(), routes)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func packet(oid int64, op seq.RoomSeq) *pkt.Packet {
	return &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(op), Obj: oid, Index: 17, ConnId: 11, Data: []byte{8, 1}}
}

func issue(t *testing.T, l *tunnel.Tunnel, p *pkt.Packet) *intra.TunnelRequest {
	t.Helper()
	before := time.Now().Add(15 * time.Second).UnixMilli()
	m := l.PacketToTunnelMsg(p)
	if rejected, ok := m.(*base.Rejected); ok {
		t.Fatal(rejected.Err)
	}
	req := m.(*intra.TunnelRequest)
	e := req.Envelope
	if e.Bind || e.Session == "" || e.CommandId == "" || e.Uid != l.UID() || req.Obj != l.OID() || e.DeadlineMs < before || e.DeadlineMs > time.Now().Add(15*time.Second).UnixMilli() {
		t.Fatal("incorrect command identity or expiry")
	}
	clone := proto.Clone(req).(*intra.TunnelRequest)
	clone.Envelope.Digest = nil
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(clone)
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(raw)
	if !bytes.Equal(want[:], e.Digest) {
		t.Fatal("incorrect request digest")
	}
	return req
}

func roundTrip(t *testing.T, l *tunnel.Tunnel, p *pkt.Packet) *bindingv1.Envelope {
	t.Helper()
	in := issue(t, l, p)
	if err := l.CSHandle(in); err != nil {
		t.Fatal(err)
	}
	out, err := l.SCHandle()
	if err != nil {
		t.Fatal(err)
	}
	if out.(*intra.TunnelResponse).Envelope.CommandId != in.Envelope.CommandId {
		t.Fatal("wrong reply")
	}
	if _, err := l.TunnelMsgToPack(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	return in.Envelope
}

func TestBindRedirectTakeoverAndLateFailure(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	c := new(testCluster)
	c.owner.Store(1)
	client := c.client(t)
	routes := new(base.Routes)
	old := newRoomLink(t, client, routes, 17, 72)
	p := packet(72, seq.RoomSeq_RoomDetail)
	first := roundTrip(t, old, p)
	if first.BootId != "node-1" || c.binds[0].Load() != 1 || c.sends[0].Load() != 0 {
		t.Fatal("redirect leaked a business command")
	}
	queued := issue(t, old, p)
	neighbor := newRoomLink(t, client, routes, 82, 72)
	second := roundTrip(t, neighbor, p)
	if second.Session == first.Session || c.binds[0].Load() != 1 {
		t.Fatal("lost preferred owner or reused session")
	}
	c.owner.Store(0)
	c.unavailable.Store(2)
	next := newRoomLink(t, client, routes, 91, 72)
	third := roundTrip(t, next, p)
	if third.Epoch != 2 || third.BootId != "node-0" {
		t.Fatal("failover did not rebind")
	}
	if old.CSHandle(queued) == nil || queued.Envelope.Session != first.Session || queued.Envelope.Epoch != 1 {
		t.Fatal("retagged queued command")
	}
	if _, err := neighbor.SCHandle(); err == nil {
		t.Fatal("old stream still open")
	}
	if err := old.OnStop(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, next, p)
	if c.sends[0].Load() != 2 || c.sends[1].Load() != 2 {
		t.Fatal("late failure affected successor")
	}
}

func TestBindRejectsCrossColorAndLostReply(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	c := new(testCluster)
	c.owner.Store(2)
	client := c.client(t)
	routes := new(base.Routes)
	p := packet(72, seq.RoomSeq_RoomDetail)
	bad := newRoomLink(t, client, routes, 17, 72)
	if _, ok := bad.PacketToTunnelMsg(p).(*base.Rejected); !ok || c.binds[2].Load() != 0 {
		t.Fatal("followed cross-color redirect")
	}
	c.owner.Store(0)
	c.loseReply.Store(true)
	l := newRoomLink(t, client, routes, 17, 72)
	in := issue(t, l, p)
	if err := l.CSHandle(in); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SCHandle(); err == nil {
		t.Fatal("lost reply reported success")
	}
	if l.CSHandle(in) == nil || c.sends[0].Load() != 1 || c.sends[1].Load() != 0 {
		t.Fatal("replayed unknown command")
	}
}

func TestListSwitchAndFragmentIdentity(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	c := new(testCluster)
	c.owner.Store(1)
	l := newRoomLink(t, c.client(t), new(base.Routes), 17, 1)
	list := packet(1, seq.RoomSeq_RoomList)
	a := roundTrip(t, l, list)
	p := packet(1, seq.RoomSeq_CreateRoom)
	p.FragId, p.FragCount = 4, 2
	first := issue(t, l, p)
	p.FragIndex, p.Index = 1, 18
	second := issue(t, l, p)
	for _, f := range []*intra.TunnelRequest{first, second} {
		if err := l.CSHandle(f); err != nil {
			t.Fatal(err)
		}
	}
	out, err := l.SCHandle()
	if err != nil || out.(*intra.TunnelResponse).Envelope.CommandId != first.Envelope.CommandId || first.Envelope.CommandId == second.Envelope.CommandId {
		t.Fatalf("fragment correlation failed: %v", err)
	}
	if _, err := l.TunnelMsgToPack(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	b := roundTrip(t, l, list)
	sessions := []string{a.Session, first.Envelope.Session, b.Session}
	slices.Sort(sessions)
	if a.Epoch != 0 || b.Epoch != 0 || first.Envelope.Epoch != 1 || len(slices.Compact(sessions)) != 3 || c.binds[1].Load() != 3 {
		t.Fatal("list and room shared a binding")
	}
}
