package base

import (
	"crypto/sha256"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func detailPacket() *pkt.Packet {
	return &pkt.Packet{Obj: 17, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Index: 93, ConnId: 5}
}

func boundLink(t *testing.T, kind tunnels.TunnelType) *Link {
	t.Helper()
	link := NewLink(t.Context(), New(kind, 17, xnet.NewSession(17, "blue", 0), slog.Default()), new(Routes), Protocol{
		Request: func(p xnet.PacketMessage, e *bindingv1.Envelope) Frame {
			return &intra.TunnelRequest{Mod: p.GetMod(), Seq: p.GetSeq(), Obj: p.GetObj(), Index: p.GetIndex(),
				ConnId: p.GetConnId(), FragId: p.GetFragId(), FragCount: p.GetFragCount(), FragIndex: p.GetFragIndex(), Envelope: e}
		},
	})
	link.current = &binding{ctx: link.ctx, envelope: &bindingv1.Envelope{
		Bind: true, Uid: 17, Session: "first", Epoch: 2, BootId: "boot", ActivationId: "act",
	}}
	return link
}

func TestRoomDetailSignedBeforeQueue(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := boundLink(t, tunnels.RoomTunnelType)
		for i, index := range []int32{93, 0, 93, 1} {
			p := detailPacket()
			p.Index = index
			f := l.PacketToTunnelMsg(p).(*intra.TunnelRequest)
			e := f.Envelope
			require.Equal(t, fmt.Sprintf("rd1:first:%d", i+1), e.CommandId)
			require.Equal(t, time.Now().Add(15*time.Second).UnixMilli(), e.DeadlineMs)
			require.True(t, l.current.matches(f))
			unsigned := proto.CloneOf(f)
			unsigned.Envelope.Digest = nil
			raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(unsigned)
			require.NoError(t, err)
			sum := sha256.Sum256(raw)
			require.Equal(t, sum[:], e.Digest)
			require.Equal(t, command{mod: p.Mod, seq: p.Seq, index: index, conn: p.ConnId}, l.pending[e.CommandId])
		}
	})
}

func TestRoomDetailCannotReissueEnvelope(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"old-random-id", "rd1:old:9"} {
		l := boundLink(t, tunnels.RoomTunnelType)
		old := &intra.TunnelRequest{Obj: 17, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail),
			Envelope: &bindingv1.Envelope{Session: "old", CommandId: id}}
		require.IsType(t, &Rejected{}, l.PacketToTunnelMsg(old))
		require.Equal(t, id, old.Envelope.CommandId)
		require.Empty(t, l.pending)
	}
}

func TestRoomDetailOrdinalLimit(t *testing.T) {
	t.Parallel()
	l := boundLink(t, tunnels.RoomTunnelType)
	l.current.detailOrdinal = math.MaxUint64 - 1
	last := l.PacketToTunnelMsg(detailPacket()).(Frame)
	require.Equal(t, "rd1:first:18446744073709551615", last.GetEnvelope().CommandId)
	write := detailPacket()
	write.Seq = int32(seq.RoomSeq_CloseRoom)
	require.NotContains(t, l.PacketToTunnelMsg(write).(Frame).GetEnvelope().CommandId, ":")
	require.IsType(t, &Rejected{}, l.PacketToTunnelMsg(detailPacket()))
	require.Equal(t, uint64(math.MaxUint64), l.current.detailOrdinal)
	require.Len(t, l.pending, 2)
	require.Error(t, l.ctx.Err())
}

func TestOnlyPlainRoomDetailAdvancesOrdinal(t *testing.T) {
	t.Parallel()
	opaque := func(l *Link, p *pkt.Packet) {
		t.Helper()
		before := len(l.pending)
		id := l.PacketToTunnelMsg(p).(Frame).GetEnvelope().CommandId
		require.NotEmpty(t, id)
		require.NotContains(t, id, ":")
		require.Len(t, l.pending, before+1)
	}
	opaque(boundLink(t, tunnels.PlayerTunnelType), detailPacket())
	l := boundLink(t, tunnels.RoomTunnelType)
	p := detailPacket()
	p.Mod = int32(mod.ModuleID_User)
	opaque(l, p)
	for _, op := range []seq.RoomSeq{seq.RoomSeq_CreateRoom, seq.RoomSeq_InviteToJoinRoom, seq.RoomSeq_CloseRoom} {
		p = detailPacket()
		p.Seq = int32(op)
		opaque(l, p)
	}
	p = detailPacket()
	p.FragId = 1
	opaque(l, p)
	p.FragId, p.FragCount = 0, 1
	opaque(l, p)
	p.FragId, p.FragCount = 3, 2
	opaque(l, p)
	opaque(l, detailPacket()) // A missing fragment header cannot start a new read.
	p.FragIndex = 1
	opaque(l, p)
	require.Equal(t, "rd1:first:1", l.PacketToTunnelMsg(detailPacket()).(Frame).GetEnvelope().CommandId)
	p = detailPacket()
	p.FragIndex = 1
	require.IsType(t, &Rejected{}, l.PacketToTunnelMsg(p))
}

func TestQueuedRoomDetailExpiredOrRetired(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := boundLink(t, tunnels.RoomTunnelType)
		expired := l.PacketToTunnelMsg(detailPacket())
		time.Sleep(15 * time.Second)
		require.Error(t, l.CSHandle(expired))

		old := boundLink(t, tunnels.RoomTunnelType)
		queued := old.PacketToTunnelMsg(detailPacket())
		old.cancel()
		require.Error(t, old.CSHandle(queued))
		require.IsType(t, &Rejected{}, old.PacketToTunnelMsg(detailPacket()))
	})
}

func TestConcurrentRoomDetailIssuance(t *testing.T) {
	t.Parallel()
	l := boundLink(t, tunnels.RoomTunnelType)
	const n = 64
	var wg sync.WaitGroup
	out := make([]xnet.TunnelMessage, n)
	for i := range out {
		wg.Go(func() { out[i] = l.PacketToTunnelMsg(detailPacket()) })
	}
	wg.Wait()
	ids := make(map[string]bool)
	for _, f := range out {
		ids[f.(Frame).GetEnvelope().CommandId] = true
	}
	for i := 1; i <= n; i++ {
		require.Contains(t, ids, fmt.Sprintf("rd1:first:%d", i))
	}
}
