package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	binding "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	player "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestMain(m *testing.M) {
	profile.Init("janus.gate.service", profile.ProfileDev, "blue", 1, "test", "janus-player")
	os.Exit(m.Run())
}

func TestInvalidArgs(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{}, {"--addr", "localhost:1234", "--boot", "b", "--activation", "a"},
		{"--addr", "127.0.0.1:0", "--boot", "b", "--activation", "a"},
		{"--addr", "127.0.0.1:1234", "--boot", "b"},
		{"--addr", "127.0.0.1:1234", "--activation", "a"},
		{"--addr", "127.0.0.1:1234", "--boot", "bad id", "--activation", "a"},
		{"--addr", "127.0.0.1:1234", "--boot", "b", "--activation", "a\n"},
		{"--addr", "127.0.0.1:1234", "--boot", "b", "--activation", "a", "extra"},
	} {
		var out bytes.Buffer
		require.Error(t, run(t.Context(), args, &out), args)
		require.Empty(t, out.String())
	}
}

type playerServer struct {
	player.UnimplementedTunnelServiceServer
	mu       sync.Mutex
	sessions []string
	change   func(int, *player.TunnelResponse) error
}

func (s *playerServer) Tunnel(stream player.TunnelService_TunnelServer) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	for k, v := range map[string]string{xcontext.CtxUID: "17", xcontext.CtxOID: "17", xcontext.CtxColor: "blue", xcontext.CtxStatus: "1"} {
		if !slices.Equal(md.Get(k), []string{v}) {
			return status.Errorf(codes.InvalidArgument, "bad metadata %s", k)
		}
	}
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	session := req.GetEnvelope().GetSession()
	want := &player.TunnelRequest{Obj: 17, Envelope: &binding.Envelope{Bind: true, Uid: 17, Session: session}}
	if session == "" || !proto.Equal(req, want) {
		return status.Error(codes.InvalidArgument, "bad bind")
	}
	s.mu.Lock()
	s.sessions = append(s.sessions, session)
	n := len(s.sessions)
	s.mu.Unlock()
	ack := &player.TunnelResponse{Obj: 17, Envelope: &binding.Envelope{
		Bind: true, Uid: 17, Session: session, Epoch: 1, BootId: "boot", ActivationId: "active",
	}}
	if s.change != nil {
		if err := s.change(n, ack); err != nil {
			return err
		}
	}
	if err := stream.Send(ack); err != nil {
		return err
	}
	_, err = stream.Recv()
	return err
}

func play(t *testing.T, s *playerServer, opts ...grpc.DialOption) (string, error) {
	t.Helper()
	l := bufconn.Listen(1 << 16)
	srv := grpc.NewServer(grpc.WaitForHandlers(true))
	player.RegisterTunnelServiceServer(srv, s)
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	}()
	defer srv.Stop()
	dial := grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		if addr != "127.0.0.1:1234" {
			return nil, net.ErrClosed
		}
		return l.DialContext(ctx)
	})
	args := []string{"--addr", "127.0.0.1:1234", "--boot", "boot", "--activation", "active"}
	var out bytes.Buffer
	err := run(t.Context(), args, &out, append(opts, dial)...)
	return out.String(), err
}

type firstStream struct {
	grpc.ClientStream
	canceled bool
}

func (s *firstStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	s.canceled = status.Code(err) == codes.Canceled
	return err
}

func TestRejoin(t *testing.T) {
	t.Parallel()
	s := new(playerServer)
	var first *firstStream
	var deadlines []time.Time
	observe := grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, next grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), 10*time.Second)
		deadlines = append(deadlines, deadline)
		if len(deadlines) == 2 {
			require.True(t, first.canceled, "先确认旧流 Recv 已取消，再尝试选路")
		}
		stream, err := next(ctx, desc, cc, method, opts...)
		switch len(deadlines) {
		case 1:
			require.NoError(t, err)
			first = &firstStream{ClientStream: stream}
			return first, nil
		case 2:
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Equal(t, "no eligible boot", status.Convert(err).Message())
		}
		return stream, err
	})
	out, err := play(t, s, observe)
	require.NoError(t, err)
	require.Len(t, deadlines, 3)
	require.Equal(t, deadlines[0], deadlines[1])
	require.Equal(t, deadlines[0], deadlines[2])
	require.Len(t, s.sessions, 2)
	require.NotEqual(t, s.sessions[0], s.sessions[1])
	require.Equal(t, "玩家 17 首次绑定成功，已核对会话和写权。\n"+
		"已移出节点，旧隧道已终止，新请求无可用节点。\n"+
		"同一节点重新加入，玩家 17 已更换会话，原激活仍有效。\nREJOINED 17 1\n", out)
}

func TestBadBindStopsImmediately(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*player.TunnelResponse){
		"obj":         func(r *player.TunnelResponse) { r.Obj++ },
		"uid":         func(r *player.TunnelResponse) { r.Envelope.Uid++ },
		"session":     func(r *player.TunnelResponse) { r.Envelope.Session += "x" },
		"epoch":       func(r *player.TunnelResponse) { r.Envelope.Epoch++ },
		"boot":        func(r *player.TunnelResponse) { r.Envelope.BootId += "x" },
		"activation":  func(r *player.TunnelResponse) { r.Envelope.ActivationId += "x" },
		"redirect":    func(r *player.TunnelResponse) { r.Envelope.RedirectBoot = "other" },
		"bind":        func(r *player.TunnelResponse) { r.Envelope.Bind = false },
		"unavailable": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, failAt := range []int{1, 2} {
				s := &playerServer{change: func(n int, ack *player.TunnelResponse) error {
					if n == failAt {
						if mutate == nil {
							return status.Error(codes.Unavailable, "bind unavailable")
						}
						mutate(ack)
					}
					return nil
				}}
				out, err := play(t, s)
				require.Error(t, err)
				require.Len(t, s.sessions, failAt)
				require.NotContains(t, out, "REJOINED")
			}
		})
	}
}

func TestRemovalRejectsOtherErrors(t *testing.T) {
	t.Parallel()
	for _, wrong := range []error{
		status.Error(codes.Unavailable, "discovery idle"),
		status.Error(codes.Canceled, "no eligible boot"),
	} {
		s := new(playerServer)
		intercept := grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, next grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			stream, err := next(ctx, desc, cc, method, opts...)
			if status.Code(err) == codes.Unavailable {
				return nil, wrong
			}
			return stream, err
		})
		out, err := play(t, s, intercept)
		require.ErrorIs(t, err, wrong)
		require.Len(t, s.sessions, 1)
		require.NotContains(t, out, "REJOINED")
	}
}

func TestReadinessTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	blocked := grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	var out bytes.Buffer
	err := run(ctx, []string{"--addr", "127.0.0.1:1234", "--boot", "boot", "--activation", "active"}, &out, blocked)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, out.String())
}
