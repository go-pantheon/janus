package main

import (
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type outageCodec struct {
	t            *testing.T
	replies      []*pkt.Packet
	registration []bool
	requests     int
	sent         int64
	deltas       [2]int64
}

func (c *outageCodec) Encode(raw xnet.Pack) error {
	t := c.t
	require.Less(t, c.requests, 2)
	require.Len(t, c.registration, c.requests+1)
	require.Equal(t, c.requests == 1, c.registration[c.requests])
	var q pkt.Packet
	require.NoError(t, proto.Unmarshal(raw, &q))
	want := &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), RouteId: 72, Index: 41 + int32(c.requests)}
	require.True(t, proto.Equal(want, &q), "unexpected request %v", &q)
	c.sent += c.deltas[c.requests]
	c.requests++
	return nil
}

func (c *outageCodec) Decode() (xnet.Pack, func(), error) {
	raw, err := proto.Marshal(c.replies[c.requests-1])
	return raw, func() {}, err
}

func TestOutageDetail(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"success", "module", "operation", "index", "conn", "obj", "route", "fragment", "original-module", "original-operation", "draining", "forwarded", "missing-send", "duplicate-send", "member", "code", "stale"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			rejected := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr), Index: 41, Obj: 72, RouteId: 72}
			body := &msg.SCServerUnexpectedErr{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Msg: "gateway unavailable"}
			recovered := &pkt.Packet{Mod: body.Mod, Seq: body.Seq, Index: 42, Obj: 72, RouteId: 72}
			detail := &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: demoSnapshot(72, 17, 82)}
			codec := &outageCodec{t: t, replies: []*pkt.Packet{rejected, recovered}, sent: 9, deltas: [2]int64{0, 1}}
			wantRequests := 1
			switch fault {
			case "module":
				rejected.Mod++
			case "operation":
				rejected.Seq++
			case "index":
				rejected.Index++
			case "conn":
				rejected.ConnId++
			case "obj":
				rejected.Obj++
			case "route":
				rejected.RouteId++
			case "fragment":
				rejected.FragCount++
			case "original-module":
				body.Mod++
			case "original-operation":
				body.Seq++
			case "draining":
				body.Msg = "gateway draining"
			case "forwarded":
				codec.deltas[0] = 1
			default:
				wantRequests = 2
				switch fault {
				case "missing-send":
					codec.deltas[1] = 0
				case "duplicate-send":
					codec.deltas[1] = 2
				case "member":
					detail.Room.Members[82].User.Id = "17"
				case "code":
					detail.Code = msg.SCRoomDetail_ErrRoomNotFound
				case "stale":
					recovered.Index--
				}
			}
			var err error
			rejected.Data, err = proto.Marshal(body)
			require.NoError(t, err)
			recovered.Data, err = proto.Marshal(detail)
			require.NoError(t, err)
			owner := &roomClient{uid: 17, roomID: 72, index: 41, codec: codec, cipher: xnet.NewUnCryptor()}
			err = checkOutage(t.Context(), owner, func(ok bool) { codec.registration = append(codec.registration, ok) }, func() int64 { return codec.sent })
			require.Equal(t, wantRequests, codec.requests)
			if fault == "success" {
				require.NoError(t, err)
				require.Equal(t, int32(43), owner.index)
			} else {
				require.Error(t, err)
			}
		})
	}
}
