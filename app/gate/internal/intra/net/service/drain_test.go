package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func qualified(s *Service) *admission.Gate {
	g := admission.New()
	s.routes.Admission = g
	for _, k := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.Report(k, true)
	}
	return g
}

func TestDrainBetweenAuthAndConnect(t *testing.T) {
	t.Parallel()
	s := sessionService(new(sessionClient))
	g := qualified(s)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	old := authenticate(t, s, ctx, 17, "blue")
	require.NoError(t, s.OnConnected(ctx, old))
	player := openSession(t, s, old)
	lazy, err := s.CreateAppTunnel(ctx, old, int32(tunnels.RoomTunnelType), 1, routeWorker{})
	require.NoError(t, err)
	pending := authenticate(t, s, ctx, 17, "blue")
	st, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, 2, st.Connections)
	require.ErrorIs(t, s.OnConnected(ctx, pending), admission.ErrClosed)
	require.NoError(t, s.checkSession(old))
	_, _, err = s.Auth(ctx, nil)
	require.ErrorIs(t, err, admission.ErrClosed)
	_, err = s.CreateAppTunnel(ctx, old, int32(tunnels.PlayerTunnelType), 17, routeWorker{})
	require.ErrorIs(t, err, admission.ErrClosed)
	refusal := lazy.PacketToTunnelMsg(&pkt.Packet{Mod: int32(mod.ModuleID_Room), Obj: 1, Seq: int32(seq.RoomSeq_RoomList)})
	require.ErrorIs(t, refusal.(*base.Rejected).Err, admission.ErrClosed)
	require.Nil(t, s.roomClient.(*captureClient).md)
	w := &roomWorker{svc: s, ss: old, cached: &cachedRoom{AppTunnel: player}}
	for _, p := range []*pkt.Packet{
		{Mod: int32(mod.ModuleID_User), Seq: int32(seq.UserSeq_Login)},
		roomPacket(seq.RoomSeq_RoomDetail),
		{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Heartbeat), FragId: 1, FragCount: 2},
	} {
		require.NoError(t, s.Handle(ctx, old, w, encode(t, p)))
		var reply pkt.Packet
		require.NoError(t, proto.Unmarshal(w.out[len(w.out)-1], &reply))
		require.Equal(t, int32(seq.SystemSeq_ServerUnexpectedErr), reply.Seq)
		require.True(t, w.guard.BeforeWrite())
	}
	require.Len(t, w.out, 3)
	require.NoError(t, s.Handle(ctx, old, w, encode(t, &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Heartbeat)})))
	require.Len(t, w.out, 3)
	require.NoError(t, s.checkSession(old))
	cancel()
	require.Eventually(t, func() bool { return g.Status().State == "drained" }, time.Second, time.Millisecond)
}

func TestDrainDuringNewBinding(t *testing.T) {
	t.Parallel()
	c := &sessionClient{entered: make(chan struct{}), release: make(chan struct{})}
	s := sessionService(c)
	g := qualified(s)
	ss := authenticate(t, s, t.Context(), 17, "blue")
	require.NoError(t, s.OnConnected(t.Context(), ss))
	result := make(chan error, 1)
	go func() {
		_, err := s.CreateAppTunnel(t.Context(), ss, int32(tunnels.PlayerTunnelType), 17, routeWorker{})
		result <- err
	}()
	select {
	case <-c.entered:
	case <-time.After(time.Second):
		t.Fatal("bind not reached")
	}
	_, err := g.Drain(g.ID())
	close(c.release)
	require.NoError(t, err)
	require.ErrorIs(t, <-result, admission.ErrClosed)
}

var _ xnet.TunnelManager = (*roomWorker)(nil)

func TestDrainUsesValidatedTarget(t *testing.T) {
	t.Parallel()
	w, client := roomHarness(t)
	g := qualified(w.svc)
	require.True(t, g.Connection(t.Context()))
	_, err := g.Drain(g.ID())
	require.NoError(t, err)
	login := &pkt.Packet{Mod: int32(mod.ModuleID_User), Seq: int32(seq.UserSeq_Login), Index: 8, ConnId: 9, Obj: 999, RouteId: 999}
	detail := roomPacket(seq.RoomSeq_RoomDetail)
	detail.Data = encode(t, &msg.CSRoomDetail{RoomId: 72})
	list := roomPacket(seq.RoomSeq_RoomList)
	list.RouteId = 0
	for _, tc := range []struct {
		q   *pkt.Packet
		oid int64
	}{{login, 42}, {detail, 72}, {list, 1}} {
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, tc.q)))
		var reply pkt.Packet
		require.NoError(t, proto.Unmarshal(w.out[len(w.out)-1], &reply))
		checkDrainReply(t, tc.q, &reply, tc.oid)
	}
	detail.RouteId = 71
	list.RouteId = 1
	for _, q := range []*pkt.Packet{detail, list} {
		require.Error(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, q)))
	}
	require.Len(t, w.out, 3)
	require.Zero(t, client.opens)
}

func checkDrainReply(t *testing.T, q, r *pkt.Packet, oid int64) {
	t.Helper()
	require.Equal(t, int32(mod.ModuleID_System), r.Mod)
	require.Equal(t, int32(seq.SystemSeq_ServerUnexpectedErr), r.Seq)
	require.Equal(t, oid, r.Obj)
	require.Equal(t, oid, r.RouteId)
	require.Equal(t, q.Index, r.Index)
	require.Equal(t, q.ConnId, r.ConnId)
	var body msg.SCServerUnexpectedErr
	require.NoError(t, proto.Unmarshal(r.Data, &body))
	require.Equal(t, q.Mod, body.Mod)
	require.Equal(t, q.Seq, body.Seq)
	require.Equal(t, "gateway draining", body.Msg)
}

func TestTemporaryOutageIsNotDrain(t *testing.T) {
	t.Parallel()
	w, client := roomHarness(t)
	g := qualified(w.svc)
	g.Report(admission.Room, false)
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPacket(seq.RoomSeq_RoomDetail))))
	require.Zero(t, client.opens)
	require.Len(t, w.out, 1)
	var reply pkt.Packet
	require.NoError(t, proto.Unmarshal(w.out[0], &reply))
	require.Equal(t, int64(72), reply.Obj)
	require.Equal(t, int64(72), reply.RouteId)
	var body msg.SCServerUnexpectedErr
	require.NoError(t, proto.Unmarshal(reply.Data, &body))
	require.Equal(t, "gateway unavailable", body.Msg)
}

func TestBootExpiresBetweenAuthAndConnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := sessionService(new(sessionClient))
		g := qualified(s)
		g.ReportUntil(admission.Room, time.Now().Add(time.Second), nil)
		time.Sleep(time.Second - time.Nanosecond)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pending := authenticate(t, s, ctx, 17, "blue")
		time.Sleep(time.Nanosecond)
		require.ErrorIs(t, s.OnConnected(ctx, pending), admission.ErrClosed)
		_, _, err := s.Auth(t.Context(), nil)
		require.ErrorIs(t, err, admission.ErrClosed)
		require.Equal(t, 1, g.Status().Connections)
		cancel()
		synctest.Wait()
		require.Zero(t, g.Status().Connections)
	})
}
