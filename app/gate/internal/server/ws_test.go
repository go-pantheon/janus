package server

import (
	"log/slog"
	"testing"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/file"
	netconf "github.com/go-pantheon/fabrica-net/conf"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	"github.com/stretchr/testify/require"
)

func TestWebSocketOriginsDefaultDeny(t *testing.T) {
	t.Parallel()
	for _, origins := range [][]string{nil, {}} {
		cfg := &conf.Server{
			Ws:  &conf.Server_WebSocket{Addr: "127.0.0.1:7002", Path: "/ws", AllowOrigins: origins},
			Tcp: &conf.Server_TCP{Addr: "127.0.0.1:7001"},
		}
		rt, svc := new(router.RouteTable), new(service.Service)
		s, err := NewWebSocketServer(cfg, slog.Default(), rt, svc)
		require.NoError(t, err)
		require.Empty(t, s.Conf().WebSocket.AllowOrigins)
		tcp, err := NewTCPServer(cfg, slog.Default(), rt, svc)
		require.NoError(t, err)
		require.Equal(t, netconf.Default(), tcp.Conf())
	}
}

func loadWebSocketConfig(t *testing.T) *conf.Server {
	t.Helper()
	c := config.New(config.WithSource(file.NewSource("testdata/ws.yaml")))
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	require.NoError(t, c.Load())
	var bc conf.Bootstrap
	require.NoError(t, c.Scan(&bc))
	require.Equal(t, "/ws", bc.GetServer().GetWs().GetPath())
	return bc.Server
}

func TestWebSocketOriginsFromConfig(t *testing.T) {
	t.Parallel()
	cfg := loadWebSocketConfig(t)
	want := netconf.Default()
	want.WebSocket.AllowOrigins = []string{"http://localhost:7002", "https://gate.example"}
	require.Equal(t, want.WebSocket.AllowOrigins, cfg.Ws.AllowOrigins)
	rt, svc := new(router.RouteTable), new(service.Service)
	first, err := NewWebSocketServer(cfg, slog.Default(), rt, svc)
	require.NoError(t, err)
	second, err := NewWebSocketServer(cfg, slog.Default(), rt, svc)
	require.NoError(t, err)
	require.Equal(t, want, first.Conf())
	cfg.Ws.AllowOrigins[0] = "http://localhost:7003"
	require.Equal(t, want, first.Conf())
	first.Conf().WebSocket.AllowOrigins[1] = "https://other.example"
	require.Equal(t, want, second.Conf())
}

func TestWebSocketOriginsRejectInvalidConfig(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{
		"", " ", "*", "null", "http://*.example", "https://host*", "localhost:7002",
		" http://localhost", "http://localhost ", "http://a b", "https://a\tb",
		"ws://example.com", "file://host", "http://", "https://:443",
		"https://user@host", "https://host/", "https://host/path", "https://host?",
		"https://host?q", "https://host#", "https://host#fragment", "http://host:",
		"http://host:0", "http://host:65536", "http://host:abc", "http://::1",
		"http://[bad]", "http://bad..example", "https://host,https://other",
	} {
		cfg := &conf.Server{Ws: &conf.Server_WebSocket{Addr: "127.0.0.1:7002", Path: "/ws",
			AllowOrigins: []string{"http://localhost:7002", bad}}}
		s, err := NewWebSocketServer(cfg, slog.Default(), new(router.RouteTable), new(service.Service))
		require.Error(t, err, "accepted %q", bad)
		require.Nil(t, s)
		require.EqualError(t, err, "invalid server.ws.allow_origins[1]")
	}
}

func TestWebSocketOriginsExactValues(t *testing.T) {
	t.Parallel()
	origins := []string{"http://127.0.0.1:1", "https://[::1]:65535", "https://[2001:db8::1]", "https://Gate-1.example:443"}
	cfg := &conf.Server{Ws: &conf.Server_WebSocket{Addr: "127.0.0.1:7002", Path: "/ws", AllowOrigins: origins}}
	s, err := NewWebSocketServer(cfg, slog.Default(), new(router.RouteTable), new(service.Service))
	require.NoError(t, err)
	require.Equal(t, origins, s.Conf().WebSocket.AllowOrigins)
}
