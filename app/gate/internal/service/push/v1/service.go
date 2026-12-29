package v1

import (
	"log/slog"

	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	servicev1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
)

var _ servicev1.PushServiceServer = (*PushService)(nil)

// PushService keeps the standalone RPC unimplemented. Player pushes use the bound tunnel.
type PushService struct {
	servicev1.UnimplementedPushServiceServer
}

func NewPushService(*slog.Logger, *tcp.Server) servicev1.PushServiceServer {
	return &PushService{}
}
