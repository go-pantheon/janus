package v1

import (
	"context"
	"log/slog"

	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	servicev1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
)

var _ servicev1.PushServiceServer = (*PushService)(nil)

type PushService struct {
	servicev1.UnimplementedPushServiceServer

	log    *slog.Logger
	server *tcp.Server
}

func NewPushService(logger *slog.Logger, ts *tcp.Server) servicev1.PushServiceServer {
	return &PushService{
		UnimplementedPushServiceServer: servicev1.UnimplementedPushServiceServer{},
		log:                            logger.With("module", "gate/service/push"),
		server:                         ts,
	}
}

func (s *PushService) Push(ctx context.Context, req *servicev1.PushRequest) (*servicev1.PushResponse, error) {
	// TODO: implement
	return &servicev1.PushResponse{}, nil
}
