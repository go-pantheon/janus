package player

import (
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

func NewCrossServerProfileClient(conn *Conn) intrav1.CrossServerProfileServiceClient {
	return intrav1.NewCrossServerProfileServiceClient(conn.ClientConnInterface)
}

type Conn struct {
	*conn.Conn
}

func NewConn(r registry.Discovery, g *admission.Gate) (*Conn, error) {
	conn, err := routing.Dial(r, serviceName, 0, g)
	if err != nil {
		return nil, err
	}

	return &Conn{
		Conn: conn,
	}, nil
}
