package service

import (
	"context"
	"log/slog"
	"strconv"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

func TestRouteOID(t *testing.T) {
	t.Parallel()
	player, room := int32(tunnels.PlayerTunnelType), int32(tunnels.RoomTunnelType)
	for _, tc := range []struct {
		kind           int32
		uid, obj, want int64
		invalid        bool
	}{
		{player, 42, 99, 42, false}, {room, 42, 99, 99, false}, {room, 42, 0, 0, true}, {room, 42, -1, 0, true}, {player, 0, 99, 0, true}, {room, 0, 99, 0, true}, {98, 42, 99, 0, true},
	} {
		got, err := routeOID(tc.kind, tc.uid, tc.obj)
		if got != tc.want || (err != nil) != tc.invalid {
			t.Fatalf("route %+v: got %d, %v", tc, got, err)
		}
	}
}

type captureTunnel struct {
	xnet.Tunnel
	oid, obj int64
}

func (c *captureTunnel) PacketToTunnelMsg(p xnet.PacketMessage) xnet.TunnelMessage { return p }
func (c *captureTunnel) Forward(_ context.Context, p xnet.TunnelMessage) error {
	c.obj = p.GetObj()
	return nil
}

type captureManager struct {
	c     *captureTunnel
	bound *base.BaseTunnel
}

func (m captureManager) Tunnel(ctx context.Context, mod int32, oid int64) (xnet.Tunnel, error) {
	m.c.oid = oid
	if m.bound != nil {
		return &boundTunnel{m.c, m.bound}, nil
	}
	return m.c, nil
}

func encode(t *testing.T, p proto.Message) []byte {
	t.Helper()
	data, err := proto.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func connectedRoute(t *testing.T, s *Service, uid int64) xnet.Session {
	t.Helper()
	ss := s.routes.Authenticated(t.Context(), xnet.NewSession(uid, "blue", 0))
	if err := s.routes.Connect(ss); err != nil {
		t.Fatal(err)
	}
	return ss
}

func TestHandleRoutesBeforeTunnelLookup(t *testing.T) {
	t.Parallel()
	const room = mod.ModuleID_Room
	for _, tc := range []struct {
		module mod.ModuleID
		op     seq.RoomSeq
		route  int64
		body   proto.Message
		want   int64
	}{
		{mod.ModuleID_User, 1, 77, nil, 42},
		{mod.ModuleID_User, 1, -1, nil, 42},
		{room, seq.RoomSeq_RoomList, 0, &msg.CSRoomList{Page: 2}, 1},
		{room, seq.RoomSeq_RoomList, 1, nil, 0},
		{room, seq.RoomSeq_CreateRoom, 0, nil, 0},
		{room, seq.RoomSeq_CreateRoom, -1, nil, 0},
		{room, seq.RoomSeq_CreateRoom, 77, &msg.CSCreateRoom{RoomType: 3}, 77},
		{room, seq.RoomSeq_InviteToJoinRoom, 78, &msg.CSInviteToJoinRoom{UserId: 77}, 78},
		{room, seq.RoomSeq_RoomDetail, 77, &msg.CSRoomDetail{RoomId: 77}, 77},
		{room, seq.RoomSeq_RoomDetail, 77, &msg.CSRoomDetail{}, 77},
		{room, seq.RoomSeq_RoomDetail, 77, &msg.CSRoomDetail{RoomId: 45}, 0},
		{room, seq.RoomSeq_AgreeToInviteJoinRoom, 77, &msg.CSAgreeToInviteJoinRoom{RoomId: 45}, 0},
		{room, seq.RoomSeq_RequestToJoinRoom, 77, &msg.CSRequestToJoinRoom{RoomId: 45}, 0},
		{room, seq.RoomSeq_CloseRoom, 77, &msg.CSCloseRoom{RoomId: 45}, 0},
		{room, seq.RoomSeq_LeaveRoom, 77, &msg.CSLeaveRoom{RoomId: 45}, 0},
	} {
		p := &pkt.Packet{Mod: int32(tc.module), Seq: int32(tc.op), Obj: 45, RouteId: tc.route, Data: encode(t, tc.body)}
		c := &captureTunnel{}
		s := new(Service)
		err := s.Handle(t.Context(), connectedRoute(t, s, 42), captureManager{c: c}, encode(t, p))
		if (err != nil) != (tc.want == 0) || c.oid != tc.want || c.obj != tc.want {
			t.Errorf("%+v: oid=%d obj=%d err=%v", tc, c.oid, c.obj, err)
		}
	}
}

type captureClient struct{ md metadata.MD }

func (c *captureClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (roomv1.TunnelService_TunnelClient, error) {
	c.md, _ = metadata.FromOutgoingContext(ctx)
	return &captureStream{}, nil
}

type captureStream struct {
	roomv1.TunnelService_TunnelClient
	hello *roomv1.TunnelRequest
}

func (s *captureStream) SendMsg(in any) error {
	s.hello = in.(*roomv1.TunnelRequest)
	return nil
}
func (s *captureStream) RecvMsg(out any) error {
	in := s.hello
	reply := out.(*roomv1.TunnelResponse)
	reply.Obj = in.Obj
	reply.Envelope = &bindingv1.Envelope{Bind: true, Uid: in.Envelope.Uid, Session: in.Envelope.Session, Epoch: 1, BootId: "A", ActivationId: "a"}
	return nil
}

type routeWorker struct{ xnet.Worker }

func (routeWorker) WID() uint64 { return 5 }

func TestTunnelMetadataIsolation(t *testing.T) {
	t.Parallel()
	ctx := metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxOID, "99", xcontext.CtxColor, "old", xcontext.CtxUID, "88", xcontext.CtxUID, "67")
	for _, id := range []int64{42, 43} {
		uid := strconv.FormatInt(id, 10)
		t.Run(uid, func(t *testing.T) {
			t.Parallel()
			client := new(captureClient)
			s := &Service{roomClient: client, logger: slog.Default()}
			ss := connectedRoute(t, s, id)
			tunnel, err := s.CreateAppTunnel(ctx, ss, int32(tunnels.RoomTunnelType), 77, routeWorker{})
			if err != nil {
				t.Fatal(err)
			}
			first := tunnel.PacketToTunnelMsg(&pkt.Packet{Obj: 77, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail)})
			if err := tunnel.CSHandle(first); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{xcontext.CtxOID: "77", xcontext.CtxUID: uid, xcontext.CtxColor: "blue"} {
				if got := client.md.Get(key); len(got) != 1 || got[0] != want {
					t.Errorf("%s=%v want %s", key, got, want)
				}
			}
			if tunnel.OID() != 77 || tunnel.UID() != id {
				t.Fatal("tunnel identity changed")
			}
		})
	}
}

func TestResponseRoute(t *testing.T) {
	t.Parallel()
	ss := xnet.NewSession(42, "blue", 0)
	for _, tc := range []struct {
		kind      tunnels.TunnelType
		module    mod.ModuleID
		op        seq.RoomSeq
		oid, want int64
	}{
		{tunnels.PlayerTunnelType, mod.ModuleID_User, 1, 42, 42},
		{tunnels.RoomTunnelType, mod.ModuleID_Room, seq.RoomSeq_RoomList, 1, 0},
		{tunnels.RoomTunnelType, mod.ModuleID_Room, seq.RoomSeq_CreateRoom, 1, 1},
		{tunnels.RoomTunnelType, mod.ModuleID_Room, seq.RoomSeq_RoomDetail, 77, 77},
	} {
		tunnel := base.New(tc.kind, tc.oid, ss, slog.Default())
		data, err := tunnel.TunnelMsgToPack(t.Context(), &roomv1.TunnelResponse{Mod: int32(tc.module), Seq: int32(tc.op), Obj: tc.oid})
		if err != nil {
			t.Fatal(err)
		}
		p := new(pkt.Packet)
		if err := proto.Unmarshal(data, p); err != nil || p.RouteId != tc.want {
			t.Fatalf("%+v: got %v err=%v", tc, p, err)
		}
	}
}

type boundTunnel struct {
	*captureTunnel
	*base.BaseTunnel
}

func (b *boundTunnel) Type() int32 { return b.BaseTunnel.Type() }

func TestRejectStaleTunnel(t *testing.T) {
	t.Parallel()
	s := new(Service)
	ss := connectedRoute(t, s, 42)
	in := encode(t, &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_CreateRoom), RouteId: 77})
	for _, bound := range []*base.BaseTunnel{
		base.New(tunnels.RoomTunnelType, 78, ss, slog.Default()),
		base.New(tunnels.RoomTunnelType, 77, xnet.NewSession(43, "blue", 0), slog.Default()),
		base.New(tunnels.RoomTunnelType, 77, xnet.NewSession(42, "red", 0), slog.Default()),
		base.New(tunnels.PlayerTunnelType, 77, ss, slog.Default()),
	} {
		c := &captureTunnel{}
		if err := s.Handle(t.Context(), ss, captureManager{c, bound}, in); err == nil || c.obj != 0 {
			t.Fatal("reused mismatched tunnel")
		}
	}
}
