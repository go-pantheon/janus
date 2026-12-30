package routing

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	playerpb "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type sidTestDiscovery struct {
	registry.Discovery
	instances []*registry.ServiceInstance
	updates   <-chan []*registry.ServiceInstance
}

func (d sidTestDiscovery) Watch(ctx context.Context, _ string) (registry.Watcher, error) {
	return &sidTestWatcher{ctx: ctx, first: d.instances, updates: d.updates}, nil
}

type sidTestWatcher struct {
	ctx     context.Context
	first   []*registry.ServiceInstance
	updates <-chan []*registry.ServiceInstance
}

func (w *sidTestWatcher) Next() ([]*registry.ServiceInstance, error) {
	if w.first != nil {
		out := w.first
		w.first = nil
		return out, nil
	}
	if w.updates == nil {
		<-w.ctx.Done()
		return nil, w.ctx.Err()
	}
	select {
	case next := <-w.updates:
		return next, nil
	case <-w.ctx.Done():
		return nil, w.ctx.Err()
	}
}

func (*sidTestWatcher) Stop() error { return nil }

type sidPlayerServer struct {
	playerpb.UnimplementedTunnelServiceServer
	playerpb.UnimplementedCrossServerProfileServiceServer
	boot   string
	sid    int64
	lastMD chan metadata.MD
}

func (s *sidPlayerServer) Tunnel(stream playerpb.TunnelService_TunnelServer) error {
	if err := stream.Send(&playerpb.TunnelResponse{Obj: s.sid, Data: []byte(s.boot)}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func (s *sidPlayerServer) ReadCrossServerSelfProfile(ctx context.Context, req *playerpb.ReadCrossServerSelfProfileRequest) (*playerpb.ReadCrossServerSelfProfileResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if s.lastMD != nil {
		select {
		case s.lastMD <- md.Copy():
		default:
		}
	}
	return &playerpb.ReadCrossServerSelfProfileResponse{
		Sid:  s.sid,
		Name: s.boot + ":" + req.String(),
	}, nil
}

func startSIDBufServer(t *testing.T, listeners map[string]*bufconn.Listener, addr, boot string, sid int64) *sidPlayerServer {
	t.Helper()
	l := bufconn.Listen(1 << 20)
	listeners[addr] = l
	srv := &sidPlayerServer{boot: boot, sid: sid, lastMD: make(chan metadata.MD, 4)}
	gs := grpc.NewServer()
	playerpb.RegisterTunnelServiceServer(gs, srv)
	playerpb.RegisterCrossServerProfileServiceServer(gs, srv)
	go func() {
		if err := gs.Serve(l); err != nil {
			t.Errorf("serve %s: %v", boot, err)
		}
	}()
	t.Cleanup(gs.Stop)
	return srv
}

func TestDiscoverySIDParsingAndIllegalDiscard(t *testing.T) {
	t.Parallel()

	badSIDs := []string{"", "0", "-1", "+1", "01", " 7", "7 ", "abc", "9223372036854775808"}
	instances := make([]*registry.ServiceInstance, 0, 4+len(badSIDs))
	instances = append(instances,
		&registry.ServiceInstance{
			ID: "b1", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:21101"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", bootKey: "boot-s1", SIDMetadataKey: "1"},
		},
		&registry.ServiceInstance{
			ID: "blegacy", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:21102"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", bootKey: "boot-legacy"},
		},
		&registry.ServiceInstance{
			ID: "b7", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:21103"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", bootKey: "boot-s7", SIDMetadataKey: "7"},
		},
		&registry.ServiceInstance{
			ID: "bgreen", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:21104"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "green", bootKey: "boot-green", SIDMetadataKey: "1"},
		},
	)
	for i, badSID := range badSIDs {
		instances = append(instances, &registry.ServiceInstance{
			ID: "bad-" + badSID, Name: "roma.player.service",
			Endpoints: []string{"grpc://127.0.0.1:" + string(rune('a'+i))},
			Metadata: map[string]string{
				profile.ProfileKey: "dev",
				profile.ColorKey:   "blue",
				bootKey:            "boot-bad-" + badSID,
				SIDMetadataKey:     badSID,
			},
		})
	}

	d := &discovery{
		Discovery: sidTestDiscovery{instances: instances},
		service:   "roma.player.service",
		env:       "dev",
	}
	w, err := d.Watch(t.Context(), "roma.player.service")
	require.NoError(t, err)
	local, err := w.Next()
	require.NoError(t, err)
	require.Len(t, local, 4)

	require.Len(t, d.nodes, 4)
	require.Equal(t, int64(1), d.nodes["boot-s1"].sid)
	require.Equal(t, int64(1), d.nodes["boot-legacy"].sid)
	require.Equal(t, int64(7), d.nodes["boot-s7"].sid)
	require.Equal(t, int64(1), d.nodes["boot-green"].sid)

	// SID-scoped lookups keep SID 1 (including absent-SID legacy) isolated from SID 7.
	require.Len(t, d.byColorSID[colorSIDKey{"blue", 1}], 2)
	require.Len(t, d.byColorSID[colorSIDKey{"blue", 7}], 1)
	require.Len(t, d.byColor["blue"], 3)

	// Same boot changing SID revokes the old discovery context.
	oldCtx := d.nodes["boot-s7"].ctx
	require.NoError(t, oldCtx.Err())
	d.replace(map[string]*node{
		"boot-s7": {id: "b7", address: "127.0.0.1:21103", color: "blue", boot: "boot-s7", sid: 8},
	})
	require.ErrorIs(t, oldCtx.Err(), context.Canceled)
	require.NoError(t, d.nodes["boot-s7"].ctx.Err())
}

func TestMain(m *testing.M) {
	profile.Init("janus.gate.interface", "dev", "blue", 1, "test", "gate-a")
	os.Exit(m.Run())
}

func TestStreamSIDIsolationGuildCrossSIDAndUnaryTargetSID(t *testing.T) {
	t.Parallel()

	listeners := make(map[string]*bufconn.Listener)
	srv1 := startSIDBufServer(t, listeners, "127.0.0.1:22001", "boot-s1", 1)
	srv7 := startSIDBufServer(t, listeners, "127.0.0.1:22007", "boot-s7", 7)
	_ = startSIDBufServer(t, listeners, "127.0.0.1:22008", "boot-bad", 99)
	_ = startSIDBufServer(t, listeners, "127.0.0.1:22009", "boot-green", 7)

	instances := []*registry.ServiceInstance{
		{
			ID: "s1", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:22001"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", bootKey: "boot-s1", SIDMetadataKey: "1"},
		},
		{
			ID: "s7", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:22007"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", bootKey: "boot-s7", SIDMetadataKey: "7"},
		},
		{
			ID: "sbad", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:22008"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", bootKey: "boot-bad", SIDMetadataKey: "01"},
		},
		{
			ID: "sgreen", Name: "roma.player.service", Endpoints: []string{"grpc://127.0.0.1:22009"},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "green", bootKey: "boot-green", SIDMetadataKey: "7"},
		},
	}

	g, withdraw := probe.NewLoopbackGateWithBoots([]string{"boot-s1", "boot-s7"}, nil, time.Now().Add(10*time.Second))
	defer withdraw()

	dialOpt := grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		l, ok := listeners[addr]
		if !ok {
			return nil, net.ErrClosed
		}
		return l.DialContext(ctx)
	})
	conn, err := Dial(sidTestDiscovery{instances: instances}, "roma.player.service", 0, g, dialOpt)
	require.NoError(t, err)
	cc := conn.ClientConnInterface.(*grpc.ClientConn)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	// Wait until discovery watcher has populated the initial snapshot and subchannels are ready.
	cc.Connect()
	readyCtx, cancelReady := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelReady()
	for state := cc.GetState(); state != connectivity.Ready; state = cc.GetState() {
		require.True(t, cc.WaitForStateChange(readyCtx, state), "waiting for Ready, got %v", state)
	}

	tunnelCli := playerpb.NewTunnelServiceClient(cc)
	profileCli := playerpb.NewCrossServerProfileServiceClient(cc)

	openStream := func(ctx context.Context, attempt *Attempt) (string, error) {
		var (
			gotBoot string
			lastErr error
		)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			stream, err := tunnelCli.Tunnel(attempt.Context(ctx))
			if err != nil {
				lastErr = err
				if status.Code(err) == codes.InvalidArgument || errors.Is(err, admission.ErrClosed) {
					return "", err
				}
				time.Sleep(5 * time.Millisecond)
				continue
			}
			resp, err := stream.Recv()
			if err != nil {
				return "", err
			}
			gotBoot = string(resp.Data)
			return gotBoot, nil
		}
		return "", lastErr
	}

	// 1. Stream routing strictly isolates SID 1 and SID 7.
	ctx1 := metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxOID, "17", xcontext.CtxUID, "17", xcontext.CtxColor, "blue", xcontext.CtxSID, "1")
	a1 := &Attempt{Gate: g}
	gotBoot, err := openStream(ctx1, a1)
	require.NoError(t, err)
	require.Equal(t, "boot-s1", gotBoot)
	require.Equal(t, "boot-s1", a1.Selected)

	ctx7 := metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxOID, "17", xcontext.CtxUID, "17", xcontext.CtxColor, "blue", xcontext.CtxSID, "7")
	a7 := &Attempt{Gate: g}
	gotBoot, err = openStream(ctx7, a7)
	require.NoError(t, err)
	require.Equal(t, "boot-s7", gotBoot)
	require.Equal(t, "boot-s7", a7.Selected)

	// Preferred boot from another SID is ignored; redirect to another SID is rejected.
	prefCross := &Attempt{Gate: g, Preferred: "boot-s7"}
	gotBoot, err = openStream(ctx1, prefCross)
	require.NoError(t, err)
	require.Equal(t, "boot-s1", gotBoot)

	redirCross := &Attempt{Gate: g, Redirect: "boot-s7"}
	_, err = tunnelCli.Tunnel(redirCross.Context(ctx1))
	require.ErrorIs(t, err, admission.ErrClosed)

	// Invalid / multi-value CtxSID is rejected with InvalidArgument.
	for _, bad := range [][]string{{"0"}, {"-1"}, {"01"}, {"1", "7"}} {
		badMD := metadata.Pairs(xcontext.CtxOID, "17", xcontext.CtxColor, "blue")
		badMD[xcontext.CtxSID] = bad
		_, err = tunnelCli.Tunnel((&Attempt{Gate: g}).Context(metadata.NewOutgoingContext(t.Context(), badMD)))
		require.Equal(t, codes.InvalidArgument, status.Code(err), "bad=%v", bad)
	}

	// 2. Guild CrossServerSID allows same-color cross-SID redirect/preferred, but never cross-color or illegal SID.
	guildCross := &Attempt{Gate: g, Redirect: "boot-s7", CrossServerSID: true}
	gotBoot, err = openStream(ctx1, guildCross)
	require.NoError(t, err)
	require.Equal(t, "boot-s7", gotBoot)

	guildGreen := &Attempt{Gate: g, Redirect: "boot-green", CrossServerSID: true}
	_, err = tunnelCli.Tunnel(guildGreen.Context(ctx1))
	require.ErrorIs(t, err, admission.ErrClosed)

	guildBad := &Attempt{Gate: g, Redirect: "boot-bad", CrossServerSID: true}
	_, err = tunnelCli.Tunnel(guildBad.Context(ctx1))
	require.ErrorIs(t, err, admission.ErrClosed)

	// 3. Unary routing separates TargetSID (7) from source CtxSID ("1").
	unaryMD := metadata.Pairs(
		xcontext.CtxStatus, "1",
		xcontext.CtxUID, "1114368",
		xcontext.CtxOID, "1114368",
		xcontext.CtxSID, "1",
		xcontext.CtxColor, "blue",
	)
	ua := &UnaryAttempt{Gate: g, TargetSID: 7}
	unaryCtx := metadata.NewOutgoingContext(ua.Context(t.Context()), unaryMD)
	resp, err := profileCli.ReadCrossServerSelfProfile(unaryCtx, &playerpb.ReadCrossServerSelfProfileRequest{TargetSid: 7})
	require.NoError(t, err)
	require.Equal(t, int64(7), resp.Sid)
	require.Equal(t, "boot-s7", ua.Selected)

	select {
	case gotMD := <-srv7.lastMD:
		require.Equal(t, []string{"1"}, gotMD.Get(xcontext.CtxSID), "source CtxSID must remain 1")
		require.Equal(t, []string{"1114368"}, gotMD.Get(xcontext.CtxUID))
		require.Equal(t, []string{"1114368"}, gotMD.Get(xcontext.CtxOID))
		require.Equal(t, []string{"1"}, gotMD.Get(xcontext.CtxStatus))
		require.Equal(t, []string{"blue"}, gotMD.Get(xcontext.CtxColor))
	case <-time.After(time.Second):
		t.Fatal("target server 7 did not receive unary RPC")
	}
	require.Empty(t, srv1.lastMD, "source server 1 must not receive target-7 unary RPC")

	// Missing target SID (99) fails Unavailable with no fallback to SID 1.
	uaMissing := &UnaryAttempt{Gate: g, TargetSID: 99}
	_, err = profileCli.ReadCrossServerSelfProfile(metadata.NewOutgoingContext(uaMissing.Context(t.Context()), unaryMD), &playerpb.ReadCrossServerSelfProfileRequest{TargetSid: 99})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Empty(t, srv1.lastMD)

	// Negative TargetSID returns InvalidArgument.
	uaNeg := &UnaryAttempt{Gate: g, TargetSID: -7}
	_, err = profileCli.ReadCrossServerSelfProfile(metadata.NewOutgoingContext(uaNeg.Context(t.Context()), unaryMD), &playerpb.ReadCrossServerSelfProfileRequest{TargetSid: -7})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Wrong Gate returns admission.ErrClosed.
	uaWrongGate := &UnaryAttempt{Gate: admission.New(), TargetSID: 7}
	_, err = profileCli.ReadCrossServerSelfProfile(metadata.NewOutgoingContext(uaWrongGate.Context(t.Context()), unaryMD), &playerpb.ReadCrossServerSelfProfileRequest{TargetSid: 7})
	require.ErrorIs(t, err, admission.ErrClosed)
}
