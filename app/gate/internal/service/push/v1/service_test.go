package v1_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	gateserver "github.com/go-pantheon/janus/app/gate/internal/server"
	pushv1svc "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func readyGate(t *testing.T) *admission.Gate {
	t.Helper()
	g := admission.New()
	until := time.Now().Add(15 * time.Second)
	for _, check := range []admission.Check{
		admission.Registration, admission.Player, admission.Room, admission.Publication,
	} {
		g.ReportUntil(check, until, nil)
	}
	return g
}

func startLoopbackPushGRPC(t *testing.T, ps pushv1.PushServiceServer, g *admission.Gate) pushv1.PushServiceClient {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	srv := gateserver.NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{Network: "tcp4", Addr: addr}}, logger, ps, g)
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) && !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve push grpc: %v", err)
		}
	}()
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, srv.Stop(stopCtx))
	})

	conn, err := grpc.NewClient(
		"passthrough:///"+addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithNoProxy(),
		grpc.WithDisableRetry(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	return pushv1.NewPushServiceClient(conn)
}

func TestParseBroadcastCallers(t *testing.T) {
	t.Parallel()

	addrs, err := pushv1svc.ParseBroadcastCallers("127.0.0.1,10.0.0.5,192.168.1.10")
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("10.0.0.5"),
		netip.MustParseAddr("192.168.1.10"),
	}, addrs)

	for _, bad := range []string{
		"", " ", " 127.0.0.1", "127.0.0.1 ", "127.0.0.1,", ",127.0.0.1",
		"127.0.0.1,,10.0.0.1", "127.0.0.1, 10.0.0.1", "127.0.0.1,127.0.0.1",
		"127.0.0.1:8101", "127.0.0.1/32", "::1", "::ffff:127.0.0.1",
		"01.2.3.4", "localhost",
	} {
		_, err := pushv1svc.ParseBroadcastCallers(bad)
		require.Error(t, err, bad)
	}
}

//nolint:paralleltest // Exercises process-level PANTHEON_GATE_BROADCAST_CALLERS lookup.
func TestBroadcastCallersEnvAndDefaultDisabled(t *testing.T) {
	t.Setenv(pushv1svc.BroadcastCallersEnv, "")
	_, err := pushv1svc.BroadcastCallersFromEnv()
	require.Error(t, err)

	t.Setenv(pushv1svc.BroadcastCallersEnv, "   ")
	_, err = pushv1svc.NewBroadcastPushService(slog.New(slog.DiscardHandler), new(service.Service), readyGate(t))
	require.Error(t, err)

	t.Setenv(pushv1svc.BroadcastCallersEnv, "127.0.0.1")
	addrs, err := pushv1svc.BroadcastCallersFromEnv()
	require.NoError(t, err)
	require.Equal(t, []netip.Addr{netip.MustParseAddr("127.0.0.1")}, addrs)
}

func TestPushServiceHTTPAlways501EvenWhenEnabled(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	g := readyGate(t)
	svc := service.NewGatewayService(logger, &conf.Label{}, new(router.RouteTable), nil, nil, g)
	ps, err := pushv1svc.NewPushServiceWithCallers(logger, svc, g, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
	require.NoError(t, err)

	httpSrv := gateserver.NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, logger, ps, g)
	const body = `{"body":{"obj":"0","mod":7,"seq":1,"data":"5YWs5ZGK5LiA"}}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	httpSrv.ServeHTTP(w, r)
	require.Equal(t, http.StatusNotImplemented, w.Code)
}

func TestPushServiceGRPCAllowlistMetadataValidationAndTrailers(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	g := readyGate(t)
	svc := service.NewGatewayService(logger, &conf.Label{}, new(router.RouteTable), nil, nil, g)

	validReq := &pushv1.PushRequest{
		Body: &pushv1.PushBody{
			Mod:         service.PublicNoticeMod,
			Seq:         service.PublicNoticeSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte("公告一"),
		},
	}

	// 1. Unauthorized caller IP (even with forged forwarding headers) -> PermissionDenied + x-pantheon-rejected=1.
	psDenied, err := pushv1svc.NewPushServiceWithCallers(logger, svc, g, []netip.Addr{netip.MustParseAddr("10.20.30.40")})
	require.NoError(t, err)
	deniedClient := startLoopbackPushGRPC(t, psDenied, g)
	var tr metadata.MD
	callCtx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs(
		pushv1svc.MetadataColor, "blue",
		pushv1svc.MetadataSID, "1",
		"x-forwarded-for", "10.20.30.40",
		"x-real-ip", "10.20.30.40",
	))
	resp, err := deniedClient.Push(callCtx, validReq, grpc.Trailer(&tr))
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Nil(t, resp)
	require.Equal(t, []string{"1"}, tr.Get(pushv1svc.TrailerRejected))

	// 2. Authorized loopback caller: validate metadata & body rejections, empty, and drain.
	psAllowed, err := pushv1svc.NewPushServiceWithCallers(logger, svc, g, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
	require.NoError(t, err)
	client := startLoopbackPushGRPC(t, psAllowed, g)

	badMD := []metadata.MD{
		metadata.Pairs(),
		metadata.Pairs(pushv1svc.MetadataColor, "blue"),
		metadata.Pairs(pushv1svc.MetadataSID, "1"),
		metadata.Pairs(pushv1svc.MetadataColor, "blue", pushv1svc.MetadataColor, "green", pushv1svc.MetadataSID, "1"),
		metadata.Pairs(pushv1svc.MetadataColor, "blue", pushv1svc.MetadataSID, "1", pushv1svc.MetadataSID, "2"),
		metadata.Pairs(pushv1svc.MetadataColor, "Blue", pushv1svc.MetadataSID, "1"),
		metadata.Pairs(pushv1svc.MetadataColor, "blue", pushv1svc.MetadataSID, "0"),
		metadata.Pairs(pushv1svc.MetadataColor, "blue", pushv1svc.MetadataSID, "01"),
	}
	for _, md := range badMD {
		tr = nil
		resp, err := client.Push(metadata.NewOutgoingContext(t.Context(), md), validReq, grpc.Trailer(&tr))
		require.Equal(t, codes.InvalidArgument, status.Code(err), md)
		require.Nil(t, resp)
		require.Equal(t, []string{"1"}, tr.Get(pushv1svc.TrailerRejected), md)
	}

	okCtx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs(
		pushv1svc.MetadataColor, "blue",
		pushv1svc.MetadataSID, "1",
	))
	badReqs := []*pushv1.PushRequest{
		{},
		{Body: &pushv1.PushBody{Mod: 1, Seq: 1, Data: []byte("hi")}},
		{Body: &pushv1.PushBody{Mod: 7, Seq: 2, Data: []byte("hi")}},
		{Body: &pushv1.PushBody{Mod: 7, Seq: 1, Obj: 17, Data: []byte("hi")}},
		{Body: &pushv1.PushBody{Mod: 7, Seq: 1, DataVersion: 1, Data: []byte("hi")}},
		{Body: &pushv1.PushBody{Mod: 7, Seq: 1, Data: nil}},
		{Body: &pushv1.PushBody{Mod: 7, Seq: 1, Data: []byte("a\nb")}},
		{Body: &pushv1.PushBody{Mod: 7, Seq: 1, Data: []byte{0xff}}},
		{Body: &pushv1.PushBody{Mod: 7, Seq: 1, Data: []byte(strings.Repeat("x", 1025))}},
	}
	for _, bad := range badReqs {
		tr = nil
		resp, err := client.Push(okCtx, bad, grpc.Trailer(&tr))
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Nil(t, resp)
		require.Equal(t, []string{"1"}, tr.Get(pushv1svc.TrailerRejected))
	}

	// 3. Zero matching sessions -> RPC OK, pushed=false, queued=0, failed=0 (empty).
	tr = nil
	resp, err = client.Push(okCtx, validReq, grpc.Trailer(&tr))
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.False(t, resp.Pushed)
	require.Equal(t, []string{"0"}, tr.Get(pushv1svc.TrailerQueued))
	require.Equal(t, []string{"0"}, tr.Get(pushv1svc.TrailerFailed))
	require.Empty(t, tr.Get(pushv1svc.TrailerRejected))

	// 4. Draining gateway -> Unavailable, no x-pantheon-rejected trailer.
	_, err = g.Drain(g.ID())
	require.NoError(t, err)
	tr = nil
	resp, err = client.Push(okCtx, validReq, grpc.Trailer(&tr))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, resp)
	require.Empty(t, tr.Get(pushv1svc.TrailerRejected))
}
