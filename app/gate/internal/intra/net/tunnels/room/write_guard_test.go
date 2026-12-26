package room

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type replyClient struct{ epoch int64 }

func (c replyClient) Tunnel(context.Context, ...grpc.CallOption) (intra.TunnelService_TunnelClient, error) {
	return &replyStream{epoch: c.epoch}, nil
}

type replyStream struct {
	intra.TunnelService_TunnelClient
	epoch int64
	reply *intra.TunnelResponse
}

func (s *replyStream) SendMsg(msg any) error {
	req := msg.(*intra.TunnelRequest)
	e := proto.CloneOf(req.Envelope)
	if e.Bind && req.Seq != int32(seq.RoomSeq_RoomList) {
		e.Epoch, e.BootId, e.ActivationId = s.epoch, "boot", "activation"
	}
	s.reply = &intra.TunnelResponse{Mod: req.Mod, Seq: req.Seq, Obj: req.Obj, Index: req.Index, Envelope: e}
	return nil
}

func (s *replyStream) RecvMsg(msg any) error {
	if s.reply == nil {
		return io.EOF
	}
	proto.Merge(msg.(*intra.TunnelResponse), s.reply)
	s.reply = nil
	return nil
}

func openRoom(t testing.TB, ctx context.Context, routes *base.Routes, uid, epoch int64) *Tunnel {
	t.Helper()
	l, err := NewTunnel(ctx, 1, replyClient{epoch}, xnet.NewSession(uid, "blue", 0), slog.Default(), routes)
	require.NoError(t, err)
	return l
}

func roomPacket(op seq.RoomSeq) *pkt.Packet {
	return &pkt.Packet{Obj: 1, Mod: int32(mod.ModuleID_Room), Seq: int32(op), Index: 7}
}

func queueReply(t testing.TB, l *Tunnel, msg xnet.TunnelMessage) xnet.WriteGuard {
	t.Helper()
	require.NoError(t, l.CSHandle(msg))
	out, err := l.SCHandle()
	require.NoError(t, err)
	pack, guard, err := l.TunnelMsgToGuardedPack(t.Context(), out)
	require.NoError(t, err)
	var packet pkt.Packet
	require.NoError(t, proto.Unmarshal(pack, &packet))
	want := int64(1)
	if msg.GetSeq() == int32(seq.RoomSeq_RoomList) {
		want = 0
	}
	require.Equal(t, want, packet.RouteId)
	return guard
}

func TestQueuedReplyKeepsOriginalBinding(t *testing.T) {
	t.Parallel()
	routes := new(base.Routes)
	queue := func(uid, epoch int64) xnet.WriteGuard {
		l := openRoom(t, t.Context(), routes, uid, epoch)
		return queueReply(t, l, l.PacketToTunnelMsg(roomPacket(seq.RoomSeq_RoomDetail)))
	}
	first := queue(17, 1)
	peer := queue(82, 1)
	second := queue(17, 1)
	require.False(t, first.BeforeWrite())
	first.AfterWrite(context.Canceled)
	require.True(t, peer.BeforeWrite())
	peer.AfterWrite(nil)
	next := queue(82, 2)
	require.False(t, second.BeforeWrite())
	second.AfterWrite(context.Canceled)
	require.True(t, next.BeforeWrite())
	next.AfterWrite(nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	list := openRoom(t, ctx, routes, 17, 2)
	pending := queueReply(t, list, list.PacketToTunnelMsg(roomPacket(seq.RoomSeq_RoomList)))
	cancel()
	require.False(t, pending.BeforeWrite())
	pending.AfterWrite(context.Canceled)
}

func TestQueuedRepliesDrainOnSwitchAndEOF(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := openRoom(t, t.Context(), new(base.Routes), 17, 1)
		msg := l.PacketToTunnelMsg(roomPacket(seq.RoomSeq_RoomList))
		for _, op := range []seq.RoomSeq{seq.RoomSeq_RoomDetail, seq.RoomSeq_RoomList} {
			first := queueReply(t, l, msg)
			last := queueReply(t, l, l.PacketToTunnelMsg(roomPacket(seq.RoomSeq(msg.GetSeq()))))
			next := make(chan xnet.TunnelMessage, 1)
			go func() { next <- l.PacketToTunnelMsg(roomPacket(op)) }()
			synctest.Wait()
			require.True(t, first.BeforeWrite())
			first.AfterWrite(nil)
			synctest.Wait()
			require.Empty(t, next)
			require.True(t, last.BeforeWrite())
			synctest.Wait()
			require.Empty(t, next)
			last.AfterWrite(nil)
			msg = <-next
		}
		final := queueReply(t, l, msg)
		done := make(chan error, 1)
		go func() {
			_, err := l.SCHandle()
			done <- err
		}()
		synctest.Wait()
		require.Empty(t, done)
		require.True(t, final.BeforeWrite())
		synctest.Wait()
		require.Empty(t, done)
		final.AfterWrite(nil)
		require.ErrorIs(t, <-done, io.EOF)
	})
}
