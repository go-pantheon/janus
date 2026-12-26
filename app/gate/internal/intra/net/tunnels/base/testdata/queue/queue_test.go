package internal

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/room"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// The overlay supplies Fabrica's unmodified internal/tunnel.go. Consume
// its guarded replies here instead of starting a network worker.
type Worker struct {
	xnet.Pusher
	written chan xnet.Pack
}

func (w *Worker) push(ctx context.Context, p xnet.Pack, g xnet.WriteGuard) (err error) {
	defer func() { g.AfterWrite(err) }()
	if !g.BeforeWrite() {
		return errors.New("retired reply")
	}
	select {
	case w.written <- p:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type client chan *intra.TunnelRequest

func (c client) Tunnel(ctx context.Context, _ ...grpc.CallOption) (intra.TunnelService_TunnelClient, error) {
	return &stream{ctx: ctx, sent: c, replies: make(chan *intra.TunnelRequest, 1)}, nil
}

type stream struct {
	intra.TunnelService_TunnelClient
	ctx     context.Context
	sent    client
	replies chan *intra.TunnelRequest
}

func (s *stream) SendMsg(v any) error {
	in := v.(*intra.TunnelRequest)
	if !in.Envelope.Bind {
		select {
		case s.sent <- in:
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
	select {
	case s.replies <- in:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *stream) RecvMsg(v any) error {
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case in := <-s.replies:
		e := proto.CloneOf(in.Envelope)
		e.DeadlineMs, e.Digest = 0, nil
		if e.Bind && in.Seq != int32(seq.RoomSeq_RoomList) {
			e.Epoch, e.BootId, e.ActivationId = 1, "boot", "act"
		}
		out := v.(*intra.TunnelResponse)
		out.Mod, out.Seq, out.Obj, out.Index, out.ConnId, out.Envelope = in.Mod, in.Seq, in.Obj, in.Index, in.ConnId, e
		return nil
	}
}

func TestRoomDetailFabricaQueue(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sent := make(client)
		routes := new(base.Routes)
		open := func() *room.Tunnel {
			t.Helper()
			app, err := room.NewTunnel(ctx, 1, sent, xnet.NewSession(17, "blue", 0), slog.Default(), routes)
			require.NoError(t, err)
			return app
		}
		w := &Worker{written: make(chan xnet.Pack, 4)}
		q := newTunnel(ctx, w, open())
		enqueue := func(op seq.RoomSeq, index int32) {
			t.Helper()
			p := &pkt.Packet{Obj: 1, Mod: int32(mod.ModuleID_Room), Seq: int32(op), Index: index, ConnId: 5}
			f := q.PacketToTunnelMsg(p)
			require.IsType(t, &intra.TunnelRequest{}, f)
			require.NoError(t, q.Forward(ctx, f))
		}
		receive := func(index int32, ordinal string) string {
			t.Helper()
			var in *intra.TunnelRequest
			select {
			case in = <-sent:
			case <-ctx.Done():
				t.Fatal("send did not reach stream")
			}
			require.Equal(t, index, in.Index)
			e := in.Envelope
			require.NotEmpty(t, e.Session)
			if ordinal == "" {
				require.NotEmpty(t, e.CommandId)
				require.NotContains(t, e.CommandId, ":")
			} else {
				require.Equal(t, "rd1:"+e.Session+":"+ordinal, e.CommandId)
			}
			select {
			case data := <-w.written:
				var out pkt.Packet
				require.NoError(t, proto.Unmarshal(data, &out))
				require.Equal(t, index, out.Index)
				require.Equal(t, int32(5), out.ConnId)
			case <-ctx.Done():
				t.Fatal("reply did not drain")
			}
			return e.Session
		}
		// Hold the first SendMsg while the same producer queues mixed work.
		enqueue(seq.RoomSeq_RoomDetail, 8)
		enqueue(seq.RoomSeq_InviteToJoinRoom, 4)
		enqueue(seq.RoomSeq_RoomDetail, 2)
		enqueue(seq.RoomSeq_RoomDetail, 8)
		synctest.Wait()
		require.Len(t, q.csChan, 3)
		first := receive(8, "1")
		require.Equal(t, first, receive(4, ""))
		require.Equal(t, first, receive(2, "2"))
		require.Equal(t, first, receive(8, "3"))
		enqueue(seq.RoomSeq_RoomList, 8)
		list := receive(8, "")
		require.NotEqual(t, first, list)
		enqueue(seq.RoomSeq_RoomDetail, 8)
		next := receive(8, "1")
		require.NotEqual(t, list, next)
		require.NotEqual(t, first, next)

		// A replacement for the same UID and owner retires both the blocked
		// SendMsg and the read still waiting behind it.
		enqueue(seq.RoomSeq_RoomDetail, 9)
		enqueue(seq.RoomSeq_RoomDetail, 10)
		synctest.Wait()
		require.Len(t, q.csChan, 1)
		replacement := open()
		p := &pkt.Packet{Obj: 1, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Index: 9, ConnId: 5}
		fresh := replacement.PacketToTunnelMsg(p).(*intra.TunnelRequest)
		require.NotEqual(t, next, fresh.Envelope.Session)
		require.Equal(t, "rd1:"+fresh.Envelope.Session+":1", fresh.Envelope.CommandId)
		<-q.WaitStopped()
		require.NoError(t, ctx.Err())
		require.Empty(t, w.written)
		require.IsType(t, &base.Rejected{}, q.PacketToTunnelMsg(p))
		require.NoError(t, replacement.OnStop(ctx, nil))
	})
}
