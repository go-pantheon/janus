package service

import (
	"context"
	"fmt"
	"strconv"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/player"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/room"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	"github.com/pkg/errors"
	grpcmd "google.golang.org/grpc/metadata"
)

const (
	playerTunnelCapacity = 1
	roomTunnelCapacity   = 8
)

// TunnelType returns the tunnel type based on the module ID
// most modules have the specific tunnel type, except for the player module
func (s *Service) TunnelType(mod int32) (t int32, initCapacity int, err error) {
	switch climod.ModuleID(mod) {
	case climod.ModuleID_Room:
		return int32(tunnels.RoomTunnelType), roomTunnelCapacity, nil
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
	default:
		return 0, errors.Errorf("unknown tunnel type=%d", tp)
	}
}

func (s *Service) CreateAppTunnel(ctx context.Context, ss xnet.Session, tp int32, oid int64, worker xnet.Worker) (xnet.AppTunnel, error) {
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
	ctx = grpcmd.NewOutgoingContext(ctx, md)

	switch tunnels.TunnelType(tp) {
	case tunnels.PlayerTunnelType:
		return player.NewTunnel(ctx, s.playerClient, ss, s.logger, &s.routes)
	case tunnels.RoomTunnelType:
		return room.NewTunnel(ctx, oid, s.roomClient, ss, s.logger, &s.routes)
	default:
		return nil, errors.Errorf("unknown tunnel type. tunnel-type=%d", tp)
	}
}
