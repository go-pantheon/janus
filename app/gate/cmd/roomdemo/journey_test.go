package main

import (
	"bytes"
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestJourneyArgs(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"--resume", "--room=72"} {
		require.ErrorContains(t, run([]string{"--player-journey", arg}), "不能与")
	}
	require.ErrorContains(t, run([]string{"--player-journey", "--addr", "192.0.2.1:1234", "--boot", "demo"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--player-journey", "--addr", "127.0.0.1:1"}), "boot")
}

func TestJourneyReplyTarget(t *testing.T) {
	t.Parallel()
	q := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Heartbeat), Index: 9}
	r := proto.CloneOf(q)
	require.Error(t, matchReply(q, r, 17))
	r.Obj = 17
	require.Error(t, matchReply(q, r, 17))
	r.RouteId = 17
	require.NoError(t, matchReply(q, r, 17))
	r.Obj = 82
	require.Error(t, matchReply(q, r, 17))
}

func TestJourneyTimeWindow(t *testing.T) {
	t.Parallel()
	const now int64 = 1700000000
	require.NoError(t, checkSeconds("Login", now, now, now+1))
	require.NoError(t, checkSeconds("Heartbeat", now+1, now, now+1))
	require.Error(t, checkSeconds("Heartbeat", now+1800, now, now+1))
	require.Error(t, checkSeconds("Show current time", now+30, now+1800, now+1801))
	require.NoError(t, checkSeconds("Show current time", now+1800, now+1800, now+1801))
}

func TestLoginRequiresInitialHero(t *testing.T) {
	t.Parallel()
	require.Error(t, checkInitialHero(nil))
	h := &msg.HeroProto{Id: 2}
	user := &msg.UserProto{HeroList: &msg.UserHeroListProto{Heroes: map[int64]*msg.HeroProto{1: h}}}
	require.Error(t, checkInitialHero(user))
	h.Id = 1
	require.NoError(t, checkInitialHero(user))
}

type loginCodec struct {
	packCodec
	t    *testing.T
	user *msg.UserProto
}

func (c *loginCodec) Decode() (xnet.Pack, func(), error) {
	reply := &msg.SCLogin{Code: msg.SCLogin_Succeeded, ServerTime: time.Now().Unix(), User: c.user}
	c.replies = []*pkt.Packet{packFrame(c.t, mod.ModuleID_User, int32(seq.UserSeq_Login), 1, reply)}
	return c.packCodec.Decode()
}

func TestJourneyLoginIdentity(t *testing.T) {
	t.Parallel()
	owner, err := xid.EncodeID(17)
	require.NoError(t, err)
	guest, err := xid.EncodeID(82)
	require.NoError(t, err)
	for _, reconnect := range []bool{false, true} {
		for _, id := range []string{owner, guest, "17", "017", ""} {
			user := &msg.UserProto{Basic: &msg.UserBasicProto{Id: id}, HeroList: &msg.UserHeroListProto{Heroes: map[int64]*msg.HeroProto{1: {Id: 1}}}}
			codec := &loginCodec{t: t, user: user}
			c := &roomClient{uid: 17, roomID: 72, index: 1, codec: codec, cipher: xnet.NewUnCryptor()}
			_, err := c.login(t.Context(), reconnect)
			if id == owner {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "身份")
			}
			require.Len(t, codec.sent, 1)
			require.Zero(t, codec.sent[0].RouteId)
			var request msg.CSLogin
			require.NoError(t, proto.Unmarshal(codec.sent[0].Data, &request))
			require.Equal(t, reconnect, request.Reconnect)
		}
	}
}

func TestJourneyRoomArgs(t *testing.T) {
	t.Parallel()
	require.ErrorContains(t, run([]string{"--room-addr=127.0.0.1:1", "--room-boot=r"}), "仅用于")
	for _, arg := range []string{"--room-addr=127.0.0.1:1", "--room-boot=r", "--room-addr="} {
		require.ErrorContains(t, run([]string{"--player-journey", arg}), "同时指定")
	}
	require.ErrorContains(t, run([]string{"--player-journey", "--addr=127.0.0.1:1", "--boot=p", "--room-addr=192.0.2.1:1", "--room-boot=r"}), "127.0.0.1")
}

func TestJourneyRoomAfterPlayerPush(t *testing.T) {
	t.Parallel()
	push := packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_PushItemUpdated), 0, &msg.SCPushItemUpdated{Items: map[int64]uint64{1: 1}})
	reply := packFrame(t, mod.ModuleID_Room, int32(seq.RoomSeq_CreateRoom), 7, &msg.SCCreateRoom{Code: msg.SCCreateRoom_Succeeded, Room: demoSnapshot(72, 17)})
	reply.RouteId, reply.Obj = 72, 72
	for _, uid := range []int64{17, 82} {
		push.RouteId, push.Obj = uid, uid
		codec := &packCodec{replies: []*pkt.Packet{push, reply}}
		c := &roomClient{uid: 17, roomID: 72, index: 7, codec: codec, cipher: xnet.NewUnCryptor(), playerPushLimit: maxPlayerPushes}
		var created msg.SCCreateRoom
		err := c.call(t.Context(), seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: demoRoomType}, &created)
		require.Len(t, codec.sent, 1)
		require.EqualValues(t, 72, codec.sent[0].RouteId)
		if uid == 17 {
			require.NoError(t, err)
			require.EqualValues(t, 8, c.index)
		} else {
			require.ErrorContains(t, err, "不重试")
			require.Len(t, codec.replies, 1)
		}
	}
}

func TestVerifyGuildDisabledIsolation(t *testing.T) {
	t.Parallel()

	now := time.Now().Unix()
	push := packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_PushItemUpdated), 0, &msg.SCPushItemUpdated{Items: map[int64]uint64{1: 1}})
	push.RouteId, push.Obj = 17, 17
	guildCode5 := &pkt.Packet{
		Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 7, RouteId: 72, Obj: 72,
		Data: base.EncodeGuildErrorReply(base.GuildCodeUnavailable),
	}
	roomOK := packFrame(t, mod.ModuleID_Room, int32(seq.RoomSeq_RoomDetail), 8, &msg.SCRoomDetail{
		Code: msg.SCRoomDetail_Succeeded,
		Room: demoSnapshot(72, 17, 82),
	})
	roomOK.RouteId, roomOK.Obj = 72, 72
	hbOK := packFrame(t, mod.ModuleID_System, int32(seq.SystemSeq_Heartbeat), 9, &msg.SCHeartbeat{
		Code: msg.SCHeartbeat_Succeeded, ServerTime: now,
	})
	hbOK.RouteId, hbOK.Obj = 17, 17

	codec := &packCodec{replies: []*pkt.Packet{push, guildCode5, roomOK, hbOK}}
	c := &roomClient{uid: 17, roomID: 72, index: 7, codec: codec, cipher: xnet.NewUnCryptor(), playerPushLimit: maxPlayerPushes}
	var out bytes.Buffer
	require.NoError(t, verifyGuildDisabledIsolation(t.Context(), c, []int64{17, 82}, &out))
	require.Equal(t, guildDisabledIsolationMarker+"\n", out.String())
	require.EqualValues(t, 10, c.index)
	require.Len(t, codec.sent, 3)
	require.Equal(t, base.GuildMod, codec.sent[0].Mod)
	require.Equal(t, base.GuildSeqDetail, codec.sent[0].Seq)
	require.EqualValues(t, 72, codec.sent[0].RouteId)
	require.Equal(t, []byte{base.GuildWireVersion}, codec.sent[0].Data)

	// Negative cases must fail and NEVER emit GUILD_DISABLED_ISOLATION_OK.
	for _, tc := range []struct {
		name    string
		replies []*pkt.Packet
	}{
		{
			name: "guild_not_code5",
			replies: []*pkt.Packet{
				{Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 7, RouteId: 72, Obj: 72, Data: base.EncodeGuildErrorReply(base.GuildCodeNotFound)},
			},
		},
		{
			name: "guild_compressed_forbidden",
			replies: []*pkt.Packet{
				{Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 7, RouteId: 72, Obj: 72, Compress: true, Data: base.EncodeGuildErrorReply(base.GuildCodeUnavailable)},
			},
		},
		{
			name: "room_fails_after_code5",
			replies: []*pkt.Packet{
				proto.CloneOf(guildCode5),
				func() *pkt.Packet {
					p := packFrame(t, mod.ModuleID_Room, int32(seq.RoomSeq_RoomDetail), 8, &msg.SCRoomDetail{Code: msg.SCRoomDetail_ErrUnspecified})
					p.RouteId, p.Obj = 72, 72
					return p
				}(),
			},
		},
		{
			name: "heartbeat_fails_after_code5",
			replies: []*pkt.Packet{
				proto.CloneOf(guildCode5),
				proto.CloneOf(roomOK),
				func() *pkt.Packet {
					p := packFrame(t, mod.ModuleID_System, int32(seq.SystemSeq_Heartbeat), 9, &msg.SCHeartbeat{Code: msg.SCHeartbeat_ErrTime, ServerTime: now})
					p.RouteId, p.Obj = 17, 17
					return p
				}(),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			badCodec := &packCodec{replies: tc.replies}
			badClient := &roomClient{uid: 17, roomID: 72, index: 7, codec: badCodec, cipher: xnet.NewUnCryptor()}
			var badOut bytes.Buffer
			require.Error(t, verifyGuildDisabledIsolation(t.Context(), badClient, []int64{17, 82}, &badOut))
			require.Empty(t, badOut.String())
		})
	}
}

type disabledGuildRoomClient struct {
	roomv1.TunnelServiceClient
	guildOpens atomic.Int32
	roomOpens  atomic.Int32
}

func (c *disabledGuildRoomClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (roomv1.TunnelService_TunnelClient, error) {
	return &disabledGuildRoomStream{ctx: ctx, parent: c, in: make(chan *roomv1.TunnelResponse, 4)}, nil
}

type disabledGuildRoomStream struct {
	roomv1.TunnelService_TunnelClient
	ctx     context.Context
	parent  *disabledGuildRoomClient
	in      chan *roomv1.TunnelResponse
	recvErr error
}

func (s *disabledGuildRoomStream) Context() context.Context { return s.ctx }

func (s *disabledGuildRoomStream) SendMsg(m any) error {
	req := m.(*roomv1.TunnelRequest)
	if req.GetEnvelope().GetBind() {
		if req.Mod == base.GuildMod {
			s.parent.guildOpens.Add(1)
			s.recvErr = status.Error(codes.FailedPrecondition, base.GuildBindDisabledMessage)
			return nil
		}
		s.parent.roomOpens.Add(1)
		s.in <- &roomv1.TunnelResponse{
			Mod: req.Mod, Seq: req.Seq, Obj: req.Obj,
			Envelope: &bindingv1.Envelope{
				Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session,
				Epoch: 1, BootId: "room-boot", ActivationId: "room-act",
			},
		}
		return nil
	}
	raw, err := proto.Marshal(&msg.SCRoomDetail{
		Code: msg.SCRoomDetail_Succeeded,
		Room: demoSnapshot(req.Obj, 17, 82),
	})
	if err != nil {
		return err
	}
	s.in <- &roomv1.TunnelResponse{
		Mod: req.Mod, Seq: req.Seq, Obj: req.Obj, Index: req.Index, ConnId: req.ConnId,
		Data: raw,
		Envelope: &bindingv1.Envelope{
			Uid: req.Envelope.Uid, Session: req.Envelope.Session,
			Epoch: req.Envelope.Epoch, BootId: req.Envelope.BootId, ActivationId: req.Envelope.ActivationId,
			CommandId: req.Envelope.CommandId,
		},
	}
	return nil
}

func (s *disabledGuildRoomStream) RecvMsg(m any) error {
	if s.recvErr != nil {
		return s.recvErr
	}
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case r := <-s.in:
		proto.Merge(m.(*roomv1.TunnelResponse), r)
		return nil
	}
}

type heartbeatPlayerClient struct {
	playerv1.TunnelServiceClient
	opens atomic.Int32
}

func (c *heartbeatPlayerClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (playerv1.TunnelService_TunnelClient, error) {
	c.opens.Add(1)
	return &heartbeatPlayerStream{ctx: ctx, in: make(chan *playerv1.TunnelResponse, 4)}, nil
}

type heartbeatPlayerStream struct {
	playerv1.TunnelService_TunnelClient
	ctx context.Context
	in  chan *playerv1.TunnelResponse
}

func (s *heartbeatPlayerStream) Context() context.Context { return s.ctx }

func (s *heartbeatPlayerStream) SendMsg(m any) error {
	req := m.(*playerv1.TunnelRequest)
	if req.GetEnvelope().GetBind() {
		s.in <- &playerv1.TunnelResponse{
			Mod: req.Mod, Seq: req.Seq, Obj: req.Obj,
			Envelope: &bindingv1.Envelope{
				Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session,
				Epoch: 1, BootId: "player-boot", ActivationId: "player-act",
			},
		}
		return nil
	}
	raw, err := proto.Marshal(&msg.SCHeartbeat{Code: msg.SCHeartbeat_Succeeded, ServerTime: time.Now().Unix()})
	if err != nil {
		return err
	}
	s.in <- &playerv1.TunnelResponse{
		Mod: req.Mod, Seq: req.Seq, Obj: req.Obj, Index: req.Index,
		Data: raw,
		Envelope: &bindingv1.Envelope{
			Uid: req.Envelope.Uid, Session: req.Envelope.Session,
			Epoch: req.Envelope.Epoch, BootId: req.Envelope.BootId, ActivationId: req.Envelope.ActivationId,
			CommandId: req.Envelope.CommandId,
		},
	}
	return nil
}

func (s *heartbeatPlayerStream) RecvMsg(m any) error {
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case r := <-s.in:
		proto.Merge(m.(*playerv1.TunnelResponse), r)
		return nil
	}
}

func TestCombinedGatewayGuildDisabledIsolationLoopback(t *testing.T) {
	t.Parallel()

	creds, err := testCredentials()
	require.NoError(t, err)
	ticket, err := creds.issuePositiveTicket(17, demoSID, demoColor)
	require.NoError(t, err)

	runCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	g, withdraw := probe.NewLoopbackGate("player-boot", "room-boot", time.Now().Add(5*time.Second))
	defer withdraw()

	roomCli := new(disabledGuildRoomClient)
	playerCli := new(heartbeatPlayerClient)
	srv, addr, err := startGatewayWithOptions(runCtx, roomCli, playerCli, new(offlineDirectory), g, true, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	defer func() { require.NoError(t, stopGateway(srv)) }()

	owner, closeOwner, err := dialRoomClientWithSID(runCtx, addr, 17, 1, 72, ticket, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeOwner()

	// Warm both Room and Player bindings on the same owner connection before triggering guild disabled code=5.
	require.NoError(t, owner.heartbeat(runCtx, 0, msg.SCHeartbeat_Succeeded))
	var preDetail msg.SCRoomDetail
	require.NoError(t, owner.call(runCtx, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{}, &preDetail))
	require.Equal(t, msg.SCRoomDetail_Succeeded, preDetail.Code)
	require.Equal(t, int32(1), playerCli.opens.Load())
	require.Equal(t, int32(1), roomCli.roomOpens.Load())

	var out bytes.Buffer
	require.NoError(t, verifyGuildDisabledIsolation(runCtx, owner, []int64{17, 82}, &out))
	require.Equal(t, guildDisabledIsolationMarker+"\n", out.String())
	require.Equal(t, int32(1), roomCli.guildOpens.Load(), "disabled guild bind must not retry")
	require.Equal(t, int32(1), roomCli.roomOpens.Load(), "Room tunnel must survive on same connection")
	require.Equal(t, int32(1), playerCli.opens.Load(), "Player tunnel must survive on same connection")
}
