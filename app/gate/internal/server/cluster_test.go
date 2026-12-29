package server

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	etcd "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

type registryMember struct {
	pb.UnimplementedMaintenanceServer
	cluster uint64
	probes  atomic.Int32
}

func (m *registryMember) Status(context.Context, *pb.StatusRequest) (*pb.StatusResponse, error) {
	m.probes.Add(1)
	return &pb.StatusResponse{Header: &pb.ResponseHeader{ClusterId: m.cluster}}, nil
}

func clusterClient(t *testing.T, store *testRegistry, endpoints []string, members []*registryMember) *etcd.Client {
	t.Helper()
	listeners := make(map[string]*bufconn.Listener)
	for i, member := range members {
		l := bufconn.Listen(1 << 20)
		listeners[endpoints[i]] = l
		s := grpc.NewServer()
		pb.RegisterKVServer(s, store)
		pb.RegisterLeaseServer(s, store)
		pb.RegisterMaintenanceServer(s, member)
		t.Cleanup(s.Stop)
		go func() { _ = s.Serve(l) }()
	}
	c, err := registrationClient(etcd.Config{Endpoints: endpoints, DialTimeout: time.Second, DialOptions: []grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			l := listeners[addr]
			if l == nil {
				return nil, net.ErrClosed
			}
			return l.DialContext(ctx)
		}),
	}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return c
}

func TestConfiguredRegistryCluster(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"none", "mixed", "grant cluster", "changed"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			g := admission.New()
			si := gateInstance(g.ID(), "gate-a")
			si.Metadata["profile"] = "STAGING"
			si.Metadata["color"] = "blue"
			eps := []string{"etcd-a:2379", "etcd-b:2379"}
			label := &conf.Label{Service: si.Name, Version: si.Version, Node: "gate-a", Profile: "STAGING", Color: "blue", Encrypted: true}
			cfg := &conf.Server{Health: "0.0.0.0:8000",
				Tcp:  &conf.Server_TCP{Addr: "192.0.2.8:7001"},
				Ws:   &conf.Server_WebSocket{Addr: "192.0.2.8:7002", Path: "/ws"},
				Kcp:  &conf.Server_KCP{Addr: "192.0.2.8:7003"},
				Http: &conf.Server_HTTP{Addr: "192.0.2.8:8100"},
				Grpc: &conf.Server_GRPC{Addr: "192.0.2.8:9100"}}
			plan, err := NewDeployment(label, cfg, &conf.Registry{Etcd: &conf.Etcd{Endpoints: eps}}, "192.0.2.8", "42")
			require.NoError(t, err)
			store := &testRegistry{rows: make(map[string]*mvccpb.KeyValue), leases: make(map[int64]int64), fault: fault}
			members := []*registryMember{{cluster: 42}, {cluster: 42}}
			if fault == "mixed" {
				members[1].cluster++
			}
			c := clusterClient(t, store, eps, members)
			r := &gateRegistrar{client: c, gate: g, plan: plan}
			err = r.Register(ctx, si)
			for _, member := range members {
				require.Equal(t, int32(1), member.probes.Load())
			}
			if fault == "mixed" || fault == "grant cluster" {
				require.Error(t, err)
				require.Empty(t, store.rows)
				require.Zero(t, store.claims)
				if fault == "mixed" {
					require.Empty(t, store.leases)
				}
				return
			}
			require.NoError(t, err)
			require.True(t, r.valid(ctx, si))
			if fault == "changed" {
				c.SetEndpoints(eps[1])
				require.False(t, r.valid(ctx, si))
				require.ErrorIs(t, g.Err(), errRegistrationLost)
				require.ErrorIs(t, r.Deregister(ctx, si), errRegistrationLost)
				require.Len(t, store.rows, 3)
				return
			}
			require.NoError(t, g.BeforeStop(ctx))
			require.NoError(t, r.Deregister(ctx, si))
			require.Len(t, store.rows, 1)
			require.Equal(t, g.ID(), string(store.rows[pendingKey].GetValue()))
			require.Empty(t, store.leases)
		})
	}
}
