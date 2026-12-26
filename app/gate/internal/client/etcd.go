package client

import (
	"io"
	"log/slog"

	"github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/player"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/room"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	gate "github.com/go-pantheon/janus/app/gate/internal/router"
	"github.com/google/wire"
	"github.com/pkg/errors"
	etcdclient "go.etcd.io/etcd/client/v3"
)

var ProviderSet = wire.NewSet(
	NewDiscovery,
	player.NewRouteTable, OpenPlayer, player.NewClient,
	OpenRoom, room.NewClient,
	gate.NewRouteTable,
)

// Wire closes the downstream connections before their discovery client.
func OpenPlayer(logger *slog.Logger, rt *player.RouteTable, d registry.Discovery, g *admission.Gate) (*player.Conn, func(), error) {
	c, err := player.NewConn(logger, rt, d, g)
	if err != nil {
		return nil, nil, err
	}
	return c, closeConn(c.ClientConnInterface, g), nil
}

func OpenRoom(d registry.Discovery, g *admission.Gate) (*room.Conn, func(), error) {
	c, err := room.Dial(d, g)
	if err != nil {
		return nil, nil, err
	}
	return c, closeConn(c.ClientConnInterface, g), nil
}

func closeConn(conn any, g *admission.Gate) func() {
	return func() {
		if c, ok := conn.(io.Closer); ok {
			g.Fail(c.Close())
		}
	}
}

func NewDiscovery(conf *conf.Registry, g *admission.Gate) (registry.Discovery, func(), error) {
	client, err := etcdclient.New(etcdclient.Config{
		Endpoints: conf.Etcd.Endpoints,
		Username:  conf.Etcd.Username,
		Password:  conf.Etcd.Password,
	})
	if err != nil {
		return nil, nil, errors.Wrapf(err, "new etcdclient failed")
	}

	d := etcd.New(client)
	stop := probe.Start(client, d, g)
	return d, func() {
		stop()
		g.Fail(client.Close())
	}, nil
}
