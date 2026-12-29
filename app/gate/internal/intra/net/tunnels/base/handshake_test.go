package base_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/player"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/room"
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
)

// Keep the generated clients and both tunnel constructors on the call path.
type bindConn struct {
	grpc.ClientConnInterface
	opens   int
	streams []*bindStream
	open    func(context.Context, int) error
}

func (c *bindConn) NewStream(ctx context.Context, _ *grpc.StreamDesc, _ string, _ ...grpc.CallOption) (grpc.ClientStream, error) {
	c.opens++
	if c.open != nil {
		if err := c.open(ctx, c.opens); err != nil {
			return nil, err
		}
	}
	if len(c.streams) == 0 {
		return nil, status.Error(codes.InvalidArgument, "unexpected extra stream")
	}
	s := c.streams[0]
	c.streams = c.streams[1:]
	s.ctx = ctx
	return s, nil
}

type bindStream struct {
	grpc.ClientStream
	ctx              context.Context
	hello            base.Frame
	sends            int
	sendErr, recvErr error
	wait             bool
	redirect         string
	withToken        bool
}

func (s *bindStream) SendMsg(v any) error {
	s.sends++
	s.hello = v.(base.Frame)
	return s.sendErr
}

func (s *bindStream) RecvMsg(v any) error {
	if s.wait {
		<-s.ctx.Done()
		return s.ctx.Err()
	}
	if s.recvErr != nil {
		return s.recvErr
	}
	h := s.hello.GetEnvelope()
	e := &bindingv1.Envelope{Bind: true, Uid: h.Uid, Session: h.Session, RedirectBoot: s.redirect}
	if s.redirect == "" || s.withToken {
		e.Epoch, e.BootId, e.ActivationId = 1, "owner", "active"
	}
	switch out := v.(type) {
	case *playerv1.TunnelResponse:
		out.Obj, out.Envelope = s.hello.GetObj(), e
	case *roomv1.TunnelResponse:
		out.Obj, out.Envelope = s.hello.GetObj(), e
	}
	return nil
}

func (c *bindConn) player(ctx context.Context, routes *base.Routes) (*player.Tunnel, error) {
	return player.NewTunnel(ctx, playerv1.NewTunnelServiceClient(c), xnet.NewSession(17, "blue", 0), slog.Default(), routes)
}

func TestPlayerBindStopsAfterSendAttempt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		first bindStream
		want  error
	}{
		{"send", bindStream{sendErr: status.Error(codes.Unavailable, "send failed")}, nil},
		{"lost_reply", bindStream{recvErr: io.EOF}, nil},
		{"remote_deadline", bindStream{recvErr: status.Error(codes.DeadlineExceeded, "storage deadline")}, nil},
		{"remote_cancel", bindStream{recvErr: status.Error(codes.Canceled, "bind canceled")}, nil},
		{"timer", bindStream{wait: true}, context.DeadlineExceeded},
		{"redirect_with_ownership", bindStream{redirect: "other", withToken: true}, status.Error(codes.FailedPrecondition, "invalid bind reply")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				next := new(bindStream)
				c := &bindConn{streams: []*bindStream{&tc.first, next}}
				start := time.Now()
				link, err := c.player(t.Context(), new(base.Routes))
				require.Equal(t, 1, c.opens, "unexpected second stream, sends=%d", next.sends)
				require.Nil(t, link)
				require.Equal(t, 1, tc.first.sends)
				require.True(t, tc.first.hello.GetEnvelope().Bind)
				require.ErrorIs(t, tc.first.ctx.Err(), context.Canceled)
				switch {
				case tc.first.sendErr != nil:
					require.Same(t, tc.first.sendErr, err)
				case tc.first.recvErr != nil:
					require.Same(t, tc.first.recvErr, err)
				default:
					require.ErrorIs(t, err, tc.want)
				}
				if tc.first.wait {
					require.Equal(t, 2*time.Second, time.Since(start))
				}
			})
		})
	}
}

func TestPlayerBindOpenFallbackAndRedirect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, owner := &bindStream{redirect: "owner"}, new(bindStream)
		c := &bindConn{streams: []*bindStream{first, owner}, open: func(ctx context.Context, n int) error {
			switch n {
			case 1:
				<-ctx.Done()
				return ctx.Err()
			case 2:
				return status.Error(codes.Unavailable, "not ready")
			}
			return nil
		}}
		routes := new(base.Routes)
		_, err := c.player(t.Context(), routes)
		require.NoError(t, err)
		require.Equal(t, 4, c.opens)
		require.Equal(t, 1, first.sends)
		require.Equal(t, 1, owner.sends)
		require.ErrorIs(t, first.ctx.Err(), context.Canceled)
		require.NotEqual(t, first.hello.GetEnvelope().Session, owner.hello.GetEnvelope().Session)
		time.Sleep(3 * time.Second)
		require.NoError(t, owner.ctx.Err())
		_, err = (&bindConn{streams: []*bindStream{{}}}).player(t.Context(), routes)
		require.NoError(t, err)
		require.ErrorIs(t, owner.ctx.Err(), context.Canceled)
	})
}

func TestPlayerBindRedirectKeepsCallerDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first, owner := &bindStream{redirect: "owner"}, &bindStream{wait: true}
		c := &bindConn{streams: []*bindStream{first, owner}}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		link, err := c.player(ctx, new(base.Routes))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, link)
		require.Equal(t, 100*time.Millisecond, time.Since(start))
		require.Equal(t, 2, c.opens)
		require.Equal(t, 1, owner.sends)
	})
}

func TestRoomBindStillRetriesAfterSend(t *testing.T) {
	t.Parallel()
	first, owner := &bindStream{recvErr: status.Error(codes.Unavailable, "lost reply")}, new(bindStream)
	c := &bindConn{streams: []*bindStream{first, owner}}
	link, err := room.NewTunnel(t.Context(), 72, roomv1.NewTunnelServiceClient(c), xnet.NewSession(17, "blue", 0), slog.Default(), new(base.Routes))
	require.NoError(t, err)
	msg := link.PacketToTunnelMsg(&pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Obj: 72})
	require.IsType(t, &roomv1.TunnelRequest{}, msg)
	require.Equal(t, 2, c.opens)
	require.Equal(t, 1, first.sends)
	require.Equal(t, 1, owner.sends)
}
