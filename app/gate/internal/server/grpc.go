package server

import (
	"log/slog"
	"math"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	grpcgo "google.golang.org/grpc"
)

func grpcMiddlewareList(logger *slog.Logger, rec *slimetric.Recorder) []middleware.Middleware {
	return pushMiddlewareList(rec, newPushRequestLogger(logger), newPushRecoveryLogger(logger))
}

func NewGRPCServer(c *conf.Server, logger *slog.Logger, ps pushv1.PushServiceServer, g *admission.Gate) *grpc.Server {
	var opts = []grpc.ServerOption{
		grpc.UnaryInterceptor(unary(g)),
		grpc.Middleware(grpcMiddlewareList(logger, slimetric.Default())...),
	}

	if c.Grpc.Network != "" {
		opts = append(opts, grpc.Network(c.Grpc.Network))
	}

	if c.Grpc.Addr != "" {
		opts = append(opts, grpc.Address(c.Grpc.Addr))
	}

	if c.Grpc.Timeout != nil {
		opts = append(opts, grpc.Timeout(c.Grpc.Timeout.AsDuration()))
	}

	opts = append(opts, grpc.Options(
		grpcgo.InitialConnWindowSize(1<<30),
		grpcgo.InitialWindowSize(1<<30),
		grpcgo.MaxConcurrentStreams(math.MaxInt32),
	))

	svr := grpc.NewServer(opts...)

	pushv1.RegisterPushServiceServer(svr, ps)

	return svr
}
