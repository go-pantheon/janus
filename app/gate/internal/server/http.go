package server

import (
	"log/slog"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
)

func httpMiddlewareChain(logger *slog.Logger, rec *slimetric.Recorder) middleware.Middleware {
	return middleware.Chain(pushMiddlewareList(rec, newPushRequestLogger(logger), newPushRecoveryLogger(logger))...)
}

func NewHTTPServer(c *conf.Server, logger *slog.Logger, ps pushv1.PushServiceServer, g *admission.Gate) *http.Server {
	var opts = []http.ServerOption{
		protohttp.JSON,
		http.Filter(httpFilter(g)),
		http.Middleware(httpMiddlewareChain(logger, slimetric.Default())),
	}

	if c.Http.Network != "" {
		opts = append(opts, http.Network(c.Http.Network))
	}

	if c.Http.Addr != "" {
		opts = append(opts, http.Address(c.Http.Addr))
	}

	if c.Http.Timeout != nil {
		opts = append(opts, http.Timeout(c.Http.Timeout.AsDuration()))
	}

	svr := http.NewServer(opts...)

	pushv1.RegisterPushServiceHTTPServer(svr, ps)

	return svr
}
