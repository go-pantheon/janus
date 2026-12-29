//go:build janus_loopback

package routing_test

import (
	"context"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client"
	"github.com/go-pantheon/janus/app/gate/internal/client/player"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/room"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	tunnel "github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/room"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	playerpb "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roompb "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	etcd "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Only the discovery snapshot and successful challenge transactions are local
// fixtures. The probe, both gateway clients and the gRPC streams are real.
type replicas map[string]string

func (r replicas) GetService(_ context.Context, service string) ([]*registry.ServiceInstance, error) {
	instances := make([]*registry.ServiceInstance, 0, len(r))
	for boot, addr := range r {
		instances = append(instances, &registry.ServiceInstance{
			Name: service, ID: boot, Endpoints: []string{"grpc://" + addr},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", "pantheon.boot": boot},
		})
	}
	return instances, nil
}

func (r replicas) Watch(ctx context.Context, service string) (registry.Watcher, error) {
	first, err := r.GetService(ctx, service)
	return &snapshot{ctx, first}, err
}

type snapshot struct {
	ctx   context.Context
	first []*registry.ServiceInstance
}

func (w *snapshot) Next() ([]*registry.ServiceInstance, error) {
	if w.first == nil {
		<-w.ctx.Done()
		return nil, w.ctx.Err()
	}
	first := w.first
	w.first = nil
	return first, nil
}

func (*snapshot) Stop() error { return nil }

type votes struct {
	pb.KVClient
	etcd.Lease
}

func (votes) Grant(context.Context, int64) (*etcd.LeaseGrantResponse, error) {
	return &etcd.LeaseGrantResponse{ResponseHeader: &pb.ResponseHeader{}, ID: 1}, nil
}

func (votes) Range(_ context.Context, req *pb.RangeRequest, _ ...grpc.CallOption) (*pb.RangeResponse, error) {
	out := &pb.RangeResponse{Header: &pb.ResponseHeader{}}
	for _, boot := range []string{"a", "b"} {
		out.Kvs = append(out.Kvs, &mvccpb.KeyValue{Key: []byte(string(req.Key) + boot), Value: []byte("round"), Lease: 2})
	}
	return out, nil
}

func (votes) Put(context.Context, *pb.PutRequest, ...grpc.CallOption) (*pb.PutResponse, error) {
	return &pb.PutResponse{}, nil
}

func (votes) Txn(context.Context, *pb.TxnRequest, ...grpc.CallOption) (*pb.TxnResponse, error) {
	return &pb.TxnResponse{Succeeded: true}, nil
}

func serveBoot(t *testing.T, boot string, switched *atomic.Bool) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer(grpc.StreamInterceptor(func(_ any, stream grpc.ServerStream, info *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		isPlayer := info.FullMethod == playerpb.TunnelService_Tunnel_FullMethodName
		// The two services grant opposite boots. Switching does not change discovery.
		roomBoot, playerBoot := "b", "a"
		if switched.Load() {
			roomBoot, playerBoot = playerBoot, roomBoot
		}
		if len(metadata.ValueFromIncomingContext(stream.Context(), "pantheon-probe")) != 0 {
			value := "closed"
			if isPlayer && boot == playerBoot || !isPlayer && boot == roomBoot {
				value = boot
			}
			stream.SetTrailer(metadata.Pairs("pantheon-admission", value))
		}
		if isPlayer {
			var in playerpb.TunnelRequest
			if err := stream.RecvMsg(&in); err != nil {
				return err
			}
			return stream.SendMsg(&playerpb.TunnelResponse{Data: []byte(boot + "/" + string(in.Data))})
		}
		var in roompb.TunnelRequest
		if err := stream.RecvMsg(&in); err != nil {
			return err
		}
		if in.GetEnvelope().GetBind() {
			switch seq.RoomSeq(in.Seq) {
			case seq.RoomSeq_RoomDetail:
				in.Envelope.RedirectBoot = "a"
			case seq.RoomSeq_CreateRoom:
				in.Envelope.BootId, in.Envelope.Epoch, in.Envelope.ActivationId = boot, 1, "active"
			}
			if err := stream.SendMsg(&roompb.TunnelResponse{Obj: in.Obj, Envelope: in.Envelope}); err != nil {
				return err
			}
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		return stream.SendMsg(&roompb.TunnelResponse{Data: []byte(boot + "/" + string(in.Data))})
	}))
	roompb.RegisterTunnelServiceServer(s, roompb.UnimplementedTunnelServiceServer{})
	playerpb.RegisterTunnelServiceServer(s, playerpb.UnimplementedTunnelServiceServer{})
	t.Cleanup(s.Stop)
	go func() {
		if err := s.Serve(l); err != nil {
			t.Error(err)
		}
	}()
	return l.Addr().String()
}

func checkRoomBinds(t *testing.T, rc *room.Conn, g *admission.Gate) {
	t.Helper()
	ctx := metadata.AppendToOutgoingContext(t.Context(), xcontext.CtxOID, "1", xcontext.CtxColor, "blue")
	link, err := tunnel.NewTunnel(ctx, 1, room.NewClient(rc), xnet.NewSession(17, "blue", 0), slog.Default(), &base.Routes{Admission: g})
	require.NoError(t, err)
	p := &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Obj: 1}
	rejected, ok := link.PacketToTunnelMsg(p).(*base.Rejected)
	require.True(t, ok)
	require.ErrorIs(t, rejected.Err, admission.ErrClosed)
	// The same link can still bind a list without an ownership token.
	p.Seq = int32(seq.RoomSeq_RoomList)
	list, ok := link.PacketToTunnelMsg(p).(*roompb.TunnelRequest)
	require.True(t, ok)
	require.Empty(t, list.Envelope.BootId)
	require.NoError(t, link.OnStop(ctx, nil))

	// A confirmed owner must publish through Gate.Commit without re-entering it.
	link, err = tunnel.NewTunnel(ctx, 1, room.NewClient(rc), xnet.NewSession(18, "blue", 0), slog.Default(), &base.Routes{Admission: g})
	require.NoError(t, err)
	p.Seq = int32(seq.RoomSeq_CreateRoom)
	create, ok := link.PacketToTunnelMsg(p).(*roompb.TunnelRequest)
	require.True(t, ok)
	require.Equal(t, "b", create.Envelope.BootId)
	require.NoError(t, link.OnStop(ctx, nil))
}

func TestGatewaySelectsOnlyAdmittingBoot(t *testing.T) {
	t.Parallel()
	profile.Init("janus.gate.interface", "dev", "blue", 1, "test", "gateway")
	var switched atomic.Bool
	d := replicas{"a": serveBoot(t, "a", &switched), "b": serveBoot(t, "b", &switched)}
	g := admission.New()
	c := etcd.NewCtxClient(t.Context())
	c.KV, c.Lease = etcd.NewKVFromKVClient(votes{}, c), votes{}
	t.Cleanup(probe.Start(c, d, g))
	rc, closeRoom, err := client.OpenRoom(d, g)
	require.NoError(t, err)
	t.Cleanup(closeRoom)
	pc, closePlayer, err := client.OpenPlayer(slog.Default(), nil, d, g)
	require.NoError(t, err)
	t.Cleanup(closePlayer)
	wait := func(roomBoot, playerBoot string) {
		t.Helper()
		require.Eventually(t, func() bool {
			return probe.Eligible(g, "roma.room.service", roomBoot) && probe.Eligible(g, "roma.player.service", playerBoot) &&
				!probe.Eligible(g, "roma.room.service", playerBoot) && !probe.Eligible(g, "roma.player.service", roomBoot)
		}, 4*time.Second, 10*time.Millisecond)
		g.Report(admission.Publication, true)
		g.Report(admission.Registration, true)
		require.True(t, g.Ready())
	}
	wait("b", "a")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, xcontext.CtxOID, "2", xcontext.CtxColor, "blue")
	attempt := &routing.Attempt{Preferred: "a"}
	var old roompb.TunnelService_TunnelClient
	require.Eventually(t, func() bool {
		old, err = room.NewClient(rc).Tunnel(attempt.Context(ctx))
		return err == nil
	}, time.Second, time.Millisecond)
	require.Equal(t, "b", attempt.Selected)
	original := attempt.Eligible
	attempt = &routing.Attempt{Preferred: "b"}
	require.Eventually(t, func() bool {
		_, err = player.NewClient(pc).Tunnel(attempt.Context(ctx))
		return err == nil
	}, time.Second, time.Millisecond)
	require.Equal(t, "a", attempt.Selected)
	blocked := &routing.Attempt{Redirect: "a"}
	_, err = room.NewClient(rc).Tunnel(blocked.Context(ctx))
	require.ErrorIs(t, err, admission.ErrClosed)
	_, err = room.NewClient(rc).Tunnel((&routing.Attempt{Gate: admission.New()}).Context(ctx))
	require.ErrorIs(t, err, admission.ErrClosed)
	checkRoomBinds(t, rc, g)
	switched.Store(true)
	wait("a", "b")
	require.False(t, original())
	require.NoError(t, old.Send(&roompb.TunnelRequest{Data: []byte("old")}))
	reply, err := old.Recv()
	require.NoError(t, err)
	require.Equal(t, "b/old", string(reply.Data))
	_, err = player.NewClient(pc).Tunnel((&routing.Attempt{Redirect: "a"}).Context(ctx))
	require.ErrorIs(t, err, admission.ErrClosed)
	_, err = room.NewClient(rc).Tunnel(blocked.Context(ctx))
	require.NoError(t, err)
	require.Equal(t, "a", blocked.Selected)
}
