package main

import (
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xid"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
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
