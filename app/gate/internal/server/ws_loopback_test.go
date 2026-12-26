//go:build janus_loopback

package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	"github.com/stretchr/testify/require"
)

func TestWebSocketOriginsLoopback(t *testing.T) {
	t.Parallel()
	cfg := loadWebSocketConfig(t)
	endpoint := startLoopbackWS(t, cfg)
	checkUpgrade(t, endpoint, []string{"http://localhost:7002"}, http.StatusSwitchingProtocols)
	checkUpgrade(t, endpoint, []string{"https://gate.example"}, http.StatusSwitchingProtocols)
	checkUpgrade(t, endpoint, nil, http.StatusForbidden)
	for _, origin := range []string{"", "*", "null", "https://localhost:7002", "http://127.0.0.1:7002", "http://localhost:7003"} {
		checkUpgrade(t, endpoint, []string{origin}, http.StatusForbidden)
	}
	cfg.Ws.AllowOrigins = nil
	empty := startLoopbackWS(t, cfg)
	checkUpgrade(t, empty, []string{"http://localhost:7002"}, http.StatusForbidden)
	checkUpgrade(t, empty, []string{"*"}, http.StatusForbidden)
}

func startLoopbackWS(t *testing.T, cfg *conf.Server) string {
	t.Helper()
	// Fabrica reports the configured address even when port zero was requested.
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	cfg.Ws.Addr = l.Addr().String()
	require.NoError(t, l.Close())
	s, err := NewWebSocketServer(cfg, slog.Default(), new(router.RouteTable), new(service.Service))
	require.NoError(t, err)
	// Stop the server explicitly before its context cancels the accept loop.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() {
		stop, release := context.WithTimeout(ctx, 5*time.Second)
		defer release()
		require.NoError(t, s.Stop(stop))
	})
	return "http://" + cfg.Ws.Addr + cfg.Ws.Path
}

func checkUpgrade(t *testing.T, endpoint string, origins []string, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	require.NoError(t, err)
	var nonce [16]byte
	_, err = rand.Read(nonce[:])
	require.NoError(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(nonce[:]))
	req.Header["Origin"] = origins
	// No proxy lookup or redirects. Only contact the listener started by this test.
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, want, resp.StatusCode, "Origin %q", origins)
	if want == http.StatusSwitchingProtocols {
		require.Equal(t, "websocket", resp.Header.Get("Upgrade"))
		require.NotEmpty(t, resp.Header.Get("Sec-WebSocket-Accept"))
	}
}
