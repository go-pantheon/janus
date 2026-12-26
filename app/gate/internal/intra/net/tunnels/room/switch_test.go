package room

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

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

// Hold sends and return already-buffered replies even after cancellation.
type controlledClient chan *controlledStream

type controlledStream struct {
	intra.TunnelService_TunnelClient
	ctx     context.Context
	sent    chan *intra.TunnelRequest
	replies chan *intra.TunnelResponse
}

func (c controlledClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (intra.TunnelService_TunnelClient, error) {
	s := &controlledStream{ctx: ctx, sent: make(chan *intra.TunnelRequest), replies: make(chan *intra.TunnelResponse, 1)}
	c <- s
	return s, nil
}

func (s *controlledStream) SendMsg(v any) error {
	s.sent <- v.(*intra.TunnelRequest)
	return nil
}

func (s *controlledStream) RecvMsg(v any) error {
	proto.Merge(v.(*intra.TunnelResponse), <-s.replies)
	return nil
}

func response(req *intra.TunnelRequest) *intra.TunnelResponse {
	e := proto.CloneOf(req.Envelope)
	if e.Bind && req.Seq != int32(seq.RoomSeq_RoomList) {
		e.Epoch, e.BootId, e.ActivationId = 1, "boot", "activation"
	}
	return &intra.TunnelResponse{Obj: req.Obj, Mod: req.Mod, Seq: req.Seq, Index: req.Index, Envelope: e}
}

func issueAsync(l *Tunnel, p *pkt.Packet) <-chan xnet.TunnelMessage {
	done := make(chan xnet.TunnelMessage, 1)
	go func() { done <- l.PacketToTunnelMsg(p) }()
	return done
}

func sendAsync(l *Tunnel, msg xnet.TunnelMessage) <-chan error {
	done := make(chan error, 1)
	go func() { done <- l.CSHandle(msg) }()
	return done
}

func startCommand(t *testing.T, p *pkt.Packet) (*Tunnel, controlledClient, *controlledStream, *intra.TunnelRequest) {
	t.Helper()
	client := make(controlledClient, 1)
	l, err := NewTunnel(t.Context(), 1, client, xnet.NewSession(17, "blue", 0), slog.Default(), new(base.Routes))
	require.NoError(t, err)
	msg := issueAsync(l, p)
	s := <-client
	s.replies <- response(<-s.sent)
	sent := sendAsync(l, <-msg)
	req := <-s.sent
	require.NoError(t, <-sent)
	return l, client, s, req
}

func finishReply(t *testing.T, l *Tunnel) {
	t.Helper()
	out, err := l.SCHandle()
	require.NoError(t, err)
	_, err = l.TunnelMsgToPack(t.Context(), out)
	require.NoError(t, err)
}

func TestSwitchDiscardsPushDuringBind(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l, client, old, req := startCommand(t, roomPacket(seq.RoomSeq_RoomDetail))
		old.replies <- response(req)
		finishReply(t, l)
		type result struct {
			msg xnet.TunnelMessage
			err error
		}
		received := make(chan result, 1)
		go func() {
			out, err := l.SCHandle()
			received <- result{out, err}
		}()
		synctest.Wait()

		next := issueAsync(l, roomPacket(seq.RoomSeq_RoomList))
		list := <-client
		hello := <-list.sent
		push := response(req)
		push.Seq, push.Index, push.Envelope.CommandId = int32(seq.RoomSeq_PushJoinedRoom), 1, ""
		old.replies <- push
		synctest.Wait()
		early := len(received)
		retired := old.ctx.Err()
		idle := l.Idle()
		list.replies <- response(hello)
		sent := sendAsync(l, <-next)
		list.replies <- response(<-list.sent)
		require.NoError(t, <-sent)
		got := <-received
		require.Zero(t, early)
		require.False(t, idle)
		require.ErrorIs(t, retired, context.Canceled)
		require.NoError(t, got.err)
		require.Equal(t, int32(seq.RoomSeq_RoomList), got.msg.GetSeq())
		_, err := l.TunnelMsgToPack(t.Context(), got.msg)
		require.NoError(t, err)
		require.NoError(t, list.ctx.Err())
	})
}

func fragment(i int32) *pkt.Packet {
	p := roomPacket(seq.RoomSeq_RoomDetail)
	p.FragId, p.FragCount, p.FragIndex, p.Index, p.Data = 3, 2, i, p.Index+i, []byte{1}
	return p
}

func TestSwitchWaitsForContinuationAfterEarlyError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l, client, old, first := startCommand(t, fragment(0))
		last := l.PacketToTunnelMsg(fragment(1))
		next := issueAsync(l, roomPacket(seq.RoomSeq_RoomList))
		synctest.Wait()
		failure := response(first)
		failure.Mod, failure.Seq = int32(mod.ModuleID_System), int32(seq.SystemSeq_ServerUnexpectedErr)
		old.replies <- failure
		finishReply(t, l)
		sent := sendAsync(l, last)
		synctest.Wait()
		require.Empty(t, client)
		require.NoError(t, old.ctx.Err())
		require.Equal(t, int32(1), (<-old.sent).FragIndex)
		require.NoError(t, <-sent)
		synctest.Wait()
		require.Len(t, client, 1)
		list := <-client
		list.replies <- response(<-list.sent)
		require.IsType(t, &intra.TunnelRequest{}, <-next)
		require.ErrorIs(t, old.ctx.Err(), context.Canceled)
	})
}

func TestRoomIdlePreservesCompleteRequestAndReceivedFrame(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l, client, old, first := startCommand(t, fragment(0))
		time.Sleep(10 * time.Second)
		last := l.PacketToTunnelMsg(fragment(1))
		time.Sleep(6 * time.Second)
		sent := sendAsync(l, last)
		require.Equal(t, first.Envelope.Session, (<-old.sent).Envelope.Session)
		require.NoError(t, <-sent)
		time.Sleep(time.Minute)
		require.NoError(t, old.ctx.Err())
		old.replies <- response(first)
		out, err := l.SCHandle()
		require.NoError(t, err)
		time.Sleep(time.Minute)
		_, err = l.TunnelMsgToPack(t.Context(), out)
		require.NoError(t, err)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.ErrorIs(t, old.ctx.Err(), context.Canceled)
		require.Empty(t, client)
	})
}
