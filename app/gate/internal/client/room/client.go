package room

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/balancer"
	"github.com/go-pantheon/fabrica-kit/router/conn"
	intrav1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	ggrpc "google.golang.org/grpc"
)

const serviceName = "roma.room.service"

func NewClient(conn *Conn) intrav1.TunnelServiceClient {
	return intrav1.NewTunnelServiceClient(conn.ClientConnInterface)
}

type Conn struct {
	*conn.Conn
}

// Room streams select a node by color without consulting the process-wide player master.
func NewConn(r registry.Discovery) (*Conn, error) {
	return dial(r)
}

func dial(r registry.Discovery, opts ...ggrpc.DialOption) (*Conn, error) {
	total := uint64(1)
	if raw, ok := os.LookupEnv("PANTHEON_SHARDS"); ok {
		n, err := strconv.ParseUint(raw, 10, 31)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("invalid PANTHEON_SHARDS=%q", raw)
		}
		total = n
	}
	env := profile.Profile()
	if env == "" {
		return nil, fmt.Errorf("room routing requires a profile")
	}
	routes := &shardDiscovery{Discovery: r, total: total, env: env}
	cc, err := grpc.NewClient(context.Background(),
		grpc.WithEndpoint("discovery:///"+serviceName),
		grpc.WithDiscovery(routes),
		grpc.WithSubset(0),
		grpc.WithNodeFilter(balancer.NewFilter(), pickRoomNode),
		grpc.WithStreamInterceptor(routes.bind),
		grpc.WithOptions(opts...),
	)
	if err != nil {
		return nil, err
	}
	return &Conn{Conn: &conn.Conn{ClientConnInterface: cc}}, nil
}
