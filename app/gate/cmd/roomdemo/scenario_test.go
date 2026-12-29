package main

import (
	"math"
	"strconv"
	"testing"

	msg "github.com/go-pantheon/janus/gen/api/client/message"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func demoSnapshot(id int64, members ...int64) *msg.RoomProto {
	r := &msg.RoomProto{
		Basic:   &msg.RoomBasicProto{Id: id, RoomType: 4, Creator: &msg.UserBasicProto{Id: "17"}},
		Members: make(map[int64]*msg.RoomMemberProto),
	}
	for _, uid := range members {
		r.Members[uid] = &msg.RoomMemberProto{User: &msg.UserBasicProto{Id: strconv.FormatInt(uid, 10)}}
	}
	return r
}

func TestDemoRoomViews(t *testing.T) {
	t.Parallel()
	for _, id := range []int64{1, 72, math.MaxInt64} {
		guest := demoSnapshot(id)
		require.NoError(t, checkView(guest, id, nil, nil))
		guest.Requests = []int64{82}
		require.Error(t, checkView(guest, id, nil, nil))
		require.Error(t, checkView(demoSnapshot(id, 17), id, nil, nil))

		owner := demoSnapshot(id, 17)
		owner.Requests = []int64{82}
		require.NoError(t, checkView(owner, id, []int64{17}, []int64{82}))
		owner.Requests = []int64{17}
		require.Error(t, checkView(owner, id, []int64{17}, []int64{82}))

		final := demoSnapshot(id, 17, 82)
		joined := []int64{17, 82}
		require.NoError(t, checkView(final, id, joined, nil))
		for _, change := range []func(*msg.RoomProto){
			func(r *msg.RoomProto) { r.Basic = nil },
			func(r *msg.RoomProto) { r.Basic.Id = 0 },
			func(r *msg.RoomProto) { r.Basic.RoomType++ },
			func(r *msg.RoomProto) { r.Basic.Creator.Id = "82" },
			func(r *msg.RoomProto) { r.Basic.Creator.Id = "017" },
			func(r *msg.RoomProto) { r.Members[17].User.Id = "017" },
			func(r *msg.RoomProto) { r.Members[18] = r.Members[17]; delete(r.Members, 17) },
			func(r *msg.RoomProto) { r.Members[82].User.Id = "17" },
			func(r *msg.RoomProto) { r.Members[17] = nil },
			func(r *msg.RoomProto) { r.Members[9] = r.Members[82] },
			func(r *msg.RoomProto) { r.Requests = []int64{82} },
			func(r *msg.RoomProto) { r.Invitees = []int64{17} },
		} {
			r := proto.CloneOf(final)
			change(r)
			require.Error(t, checkView(r, id, joined, nil))
		}
	}
}

func TestDemoReplyCorrelation(t *testing.T) {
	t.Parallel()
	q := &pkt.Packet{Mod: 3, Seq: 2, Index: 9, RouteId: math.MaxInt64}
	reply := proto.CloneOf(q)
	reply.Obj = q.RouteId
	require.NoError(t, matchReply(q, reply, q.RouteId))
	for _, change := range []func(*pkt.Packet){
		func(r *pkt.Packet) { r.Mod++ },
		func(r *pkt.Packet) { r.Seq++ },
		func(r *pkt.Packet) { r.Index-- },
		func(r *pkt.Packet) { r.ConnId++ },
		func(r *pkt.Packet) { r.Obj-- },
		func(r *pkt.Packet) { r.RouteId-- },
		func(r *pkt.Packet) { r.FragId++ },
		func(r *pkt.Packet) { r.FragCount++ },
		func(r *pkt.Packet) { r.FragIndex++ },
	} {
		r := proto.CloneOf(reply)
		change(r)
		require.Error(t, matchReply(q, r, q.RouteId))
	}
}

func TestDemoRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	for _, id := range []int64{0, -1, math.MinInt64} {
		require.ErrorContains(t, play(t.Context(), "127.0.0.1:1", id, &credentials{}, false), "房间号")
	}
	for _, addr := range []string{"localhost:1", "192.0.2.1:80", "127.0.0.1:0", ":80"} {
		require.ErrorContains(t, play(t.Context(), addr, 1, &credentials{}, false), "回环")
	}
}
