//go:build janus_loopback

package server

import (
	"context"
	"log/slog"
	"testing"
	"time"

	netserver "github.com/go-pantheon/fabrica-net/server"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/stretchr/testify/require"
)

func TestKCPServerBroadcastHooksLoopback(t *testing.T) {
	t.Parallel()

	store := newHookRouteStore()
	svc, rt := newReadyHookService(t, store)

	cfg := &conf.Server{
		Tcp: &conf.Server_TCP{Addr: "127.0.0.1:0"},
		Ws:  &conf.Server_WebSocket{Addr: "127.0.0.1:0", Path: "/ws", AllowOrigins: []string{"http://localhost:7002"}},
		Kcp: &conf.Server_KCP{Addr: "127.0.0.1:0"},
	}

	tcpSrv, err := NewTCPServer(cfg, slog.New(slog.DiscardHandler), rt, svc)
	require.NoError(t, err)
	wsSrv, err := NewWebSocketServer(cfg, slog.New(slog.DiscardHandler), rt, svc)
	require.NoError(t, err)
	kcpSrv, err := NewKCPServer(cfg, slog.New(slog.DiscardHandler), rt, svc)
	require.NoError(t, err)
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		require.NoError(t, kcpSrv.Stop(stopCtx))
	})

	// All three real server instances wire afterBroadcastConnect and afterBroadcastDisconnect on one Service.
	wTCP := &hookBroadcastWorker{wid: 21, session: authenticateHookSession(t, svc, 301)}
	wWS := &hookBroadcastWorker{wid: 22, session: authenticateHookSession(t, svc, 302)}
	wKCP := &hookBroadcastWorker{wid: 23, session: authenticateHookSession(t, svc, 303)}

	require.NoError(t, tcpSrv.AfterConnect()(netserver.EmptyInspectorFunc)(t.Context(), wTCP))
	require.NoError(t, wsSrv.AfterConnect()(netserver.EmptyInspectorFunc)(t.Context(), wWS))
	require.NoError(t, kcpSrv.AfterConnect()(netserver.EmptyInspectorFunc)(t.Context(), wKCP))
	require.Equal(t, 3, svc.ActiveBroadcastSessions("blue", 1))

	pack, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("kcp-loopback-notice"))
	require.NoError(t, err)
	q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 3, q)
	require.Zero(t, f)
	require.Len(t, wTCP.received(), 1)
	require.Len(t, wWS.received(), 1)
	require.Len(t, wKCP.received(), 1)

	// Cut over UID 303 from KCP to WS, then fire KCP's real AfterDisconnect hook.
	w303WS := &hookBroadcastWorker{wid: 24, session: authenticateHookSession(t, svc, 303)}
	require.NoError(t, wsSrv.AfterConnect()(netserver.EmptyInspectorFunc)(t.Context(), w303WS))
	require.NoError(t, kcpSrv.AfterDisconnect()(netserver.EmptyInspectorFunc)(t.Context(), wKCP))
	require.Equal(t, 3, svc.ActiveBroadcastSessions("blue", 1))

	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack)
	require.NoError(t, err)
	require.Equal(t, 3, q)
	require.Zero(t, f)
	require.Len(t, wKCP.received(), 1, "disconnected KCP worker must not receive post-cutover broadcast")
	require.Len(t, w303WS.received(), 1, "replacement WS worker must receive broadcast")
}
