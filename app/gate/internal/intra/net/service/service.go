package service

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/player"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(NewGatewayService)

var _ xnet.Service = (*Service)(nil)

type Service struct {
	routes    base.Routes
	logger    *slog.Logger
	encrypted bool

	gateRT       *router.RouteTable
	playerClient playerv1.TunnelServiceClient
	playerRT     *player.RouteTable

	roomClient roomv1.TunnelServiceClient
	metrics    *slimetric.Recorder
}

// SetRecorder injects an isolated SLI metrics recorder (for tests).
func (s *Service) SetRecorder(r *slimetric.Recorder) {
	s.metrics = r
}

func (s *Service) recorder() *slimetric.Recorder {
	if s.metrics != nil {
		return s.metrics
	}
	return slimetric.Default()
}

// The process graph supplies one admission boundary for all three transports.
func NewGatewayService(logger *slog.Logger, label *conf.Label, gateRT *router.RouteTable,
	playerRT *player.RouteTable, playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient, g *admission.Gate) *Service {
	s := NewTCPService(logger, label, gateRT, playerRT, playerClient, roomClient)
	s.routes.Admission = g
	return s
}

func NewTCPService(logger *slog.Logger, label *conf.Label,
	gateRT *router.RouteTable,
	playerRT *player.RouteTable, playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
) *Service {
	return &Service{
		routes:       base.NewGatewayRoutes(),
		logger:       logger,
		encrypted:    label.Encrypted,
		gateRT:       gateRT,
		playerClient: playerClient,
		playerRT:     playerRT,
		roomClient:   roomClient,
	}
}

// Fabrica calls OnConnected only after the handshake reply was written.
func (s *Service) connected(ctx context.Context, ss xnet.Session) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g := s.routes.Admission; g != nil {
		return g.Commit(func() error { return s.routes.Connect(ss) })
	}
	return s.routes.Connect(ss)
}

func (s *Service) checkSession(ss xnet.Session) error {
	return s.routes.CheckSession(ss)
}
