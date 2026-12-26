package player

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/router/conn"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	intrav1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
)

const (
	serviceName = "roma.player.service"
)

func NewClient(conn *Conn) intrav1.TunnelServiceClient {
	return intrav1.NewTunnelServiceClient(conn.ClientConnInterface)
}

type Conn struct {
	*conn.Conn
}

// Keep the existing Wire inputs while routing streams solely by discovery
// and the binding returned by Roma. No Redis write is needed to pick a node.
func NewConn(_ *slog.Logger, _ *RouteTable, r registry.Discovery, g *admission.Gate) (*Conn, error) {
	conn, err := routing.Dial(r, serviceName, 0, g)
	if err != nil {
		return nil, err
	}

	return &Conn{
		Conn: conn,
	}, nil
}
