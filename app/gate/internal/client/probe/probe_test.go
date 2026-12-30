package probe

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	playerpb "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestDiscoveredPeers(t *testing.T) {
	t.Parallel()
	entry := func(boot, addr, env, color, service string) *registry.ServiceInstance {
		return &registry.ServiceInstance{Name: service, Endpoints: []string{"http://example.org", "grpc://" + addr},
			Metadata: map[string]string{"pantheon.boot": boot, profile.ProfileKey: env, profile.ColorKey: color}}
	}
	a := entry("a", "localhost:1", "DEV", "red", player)
	b := entry("b", "localhost:2", "DEV", "red", player)
	candidates := []*registry.ServiceInstance{nil, a, b,
		entry("c", "localhost:3", "DEV", "blue", player),
		entry("d", "localhost:4", "DEV", "red", room),
		entry("e", "localhost:5", "PROD", "red", player),
		entry("../a", "localhost:6", "DEV", "red", player),
		entry("f", "", "DEV", "red", player)}
	got := peers(candidates, "DEV", "red", player)
	if len(got) != 2 || got["a"] != "localhost:1" || got["b"] != "localhost:2" {
		t.Fatalf("unexpected peers %v", got)
	}
	if got = peers([]*registry.ServiceInstance{a, b, entry("a", "localhost:2", "DEV", "red", player)}, "DEV", "red", player); len(got) != 0 {
		t.Fatalf("ambiguous peers %v", got)
	}
}

func TestReferenceRequired(t *testing.T) {
	t.Parallel()
	for _, other := range []outcome{unknown, failed, healthy} {
		for _, own := range []outcome{unknown, failed, healthy} {
			batch := []target{{boot: "a", result: own}, {boot: "b", result: other}}
			ref := witnessesBySID(batch)[batch[0].sid]
			got := batch[0].evidence(ref)
			want := ""
			if own == healthy {
				want = "a"
			} else if own == failed && other == healthy {
				want = "b"
			}
			if got != want {
				t.Fatalf("own %d other %d: got %q want %q", own, other, got, want)
			}
		}
	}
}

func TestCanceledSweepAbstains(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	batch := []target{{addr: "localhost:1"}}
	challenge(ctx, batch, player, "red", "DEV/roma.player.service/red/g1/12")
	if batch[0].result != unknown {
		t.Fatal("observer cancellation treated as failure")
	}
}

func BenchmarkDiscoveredPeers(b *testing.B) {
	list := make([]*registry.ServiceInstance, 32)
	for i := range list {
		list[i] = &registry.ServiceInstance{Name: player, Endpoints: []string{"grpc://127.0.0.1:" + strconv.Itoa(10000+i)},
			Metadata: map[string]string{"pantheon.boot": strconv.Itoa(i), profile.ProfileKey: "DEV", profile.ColorKey: "red"}}
	}
	b.ReportAllocs()
	for b.Loop() {
		if len(peers(list, "DEV", "red", player)) != len(list) {
			b.Fatal("missing peers")
		}
	}
}

type challengePlayer struct {
	playerpb.UnimplementedTunnelServiceServer
	reject atomic.Bool
}

func (s *challengePlayer) Tunnel(stream playerpb.TunnelService_TunnelServer) error {
	if s.reject.Load() {
		return status.Error(codes.Unavailable, "tunnel disabled")
	}
	in, err := stream.Recv()
	if err != nil {
		return err
	}
	md, _ := metadata.FromIncomingContext(stream.Context())
	if len(md.Get(xcontext.CtxUID))+len(md.Get(xcontext.CtxOID))+len(md.Get(xcontext.CtxSID)) != 0 ||
		len(md.Get("pantheon-probe")) != 1 || len(md.Get(xcontext.CtxStatus)) != 1 || md.Get(xcontext.CtxStatus)[0] != "1" ||
		len(md.Get(xcontext.CtxColor)) != 1 || md.Get(xcontext.CtxColor)[0] != "red" ||
		!proto.Equal(in, &playerpb.TunnelRequest{Data: in.Data}) {
		return status.Error(codes.InvalidArgument, "unexpected probe identity or business payload")
	}
	return stream.Send(&playerpb.TunnelResponse{Data: []byte("b/current")})
}

func TestChallengeBootAndNonce(t *testing.T) {
	t.Parallel()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if err := grpc.SetHeader(ctx, metadata.Pairs("pantheon-challenge", "current", "pantheon-boot", "b")); err != nil {
			return nil, err
		}
		return next(ctx, req)
	}))
	healthpb.RegisterHealthServer(s, health.NewServer())
	tunnel := &challengePlayer{}
	playerpb.RegisterTunnelServiceServer(s, tunnel)
	done := make(chan error, 1)
	go func() { done <- s.Serve(lis) }()
	defer func() {
		s.Stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	addr := "127.0.0.1:19100"
	batch := []target{
		{addr: addr, boot: "b", nonce: "current"},
		{addr: addr, boot: "b", nonce: "old"},
		{addr: addr, boot: "old", nonce: "current"},
	}
	dial := grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) })
	challenge(t.Context(), batch, player, "red", "DEV/roma.player.service/red/g1/12", dial)
	if batch[0].result != healthy || batch[1].result != unknown || batch[2].result != unknown {
		t.Fatalf("accepted stale boot or nonce: %+v", batch)
	}
	tunnel.reject.Store(true)
	challenge(t.Context(), batch[:1], player, "red", "DEV/roma.player.service/red/g1/12", dial)
	if batch[0].result != failed {
		t.Fatal("Health.Check masked rejected player Tunnel")
	}
}
