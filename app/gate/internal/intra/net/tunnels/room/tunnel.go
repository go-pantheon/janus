package room

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intrav1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
)

var _ xnet.AppTunnel = (*Tunnel)(nil)

type Tunnel struct{ *base.Link }

func NewTunnel(ctx context.Context, oid int64, cli intrav1.TunnelServiceClient, ss xnet.Session, logger *slog.Logger, routes *base.Routes) (*Tunnel, error) {
	t := base.New(tunnels.RoomTunnelType, oid, ss, logger)
	link := base.NewLink(ctx, t, routes, base.Protocol{
		Open: func(ctx context.Context) (grpc.ClientStream, error) { return cli.Tunnel(ctx) },
		Hello: func(mod, seq int32, e *bindingv1.Envelope) base.Frame {
			return &intrav1.TunnelRequest{Obj: oid, Mod: mod, Seq: seq, Envelope: e}
		},
		Response: func() base.Frame { return new(intrav1.TunnelResponse) },
		Request: func(p xnet.PacketMessage, e *bindingv1.Envelope) base.Frame {
			return &intrav1.TunnelRequest{
				Mod: p.GetMod(), Seq: p.GetSeq(), Obj: oid, Index: p.GetIndex(),
				Data: p.GetData(), DataVersion: p.GetDataVersion(), Envelope: e,
				ConnId: p.GetConnId(), FragId: p.GetFragId(), FragCount: p.GetFragCount(), FragIndex: p.GetFragIndex(),
			}
		},
	})

	return &Tunnel{Link: link}, nil
}
