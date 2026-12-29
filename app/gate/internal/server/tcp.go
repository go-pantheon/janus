package server

import (
	"context"
	"log/slog"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-net/server"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/middleware/logging"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/middleware/metadata"
	"github.com/go-pantheon/janus/app/gate/internal/router"
)

func NewTCPServer(c *conf.Server, logger *slog.Logger, rt *router.RouteTable, svc *service.Service) (*tcp.Server, error) {
	if rt == nil {
		return nil, errors.New("route table is nil")
	}

	if svc == nil {
		return nil, errors.New("service is nil")
	}

	var opts = []server.Option{
		server.WithReadFilter(
			middleware.Chain(
				recovery.Recovery(recovery.WithLogger(logger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Request(xnet.NetKindTCP),
			),
		),
		server.WithWriteFilter(
			middleware.Chain(
				logging.Reply(xnet.NetKindTCP),
			),
		),
	}

	if logger != nil {
		opts = append(opts, server.WithLogger(logger))
	}

	opts = append(opts,
		server.WithAfterConnect(afterTCPConnect(svc)),
		server.WithAfterDisconnect(afterTCPDisconnect(svc)),
	)

	s, err := tcp.NewServer(c.Tcp.Addr, svc, opts...)
	if err != nil {
		return nil, errors.Wrap(err, "create TCP server failed")
	}

	return s, nil
}

func afterConnect(svc *service.Service) server.Inspector {
	return func(f server.InspectorFunc) server.InspectorFunc {
		return func(ctx context.Context, w xnet.Worker) error {
			return svc.RegisterPublication(ctx, w.Session())
		}
	}
}

func afterTCPConnect(svc *service.Service) server.Inspector {
	return func(f server.InspectorFunc) server.InspectorFunc {
		return func(ctx context.Context, w xnet.Worker) error {
			if err := svc.RegisterPublication(ctx, w.Session()); err != nil {
				return err
			}
			if err := svc.RegisterBroadcastWorker(w); err != nil {
				return err
			}
			return f(ctx, w)
		}
	}
}

func afterTCPDisconnect(svc *service.Service) server.Inspector {
	return func(f server.InspectorFunc) server.InspectorFunc {
		return func(ctx context.Context, w xnet.Worker) error {
			svc.UnregisterBroadcastWorker(w)
			return f(ctx, w)
		}
	}
}
