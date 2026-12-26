package service

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xsync"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type bindStream struct {
	captureStream
	sendErr, recvErr error
	badReply         bool
}

func (s *bindStream) SendMsg(in any) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	return s.captureStream.SendMsg(in)
}

func (s *bindStream) RecvMsg(out any) error {
	if s.recvErr != nil || s.badReply {
		return s.recvErr
	}
	return s.captureStream.RecvMsg(out)
}

type bindClient struct {
	stream *bindStream
	opens  int
}

func (c *bindClient) Tunnel(context.Context, ...grpc.CallOption) (roomv1.TunnelService_TunnelClient, error) {
	c.opens++
	return c.stream, nil
}

type cachedRoom struct {
	xsync.Stoppable
	xnet.AppTunnel
}

func (r *cachedRoom) Forward(_ context.Context, m xnet.TunnelMessage) error {
	return r.CSHandle(m)
}

type roomWorker struct {
	routeWorker
	svc     *Service
	ss      xnet.Session
	cached  *cachedRoom
	out     []xnet.Pack
	guard   xnet.WriteGuard
	pushErr error
}

func (w *roomWorker) Tunnel(ctx context.Context, _ int32, oid int64) (xnet.Tunnel, error) {
	if w.cached == nil {
		app, err := w.svc.CreateAppTunnel(ctx, w.ss, int32(tunnels.RoomTunnelType), oid, w)
		if err != nil {
			return nil, err
		}
		w.cached = &cachedRoom{AppTunnel: app}
	}
	return w.cached, nil
}

func (w *roomWorker) ForgetTunnel(t xnet.Tunnel) {
	if t == w.cached {
		if err := w.cached.OnStop(context.Background(), nil); err != nil {
			panic(err)
		}
		w.cached = nil
	}
}

func (w *roomWorker) PushGuarded(_ context.Context, data xnet.Pack, guard xnet.WriteGuard) error {
	w.guard = guard
	w.out = append(w.out, data)
	return w.pushErr
}

func roomHarness(t testing.TB) (*roomWorker, *bindClient) {
	t.Helper()
	client := &bindClient{stream: new(bindStream)}
	s := &Service{roomClient: client, logger: slog.Default()}
	ss := s.routes.Authenticated(t.Context(), xnet.NewSession(42, "blue", 1))
	require.NoError(t, s.OnConnected(t.Context(), ss))
	return &roomWorker{svc: s, ss: ss}, client
}

func roomPacket(op seq.RoomSeq) *pkt.Packet {
	return &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(op), RouteId: 72, Obj: 999, Index: 11, ConnId: 5}
}

func TestRoomRefusalAllowsImmediateRetry(t *testing.T) {
	t.Parallel()
	w, client := roomHarness(t)
	p := roomPacket(seq.RoomSeq_RoomDetail)
	p.Data = encode(t, &msg.CSRoomDetail{RoomId: 72})
	for _, refusal := range []error{status.Error(codes.NotFound, "room not found"), status.Error(codes.FailedPrecondition, "room closed")} {
		client.stream = &bindStream{recvErr: refusal}
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
		require.True(t, client.stream.hello.GetEnvelope().GetBind())
		require.Nil(t, w.cached)
		require.Len(t, w.out, 1)
		require.True(t, w.guard.BeforeWrite())
		data, err := proto.Marshal(&msg.SCRoomDetail{Code: msg.SCRoomDetail_ErrRoomNotFound})
		require.NoError(t, err)
		got := new(pkt.Packet)
		require.NoError(t, proto.Unmarshal(w.out[0], got))
		want := &pkt.Packet{Mod: p.Mod, Seq: p.Seq, Obj: 72, RouteId: 72, Index: p.Index, ConnId: 5, Data: data}
		require.True(t, proto.Equal(want, got), "unexpected response %v", got)
		w.out = nil
		p.Index++
	}
	client.stream = new(bindStream)
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
	require.Equal(t, 3, client.opens)
	require.NotEmpty(t, client.stream.hello.GetEnvelope().GetCommandId())
	require.Equal(t, p.Index, client.stream.hello.Index)
	require.Empty(t, w.out)
}

func TestRoomRefusalLeavesFailuresVisible(t *testing.T) {
	t.Parallel()
	for _, stream := range []*bindStream{
		{sendErr: status.Error(codes.NotFound, "room not found")},
		{recvErr: status.Error(codes.PermissionDenied, "room closed")},
		{recvErr: status.Error(codes.FailedPrecondition, "wrong binding")},
		{recvErr: status.Error(codes.NotFound, "unknown service")},
		{recvErr: status.Error(codes.Unavailable, "offline")},
		{badReply: true},
	} {
		w, client := roomHarness(t)
		client.stream = stream
		require.Error(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPacket(seq.RoomSeq_RoomDetail))))
		require.Empty(t, w.out)
	}
	w, client := roomHarness(t)
	client.stream.recvErr = status.Error(codes.NotFound, "room not found")
	w.pushErr = errors.New("worker stopped")
	require.ErrorIs(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPacket(seq.RoomSeq_RoomDetail))), w.pushErr)
}

func TestRoomRefusalDropsQueuedReplyOnReconnect(t *testing.T) {
	t.Parallel()
	w, client := roomHarness(t)
	client.stream.recvErr = status.Error(codes.NotFound, "room not found")
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPacket(seq.RoomSeq_RoomDetail))))
	require.Len(t, w.out, 1)
	fresh := w.svc.routes.Authenticated(t.Context(), xnet.NewSession(w.ss.UID(), w.ss.Color(), 1))
	require.NoError(t, w.svc.OnConnected(t.Context(), fresh))
	require.False(t, w.guard.BeforeWrite())
}

func TestRoomRefusalCodes(t *testing.T) {
	t.Parallel()
	for op, want := range map[seq.RoomSeq]proto.Message{
		seq.RoomSeq_CreateRoom:               &msg.SCCreateRoom{Code: msg.SCCreateRoom_ErrAlreadyInRoom},
		seq.RoomSeq_RequestToJoinRoom:        &msg.SCRequestToJoinRoom{Code: msg.SCRequestToJoinRoom_ErrRoomNotFound},
		seq.RoomSeq_InviteToJoinRoom:         &msg.SCInviteToJoinRoom{Code: msg.SCInviteToJoinRoom_ErrNotInRoom},
		seq.RoomSeq_AgreeToInviteJoinRoom:    &msg.SCAgreeToInviteJoinRoom{Code: msg.SCAgreeToInviteJoinRoom_ErrNotInRoom},
		seq.RoomSeq_ApproveRequestToJoinRoom: &msg.SCApproveRequestToJoinRoom{Code: msg.SCApproveRequestToJoinRoom_ErrNotInRoom},
		seq.RoomSeq_KickUserFromRoom:         &msg.SCKickUserFromRoom{Code: msg.SCKickUserFromRoom_ErrNotInRoom},
		seq.RoomSeq_LeaveRoom:                &msg.SCLeaveRoom{Code: msg.SCLeaveRoom_ErrNotInRoom},
		seq.RoomSeq_CloseRoom:                &msg.SCCloseRoom{Code: msg.SCCloseRoom_ErrNotInRoom},
	} {
		w, client := roomHarness(t)
		client.stream.recvErr = status.Error(codes.FailedPrecondition, "room closed")
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPacket(op))))
		require.Len(t, w.out, 1)
		got := new(pkt.Packet)
		require.NoError(t, proto.Unmarshal(w.out[0], got))
		require.Equal(t, int32(op), got.Seq)
		require.Equal(t, encode(t, want), got.Data)
	}
}

func TestRoomRefusalConsumesOneLogicalRequest(t *testing.T) {
	t.Parallel()
	w, client := roomHarness(t)
	client.stream.recvErr = status.Error(codes.NotFound, "room not found")
	p := roomPacket(seq.RoomSeq_RoomDetail)
	p.FragId, p.FragCount, p.Data = 33, 2, []byte{8}
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
	require.Empty(t, w.out)
	p.FragIndex, p.Data = 1, []byte{72}
	p.Index++
	client.stream = new(bindStream)
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
	require.Equal(t, 1, client.opens)
	require.Len(t, w.out, 1)
	r := new(pkt.Packet)
	require.NoError(t, proto.Unmarshal(w.out[0], r))
	require.Equal(t, p.Index-1, r.Index)
	require.Zero(t, r.FragId)
	require.Equal(t, encode(t, &msg.SCRoomDetail{Code: msg.SCRoomDetail_ErrRoomNotFound}), r.Data)
}

func TestRoomRefusalReleasesIncompleteRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w, client := roomHarness(t)
		client.stream.recvErr = status.Error(codes.NotFound, "room not found")
		p := roomPacket(seq.RoomSeq_RoomDetail)
		p.FragId, p.FragCount, p.Data = 33, 2, []byte{8}
		require.NoError(t, w.svc.Handle(ctx, w.ss, w, encode(t, p)))
		_, pending := refusedRooms.Load(w.ss)
		require.True(t, pending)
		cancel()
		synctest.Wait()
		_, pending = refusedRooms.Load(w.ss)
		require.False(t, pending)
		require.Empty(t, w.out)
	})
}

func BenchmarkRoomBindRefusal(b *testing.B) {
	w, client := roomHarness(b)
	client.stream.recvErr = status.Error(codes.NotFound, "room not found")
	p, err := proto.Marshal(roomPacket(seq.RoomSeq_RoomDetail))
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		if err := w.svc.Handle(b.Context(), w.ss, w, p); err != nil {
			b.Fatal(err)
		}
		if len(w.out) != 1 || !w.guard.BeforeWrite() {
			b.Fatal("reply lost")
		}
		w.out = w.out[:0]
	}
}

func TestRoomRefusalRejectsMalformedPackets(t *testing.T) {
	t.Parallel()
	for _, change := range []func(*pkt.Packet){
		func(p *pkt.Packet) { p.FragIndex = 1 },
		func(p *pkt.Packet) { p.FragId = 8; p.FragCount = 1 },
		func(p *pkt.Packet) { p.FragCount = 3 },
		func(p *pkt.Packet) { p.Seq = int32(seq.RoomSeq_CreateRoom); p.Data = []byte{0xff} },
		func(p *pkt.Packet) { p.Seq = int32(seq.RoomSeq_PushJoinedRoom) },
		func(p *pkt.Packet) { p.Seq = int32(seq.RoomSeq_RoomList); p.RouteId = 0 },
	} {
		w, client := roomHarness(t)
		client.stream.recvErr = status.Error(codes.NotFound, "room not found")
		p := roomPacket(seq.RoomSeq_RoomDetail)
		change(p)
		require.Error(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
		require.Empty(t, w.out)
	}
}

func TestRoomRefusalRejectsMixedFragments(t *testing.T) {
	t.Parallel()
	for _, change := range []func(*pkt.Packet){
		func(p *pkt.Packet) { p.Data = []byte{73} },
		func(p *pkt.Packet) { p.FragId++ },
		func(p *pkt.Packet) { p.ConnId++ },
		func(p *pkt.Packet) { p.Index++ },
		func(p *pkt.Packet) { p.RouteId++ },
	} {
		w, client := roomHarness(t)
		client.stream.recvErr = status.Error(codes.NotFound, "room not found")
		p := roomPacket(seq.RoomSeq_RoomDetail)
		p.FragId, p.FragCount, p.Data = 33, 2, []byte{8}
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
		p.FragIndex, p.Data = 1, []byte{72}
		p.Index++
		change(p)
		require.Error(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
		require.Empty(t, w.out)
		require.Equal(t, 1, client.opens)
	}
}
