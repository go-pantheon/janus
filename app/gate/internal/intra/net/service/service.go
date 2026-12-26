package service

import (
	"log/slog"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/client/player"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(NewTCPService)

var _ xnet.Service = (*Service)(nil)

type Service struct {
	routes    base.Routes
	logger    *slog.Logger
	encrypted bool

	gateRT       *router.RouteTable
	playerClient playerv1.TunnelServiceClient
	playerRT     *player.RouteTable

	roomClient roomv1.TunnelServiceClient
}

func NewTCPService(logger *slog.Logger, label *conf.Label,
	gateRT *router.RouteTable,
	playerRT *player.RouteTable, playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
) *Service {
	return &Service{
		logger:       logger,
		encrypted:    label.Encrypted,
		gateRT:       gateRT,
		playerClient: playerClient,
		playerRT:     playerRT,
		roomClient:   roomClient,
	}
}
