package service

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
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

	roomClient   roomv1.TunnelServiceClient
	guildEnabled bool
	metrics      *slimetric.Recorder

	broadcastMu       sync.RWMutex
	broadcastWorkers  map[xnet.Worker]*broadcastTarget
	broadcastTimeout  time.Duration
	broadcastBatches  atomic.Int32
	broadcastPoolSize int
	broadcastOrder    func([]*broadcastTarget)
	principals        principalLocks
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
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient, g *admission.Gate) *Service {
	s := NewTCPService(logger, label, gateRT, playerClient, roomClient)
	s.routes.Admission = g
	return s
}

func NewTCPService(logger *slog.Logger, label *conf.Label,
	gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
) *Service {
	guildEnabled, err := GuildEnabled()
	if err != nil {
		guildEnabled = false
	}
	return &Service{
		routes:       base.NewGatewayRoutes(),
		logger:       logger,
		encrypted:    label.Encrypted,
		gateRT:       gateRT,
		playerClient: playerClient,
		roomClient:   roomClient,
		guildEnabled: guildEnabled,
	}
}

// Fabrica calls OnConnected only after the handshake reply was written.
func (s *Service) connected(ctx context.Context, ss xnet.Session) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ss == nil {
		return s.routes.Connect(ss)
	}
	unlock, err := s.acquirePrincipal(ctx, ss.Color(), ss.UID())
	if err != nil {
		return err
	}
	defer unlock()
	if g := s.routes.Admission; g != nil {
		return g.Commit(func() error { return s.routes.Connect(ss) })
	}
	return s.routes.Connect(ss)
}

func (s *Service) checkSession(ss xnet.Session) error {
	return s.routes.CheckSession(ss)
}
