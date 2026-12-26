package client

import (
	"log/slog"

	"github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3/registry"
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
	player.NewRouteTable, player.NewConn, player.NewClient,
	room.NewConn, room.NewClient,
	gate.NewRouteTable,
)

func NewDiscovery(conf *conf.Registry) (registry.Discovery, func(), error) {
	client, err := etcdclient.New(etcdclient.Config{
		Endpoints: conf.Etcd.Endpoints,
		Username:  conf.Etcd.Username,
		Password:  conf.Etcd.Password,
	})
	if err != nil {
		return nil, nil, errors.Wrapf(err, "new etcdclient failed")
	}

	d := etcd.New(client)
	stop := probe.Start(client, d)
	return d, func() {
		stop()
		if err := client.Close(); err != nil {
			slog.Warn("closing gateway discovery failed")
		}
	}, nil
}
