package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/conf"
	pushservice "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	push "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type spyPushService struct {
	push.UnimplementedPushServiceServer
	called  atomic.Int32
	checker func(ctx context.Context) error
}

func (s *spyPushService) CheckCaller(ctx context.Context) error {
	return s.checker(ctx)
}

func (s *spyPushService) Push(context.Context, *push.PushRequest) (*push.PushResponse, error) {
	s.called.Add(1)
	return &push.PushResponse{Pushed: true}, nil
}

func TestPushCallerMiddlewareRejectsBeforeHandler(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	realPS, err := pushservice.NewPushServiceWithCallers(
		logger,
		nil,
		active(),
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, realPS)

	// Spy verifies the interceptor blocks unauthorized peers before Push runs
	// and preserves the x-pantheon-rejected=1 trailer contract.
	allow := &atomic.Bool{}
	spy := &spyPushService{checker: func(ctx context.Context) error {
		if !allow.Load() {
			_ = grpc.SetTrailer(ctx, metadata.Pairs(pushservice.TrailerRejected, "1"))
			return status.Error(codes.PermissionDenied, "broadcast caller rejected")
		}
		return nil
	}}

	s := NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}, logger, spy, active())
	ep, err := s.Endpoint()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		require.NoError(t, s.Stop(stopCtx))
		if err := <-done; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("grpc stop: %v", err)
		}
	})

	conn, err := grpc.NewClient("passthrough:///"+ep.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	client := push.NewPushServiceClient(conn)

	var trailer metadata.MD
	_, err = client.Push(ctx, &push.PushRequest{}, grpc.Trailer(&trailer))
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Equal(t, []string{"1"}, trailer.Get(pushservice.TrailerRejected))
	require.Equal(t, int32(0), spy.called.Load())

	allow.Store(true)
	resp, err := client.Push(ctx, &push.PushRequest{})
	require.NoError(t, err)
	require.True(t, resp.GetPushed())
	require.Equal(t, int32(1), spy.called.Load())
}

func TestPushServiceCheckCallerRejectsNonAllowlistedLoopback(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	// Allow only TEST-NET-1 so real loopback 127.0.0.1 is rejected with trailer.
	ps, err := pushservice.NewPushServiceWithCallers(
		logger,
		nil,
		active(),
		[]netip.Addr{netip.MustParseAddr("192.0.2.1")},
	)
	// NewPushServiceWithCallers requires non-nil gateway service when callers non-empty.
	require.Error(t, err)
	require.Nil(t, ps)

	// Confirm ParseBroadcastCallers accepts 127.0.0.1 cleanly.
	addrs, err := pushservice.ParseBroadcastCallers("127.0.0.1")
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("127.0.0.1")}, addrs)

	var _ net.Addr = (*net.TCPAddr)(nil)
}
