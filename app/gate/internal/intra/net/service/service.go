package service

import (
	"context"
	"errors"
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

var ProviderSet = wire.NewSet(NewWiredGatewayService)

var _ xnet.Service = (*Service)(nil)

type Service struct {
	routes    base.Routes
	logger    *slog.Logger
	encrypted bool
	domain    authDomain

	gateRT              *router.RouteTable
	playerClient        playerv1.TunnelServiceClient
	crossProfileClient  playerv1.CrossServerProfileServiceClient
	multiSID            bool
	profileTargets      map[int64]struct{}
	crossProfileTimeout time.Duration
	grpcEndpoint        func() string

	roomClient      roomv1.TunnelServiceClient
	guildEnabled    bool
	guildV2Disabled bool
	metrics         *slimetric.Recorder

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

// ServerID returns the immutable server ID bound to this Service instance, or 0 if unconfigured.
func (s *Service) ServerID() int64 {
	return s.domain.sid
}

// AuthColor returns the immutable color bound to this Service instance.
func (s *Service) AuthColor() string {
	return s.domain.color
}

// AuthZone returns the immutable zone bound to this Service instance.
func (s *Service) AuthZone() uint32 {
	return s.domain.zone
}

func newGatewayServiceWithDomain(
	logger *slog.Logger,
	label *conf.Label,
	gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
	g *admission.Gate,
	domain authDomain,
	guildEnabled bool,
) *Service {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Service{
		routes:       base.NewGatewayRoutes(),
		logger:       logger,
		encrypted:    label != nil && label.Encrypted,
		domain:       domain,
		gateRT:       gateRT,
		playerClient: playerClient,
		roomClient:   roomClient,
		guildEnabled: guildEnabled,
	}
	s.routes.Admission = g
	return s
}

// ServiceOptions configures the unified gateway Service constructor.
type ServiceOptions struct {
	Logger             *slog.Logger
	Label              *conf.Label
	GateRT             *router.RouteTable
	PlayerClient       playerv1.TunnelServiceClient
	CrossProfileClient playerv1.CrossServerProfileServiceClient
	RoomClient         roomv1.TunnelServiceClient
	Admission          *admission.Gate
	SID                int64
	ExplicitSID        bool
	Color              string
	Zone               uint32
	StrictZone         bool
	GuildEnabled       bool
	GuildV2Disabled    bool
	CrossProfile       *CrossServerProfileConfig
}

// NewService constructs a gateway Service from explicit validated options.
func NewService(opts ServiceOptions) (*Service, error) {
	domain, err := newAuthDomain(opts.SID, opts.ExplicitSID, opts.Color, opts.Zone, opts.StrictZone)
	if err != nil {
		return nil, err
	}
	svc := newGatewayServiceWithDomain(
		opts.Logger,
		opts.Label,
		opts.GateRT,
		opts.PlayerClient,
		opts.RoomClient,
		opts.Admission,
		domain,
		opts.GuildEnabled,
	)
	svc.guildV2Disabled = opts.GuildV2Disabled
	if opts.CrossProfile != nil {
		cfg := *opts.CrossProfile
		if cfg.Client == nil {
			cfg.Client = opts.CrossProfileClient
		}
		if err := svc.ConfigureCrossServerProfile(cfg); err != nil {
			return nil, err
		}
	}
	return svc, nil
}

// NewGatewayServiceForDomain constructs a gateway Service bound to an explicit,
// strict authorization domain (sid, color, zone). Even when sid == 1, legacy
// zero-SID tickets are rejected because the domain is explicitly configured.
func NewGatewayServiceForDomain(
	logger *slog.Logger,
	label *conf.Label,
	gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
	g *admission.Gate,
	sid int64,
	color string,
	zone uint32,
) (*Service, error) {
	guildEnabled, err := GuildEnabled()
	if err != nil {
		return nil, err
	}
	return NewService(ServiceOptions{
		Logger:       logger,
		Label:        label,
		GateRT:       gateRT,
		PlayerClient: playerClient,
		RoomClient:   roomClient,
		Admission:    g,
		SID:          sid,
		ExplicitSID:  true,
		Color:        color,
		Zone:         zone,
		StrictZone:   true,
		GuildEnabled: guildEnabled,
	})
}

// NewGatewayServiceForDomainWithCrossProfile constructs a strict-domain Service
// with explicit multi-SID and cross-server profile configuration, without reading
// PANTHEON_SID, PANTHEON_MULTI_SID, or PANTHEON_PROFILE_TARGETS from process env.
func NewGatewayServiceForDomainWithCrossProfile(
	logger *slog.Logger,
	label *conf.Label,
	gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
	g *admission.Gate,
	sid int64,
	color string,
	zone uint32,
	cfg CrossServerProfileConfig,
) (*Service, error) {
	guildEnabled, err := GuildEnabled()
	if err != nil {
		return nil, err
	}
	return NewService(ServiceOptions{
		Logger:       logger,
		Label:        label,
		GateRT:       gateRT,
		PlayerClient: playerClient,
		RoomClient:   roomClient,
		Admission:    g,
		SID:          sid,
		ExplicitSID:  true,
		Color:        color,
		Zone:         zone,
		StrictZone:   true,
		GuildEnabled: guildEnabled,
		CrossProfile: &cfg,
	})
}

// NewWiredGatewayService constructs the production gateway Service via Wire,
// injecting both the Player tunnel client and the cross-server profile unary client,
// and resolving PANTHEON_SID, PANTHEON_MULTI_SID, PANTHEON_PROFILE_TARGETS, and PANTHEON_GUILD.
func NewWiredGatewayService(
	logger *slog.Logger,
	label *conf.Label,
	gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	crossProfileClient playerv1.CrossServerProfileServiceClient,
	roomClient roomv1.TunnelServiceClient,
	g *admission.Gate,
) (*Service, error) {
	sidCfg, err := ResolveServerIDFromEnv()
	if err != nil {
		return nil, err
	}
	if label == nil {
		return nil, errors.New("gateway label is required")
	}
	multiSID, err := MultiSIDEnabled()
	if err != nil {
		return nil, err
	}
	targets, err := ResolveProfileTargetsFromEnv(sidCfg.ID, multiSID)
	if err != nil {
		return nil, err
	}
	guildEnabled, err := GuildEnabled()
	if err != nil {
		return nil, err
	}
	guildV2Enabled, err := GuildV2Enabled()
	if err != nil {
		return nil, err
	}
	return NewService(ServiceOptions{
		Logger:             logger,
		Label:              label,
		GateRT:             gateRT,
		PlayerClient:       playerClient,
		CrossProfileClient: crossProfileClient,
		RoomClient:         roomClient,
		Admission:          g,
		SID:                sidCfg.ID,
		ExplicitSID:        sidCfg.Explicit,
		Color:              label.Color,
		Zone:               label.Zone,
		StrictZone:         false,
		GuildEnabled:       guildEnabled,
		GuildV2Disabled:    !guildV2Enabled,
		CrossProfile: &CrossServerProfileConfig{
			MultiSID: multiSID,
			Targets:  targets,
			Client:   crossProfileClient,
		},
	})
}

// NewGatewayServiceFromEnv is a legacy wrapper delegating to NewWiredGatewayService
// without a cross-server profile client. Prefer NewWiredGatewayService or NewService.
func NewGatewayServiceFromEnv(
	logger *slog.Logger,
	label *conf.Label,
	gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
	g *admission.Gate,
) (*Service, error) {
	return NewWiredGatewayService(logger, label, gateRT, playerClient, nil, roomClient, g)
}

// NewGatewayService is a legacy test wrapper; if PANTHEON_SID or label domain
// fields are invalid, Auth fails closed. Prefer NewService.
func NewGatewayService(logger *slog.Logger, label *conf.Label, gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient, g *admission.Gate) *Service {
	s := NewTCPService(logger, label, gateRT, playerClient, roomClient)
	s.routes.Admission = g
	return s
}

// NewTCPService is a legacy test wrapper; prefer NewService.
func NewTCPService(logger *slog.Logger, label *conf.Label,
	gateRT *router.RouteTable,
	playerClient playerv1.TunnelServiceClient,
	roomClient roomv1.TunnelServiceClient,
) *Service {
	guildEnabled, err := GuildEnabled()
	if err != nil {
		guildEnabled = false
	}
	var domain authDomain
	if sidCfg, sidErr := ResolveServerIDFromEnv(); sidErr == nil && label != nil {
		if d, domErr := newAuthDomain(sidCfg.ID, sidCfg.Explicit, label.Color, label.Zone, false); domErr == nil {
			domain = d
		}
	}
	return newGatewayServiceWithDomain(logger, label, gateRT, playerClient, roomClient, nil, domain, guildEnabled)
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
