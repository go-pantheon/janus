package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"syscall"
	"time"

	netconf "github.com/go-pantheon/fabrica-net/conf"
	kcpframe "github.com/go-pantheon/fabrica-net/kcp/frame"
	kcpserver "github.com/go-pantheon/fabrica-net/kcp/server"
	kcputil "github.com/go-pantheon/fabrica-net/kcp/util"
	wsframe "github.com/go-pantheon/fabrica-net/websocket/frame"
	wsserver "github.com/go-pantheon/fabrica-net/websocket/server"
	"github.com/go-pantheon/fabrica-net/websocket/wsconn"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	gateserver "github.com/go-pantheon/janus/app/gate/internal/server"
	"github.com/gorilla/websocket"
	kcpgo "github.com/xtaci/kcp-go/v5"
	"github.com/xtaci/smux"
)

const (
	downlinkWSPath           = "/ws"
	downlinkWSOrigin         = "http://localhost:7002"
	downlinkHandshakeTimeout = 5 * time.Second
	downlinkStopTimeout      = 3 * time.Second
)

type downlinkTransports struct {
	wsURL     string
	kcpAddr   string
	wsSrv     *wsserver.Server
	kcpSrv    *kcpserver.Server
	stopWS    func(*wsserver.Server) error
	stopKCP   func(*kcpserver.Server) error
	closeOnce sync.Once
	closeErr  error
}

type wsBindOps struct {
	probeAddr func(context.Context) (string, error)
	newServer func(string) (*wsserver.Server, error)
	start     func(context.Context, *wsserver.Server) error
	stop      func(*wsserver.Server) error
}

type kcpBindOps struct {
	newServer func() (*kcpserver.Server, error)
	endpoint  func(*kcpserver.Server) (string, error)
	start     func(context.Context, *kcpserver.Server) error
	stop      func(*kcpserver.Server) error
}

func startDownlinkTransports(ctx context.Context, svc *service.Service) (*downlinkTransports, error) {
	if svc == nil {
		return nil, errors.New("下行传输服务不能为空")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logger := slog.New(slog.DiscardHandler)
	wsOps := newDownlinkWSBindOps(logger, svc)
	kcpOps := newDownlinkKCPBindOps(logger, svc)
	return startDownlinkTransportsWithOps(ctx, wsOps, kcpOps)
}

func newDownlinkWSBindOps(logger *slog.Logger, svc *service.Service) wsBindOps {
	return wsBindOps{
		probeAddr: probeLoopbackAddr,
		newServer: func(addr string) (*wsserver.Server, error) {
			cfg := &conf.Server{
				Ws: &conf.Server_WebSocket{
					Addr:         addr,
					Path:         downlinkWSPath,
					AllowOrigins: []string{downlinkWSOrigin},
				},
			}
			rt := &router.RouteTable{RouteTable: new(offlineDirectory)}
			return gateserver.NewWebSocketServer(cfg, logger, rt, svc)
		},
		start: func(ctx context.Context, srv *wsserver.Server) error {
			return srv.Start(ctx)
		},
		stop: stopWSServer,
	}
}

func newDownlinkKCPBindOps(logger *slog.Logger, svc *service.Service) kcpBindOps {
	return kcpBindOps{
		newServer: func() (*kcpserver.Server, error) {
			cfg := &conf.Server{
				Kcp: &conf.Server_KCP{
					Addr: "127.0.0.1:0",
				},
			}
			rt := &router.RouteTable{RouteTable: new(offlineDirectory)}
			return gateserver.NewKCPServer(cfg, logger, rt, svc)
		},
		endpoint: func(srv *kcpserver.Server) (string, error) {
			u, err := srv.Endpoint()
			if err != nil {
				return "", err
			}
			if err := validateLoopbackAddr(u.Host); err != nil {
				return "", fmt.Errorf("KCP 监听地址无效: %w", err)
			}
			return u.Host, nil
		},
		start: func(ctx context.Context, srv *kcpserver.Server) error {
			return srv.Start(ctx)
		},
		stop: stopKCPServer,
	}
}

func startDownlinkTransportsWithOps(ctx context.Context, wsOps wsBindOps, kcpOps kcpBindOps) (*downlinkTransports, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wsSrv, wsURL, err := startWSWithOps(ctx, wsOps)
	if err != nil {
		return nil, fmt.Errorf("启动 WebSocket 下行服务失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, wsOps.stop(wsSrv))
	}

	kcpSrv, err := kcpOps.newServer()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("创建 KCP 下行服务失败: %w", err), wsOps.stop(wsSrv))
	}
	kcpAddr, err := kcpOps.endpoint(kcpSrv)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("获取 KCP 绑定地址失败: %w", err), kcpOps.stop(kcpSrv), wsOps.stop(wsSrv))
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, kcpOps.stop(kcpSrv), wsOps.stop(wsSrv))
	}
	if err := kcpOps.start(ctx, kcpSrv); err != nil {
		return nil, errors.Join(fmt.Errorf("启动 KCP 下行服务失败: %w", err), kcpOps.stop(kcpSrv), wsOps.stop(wsSrv))
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, kcpOps.stop(kcpSrv), wsOps.stop(wsSrv))
	}

	return &downlinkTransports{
		wsURL:   wsURL,
		kcpAddr: kcpAddr,
		wsSrv:   wsSrv,
		kcpSrv:  kcpSrv,
		stopWS:  wsOps.stop,
		stopKCP: kcpOps.stop,
	}, nil
}

func startWSWithOps(ctx context.Context, ops wsBindOps) (*wsserver.Server, string, error) {
	var lastErr error
	for attempt := 1; attempt <= maxGatewayBindAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		addr, err := ops.probeAddr(ctx)
		if err != nil {
			return nil, "", err
		}
		if err := validateLoopbackAddr(addr); err != nil {
			return nil, "", err
		}
		srv, err := ops.newServer(addr)
		if err != nil {
			return nil, "", err
		}
		if err := ctx.Err(); err != nil {
			return nil, "", errors.Join(err, ops.stop(srv))
		}
		startErr := ops.start(ctx, srv)
		if startErr == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, "", errors.Join(ctxErr, ops.stop(srv))
			}
			return srv, "ws://" + addr + downlinkWSPath, nil
		}
		retryable := errors.Is(startErr, syscall.EADDRINUSE)
		if stopErr := ops.stop(srv); stopErr != nil {
			return nil, "", errors.Join(startErr, stopErr)
		}
		if !retryable {
			return nil, "", startErr
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", errors.Join(startErr, ctxErr)
		}
		lastErr = startErr
	}
	return nil, "", lastErr
}

func (t *downlinkTransports) close() error {
	if t == nil {
		return nil
	}
	t.closeOnce.Do(func() {
		var kcpErr, wsErr error
		if t.kcpSrv != nil {
			stopKCP := t.stopKCP
			if stopKCP == nil {
				stopKCP = stopKCPServer
			}
			kcpErr = stopKCP(t.kcpSrv)
		}
		if t.wsSrv != nil {
			stopWS := t.stopWS
			if stopWS == nil {
				stopWS = stopWSServer
			}
			wsErr = stopWS(t.wsSrv)
		}
		t.closeErr = errors.Join(kcpErr, wsErr)
	})
	return t.closeErr
}

func stopWSServer(srv *wsserver.Server) error {
	if srv == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), downlinkStopTimeout)
	defer cancel()
	return srv.Stop(stopCtx)
}

func stopKCPServer(srv *kcpserver.Server) error {
	if srv == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), downlinkStopTimeout)
	defer cancel()
	var err error
	for _, wid := range srv.WIDList() {
		if dErr := srv.Disconnect(stopCtx, wid); dErr != nil && dErr.Error() != "worker not found" {
			err = errors.Join(err, dErr)
		}
	}
	return errors.Join(err, srv.Stop(stopCtx))
}

func validateLoopbackAddr(addr string) error {
	endpoint, err := netip.ParseAddrPort(addr)
	if err != nil || endpoint.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || endpoint.Port() == 0 || endpoint.String() != addr {
		return errors.New("网关必须使用 127.0.0.1 回环地址和非零端口")
	}
	return nil
}

func validateLoopbackWSURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ws" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("WebSocket 地址必须为 ws://127.0.0.1:有效端口/路径")
	}
	if err := validateLoopbackAddr(u.Host); err != nil {
		return nil, err
	}
	if u.Path == "" || u.Path[0] != '/' {
		return nil, errors.New("WebSocket 路径无效")
	}
	return u, nil
}

func handshakeDeadline(ctx context.Context) time.Time {
	deadline := time.Now().Add(downlinkHandshakeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	return deadline
}

func dialDownlinkWS(ctx context.Context, wsURL string, uid int64, creds *credentials) (*downlinkClient, func(), error) {
	header := http.Header{}
	header.Set("Origin", downlinkWSOrigin)
	return dialDownlinkWSWithHeaders(ctx, wsURL, header, uid, creds)
}

func dialDownlinkWSWithHeaders(
	ctx context.Context,
	wsURL string,
	header http.Header,
	uid int64,
	creds *credentials,
) (*downlinkClient, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	u, err := validateLoopbackWSURL(wsURL)
	if err != nil {
		return nil, nil, err
	}
	if uid <= 0 {
		return nil, nil, fmt.Errorf("WebSocket 客户端 UID 必须为正整数: %d", uid)
	}
	if creds == nil {
		return nil, nil, errors.New("WebSocket 客户端凭据不能为空")
	}
	ticket, err := creds.issuePositiveTicket(uid, downlinkTargetSID, downlinkTargetColor)
	if err != nil {
		return nil, nil, err
	}

	dialer := websocket.Dialer{
		NetDialContext: func(dialCtx context.Context, _, address string) (net.Conn, error) {
			conn, dErr := (&net.Dialer{}).DialContext(dialCtx, "tcp4", address)
			if dErr != nil {
				return nil, dErr
			}
			return wsconn.WrapTransport(conn), nil
		},
		ReadBufferSize:   1024,
		WriteBufferSize:  1024,
		HandshakeTimeout: downlinkHandshakeTimeout,
	}
	rawConn, resp, err := dialer.DialContext(ctx, u.String(), header)
	var bodyCloseErr error
	if resp != nil && resp.Body != nil {
		bodyCloseErr = resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return nil, nil, errors.Join(fmt.Errorf("WebSocket 升级失败 (status=%d): %w", resp.StatusCode, err), bodyCloseErr)
		}
		return nil, nil, errors.Join(fmt.Errorf("WebSocket 连接失败: %w", err), bodyCloseErr)
	}

	wsConn := wsconn.NewWebSocketConn(rawConn)
	cleanup, finalize := newConnCloser(ctx, wsConn.Close)
	if bodyCloseErr != nil {
		return nil, nil, errors.Join(fmt.Errorf("关闭 WebSocket 握手响应体失败: %w", bodyCloseErr), finalize())
	}

	if err := wsConn.SetReadDeadline(handshakeDeadline(ctx)); err != nil {
		return nil, nil, errors.Join(err, finalize())
	}
	rc := &roomClient{uid: uid, codec: wsframe.New(wsConn), cipher: xnet.NewUnCryptor()}
	if err := handshakeWithSID(ctx, rc, downlinkTargetSID, ticket, creds.clientKey, creds.serverKey); err != nil {
		return nil, nil, errors.Join(err, finalize())
	}
	if err := wsConn.SetReadDeadline(time.Time{}); err != nil {
		return nil, nil, errors.Join(err, finalize())
	}
	return &downlinkClient{roomClient: rc, conn: wsConn, closeTransport: finalize}, cleanup, nil
}

func dialDownlinkKCP(ctx context.Context, addr string, uid int64, creds *credentials) (*downlinkClient, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := validateLoopbackAddr(addr); err != nil {
		return nil, nil, err
	}
	if uid <= 0 {
		return nil, nil, fmt.Errorf("KCP 客户端 UID 必须为正整数: %d", uid)
	}
	if creds == nil {
		return nil, nil, errors.New("KCP 客户端凭据不能为空")
	}
	ticket, err := creds.issuePositiveTicket(uid, downlinkTargetSID, downlinkTargetColor)
	if err != nil {
		return nil, nil, err
	}

	kcpCfg := netconf.Default().KCP
	configurer := kcputil.NewConnConfigurer(kcpCfg)

	udpSess, err := kcpgo.DialWithOptions(addr, nil, kcpCfg.DataShards, kcpCfg.ParityShards)
	if err != nil {
		return nil, nil, fmt.Errorf("KCP 拨号失败: %w", err)
	}
	configurer.ConfigureConnection(udpSess)

	smuxSess, err := smux.Client(udpSess, configurer.CreateSmuxConfig())
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("KCP 创建 smux 会话失败: %w", err), udpSess.Close())
	}
	stream, err := smuxSess.OpenStream()
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("KCP 打开 smux 单流失败: %w", err), smuxSess.Close())
	}

	closeStream, finalizeTransport := newKCPTransportCloser(ctx, stream.Close, smuxSess.Close)

	if err := stream.SetReadDeadline(handshakeDeadline(ctx)); err != nil {
		return nil, nil, errors.Join(err, finalizeTransport())
	}
	rc := &roomClient{uid: uid, codec: kcpframe.New(stream), cipher: xnet.NewUnCryptor()}
	if err := handshakeWithSID(ctx, rc, downlinkTargetSID, ticket, creds.clientKey, creds.serverKey); err != nil {
		return nil, nil, errors.Join(err, finalizeTransport())
	}
	if err := stream.SetReadDeadline(time.Time{}); err != nil {
		return nil, nil, errors.Join(err, finalizeTransport())
	}
	// Two-stage close: the returned cleanup closes only the smux stream so KCP
	// delivers cmdFIN reliably to the server; finalizeTransport cancels the ctx
	// fallback and synchronously closes smuxSess (which also closes udpSess)
	// after server active count drops to 0 and Stop ends.
	return &downlinkClient{
		roomClient:     rc,
		conn:           stream,
		closeTransport: finalizeTransport,
	}, closeStream, nil
}

func newKCPTransportCloser(
	ctx context.Context,
	closeStreamFn func() error,
	closeSessionFn func() error,
) (closeStream func(), finalize func() error) {
	var (
		streamOnce    sync.Once
		transportOnce sync.Once
		streamErr     error
		transportErr  error
	)
	closeStream = func() {
		streamOnce.Do(func() {
			if closeStreamFn != nil {
				streamErr = closeStreamFn()
			}
		})
	}
	closeTransport := func() error {
		transportOnce.Do(func() {
			closeStream()
			var sessionErr error
			if closeSessionFn != nil {
				sessionErr = closeSessionFn()
			}
			transportErr = errors.Join(streamErr, sessionErr)
		})
		return transportErr
	}
	stopCtxWatch := context.AfterFunc(ctx, func() {
		_ = closeTransport()
	})
	finalize = func() error {
		stopCtxWatch()
		return closeTransport()
	}
	return closeStream, finalize
}
