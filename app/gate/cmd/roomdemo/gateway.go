package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	netconf "github.com/go-pantheon/fabrica-net/conf"
	"github.com/go-pantheon/fabrica-net/server"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/protobuf/proto"
)

type demoGateway struct {
	*service.Service
	player, room, guild bool
	authObserver        *sidAuthObserver
}

func (s demoGateway) Auth(ctx context.Context, in xnet.Pack) (xnet.Pack, xnet.Session, error) {
	out, ss, err := s.Service.Auth(ctx, in)
	if s.authObserver != nil {
		s.authObserver.observe(in, err)
	}
	return out, ss, err
}

// Service.Handle internally calls its own TunnelType, so check the module before dispatch.
func (s demoGateway) Handle(ctx context.Context, ss xnet.Session, tm xnet.TunnelManager, in xnet.Pack) error {
	var p pkt.Packet
	if err := proto.Unmarshal(in, &p); err != nil {
		return err
	}
	switch {
	case s.player:
		switch mod.ModuleID(p.Mod) {
		case mod.ModuleID_User, mod.ModuleID_System, mod.ModuleID_Dev:
		case mod.ModuleID_Room:
			if !s.room {
				return fmt.Errorf("玩家演示不支持模块 %d", p.Mod)
			}
		case mod.ModuleID_Guild:
			if !s.guild || !s.room {
				return fmt.Errorf("玩家演示不支持模块 %d", p.Mod)
			}
		case mod.ModuleID_Storage:
			if p.Seq != int32(seq.StorageSeq_UsePack) {
				return fmt.Errorf("玩家演示不支持库存操作 %d", p.Seq)
			}
		default:
			return fmt.Errorf("玩家演示不支持模块 %d", p.Mod)
		}
	case s.guild:
		if p.Mod != int32(mod.ModuleID_Room) && p.Mod != base.GuildMod {
			return fmt.Errorf("公会演示仅支持 Room 和 Guild 模块，收到 %d", p.Mod)
		}
	case p.Mod != int32(mod.ModuleID_Room):
		return fmt.Errorf("仅支持 Room 模块，收到 %d", p.Mod)
	}
	return s.Service.Handle(ctx, ss, tm, in)
}

// Only the public routing directory is unavailable. The gateway runs the
// same registration, renewal and session checks as a deployed listener.
type offlineDirectory struct {
	routetable.RouteTable
	attempts atomic.Int32
}

func (d *offlineDirectory) Set(context.Context, string, int64, string) error {
	d.attempts.Add(1)
	return syscall.ECONNREFUSED
}
func (*offlineDirectory) TTL() time.Duration { return time.Minute }
func (*offlineDirectory) RenewSelf(context.Context, string, int64, string) error {
	return xerrors.ErrRouteTableNotFound
}

type gatewayDomain struct {
	sid   int64
	color string
	zone  uint32
}

func defaultGatewayDomain() gatewayDomain {
	return gatewayDomain{sid: demoSID, color: demoColor, zone: demoZone}
}

func (d gatewayDomain) validate() error {
	if d.sid <= 0 {
		return fmt.Errorf("网关授权 SID 必须为正整数: %d", d.sid)
	}
	if !service.ValidBroadcastColor(d.color) {
		return fmt.Errorf("网关授权颜色无效: %q", d.color)
	}
	if !service.ValidStrictAuthZone(d.zone) {
		return fmt.Errorf("网关授权 Zone 无效: %d", d.zone)
	}
	return nil
}

func newDomainGatewayService(
	logger *slog.Logger,
	domain gatewayDomain,
	rt *router.RouteTable,
	players playerv1.TunnelServiceClient,
	rooms roomv1.TunnelServiceClient,
	g *admission.Gate,
	guildEnabled bool,
) (*service.Service, error) {
	if err := domain.validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	label := &conf.Label{Color: domain.color, Zone: domain.zone, Encrypted: true}
	svc, err := service.NewGatewayServiceForDomain(logger, label, rt, players, rooms, g, domain.sid, domain.color, domain.zone)
	if err != nil {
		return nil, err
	}
	svc.SetGuildEnabled(guildEnabled)
	return svc, nil
}

func startGateway(ctx context.Context, rooms roomv1.TunnelServiceClient, players playerv1.TunnelServiceClient, directory *offlineDirectory, g *admission.Gate) (*tcp.Server, string, error) {
	return startGatewayWithOptions(ctx, rooms, players, directory, g, players != nil && rooms != nil, slog.Default())
}

func startGuildGateway(ctx context.Context, rooms roomv1.TunnelServiceClient, directory *offlineDirectory, g *admission.Gate) (*tcp.Server, string, error) {
	return startGuildGatewayForDomain(ctx, rooms, directory, g, defaultGatewayDomain())
}

func startGuildGatewayForDomain(ctx context.Context, rooms roomv1.TunnelServiceClient, directory *offlineDirectory, g *admission.Gate, domain gatewayDomain) (*tcp.Server, string, error) {
	return startGatewayForDomain(ctx, rooms, nil, directory, g, true, slog.New(slog.DiscardHandler), domain.sid, domain.color, domain.zone)
}

func startGatewayWithOptions(ctx context.Context, rooms roomv1.TunnelServiceClient, players playerv1.TunnelServiceClient, directory *offlineDirectory, g *admission.Gate, guildEnabled bool, logger *slog.Logger) (*tcp.Server, string, error) {
	domain := defaultGatewayDomain()
	return startGatewayForDomain(ctx, rooms, players, directory, g, guildEnabled, logger, domain.sid, domain.color, domain.zone)
}

func startGatewayForDomain(ctx context.Context, rooms roomv1.TunnelServiceClient, players playerv1.TunnelServiceClient, directory *offlineDirectory, g *admission.Gate, guildEnabled bool, logger *slog.Logger, sid int64, color string, zone uint32) (*tcp.Server, string, error) {
	return startGatewayForDomainWithAuthObserver(ctx, rooms, players, directory, g, guildEnabled, logger, sid, color, zone, nil)
}

func startGatewayForDomainWithAuthObserver(ctx context.Context, rooms roomv1.TunnelServiceClient, players playerv1.TunnelServiceClient, directory *offlineDirectory, g *admission.Gate, guildEnabled bool, logger *slog.Logger, sid int64, color string, zone uint32, authObserver *sidAuthObserver) (*tcp.Server, string, error) {
	domain := gatewayDomain{sid: sid, color: color, zone: zone}
	if err := domain.validate(); err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	svc, err := newDomainGatewayService(logger, domain, &router.RouteTable{RouteTable: directory}, players, rooms, g, guildEnabled)
	if err != nil {
		return nil, "", err
	}
	return startGatewayWithService(ctx, svc, players != nil, rooms != nil, guildEnabled, logger, authObserver)
}

func startEnvGatewayWithAuthObserver(ctx context.Context, rooms roomv1.TunnelServiceClient, players playerv1.TunnelServiceClient, directory *offlineDirectory, g *admission.Gate, guildEnabled bool, logger *slog.Logger, color string, zone uint32, wantSID int64, authObserver *sidAuthObserver) (*tcp.Server, string, error) {
	domain := gatewayDomain{sid: wantSID, color: color, zone: zone}
	if err := domain.validate(); err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	label := &conf.Label{Color: color, Zone: zone, Encrypted: true}
	svc, err := service.NewGatewayServiceFromEnv(logger, label, &router.RouteTable{RouteTable: directory}, players, rooms, g)
	if err != nil {
		return nil, "", err
	}
	if svc.ServerID() != wantSID || svc.AuthColor() != color || svc.AuthZone() != zone {
		return nil, "", fmt.Errorf("环境网关授权域不符: sid=%d color=%q zone=%d", svc.ServerID(), svc.AuthColor(), svc.AuthZone())
	}
	svc.SetGuildEnabled(guildEnabled)
	return startGatewayWithService(ctx, svc, players != nil, rooms != nil, guildEnabled, logger, authObserver)
}

const maxGatewayBindAttempts = 3

type gatewayBindOps struct {
	probeAddr func(context.Context) (string, error)
	newServer func(string) (*tcp.Server, error)
	start     func(context.Context, *tcp.Server) error
	stop      func(*tcp.Server) error
}

func probeLoopbackAddr(ctx context.Context) (string, error) {
	// Endpoint reports the configured literal :0. Let the OS choose a port,
	// then require Fabrica to bind that exact address before sharing it.
	probe, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		return "", err
	}
	return addr, nil
}

func newGatewayBindOps(svc *service.Service, player, room, guild bool, logger *slog.Logger, authObserver *sidAuthObserver) gatewayBindOps {
	return gatewayBindOps{
		probeAddr: probeLoopbackAddr,
		newServer: func(addr string) (*tcp.Server, error) {
			cfg := netconf.Default()
			cfg.Worker.WorkerSize = 1
			return tcp.NewServer(addr, demoGateway{Service: svc, player: player, room: room, guild: guild, authObserver: authObserver}, server.WithConf(cfg), server.WithLogger(logger),
				server.WithAfterConnect(func(_ server.InspectorFunc) server.InspectorFunc {
					return func(ctx context.Context, w xnet.Worker) error { return svc.RegisterPublication(ctx, w.Session()) }
				}))
		},
		start: func(ctx context.Context, srv *tcp.Server) error {
			return srv.Start(ctx)
		},
		stop: stopGateway,
	}
}

func startGatewayWithOps(ctx context.Context, ops gatewayBindOps) (*tcp.Server, string, error) {
	var lastErr error
	for attempt := 1; attempt <= maxGatewayBindAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		addr, err := ops.probeAddr(ctx)
		if err != nil {
			return nil, "", err
		}
		srv, err := ops.newServer(addr)
		if err != nil {
			return nil, "", err
		}
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		startErr := ops.start(ctx, srv)
		if startErr == nil {
			return srv, addr, nil
		}
		retryable := errors.Is(startErr, syscall.EADDRINUSE)
		if stopErr := ops.stop(srv); stopErr != nil {
			return nil, "", errors.Join(startErr, stopErr)
		}
		if !retryable {
			return nil, "", startErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", errors.Join(startErr, ctxErr)
		}
		lastErr = startErr
	}
	return nil, "", lastErr
}

func startGatewayWithService(ctx context.Context, svc *service.Service, player, room, guild bool, logger *slog.Logger, authObserver *sidAuthObserver) (*tcp.Server, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return startGatewayWithOps(ctx, newGatewayBindOps(svc, player, room, guild, logger, authObserver))
}

func stopGateway(srv *tcp.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.RequestStop(); err != nil {
		return err
	}
	return srv.WaitCleanup(ctx)
}
