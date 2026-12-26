package room

import (
	"context"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	intrav1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

func TestMain(m *testing.M) {
	profile.Init("janus.gate.service", "dev", "blue", 1, "test", "gateway")
	os.Exit(m.Run())
}

type roomDiscovery struct {
	registry.Discovery
	listeners map[string]*bufconn.Listener
	instances []*registry.ServiceInstance
	updates   <-chan []*registry.ServiceInstance
}

func (d roomDiscovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	if name != serviceName {
		return nil, context.Canceled
	}
	return &roomWatcher{ctx: ctx, instances: d.instances, updates: d.updates}, nil
}

type roomWatcher struct {
	ctx       context.Context
	instances []*registry.ServiceInstance
	updates   <-chan []*registry.ServiceInstance
}

func (w *roomWatcher) Next() ([]*registry.ServiceInstance, error) {
	if w.instances == nil {
		select {
		case update := <-w.updates:
			return update, nil
		case <-w.ctx.Done():
			return nil, w.ctx.Err()
		}
	}
	first := w.instances
	w.instances = nil
	return first, nil
}

func (*roomWatcher) Stop() error { return nil }

type roomNode struct {
	intrav1.UnimplementedTunnelServiceServer
	id int64
}

func (n roomNode) Tunnel(stream intrav1.TunnelService_TunnelServer) error {
	if err := stream.Send(&intrav1.TunnelResponse{Obj: n.id}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func testDiscovery(t *testing.T) roomDiscovery {
	t.Helper()
	return discoveryWith(t, func(id int64) intrav1.TunnelServiceServer { return roomNode{id: id} })
}

func discoveryWith(t *testing.T, server func(int64) intrav1.TunnelServiceServer) roomDiscovery {
	t.Helper()
	var d roomDiscovery
	if os.Getenv("JANUS_TEST_TCP") != "1" {
		d.listeners = make(map[string]*bufconn.Listener)
	}
	for i, color := range []string{"blue", "blue", "green"} {
		var l net.Listener
		var addr string
		if d.listeners != nil {
			addr = "127.0.0.1:" + strconv.Itoa(21000+i)
			b := bufconn.Listen(1 << 20)
			d.listeners[addr] = b
			l = b
		} else {
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			l = listener
			addr = l.Addr().String()
		}
		s := grpc.NewServer()
		intrav1.RegisterTunnelServiceServer(s, server(int64(i+1)))
		go func() {
			if err := s.Serve(l); err != nil {
				t.Errorf("serve: %v", err)
			}
		}()
		t.Cleanup(s.Stop)
		d.instances = append(d.instances, &registry.ServiceInstance{
			Name: serviceName, Endpoints: []string{"grpc://" + addr},
			Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: color, "pantheon.boot": "node-" + strconv.Itoa(i), "pantheon.shard": strconv.Itoa(i % 2), "pantheon.shards": "2"},
		})
	}
	return d
}

func dialGateway(t *testing.T, d roomDiscovery) intrav1.TunnelServiceClient {
	t.Helper()
	return NewClient(dialGatewayConn(t, d))
}

func dialGatewayConn(t *testing.T, d roomDiscovery, opts ...grpc.DialOption) *Conn {
	t.Helper()
	if d.listeners != nil {
		opts = append(opts, grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			l, ok := d.listeners[addr]
			if !ok {
				return nil, net.ErrClosed
			}
			return l.DialContext(ctx)
		}))
	}
	conn, err := dial(d, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.ClientConnInterface.(*grpc.ClientConn).Close(); err != nil {
			t.Error(err)
		}
	})
	return conn
}

func reachNode(t *testing.T, client intrav1.TunnelServiceClient, color, oid, uid string, want int64) intrav1.TunnelService_TunnelClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	call := metadata.AppendToOutgoingContext(ctx, xcontext.CtxOID, oid, xcontext.CtxUID, uid, xcontext.CtxColor, color)
	for {
		stream, err := client.Tunnel(call)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatalf("oid=%s color=%s: %v", oid, color, err)
			}
			time.Sleep(time.Millisecond)
			continue // Not all subchannels become ready at once.
		}
		reply, err := stream.Recv()
		if err != nil || reply.GetObj() != want {
			t.Fatalf("oid=%s color=%s: got %v, %v, want node %d", oid, color, reply, err, want)
		}
		return stream
	}
}

func rejectRoute(t *testing.T, client intrav1.TunnelServiceClient, pairs ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := client.Tunnel(metadata.AppendToOutgoingContext(ctx, pairs...)); err == nil || ctx.Err() != nil {
		t.Fatalf("expected immediate rejection for %v, got %v", pairs, err)
	}
}

func TestRoomDiscoveryByColorWithoutMaster(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	d := testDiscovery(t)
	a := dialGateway(t, d)
	d.instances = slices.Clone(d.instances)
	slices.Reverse(d.instances)
	b := dialGateway(t, d)
	for _, client := range []intrav1.TunnelServiceClient{a, b} {
		for _, uid := range []string{"17", "82", "91"} {
			reachNode(t, client, "blue", "42", uid, 1)
			reachNode(t, client, "green", "42", uid, 3)
			reachNode(t, client, "blue", "43", uid, 2)
		}
		for _, oid := range []string{"0", "-1", "bad"} {
			rejectRoute(t, client, xcontext.CtxColor, "blue", xcontext.CtxOID, oid)
		}
		rejectRoute(t, client, xcontext.CtxColor, "blue", xcontext.CtxOID, "42", xcontext.CtxOID, "43")
		rejectRoute(t, client, xcontext.CtxColor, "blue", xcontext.CtxColor, "green", xcontext.CtxOID, "42")
		reachNode(t, client, "green", "43", "17", 3)
		rejectRoute(t, client, xcontext.CtxColor, "red", xcontext.CtxOID, "42")
	}
}

func TestRoomRejectsAmbiguousDiscovery(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	d := testDiscovery(t)
	for _, md := range []map[string]string{
		{profile.ColorKey: "blue", "pantheon.shard": "0", "pantheon.shards": "2"},
		{profile.ColorKey: "blue", "pantheon.shard": "1", "pantheon.shards": "3"},
		{profile.ColorKey: "blue", "pantheon.shard": "2", "pantheon.shards": "2"},
		{profile.ColorKey: "blue", "pantheon.shard": "x", "pantheon.shards": "2"},
		{profile.ColorKey: "blue"},
	} {
		md[profile.ProfileKey] = "dev"
		extra := &registry.ServiceInstance{Name: serviceName, Endpoints: d.instances[0].Endpoints, Metadata: md}
		client := dialGateway(t, roomDiscovery{instances: []*registry.ServiceInstance{d.instances[2], extra}, listeners: d.listeners})
		reachNode(t, client, "green", "42", "42", 3)
		rejectRoute(t, client, xcontext.CtxColor, "blue", xcontext.CtxOID, "42")

		// Without a boot no shard hint is sufficient. With a boot, even
		// missing or mismatched shard metadata can be used as a fallback.
		candidate := *extra
		candidate.Metadata = maps.Clone(md)
		candidate.Metadata["pantheon.boot"] = "candidate"
		fallback := dialGateway(t, roomDiscovery{instances: []*registry.ServiceInstance{d.instances[2], &candidate}, listeners: d.listeners})
		reachNode(t, fallback, "blue", "42", "17", 1)
	}
}

func TestRoomInvalidatesOldStreams(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	d := testDiscovery(t)
	updates := make(chan []*registry.ServiceInstance, 2)
	d.updates = updates
	client := dialGateway(t, d)
	old := reachNode(t, client, "blue", "42", "17", 1)
	green := reachNode(t, client, "green", "42", "17", 3)
	updates <- append(slices.Clone(d.instances), d.instances[0])
	waitClosed(t, old)
	reachNode(t, client, "blue", "42", "17", 2)
	if green.Context().Err() != nil {
		t.Fatal("unrelated color was disconnected")
	}
	updates <- []*registry.ServiceInstance{}
	waitClosed(t, green)
	rejectRoute(t, client, xcontext.CtxColor, "green", xcontext.CtxOID, "42")
}

func waitClosed(t *testing.T, stream intrav1.TunnelService_TunnelClient) {
	t.Helper()
	start := time.Now()
	if _, err := stream.Recv(); err == nil || time.Since(start) > time.Second {
		t.Fatalf("stale stream not revoked: %v", err)
	}
}

func TestInvalidShardConfig(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "")
	for _, value := range []string{"", "0", "-1", "1x", "9223372036854775808"} {
		t.Setenv("PANTHEON_SHARDS", value)
		if conn, err := NewConn(roomDiscovery{}); err == nil {
			if err := conn.ClientConnInterface.(*grpc.ClientConn).Close(); err != nil {
				t.Error(err)
			}
			t.Fatalf("accepted PANTHEON_SHARDS=%q", value)
		}
	}
}

func TestRoomRejectsOtherEnvironment(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	d := testDiscovery(t)
	d.instances[0].Metadata[profile.ProfileKey] = "prod"
	client := dialGateway(t, d)
	reachNode(t, client, "blue", "43", "17", 2)
	reachNode(t, client, "blue", "42", "17", 2)
}

func TestRoomResumesDiscoveryAfterIdle(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	d := testDiscovery(t)
	updates := make(chan []*registry.ServiceInstance, 1)
	updates <- d.instances
	next := *d.instances[1]
	next.Metadata = d.instances[0].Metadata
	d.instances, d.updates = nil, updates
	conn := dialGatewayConn(t, d, grpc.WithIdleTimeout(100*time.Millisecond))
	cc := conn.ClientConnInterface.(*grpc.ClientConn)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, want := range []connectivity.State{connectivity.Ready, connectivity.Idle} {
		for state := cc.GetState(); state != want; state = cc.GetState() {
			if !cc.WaitForStateChange(ctx, state) {
				t.Fatalf("waiting for %v, got %v", want, state)
			}
		}
	}

	client := NewClient(conn)
	rejectRoute(t, client, xcontext.CtxColor, "blue", xcontext.CtxOID, "42")
	if !cc.WaitForStateChange(ctx, connectivity.Idle) {
		t.Fatal("room request left discovery idle")
	}
	updates <- []*registry.ServiceInstance{&next}
	reachNode(t, client, "blue", "42", "17", 2)
}

func TestSameAddressNewBootRevokesOldStream(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	d := testDiscovery(t)
	updates := make(chan []*registry.ServiceInstance, 1)
	d.updates = updates
	client := dialGateway(t, d)
	old := reachNode(t, client, "blue", "42", "17", 1)
	restarted := *d.instances[0]
	restarted.Metadata = maps.Clone(restarted.Metadata)
	restarted.Metadata["pantheon.boot"] = "restarted"
	updates <- []*registry.ServiceInstance{&restarted, d.instances[1]}
	waitClosed(t, old)
	reachNode(t, client, "blue", "42", "17", 1)
}

func TestAmbiguousBootAndEndpoint(t *testing.T) {
	t.Setenv("PANTHEON_SHARDS", "2")
	d := testDiscovery(t)
	for _, duplicateBoot := range []bool{true, false} {
		extra := *d.instances[1]
		extra.Metadata = maps.Clone(extra.Metadata)
		if duplicateBoot {
			extra.Metadata["pantheon.boot"] = d.instances[0].Metadata["pantheon.boot"]
		} else {
			extra.Endpoints = d.instances[0].Endpoints
		}
		client := dialGateway(t, roomDiscovery{instances: []*registry.ServiceInstance{d.instances[0], &extra, d.instances[2]}, listeners: d.listeners})
		reachNode(t, client, "green", "42", "17", 3)
		rejectRoute(t, client, xcontext.CtxColor, "blue", xcontext.CtxOID, "42")
	}
}
