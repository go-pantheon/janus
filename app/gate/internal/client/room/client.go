package room

import (
	"fmt"
	"os"
	"strconv"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/router/conn"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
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

// NewConn opens a standalone client without a gateway generation.
func NewConn(r registry.Discovery) (*Conn, error) {
	return dial(r)
}

func dial(r registry.Discovery, opts ...ggrpc.DialOption) (*Conn, error) {
	return Dial(r, nil, opts...)
}

// Dial uses shard hints for cold routing only. Roma decides which boot owns a room.
func Dial(r registry.Discovery, g *admission.Gate, opts ...ggrpc.DialOption) (*Conn, error) {
	total := uint64(1)
	if raw, ok := os.LookupEnv("PANTHEON_SHARDS"); ok {
		n, err := strconv.ParseUint(raw, 10, 31)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("invalid PANTHEON_SHARDS=%q", raw)
		}
		total = n
	}
	cc, err := routing.Dial(r, serviceName, total, g, opts...)
	if err != nil {
		return nil, err
	}
	return &Conn{Conn: cc}, nil
}
