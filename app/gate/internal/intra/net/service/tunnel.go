package service

import (
	"context"
	"fmt"
	"strconv"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/guild"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/player"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/room"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	"github.com/pkg/errors"
	grpcmd "google.golang.org/grpc/metadata"
)

const (
	playerTunnelCapacity = 1
	roomTunnelCapacity   = 8
	guildTunnelCapacity  = 8
)

// TunnelType returns the tunnel type based on the module ID
// most modules have the specific tunnel type, except for the player module
func (s *Service) TunnelType(mod int32) (t int32, initCapacity int, err error) {
	switch {
	case climod.ModuleID(mod) == climod.ModuleID_Room:
		return int32(tunnels.RoomTunnelType), roomTunnelCapacity, nil
	case mod == base.GuildMod:
		if !s.guildEnabled {
			return 0, 0, errors.New("guild module is disabled")
		}
		return int32(tunnels.GuildTunnelType), guildTunnelCapacity, nil
	default:
		return int32(tunnels.PlayerTunnelType), playerTunnelCapacity, nil
	}
}

func routeOID(tp int32, uid, oid int64) (int64, error) {
	if uid <= 0 {
		return 0, errors.Errorf("invalid session uid=%d", uid)
	}
	switch tunnels.TunnelType(tp) {
	case tunnels.PlayerTunnelType:
		return uid, nil
	case tunnels.RoomTunnelType:
		if oid <= 0 {
			return 0, errors.Errorf("invalid room route=%d", oid)
		}
		return oid, nil
	case tunnels.GuildTunnelType:
		if oid <= 0 {
			return 0, errors.Errorf("invalid guild route=%d", oid)
		}
		return oid, nil
	default:
		return 0, errors.Errorf("unknown tunnel type=%d", tp)
	}
}

func (s *Service) CreateAppTunnel(ctx context.Context, ss xnet.Session, tp int32, oid int64, worker xnet.Worker) (xnet.AppTunnel, error) {
	if g := s.routes.Admission; g != nil && !g.Ready() {
		return nil, admission.ErrClosed
	}
	oid, err := routeOID(tp, ss.UID(), oid)
	if err != nil {
		return nil, err
	}

	s.logger.DebugContext(ctx, "create app tunnel", "type", tp, "oid", oid, "session", ss.LogInfo())

	referer := fmt.Sprintf("%s#%d", profile.GRPCEndpoint(), worker.WID())

	md, ok := grpcmd.FromOutgoingContext(ctx)
	if !ok {
		md = grpcmd.MD{}
	}
	md.Set(xcontext.CtxOID, strconv.FormatInt(oid, 10))
	md.Set(xcontext.CtxUID, strconv.FormatInt(ss.UID(), 10))
	md.Set(xcontext.CtxSID, strconv.FormatInt(ss.SID(), 10))
	md.Set(xcontext.CtxStatus, strconv.FormatInt(ss.Status(), 10))
	md.Set(xcontext.CtxColor, ss.Color())
	md.Set(xcontext.CtxClientIP, ss.ClientIP())
	md.Set(xcontext.CtxReferer, referer)
	md.Set(xcontext.CtxGateReferer, referer)
	ctx, release, err := s.routes.TunnelContext(ctx, ss)
	if err != nil {
		return nil, err
	}
	ctx = grpcmd.NewOutgoingContext(ctx, md)
	var app xnet.GuardedAppTunnel

	switch tunnels.TunnelType(tp) {
	case tunnels.PlayerTunnelType:
		app, err = player.NewTunnel(ctx, s.playerClient, ss, s.logger, &s.routes)
	case tunnels.RoomTunnelType:
		app, err = room.NewTunnel(ctx, oid, s.roomClient, ss, s.logger, &s.routes)
	case tunnels.GuildTunnelType:
		switch {
		case !s.guildEnabled:
			err = errors.New("guild module is disabled")
		case ss.SID() <= 0:
			err = errors.Errorf("guild requires positive session sid=%d", ss.SID())
		case s.roomClient == nil:
			err = errors.New("guild requires room client")
		default:
			app, err = guild.NewTunnel(ctx, oid, s.roomClient, ss, s.logger, &s.routes)
		}
	default:
		err = errors.Errorf("unknown tunnel type. tunnel-type=%d", tp)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		release()
		return nil, err
	}
	return &sessionTunnel{GuardedAppTunnel: app, ctx: ctx, release: release}, nil
}

type sessionTunnel struct {
	xnet.GuardedAppTunnel
	ctx     context.Context
	release context.CancelFunc
}

func (t *sessionTunnel) Idle() bool {
	link, ok := t.GuardedAppTunnel.(interface{ Idle() bool })
	return ok && link.Idle()
}

// A cached Room link may still be waiting for its first packet (including
// a list request, which does not pass through Routes.publish).
func (t *sessionTunnel) PacketToTunnelMsg(p xnet.PacketMessage) xnet.TunnelMessage {
	if err := t.ctx.Err(); err != nil {
		return &base.Rejected{TunnelMessage: p, Err: err}
	}
	return t.GuardedAppTunnel.PacketToTunnelMsg(p)
}

func (t *sessionTunnel) OnStop(ctx context.Context, reason error) error {
	t.release()
	return t.GuardedAppTunnel.OnStop(ctx, reason)
}
