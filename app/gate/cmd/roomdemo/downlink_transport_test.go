package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	netconf "github.com/go-pantheon/fabrica-net/conf"
	kcpframe "github.com/go-pantheon/fabrica-net/kcp/frame"
	kcpserver "github.com/go-pantheon/fabrica-net/kcp/server"
	kcputil "github.com/go-pantheon/fabrica-net/kcp/util"
	wsframe "github.com/go-pantheon/fabrica-net/websocket/frame"
	wsserver "github.com/go-pantheon/fabrica-net/websocket/server"
	"github.com/go-pantheon/fabrica-net/websocket/wsconn"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/xtaci/smux"
	"google.golang.org/protobuf/proto"
)

func waitDownlinkTransportSessions(ctx context.Context, svc *service.Service, want int) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID) == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待网关登记 (%s,%d) 会话数为 %d 超时（当前 %d）: %w",
				downlinkTargetColor, downlinkTargetSID, want, svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID), ctx.Err())
		case <-ticker.C:
		}
	}
}

func isExpectedSupersededNoPacketErr(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var wsCloseErr *websocket.CloseError
	if errors.As(err, &wsCloseErr) {
		return wsCloseErr.Code == websocket.CloseNormalClosure || wsCloseErr.Code == websocket.CloseGoingAway
	}
	return false
}

func TestDownlinkTransportInputValidation(t *testing.T) {
	t.Parallel()

	creds, err := testCredentials()
	require.NoError(t, err)

	var nilTransports *downlinkTransports
	require.NoError(t, nilTransports.close())

	_, err = startDownlinkTransports(t.Context(), nil)
	require.Error(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = startDownlinkTransports(canceled, new(service.Service))
	require.ErrorIs(t, err, context.Canceled)

	for _, badWS := range []string{
		"",
		"http://127.0.0.1:7002/ws",
		"wss://127.0.0.1:7002/ws",
		"ws://192.0.2.1:7002/ws",
		"ws://localhost:7002/ws",
		"ws://127.0.0.1:0/ws",
		"ws://127.0.0.1:7002",
		"ws://127.0.0.1:7002/ws?a=1",
		"ws://127.0.0.1:7002/ws#frag",
		"ws://user@127.0.0.1:7002/ws",
	} {
		_, _, err := dialDownlinkWS(t.Context(), badWS, 201, creds)
		require.Error(t, err, "badWS=%q", badWS)
	}
	_, _, err = dialDownlinkWS(t.Context(), "ws://127.0.0.1:7002/ws", 0, creds)
	require.Error(t, err)
	_, _, err = dialDownlinkWS(t.Context(), "ws://127.0.0.1:7002/ws", 201, nil)
	require.Error(t, err)
	_, _, err = dialDownlinkWS(canceled, "ws://127.0.0.1:7002/ws", 201, creds)
	require.ErrorIs(t, err, context.Canceled)

	for _, badKCP := range []string{
		"",
		"192.0.2.1:7003",
		"localhost:7003",
		"127.0.0.1:0",
		"[::1]:7003",
		"127.0.0.1:65536",
		"kcp://127.0.0.1:7003",
	} {
		_, _, err := dialDownlinkKCP(t.Context(), badKCP, 202, creds)
		require.Error(t, err, "badKCP=%q", badKCP)
	}
	_, _, err = dialDownlinkKCP(t.Context(), "127.0.0.1:7003", 0, creds)
	require.Error(t, err)
	_, _, err = dialDownlinkKCP(t.Context(), "127.0.0.1:7003", 202, nil)
	require.Error(t, err)
	_, _, err = dialDownlinkKCP(canceled, "127.0.0.1:7003", 202, creds)
	require.ErrorIs(t, err, context.Canceled)
}

func TestDownlinkWSBindRetryAndReverseCleanupUnit(t *testing.T) {
	t.Parallel()

	t.Run("eaddrinuse_retries_after_clean_stop", func(t *testing.T) {
		t.Parallel()
		var attempts, stops int
		var created []*wsserver.Server
		var stopped []*wsserver.Server
		ops := wsBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return fmt.Sprintf("127.0.0.1:%d", 42000+attempts), nil
			},
			newServer: func(string) (*wsserver.Server, error) {
				s := new(wsserver.Server)
				created = append(created, s)
				return s, nil
			},
			start: func(context.Context, *wsserver.Server) error {
				if attempts == 1 {
					return fmt.Errorf("listen failed: %w", syscall.EADDRINUSE)
				}
				return nil
			},
			stop: func(s *wsserver.Server) error {
				stops++
				stopped = append(stopped, s)
				return nil
			},
		}

		srv, wsURL, err := startWSWithOps(t.Context(), ops)
		require.NoError(t, err)
		require.Equal(t, "ws://127.0.0.1:42002/ws", wsURL)
		require.Equal(t, 2, attempts)
		require.Equal(t, 1, stops)
		require.Len(t, created, 2)
		require.Same(t, created[0], stopped[0])
		require.Same(t, created[1], srv)
	})

	t.Run("persistent_eaddrinuse_exhausts_three_attempts", func(t *testing.T) {
		t.Parallel()
		var attempts, stops int
		ops := wsBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:42100", nil
			},
			newServer: func(string) (*wsserver.Server, error) { return new(wsserver.Server), nil },
			start:     func(context.Context, *wsserver.Server) error { return fmt.Errorf("busy: %w", syscall.EADDRINUSE) },
			stop: func(*wsserver.Server) error {
				stops++
				return nil
			},
		}

		srv, wsURL, err := startWSWithOps(t.Context(), ops)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.Nil(t, srv)
		require.Empty(t, wsURL)
		require.Equal(t, maxGatewayBindAttempts, attempts)
		require.Equal(t, maxGatewayBindAttempts, stops)
	})

	t.Run("non_eaddrinuse_does_not_retry", func(t *testing.T) {
		t.Parallel()
		var attempts, stops int
		ops := wsBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:42101", nil
			},
			newServer: func(string) (*wsserver.Server, error) { return new(wsserver.Server), nil },
			start:     func(context.Context, *wsserver.Server) error { return fmt.Errorf("denied: %w", syscall.EACCES) },
			stop: func(*wsserver.Server) error {
				stops++
				return nil
			},
		}

		srv, wsURL, err := startWSWithOps(t.Context(), ops)
		require.ErrorIs(t, err, syscall.EACCES)
		require.Nil(t, srv)
		require.Empty(t, wsURL)
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, stops)
	})

	t.Run("cleanup_failure_stops_retry_and_joins_errors", func(t *testing.T) {
		t.Parallel()
		stopErr := errors.New("ws cleanup failed")
		var attempts, stops int
		ops := wsBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:42102", nil
			},
			newServer: func(string) (*wsserver.Server, error) { return new(wsserver.Server), nil },
			start:     func(context.Context, *wsserver.Server) error { return fmt.Errorf("busy: %w", syscall.EADDRINUSE) },
			stop: func(*wsserver.Server) error {
				stops++
				return stopErr
			},
		}

		srv, wsURL, err := startWSWithOps(t.Context(), ops)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.ErrorIs(t, err, stopErr)
		require.Nil(t, srv)
		require.Empty(t, wsURL)
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, stops)
	})

	t.Run("canceled_context_stops_retry", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		var attempts, stops int
		ops := wsBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:42103", nil
			},
			newServer: func(string) (*wsserver.Server, error) { return new(wsserver.Server), nil },
			start: func(context.Context, *wsserver.Server) error {
				cancel()
				return fmt.Errorf("busy: %w", syscall.EADDRINUSE)
			},
			stop: func(*wsserver.Server) error {
				stops++
				return nil
			},
		}

		srv, wsURL, err := startWSWithOps(ctx, ops)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, srv)
		require.Empty(t, wsURL)
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, stops)
	})

	t.Run("kcp_start_failure_triggers_reverse_cleanup", func(t *testing.T) {
		t.Parallel()
		var order []string
		kcpStartErr := errors.New("kcp start failed")
		wsOps := wsBindOps{
			probeAddr: func(context.Context) (string, error) { return "127.0.0.1:42201", nil },
			newServer: func(string) (*wsserver.Server, error) { return new(wsserver.Server), nil },
			start:     func(context.Context, *wsserver.Server) error { return nil },
			stop: func(*wsserver.Server) error {
				order = append(order, "ws")
				return nil
			},
		}
		kcpOps := kcpBindOps{
			newServer: func() (*kcpserver.Server, error) { return new(kcpserver.Server), nil },
			endpoint:  func(*kcpserver.Server) (string, error) { return "127.0.0.1:42202", nil },
			start:     func(context.Context, *kcpserver.Server) error { return kcpStartErr },
			stop: func(*kcpserver.Server) error {
				order = append(order, "kcp")
				return nil
			},
		}

		tr, err := startDownlinkTransportsWithOps(t.Context(), wsOps, kcpOps)
		require.ErrorIs(t, err, kcpStartErr)
		require.Nil(t, tr)
		require.Equal(t, []string{"kcp", "ws"}, order)
	})

	t.Run("close_stops_reverse_order_and_is_idempotent", func(t *testing.T) {
		t.Parallel()
		var order []string
		wsOps := wsBindOps{
			probeAddr: func(context.Context) (string, error) { return "127.0.0.1:42211", nil },
			newServer: func(string) (*wsserver.Server, error) { return new(wsserver.Server), nil },
			start:     func(context.Context, *wsserver.Server) error { return nil },
			stop: func(*wsserver.Server) error {
				order = append(order, "ws")
				return nil
			},
		}
		kcpOps := kcpBindOps{
			newServer: func() (*kcpserver.Server, error) { return new(kcpserver.Server), nil },
			endpoint:  func(*kcpserver.Server) (string, error) { return "127.0.0.1:42212", nil },
			start:     func(context.Context, *kcpserver.Server) error { return nil },
			stop: func(*kcpserver.Server) error {
				order = append(order, "kcp")
				return nil
			},
		}

		tr, err := startDownlinkTransportsWithOps(t.Context(), wsOps, kcpOps)
		require.NoError(t, err)
		require.Equal(t, "ws://127.0.0.1:42211/ws", tr.wsURL)
		require.Equal(t, "127.0.0.1:42212", tr.kcpAddr)
		require.NoError(t, tr.close())
		require.NoError(t, tr.close())
		require.Equal(t, []string{"kcp", "ws"}, order)
	})
}

type singlePipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
}

func (l *singlePipeListener) Accept() (net.Conn, error) {
	select {
	case c, ok := <-l.ch:
		if !ok {
			return nil, net.ErrClosed
		}
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *singlePipeListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *singlePipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7002}
}

func makeRealPipeWebSocketPair(t *testing.T) (clientWS, serverWS *wsconn.WebSocketConn, cleanup func()) {
	t.Helper()
	clientRaw, serverRaw := net.Pipe()
	lis := &singlePipeListener{
		ch:     make(chan net.Conn, 1),
		closed: make(chan struct{}),
	}
	lis.ch <- wsconn.WrapTransport(serverRaw)

	srvConnCh := make(chan *wsconn.WebSocketConn, 1)
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return r.Header.Get("Origin") == downlinkWSOrigin
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc(downlinkWSPath, func(w http.ResponseWriter, r *http.Request) {
		c, uErr := upgrader.Upgrade(w, r, nil)
		if uErr != nil {
			return
		}
		srvConnCh <- wsconn.NewWebSocketConn(c)
	})
	httpSrv := &http.Server{Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = httpSrv.Serve(lis)
	}()

	dialer := websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return wsconn.WrapTransport(clientRaw), nil
		},
	}
	hdr := http.Header{}
	hdr.Set("Origin", downlinkWSOrigin)
	rawCli, resp, err := dialer.DialContext(t.Context(), "ws://127.0.0.1:7002"+downlinkWSPath, hdr)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.NoError(t, err)
	cliWS := wsconn.NewWebSocketConn(rawCli)
	srvWS := <-srvConnCh

	cleanup = func() {
		_ = cliWS.Close()
		_ = srvWS.Close()
		_ = lis.Close()
		_ = httpSrv.Close()
		<-serveDone
	}
	return cliWS, srvWS, cleanup
}

func TestDownlinkWSAndKCPClientFramingAndDeadline(t *testing.T) {
	t.Parallel()

	encodeNotice := func(t *testing.T, text string) xnet.Pack {
		t.Helper()
		raw, err := proto.Marshal(&pkt.Packet{
			Mod:  service.PublicNoticeMod,
			Seq:  service.PublicNoticeSeq,
			Data: []byte(text),
		})
		require.NoError(t, err)
		return raw
	}

	t.Run("ws_native_frame_read_notice_and_terminal_quiet_and_eof", func(t *testing.T) {
		t.Parallel()
		cliWS, srvWS, cleanup := makeRealPipeWebSocketPair(t)
		defer cleanup()

		srvCodec := wsframe.New(srvWS)
		cli := &downlinkClient{
			roomClient: &roomClient{uid: 201, codec: wsframe.New(cliWS), cipher: xnet.NewUnCryptor()},
			conn:       cliWS,
		}

		// Read two consecutive notices over WS native frames.
		errCh := make(chan error, 1)
		go func() {
			errCh <- srvCodec.Encode(encodeNotice(t, downlinkNoticeFirst))
		}()
		require.NoError(t, cli.readNotice(t.Context(), downlinkNoticeFirst))
		require.NoError(t, <-errCh)

		go func() {
			errCh <- srvCodec.Encode(encodeNotice(t, downlinkNoticeSecond))
		}()
		require.NoError(t, cli.readNotice(t.Context(), downlinkNoticeSecond))
		require.NoError(t, <-errCh)

		// Terminal quiet timeout returns nil (does not fail when silent).
		require.NoError(t, cli.expectNoPacket(t.Context(), 80*time.Millisecond))

		// Separate pipe proves closed connection NEVER falsely passes expectNoPacket.
		cliWS2, srvWS2, cleanup2 := makeRealPipeWebSocketPair(t)
		defer cleanup2()
		cli2 := &downlinkClient{
			roomClient: &roomClient{uid: 201, codec: wsframe.New(cliWS2), cipher: xnet.NewUnCryptor()},
			conn:       cliWS2,
		}
		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			_ = srvWS2.Close()
		}()
		require.ErrorContains(t, cli2.expectNoPacket(t.Context(), 500*time.Millisecond), "静默校验异常")
		<-closeDone
	})

	t.Run("kcp_smux_single_stream_read_notice_and_terminal_quiet_and_eof", func(t *testing.T) {
		t.Parallel()
		clientPipe, serverPipe := net.Pipe()
		defer func() {
			_ = clientPipe.Close()
			_ = serverPipe.Close()
		}()

		smuxCfg := kcputil.NewConnConfigurer(netconf.Default().KCP).CreateSmuxConfig()
		cliSess, err := smux.Client(clientPipe, smuxCfg)
		require.NoError(t, err)
		defer func() { _ = cliSess.Close() }()
		srvSess, err := smux.Server(serverPipe, smuxCfg)
		require.NoError(t, err)
		defer func() { _ = srvSess.Close() }()

		srvStreamCh := make(chan *smux.Stream, 1)
		srvAcceptErr := make(chan error, 1)
		go func() {
			s, aErr := srvSess.AcceptStream()
			if aErr != nil {
				srvAcceptErr <- aErr
				return
			}
			srvStreamCh <- s
			srvAcceptErr <- nil
		}()

		cliStream, err := cliSess.OpenStream()
		require.NoError(t, err)
		defer func() { _ = cliStream.Close() }()

		cli := &downlinkClient{
			roomClient: &roomClient{uid: 202, codec: kcpframe.New(cliStream), cipher: xnet.NewUnCryptor()},
			conn:       cliStream,
		}

		// Trigger stream accept on server by encoding a client packet first (smux sends SYN lazily on first Write).
		cliCodec := kcpframe.New(cliStream)
		go func() {
			_ = cliCodec.Encode(xnet.Pack{1, 2, 3})
		}()
		srvStream := <-srvStreamCh
		require.NoError(t, <-srvAcceptErr)
		defer func() { _ = srvStream.Close() }()

		srvCodec := kcpframe.New(srvStream)
		_, rel, err := srvCodec.Decode()
		require.NoError(t, err)
		rel()

		errCh := make(chan error, 1)
		go func() {
			errCh <- srvCodec.Encode(encodeNotice(t, downlinkNoticeFirst))
		}()
		require.NoError(t, cli.readNotice(t.Context(), downlinkNoticeFirst))
		require.NoError(t, <-errCh)

		// Terminal quiet timeout returns nil.
		require.NoError(t, cli.expectNoPacket(t.Context(), 80*time.Millisecond))

		// Closing server stream causes expectNoPacket to fail (never false quiet).
		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			_ = srvStream.Close()
		}()
		require.ErrorContains(t, cli.expectNoPacket(t.Context(), 500*time.Millisecond), "静默校验异常")
		<-closeDone
	})
}

func TestDownlinkWSBindRetryRealPlaceholderLoopback(t *testing.T) {
	t.Parallel()

	t.Run("placeholder_retry_switches_port", func(t *testing.T) {
		t.Parallel()
		runCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()

		placeholderAddr, closePlaceholder := openPlaceholderListener(t, runCtx)
		svc, withdraw := newTestBindService(t, "ws-bind-retry-switch")
		defer withdraw()

		baseOps := newDownlinkWSBindOps(slog.New(slog.DiscardHandler), svc)
		var probeCalls int
		var created []*wsserver.Server
		var stopped []*wsserver.Server
		ops := wsBindOps{
			probeAddr: func(ctx context.Context) (string, error) {
				probeCalls++
				if probeCalls == 1 {
					return placeholderAddr, nil
				}
				return baseOps.probeAddr(ctx)
			},
			newServer: func(addr string) (*wsserver.Server, error) {
				s, err := baseOps.newServer(addr)
				if err == nil {
					created = append(created, s)
				}
				return s, err
			},
			start: baseOps.start,
			stop: func(s *wsserver.Server) error {
				stopped = append(stopped, s)
				return baseOps.stop(s)
			},
		}

		srv, wsURL, err := startWSWithOps(runCtx, ops)
		require.NoError(t, err)
		require.NotNil(t, srv)
		defer func() { require.NoError(t, stopWSServer(srv)) }()

		require.Regexp(t, "^ws://127[.]0[.]0[.]1:[1-9][0-9]*/ws$", wsURL)
		require.NotEqual(t, "ws://"+placeholderAddr+downlinkWSPath, wsURL)
		require.GreaterOrEqual(t, probeCalls, 2)
		require.LessOrEqual(t, probeCalls, maxGatewayBindAttempts)
		require.Len(t, created, probeCalls)
		require.Len(t, stopped, probeCalls-1)
		require.Same(t, created[0], stopped[0])
		require.NotSame(t, created[0], srv)

		assertPlaceholderHeld(t, runCtx, placeholderAddr)
		closePlaceholder()
	})

	t.Run("persistent_occupancy_exhausts_attempts", func(t *testing.T) {
		t.Parallel()
		runCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()

		placeholderAddr, closePlaceholder := openPlaceholderListener(t, runCtx)
		svc, withdraw := newTestBindService(t, "ws-bind-retry-exhaust")
		defer withdraw()

		baseOps := newDownlinkWSBindOps(slog.New(slog.DiscardHandler), svc)
		var probeCalls, stopCalls int
		ops := wsBindOps{
			probeAddr: func(context.Context) (string, error) {
				probeCalls++
				return placeholderAddr, nil
			},
			newServer: baseOps.newServer,
			start:     baseOps.start,
			stop: func(s *wsserver.Server) error {
				stopCalls++
				return baseOps.stop(s)
			},
		}

		srv, wsURL, err := startWSWithOps(runCtx, ops)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.Nil(t, srv)
		require.Empty(t, wsURL)
		require.Equal(t, maxGatewayBindAttempts, probeCalls)
		require.Equal(t, maxGatewayBindAttempts, stopCalls)

		assertPlaceholderHeld(t, runCtx, placeholderAddr)
		closePlaceholder()
	})
}

func TestDownlinkWSIllegalOriginRejectedLoopback(t *testing.T) {
	t.Parallel()

	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	gw, err := startDownlinkGateway(ctx, time.Now().Add(10*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, gw.stop()) }()

	tr, err := startDownlinkTransports(ctx, gw.svc)
	require.NoError(t, err)
	defer func() { require.NoError(t, tr.close()) }()

	// Missing Origin header must be rejected with 403.
	_, _, err = dialDownlinkWSWithHeaders(ctx, tr.wsURL, http.Header{}, 201, creds)
	require.ErrorContains(t, err, "status=403")

	for _, badOrigin := range []string{
		"",
		"*",
		"null",
		"https://localhost:7002",
		"http://127.0.0.1:7002",
		"http://localhost:7003",
		"http://evil.example",
	} {
		hdr := http.Header{"Origin": []string{badOrigin}}
		_, _, err = dialDownlinkWSWithHeaders(ctx, tr.wsURL, hdr, 201, creds)
		require.ErrorContains(t, err, "status=403", "origin=%q", badOrigin)
	}
	require.Zero(t, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))

	// Exact configured Origin succeeds.
	wsCli, closeWS, err := dialDownlinkWS(ctx, tr.wsURL, 201, creds)
	require.NoError(t, err)
	require.NotNil(t, wsCli)
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 1))
	closeWS()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 0))
}

func TestDownlinkCrossTransportSameUIDSupersedeLoopback(t *testing.T) {
	t.Parallel()

	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	gw, err := startDownlinkGateway(ctx, time.Now().Add(12*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, gw.stop()) }()

	tr, err := startDownlinkTransports(ctx, gw.svc)
	require.NoError(t, err)
	defer func() { require.NoError(t, tr.close()) }()

	const sharedUID int64 = 301

	// 1. Connect old TCP client for sharedUID.
	tcpTicket, err := creds.issuePositiveTicket(sharedUID, downlinkTargetSID, downlinkTargetColor)
	require.NoError(t, err)
	oldTCP, closeOldTCP, err := dialDownlinkClient(ctx, gw.tcpAddr, sharedUID, downlinkTargetSID, tcpTicket, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeOldTCP()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 1))

	// 2. Connect newer WS client for the SAME sharedUID (supersedes old TCP; active count stays 1).
	newWS, closeNewWS, err := dialDownlinkWS(ctx, tr.wsURL, sharedUID, creds)
	require.NoError(t, err)
	defer closeNewWS()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 1))

	// Push Notice 1: ONLY new WS receives it; old TCP must NOT receive Notice 1.
	st1, q1, f1, err := pushOneDownlink(ctx, gw.grpcAddr, downlinkNoticeFirst)
	require.NoError(t, err)
	require.Equal(t, "queued", st1)
	require.Equal(t, 1, q1)
	require.Zero(t, f1)
	require.NoError(t, newWS.readNotice(ctx, downlinkNoticeFirst))
	// Old TCP may only return a quiet-window timeout (nil) or a normal close error; never swallow parse/read errors.
	oldTCPErr := oldTCP.expectNoPacket(ctx, 180*time.Millisecond)
	require.Truef(t, isExpectedSupersededNoPacketErr(oldTCPErr), "old TCP superseded check returned unexpected error: %v", oldTCPErr)

	// 3. Disconnect old TCP: its cleanup must NOT remove the newer WS worker!
	closeOldTCP()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 1))

	st2, q2, f2, err := pushOneDownlink(ctx, gw.grpcAddr, downlinkNoticeSecond)
	require.NoError(t, err)
	require.Equal(t, "queued", st2)
	require.Equal(t, 1, q2)
	require.Zero(t, f2)
	require.NoError(t, newWS.readNotice(ctx, downlinkNoticeSecond))

	// 4. Connect newest KCP client for the SAME sharedUID (supersedes WS; active count stays 1).
	newestKCP, closeNewestKCP, err := dialDownlinkKCP(ctx, tr.kcpAddr, sharedUID, creds)
	require.NoError(t, err)
	defer closeNewestKCP()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 1))

	// Push Notice 3: ONLY newest KCP receives it; old WS must NOT receive Notice 3.
	st3, q3, f3, err := pushOneDownlink(ctx, gw.grpcAddr, downlinkNoticeThird)
	require.NoError(t, err)
	require.Equal(t, "queued", st3)
	require.Equal(t, 1, q3)
	require.Zero(t, f3)
	require.NoError(t, newestKCP.readNotice(ctx, downlinkNoticeThird))
	oldWSErr := newWS.expectNoPacket(ctx, 180*time.Millisecond)
	require.Truef(t, isExpectedSupersededNoPacketErr(oldWSErr), "old WS superseded check returned unexpected error: %v", oldWSErr)

	// 5. Disconnect old WS: its cleanup must NOT remove the newest KCP worker!
	closeNewWS()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 1))

	st4, q4, f4, err := pushOneDownlink(ctx, gw.grpcAddr, "公告四")
	require.NoError(t, err)
	require.Equal(t, "queued", st4)
	require.Equal(t, 1, q4)
	require.Zero(t, f4)
	require.NoError(t, newestKCP.readNotice(ctx, "公告四"))
	require.NoError(t, newestKCP.expectNoPacket(ctx, 150*time.Millisecond))

	// 6. Close newest KCP and confirm zero lingering sessions.
	closeNewestKCP()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 0))
}

func TestDownlinkThreeTransportsLifecycleLoopback(t *testing.T) {
	t.Parallel()

	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	gw, err := startDownlinkGateway(ctx, time.Now().Add(12*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, gw.stop()) }()

	tr, err := startDownlinkTransports(ctx, gw.svc)
	require.NoError(t, err)
	defer func() { require.NoError(t, tr.close()) }()

	tcpTicket, err := creds.issuePositiveTicket(17, downlinkTargetSID, downlinkTargetColor)
	require.NoError(t, err)
	tcpCli, closeTCP, err := dialDownlinkClient(ctx, gw.tcpAddr, 17, 0, tcpTicket, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeTCP()

	wsCli, closeWS, err := dialDownlinkWS(ctx, tr.wsURL, 201, creds)
	require.NoError(t, err)
	defer closeWS()

	kcpCli, closeKCP, err := dialDownlinkKCP(ctx, tr.kcpAddr, 202, creds)
	require.NoError(t, err)
	defer closeKCP()

	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 3))

	// Step 1: all 3 transports decrypt Notice 1; wrong scope delivers 0.
	st1, q1, f1, err := pushOneDownlink(ctx, gw.grpcAddr, downlinkNoticeFirst)
	require.NoError(t, err)
	require.Equal(t, "queued", st1)
	require.Equal(t, 3, q1)
	require.Zero(t, f1)
	require.NoError(t, tcpCli.readNotice(ctx, downlinkNoticeFirst))
	require.NoError(t, wsCli.readNotice(ctx, downlinkNoticeFirst))
	require.NoError(t, kcpCli.readNotice(ctx, downlinkNoticeFirst))
	require.NoError(t, verifyWrongScopePush(ctx, gw.grpcAddr, downlinkWrongColor, downlinkTargetSID, downlinkNoticeFirst))
	require.NoError(t, verifyWrongScopePush(ctx, gw.grpcAddr, downlinkTargetColor, downlinkWrongSID, downlinkNoticeFirst))

	// Step 2: disconnect WS -> active count drops 3 -> 2 -> TCP + KCP receive Notice 2.
	closeWS()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 2))
	st2, q2, f2, err := pushOneDownlink(ctx, gw.grpcAddr, downlinkNoticeSecond)
	require.NoError(t, err)
	require.Equal(t, "queued", st2)
	require.Equal(t, 2, q2)
	require.Zero(t, f2)
	require.NoError(t, tcpCli.readNotice(ctx, downlinkNoticeSecond))
	require.NoError(t, kcpCli.readNotice(ctx, downlinkNoticeSecond))

	// Step 3: reconnect WS -> active count rises 2 -> 3 -> all 3 receive Notice 3 and stay quiet terminally.
	wsCli2, closeWS2, err := dialDownlinkWS(ctx, tr.wsURL, 201, creds)
	require.NoError(t, err)
	defer closeWS2()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 3))
	st3, q3, f3, err := pushOneDownlink(ctx, gw.grpcAddr, downlinkNoticeThird)
	require.NoError(t, err)
	require.Equal(t, "queued", st3)
	require.Equal(t, 3, q3)
	require.Zero(t, f3)
	require.NoError(t, tcpCli.readNotice(ctx, downlinkNoticeThird))
	require.NoError(t, wsCli2.readNotice(ctx, downlinkNoticeThird))
	require.NoError(t, kcpCli.readNotice(ctx, downlinkNoticeThird))

	require.NoError(t, tcpCli.expectNoPacket(ctx, 180*time.Millisecond))
	require.NoError(t, wsCli2.expectNoPacket(ctx, 180*time.Millisecond))
	require.NoError(t, kcpCli.expectNoPacket(ctx, 180*time.Millisecond))

	closeWS2()
	closeKCP()
	closeTCP()
	require.NoError(t, waitDownlinkTransportSessions(ctx, gw.svc, 0))
}

func TestNewKCPTransportCloserLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("two_stage_close_is_sync_idempotent_and_cancels_afterfunc", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu           sync.Mutex
			order        []string
			streamCalls  atomic.Int32
			sessionCalls atomic.Int32
		)
		closeStream, finalize := newKCPTransportCloser(ctx, func() error {
			streamCalls.Add(1)
			mu.Lock()
			order = append(order, "stream")
			mu.Unlock()
			return nil
		}, func() error {
			sessionCalls.Add(1)
			mu.Lock()
			order = append(order, "session")
			mu.Unlock()
			return nil
		})

		closeStream()
		closeStream()
		require.Equal(t, int32(1), streamCalls.Load())
		require.Equal(t, int32(0), sessionCalls.Load())

		require.NoError(t, finalize())
		require.NoError(t, finalize())
		cancel()

		require.Equal(t, int32(1), streamCalls.Load())
		require.Equal(t, int32(1), sessionCalls.Load())
		mu.Lock()
		require.Equal(t, []string{"stream", "session"}, order)
		mu.Unlock()
	})

	t.Run("propagates_both_stream_and_session_errors_without_double_close", func(t *testing.T) {
		t.Parallel()
		wantStreamErr := errors.New("smux stream close failed")
		wantSessionErr := errors.New("smux session close failed")
		var streamCalls, sessionCalls atomic.Int32
		closeStream, finalize := newKCPTransportCloser(t.Context(), func() error {
			streamCalls.Add(1)
			return wantStreamErr
		}, func() error {
			sessionCalls.Add(1)
			return wantSessionErr
		})

		closeStream()
		err := finalize()
		require.ErrorIs(t, err, wantStreamErr)
		require.ErrorIs(t, err, wantSessionErr)
		require.Equal(t, int32(1), streamCalls.Load())
		require.Equal(t, int32(1), sessionCalls.Load())

		// Idempotent on repeat calls.
		err2 := finalize()
		require.ErrorIs(t, err2, wantStreamErr)
		require.ErrorIs(t, err2, wantSessionErr)
		require.Equal(t, int32(1), streamCalls.Load())
		require.Equal(t, int32(1), sessionCalls.Load())
	})

	t.Run("ctx_cancel_fallback_releases_once_and_finalize_waits_for_result", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		entered := make(chan struct{})
		release := make(chan struct{})
		wantErr := errors.New("fallback session close error")
		var (
			streamCalls  atomic.Int32
			sessionCalls atomic.Int32
		)
		_, finalize := newKCPTransportCloser(ctx, func() error {
			streamCalls.Add(1)
			return nil
		}, func() error {
			sessionCalls.Add(1)
			close(entered)
			<-release
			return wantErr
		})

		cancel()
		<-entered

		done := make(chan error, 1)
		go func() {
			done <- finalize()
		}()

		close(release)
		err := <-done
		require.ErrorIs(t, err, wantErr)
		require.Equal(t, int32(1), streamCalls.Load())
		require.Equal(t, int32(1), sessionCalls.Load())
	})
}

func TestNewConnCloserLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("closes_once_caches_error_and_cancels_afterfunc", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		wantErr := errors.New("conn close failed")
		var calls atomic.Int32
		closeNow, finalize := newConnCloser(ctx, func() error {
			calls.Add(1)
			return wantErr
		})

		closeNow()
		closeNow()
		require.Equal(t, int32(1), calls.Load())

		require.ErrorIs(t, finalize(), wantErr)
		require.ErrorIs(t, finalize(), wantErr)
		cancel()
		require.Equal(t, int32(1), calls.Load())
	})

	t.Run("ctx_cancel_fallback_and_concurrent_finalize_preserve_first_error", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		entered := make(chan struct{})
		release := make(chan struct{})
		wantErr := errors.New("fallback close error")
		var calls atomic.Int32

		closeNow, finalize := newConnCloser(ctx, func() error {
			calls.Add(1)
			close(entered)
			<-release
			return wantErr
		})

		cancel()
		<-entered

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			closeNow()
		}()
		finalizeErr := make(chan error, 1)
		go func() {
			finalizeErr <- finalize()
		}()

		close(release)
		<-closeDone
		require.ErrorIs(t, <-finalizeErr, wantErr)
		require.Equal(t, int32(1), calls.Load())
	})

	t.Run("real_wsconn_close_error_captured_idempotently", func(t *testing.T) {
		t.Parallel()
		cliWS, _, cleanup := makeRealPipeWebSocketPair(t)
		defer cleanup()

		// Without a peer reading from net.Pipe, cliWS.Close() hits a real control-frame write timeout.
		closeNow, finalize := newConnCloser(t.Context(), cliWS.Close)
		client := &downlinkClient{
			roomClient:     &roomClient{uid: downlinkWSUID},
			conn:           cliWS,
			closeTransport: finalize,
		}

		closeNow()
		err1 := client.finalizeTransport()
		err2 := client.finalizeTransport()
		require.Error(t, err1)
		require.ErrorContains(t, err1, "write close message failed")
		require.Equal(t, err1, err2)
	})
}

func TestIsExpectedSupersededNoPacketErr(t *testing.T) {
	t.Parallel()

	newFakeClient := func(decode func() (xnet.Pack, func(), error)) *downlinkClient {
		return &downlinkClient{
			roomClient: &roomClient{
				uid:    301,
				codec:  &fakeCodec{decode: decode},
				cipher: xnet.NewUnCryptor(),
			},
			conn: &fakeDeadlineSetter{},
		}
	}

	t.Run("accepts_quiet_timeout_and_normal_close_errors", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "quiet_timeout", err: fakeTimeoutNetErr{}},
			{name: "eof", err: fmt.Errorf("read pack len failed: %w", io.EOF)},
			{name: "net_closed", err: fmt.Errorf("read pack len failed: %w", net.ErrClosed)},
			{name: "ws_normal_closure", err: fmt.Errorf("connection closed: %w", &websocket.CloseError{Code: websocket.CloseNormalClosure})},
			{name: "ws_going_away", err: fmt.Errorf("connection closed: %w", &websocket.CloseError{Code: websocket.CloseGoingAway})},
		} {
			c := newFakeClient(func() (xnet.Pack, func(), error) { return nil, nil, tc.err })
			got := c.expectNoPacket(t.Context(), 30*time.Millisecond)
			require.Truef(t, isExpectedSupersededNoPacketErr(got), "case=%s err=%v", tc.name, got)
		}
	})

	t.Run("rejects_packet_parse_decrypt_abnormal_close_and_context_errors", func(t *testing.T) {
		t.Parallel()
		rawNotice, err := proto.Marshal(&pkt.Packet{
			Mod:  service.PublicNoticeMod,
			Seq:  service.PublicNoticeSeq,
			Data: []byte(downlinkNoticeFirst),
		})
		require.NoError(t, err)
		cPacket := newFakeClient(func() (xnet.Pack, func(), error) { return rawNotice, func() {}, nil })
		require.False(t, isExpectedSupersededNoPacketErr(cPacket.expectNoPacket(t.Context(), 30*time.Millisecond)))

		// Invalid protobuf payload must NOT masquerade as no-packet.
		cBadProto := newFakeClient(func() (xnet.Pack, func(), error) { return xnet.Pack{0xff, 0xff, 0xff}, func() {}, nil })
		require.False(t, isExpectedSupersededNoPacketErr(cBadProto.expectNoPacket(t.Context(), 30*time.Millisecond)))

		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "unexpected_eof", err: io.ErrUnexpectedEOF},
			{name: "invalid_pack_len", err: wsframe.ErrInvalidPackLen},
			{name: "invalid_frame_type", err: wsconn.ErrInvalidFrameType},
			{name: "ws_abnormal_closure", err: &websocket.CloseError{Code: websocket.CloseAbnormalClosure}},
			{name: "ws_protocol_error", err: &websocket.CloseError{Code: websocket.CloseProtocolError}},
			{name: "reset_by_peer", err: syscall.ECONNRESET},
			{name: "broken_pipe", err: errors.New("broken pipe")},
		} {
			c := newFakeClient(func() (xnet.Pack, func(), error) { return nil, nil, tc.err })
			got := c.expectNoPacket(t.Context(), 30*time.Millisecond)
			require.Falsef(t, isExpectedSupersededNoPacketErr(got), "case=%s err=%v", tc.name, got)
		}

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		cCanceled := newFakeClient(func() (xnet.Pack, func(), error) { return nil, nil, io.EOF })
		require.False(t, isExpectedSupersededNoPacketErr(cCanceled.expectNoPacket(canceled, 30*time.Millisecond)))
	})
}
