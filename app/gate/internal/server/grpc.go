package server

import (
	"context"
	"log/slog"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	grpcgo "google.golang.org/grpc"
)

type pushCallerChecker interface {
	CheckCaller(ctx context.Context) error
}

func grpcMiddlewareList(logger *slog.Logger, rec *slimetric.Recorder) []middleware.Middleware {
	return pushMiddlewareList(rec, newPushRequestLogger(logger), newPushRecoveryLogger(logger))
}

func pushCallerMiddleware(ps pushv1.PushServiceServer) middleware.Middleware {
	checker, ok := ps.(pushCallerChecker)
	if !ok {
		return func(next middleware.Handler) middleware.Handler { return next }
	}
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if err := checker.CheckCaller(ctx); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	}
}

func NewGRPCServer(c *conf.Server, logger *slog.Logger, ps pushv1.PushServiceServer, g *admission.Gate) *grpc.Server {
	mws := append(grpcMiddlewareList(logger, slimetric.Default()), pushCallerMiddleware(ps))
	var opts = []grpc.ServerOption{
		grpc.UnaryInterceptor(unary(g)),
		grpc.Middleware(mws...),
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
		grpcgo.InitialConnWindowSize(1<<20),
		grpcgo.InitialWindowSize(1<<20),
		grpcgo.MaxConcurrentStreams(1024),
	))

	svr := grpc.NewServer(opts...)

	pushv1.RegisterPushServiceServer(svr, ps)

	return svr
}
