package server

import (
	"log/slog"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-pantheon/fabrica-kit/metrics"
	netconf "github.com/go-pantheon/fabrica-net/conf"
	"github.com/go-pantheon/fabrica-net/server"
	ws "github.com/go-pantheon/fabrica-net/websocket/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/middleware/logging"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/middleware/metadata"
	"github.com/go-pantheon/janus/app/gate/internal/router"
)

func NewWebSocketServer(c *conf.Server, logger *slog.Logger, rt *router.RouteTable, svc *service.Service) (*ws.Server, error) {
	if rt == nil {
		return nil, errors.New("route table is nil")
	}

	if svc == nil {
		return nil, errors.New("service is nil")
	}

	cfg := netconf.Default()
	cfg.WebSocket.AllowOrigins = slices.Clone(c.GetWs().GetAllowOrigins())
	for i, origin := range cfg.WebSocket.AllowOrigins {
		if !validWebSocketOrigin(origin) {
			return nil, errors.Errorf("invalid server.ws.allow_origins[%d]", i)
		}
	}

	var opts = []server.Option{
		server.WithConf(cfg),
		server.WithReadFilter(
			middleware.Chain(
				recovery.Recovery(recovery.WithLogger(logger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Request(xnet.NetKindWebSocket),
			),
		),
		server.WithWriteFilter(
			middleware.Chain(
				logging.Reply(xnet.NetKindWebSocket),
			),
		),
	}

	if logger != nil {
		opts = append(opts, server.WithLogger(logger))
	}

	opts = append(opts,
		server.WithAfterConnect(afterBroadcastConnect(svc)),
		server.WithAfterDisconnect(afterBroadcastDisconnect(svc)),
	)

	s, err := ws.NewServer(c.Ws.Addr, c.Ws.Path, svc, opts...)
	if err != nil {
		return nil, errors.Wrap(err, "create WebSocket server failed")
	}

	return s, nil
}

var originLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func validWebSocketOrigin(origin string) bool {
	u, err := url.Parse(origin)
	// Only a scheme and authority are allowed, including no empty ? or # suffix.
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || origin != u.Scheme+"://"+u.Host {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return false
	}

	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !originLabel.MatchString(label) {
			return false
		}
	}
	return true
}
