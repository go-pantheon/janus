package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/tcp/frame"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	gateserver "github.com/go-pantheon/janus/app/gate/internal/server"
	pushv1 "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	pushv1pb "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"golang.org/x/sync/errgroup"
	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	downlinkNoticeFirst     = "公告一"
	downlinkNoticeSecond    = "公告二"
	downlinkNoticeThird     = "公告三"
	downlinkSiblingName     = "roma-broadcast"
	downlinkSentLine        = "DOWNLINK_SENT"
	downlinkPartialLine     = "DOWNLINK_PARTIAL"
	downlinkSlowPartialLine = "DOWNLINK_SLOW_PARTIAL"
	downlinkSlowOKLine      = "DOWNLINK_SLOW_OK"
	downlinkTransportOKLine = "DOWNLINK_TRANSPORT_OK"
	downlinkOKLine          = "DOWNLINK_OK"
	downlinkTargetColor     = demoColor
	downlinkTargetSID       = demoSID
	downlinkWrongColor      = "green"
	downlinkWrongSID        = int64(2)
	downlinkSlowWorkerCount = 16
	downlinkSlowBaseUID     = int64(201)
	downlinkWSUID           = int64(201)
	downlinkKCPUID          = int64(202)
	downlinkQuietWindow     = 250 * time.Millisecond
	downlinkDrainTimeout    = 3 * time.Second
)

type downlinkGateway struct {
	domain   gatewayDomain
	svc      *service.Service
	tcpSrv   *tcp.Server
	grpcSrv  *grpc.Server
	grpcLis  net.Listener
	tcpAddr  string
	grpcAddr string
	withdraw func()
	serveErr chan error
}

func startDownlinkGateway(ctx context.Context, until time.Time) (*downlinkGateway, error) {
	return startDownlinkGatewayForDomain(ctx, until, gatewayDomain{sid: downlinkTargetSID, color: downlinkTargetColor, zone: demoZone})
}

func newDownlinkTCPBindOps(logger *slog.Logger, rt *router.RouteTable, svc *service.Service) gatewayBindOps {
	return gatewayBindOps{
		probeAddr: reserveLoopbackAddr,
		newServer: func(addr string) (*tcp.Server, error) {
			cfg := &conf.Server{Tcp: &conf.Server_TCP{Addr: addr}}
			return gateserver.NewTCPServer(cfg, logger, rt, svc)
		},
		start: func(ctx context.Context, srv *tcp.Server) error {
			return srv.Start(ctx)
		},
		stop: stopGateway,
	}
}

func startDownlinkGatewayForDomain(ctx context.Context, until time.Time, domain gatewayDomain) (*downlinkGateway, error) {
	if err := domain.validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logger := slog.New(slog.DiscardHandler)
	g, withdraw := probe.NewLoopbackGate("", "downlink", until)

	directory := new(offlineDirectory)
	rt := &router.RouteTable{RouteTable: directory}
	svc, err := newDomainGatewayService(logger, domain, rt, nil, nil, g, false)
	if err != nil {
		withdraw()
		return nil, err
	}

	tcpSrv, tcpAddr, err := startGatewayWithOps(ctx, newDownlinkTCPBindOps(logger, rt, svc))
	if err != nil {
		withdraw()
		return nil, err
	}

	grpcLis, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		withdraw()
		return nil, errors.Join(err, stopGateway(tcpSrv))
	}
	grpcAddr := grpcLis.Addr().String()

	cfg := &conf.Server{
		Tcp:  &conf.Server_TCP{Addr: tcpAddr},
		Grpc: &conf.Server_GRPC{Network: "tcp4", Addr: grpcAddr},
	}
	ps, err := pushv1.NewPushServiceWithCallers(logger, svc, g, []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1})})
	if err != nil {
		withdraw()
		return nil, errors.Join(err, grpcLis.Close(), stopGateway(tcpSrv))
	}
	grpcSrv := gateserver.NewGRPCServer(cfg, logger, ps, g)

	serveErr := make(chan error, 1)
	go func() {
		err := grpcSrv.Serve(grpcLis)
		if err != nil && !errors.Is(err, grpcgo.ErrServerStopped) && !errors.Is(err, net.ErrClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	return &downlinkGateway{
		domain:   domain,
		svc:      svc,
		tcpSrv:   tcpSrv,
		grpcSrv:  grpcSrv,
		grpcLis:  grpcLis,
		tcpAddr:  tcpAddr,
		grpcAddr: grpcAddr,
		withdraw: withdraw,
		serveErr: serveErr,
	}, nil
}

func (gw *downlinkGateway) stop() error {
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if gw.withdraw != nil {
		gw.withdraw()
	}
	var err error
	if gw.grpcSrv != nil {
		if stopErr := gw.grpcSrv.Stop(stopCtx); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("停止网关 gRPC 失败: %w", stopErr))
		}
	}
	if gw.tcpSrv != nil {
		if stopErr := stopGateway(gw.tcpSrv); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("停止网关 TCP 失败: %w", stopErr))
		}
	}
	if gw.serveErr != nil {
		select {
		case serveErr := <-gw.serveErr:
			if serveErr != nil {
				err = errors.Join(err, fmt.Errorf("网关 gRPC 服务退出异常: %w", serveErr))
			}
		case <-stopCtx.Done():
			err = errors.Join(err, fmt.Errorf("等待网关 gRPC 退出超时: %w", stopCtx.Err()))
		}
	}
	return err
}

func reserveLoopbackAddr(ctx context.Context) (string, error) {
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := lis.Addr().String()
	if err := lis.Close(); err != nil {
		return "", err
	}
	return addr, nil
}

type readDeadlineSetter interface {
	SetReadDeadline(time.Time) error
}

type downlinkClient struct {
	*roomClient
	conn           readDeadlineSetter
	closeTransport func() error
}

func (c *downlinkClient) finalizeTransport() error {
	if c == nil || c.closeTransport == nil {
		return nil
	}
	return c.closeTransport()
}

func newConnCloser(ctx context.Context, closeFn func() error) (closeNow func(), finalize func() error) {
	var (
		once     sync.Once
		closeErr error
	)
	doClose := func() error {
		once.Do(func() {
			if closeFn != nil {
				closeErr = closeFn()
			}
		})
		return closeErr
	}
	stopCtxWatch := context.AfterFunc(ctx, func() {
		_ = doClose()
	})
	closeNow = func() {
		stopCtxWatch()
		_ = doClose()
	}
	finalize = func() error {
		stopCtxWatch()
		return doClose()
	}
	return closeNow, finalize
}

func dialDownlinkClient(
	ctx context.Context,
	addr string,
	uid, sid int64,
	ticket string,
	clientKey ed25519.PrivateKey,
	serverKey ed25519.PublicKey,
) (*downlinkClient, func(), error) {
	endpoint, err := netip.ParseAddrPort(addr)
	if err != nil || endpoint.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || endpoint.Port() == 0 {
		return nil, nil, errors.New("网关必须使用 127.0.0.1 回环地址和非零端口")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, nil, err
	}
	cleanup, finalize := newConnCloser(ctx, conn.Close)
	rc := &roomClient{uid: uid, codec: frame.New(conn), cipher: xnet.NewUnCryptor()}
	if err := handshakeWithSID(ctx, rc, sid, ticket, clientKey, serverKey); err != nil {
		return nil, nil, errors.Join(err, finalize())
	}
	return &downlinkClient{roomClient: rc, conn: conn, closeTransport: finalize}, cleanup, nil
}

func handshakeWithSID(
	ctx context.Context,
	c *roomClient,
	sid int64,
	ticket string,
	clientKey ed25519.PrivateKey,
	serverKey ed25519.PublicKey,
) error {
	return handshakeWithSIDHook(ctx, c, sid, ticket, clientKey, serverKey, nil)
}

func handshakeWithSIDHook(
	ctx context.Context,
	c *roomClient,
	sid int64,
	ticket string,
	clientKey ed25519.PrivateKey,
	serverKey ed25519.PublicKey,
	beforeSend func([]byte) error,
) error {
	private, public, err := ecdh.GenKeyPair()
	if err != nil {
		return err
	}
	sig, err := certificate.Sign(clientKey, public[:])
	if err != nil {
		return err
	}
	q := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Handshake)}
	hello := &msg.CSHandshake{
		Token:     ticket,
		Pub:       public[:],
		Sign:      sig.Sign,
		Timestamp: time.Now().Unix(),
		ServerId:  sid,
	}
	var reply msg.SCHandshake
	if err := c.exchangeWithHook(ctx, q, 0, hello, &reply, beforeSend); err != nil {
		return err
	}
	if !certificate.Verify(serverKey, reply.Pub, reply.Sign) {
		return errors.New("网关握手签名校验失败")
	}
	now := time.Now().Unix()
	if reply.StartIndex <= 0 || reply.Timestamp < now-5 || reply.Timestamp > now+5 {
		return errors.New("网关握手序号或时间无效")
	}
	peer, err := ecdh.ParseKey(reply.Pub)
	if err != nil {
		return err
	}
	info, err := xnet.NewECDHInfo(private, peer)
	if err != nil {
		return err
	}
	c.index = reply.StartIndex
	c.cipher, err = xnet.NewCryptor(info.SharedKey())
	return err
}

func (c *downlinkClient) readNotice(ctx context.Context, want string) error {
	if c == nil || c.roomClient == nil || c.conn == nil {
		return errors.New("下行客户端未初始化")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("uid=%d 读取公开公告前上下文已结束: %w", c.uid, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return fmt.Errorf("uid=%d 设置公告读截止失败: %w", c.uid, err)
	}
	var p pkt.Packet
	if err := c.readPacket(&p); err != nil {
		return fmt.Errorf("uid=%d 读取公开公告失败: %w", c.uid, err)
	}
	if p.Mod != service.PublicNoticeMod || p.Seq != service.PublicNoticeSeq ||
		p.Obj != 0 || p.DataVersion != 0 || p.Index != 0 || p.ConnId != 0 ||
		p.RouteId != 0 || p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 || p.Compress {
		return fmt.Errorf("uid=%d 公告包头不符: mod=%d seq=%d obj=%d ver=%d index=%d",
			c.uid, p.Mod, p.Seq, p.Obj, p.DataVersion, p.Index)
	}
	if string(p.Data) != want {
		return fmt.Errorf("uid=%d 公告正文不符: 得到 %q，预期 %q", c.uid, string(p.Data), want)
	}
	return nil
}

func (c *downlinkClient) expectNoPacket(ctx context.Context, quiet time.Duration) error {
	if c == nil || c.roomClient == nil || c.conn == nil {
		return errors.New("下行客户端未初始化")
	}
	if quiet <= 0 {
		return fmt.Errorf("uid=%d 静默校验窗口必须大于 0: %s", c.uid, quiet)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("uid=%d 静默校验取消: %w", c.uid, err)
	}
	wantDeadline := time.Now().Add(quiet)
	deadline := wantDeadline
	ctxCapped := false
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
		ctxCapped = true
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return fmt.Errorf("uid=%d 设置静默读截止失败: %w", c.uid, err)
	}
	var p pkt.Packet
	err := c.readPacket(&p)
	if err == nil {
		return fmt.Errorf("uid=%d 收到非预期下行包: mod=%d seq=%d data=%q", c.uid, p.Mod, p.Seq, string(p.Data))
	}
	var netErr net.Error
	isTimeout := (errors.As(err, &netErr) && netErr.Timeout()) || errors.Is(err, os.ErrDeadlineExceeded)
	if !isTimeout {
		return fmt.Errorf("uid=%d 静默校验异常: %w", c.uid, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("uid=%d 静默校验期间上下文结束: %w", c.uid, ctxErr)
	}
	if ctxCapped && time.Now().Before(wantDeadline) {
		return fmt.Errorf("uid=%d 上下文截止早于静默窗口: %w", c.uid, context.DeadlineExceeded)
	}
	return nil
}

func waitBroadcastSession(ctx context.Context, svc *service.Service, color string, sid int64) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if svc.ActiveBroadcastSessions(color, sid) >= 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待网关登记 (%s,%d) 会话超时: %w", color, sid, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitDownlinkBroadcastCount(ctx context.Context, svc *service.Service, color string, sid int64, want int) error {
	if want < 0 {
		return fmt.Errorf("预期网关会话数非法: %d", want)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		got := svc.ActiveBroadcastSessions(color, sid)
		if got == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待网关 (%s,%d) 活跃广播会话数变为 %d 超时（当前 %d）: %w", color, sid, want, got, ctx.Err())
		case <-ticker.C:
		}
	}
}

func hasStandaloneLine(out, want string) bool {
	for line := range strings.SplitSeq(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if line == want {
			return true
		}
	}
	return false
}

type downlinkInvoker func(ctx context.Context, args ...string) (string, error)

func siblingBroadcastInvoker() (downlinkInvoker, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("解析当前程序路径失败: %w", err)
	}
	sibling := filepath.Join(filepath.Dir(exe), downlinkSiblingName)
	info, err := os.Stat(sibling)
	if err != nil {
		return nil, fmt.Errorf("找不到同目录兄弟程序 %s: %w", downlinkSiblingName, err)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("兄弟程序 %s 不可执行", downlinkSiblingName)
	}
	return func(ctx context.Context, args ...string) (string, error) {
		cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		//nolint:gosec // sibling binary path is fixed to same directory + constant basename
		cmd := exec.CommandContext(cmdCtx, sibling, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("%s %s 失败: %w (stderr=%s)", downlinkSiblingName, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), nil
	}, nil
}

type slowQueueWorker struct {
	xnet.Worker
	wid      uint64
	session  xnet.Session
	queue    chan xnet.Pack
	attempts atomic.Int32
}

func newSlowQueueWorker(wid uint64, ss xnet.Session) *slowQueueWorker {
	q := make(chan xnet.Pack, 1)
	q <- xnet.Pack{1}
	return &slowQueueWorker{
		wid:     wid,
		session: ss,
		queue:   q,
	}
}

func (w *slowQueueWorker) WID() uint64           { return w.wid }
func (w *slowQueueWorker) Session() xnet.Session { return w.session }

func (w *slowQueueWorker) Push(ctx context.Context, pack xnet.Pack) error {
	return w.PushGuarded(ctx, pack, xnet.WriteGuard{})
}

func (w *slowQueueWorker) PushGuarded(ctx context.Context, pack xnet.Pack, guard xnet.WriteGuard) error {
	if guard.BeforeWrite == nil {
		return errors.New("missing reply write guard")
	}
	w.attempts.Add(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-guard.Retired:
		return context.Canceled
	default:
	}
	select {
	case w.queue <- pack:
		return nil
	case <-guard.Retired:
		return context.Canceled
	case <-ctx.Done():
		return ctx.Err()
	}
}

func buildSignedHandshakePack(sid int64, ticket string, clientKey ed25519.PrivateKey) (xnet.Pack, error) {
	_, public, err := ecdh.GenKeyPair()
	if err != nil {
		return nil, err
	}
	sig, err := certificate.Sign(clientKey, public[:])
	if err != nil {
		return nil, err
	}
	hello, err := proto.Marshal(&msg.CSHandshake{
		Token:     ticket,
		Pub:       public[:],
		Sign:      sig.Sign,
		Timestamp: time.Now().Unix(),
		ServerId:  sid,
	})
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&pkt.Packet{
		Mod:  int32(mod.ModuleID_System),
		Seq:  int32(seq.SystemSeq_Handshake),
		Data: hello,
	})
}

func registerSlowBroadcastWorkers(
	ctx context.Context,
	gw *downlinkGateway,
	creds *credentials,
	count int,
) ([]*slowQueueWorker, func(), error) {
	type registeredWorker struct {
		worker *slowQueueWorker
		cancel context.CancelFunc
	}
	entries := make([]registeredWorker, 0, count)
	workers := make([]*slowQueueWorker, 0, count)
	cleanup := func() {
		for _, entry := range entries {
			if entry.worker != nil {
				gw.svc.UnregisterBroadcastWorker(entry.worker)
			}
			if entry.cancel != nil {
				entry.cancel()
			}
		}
	}

	if err := gw.domain.validate(); err != nil {
		return nil, nil, fmt.Errorf("慢端网关授权域无效: %w", err)
	}
	for i := range count {
		uid := downlinkSlowBaseUID + int64(i)
		ticket, err := creds.issuePositiveTicket(uid, gw.domain.sid, gw.domain.color)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("签发慢端 uid=%d 票据失败: %w", uid, err)
		}
		csSID := int64(0)
		if i%2 == 1 {
			csSID = gw.domain.sid
		}
		handshakePack, err := buildSignedHandshakePack(csSID, ticket, creds.clientKey)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("构造慢端 uid=%d 握手失败: %w", uid, err)
		}
		workerCtx, cancel := context.WithCancel(ctx)
		_, ss, err := gw.svc.Auth(workerCtx, handshakePack)
		if err != nil {
			cancel()
			cleanup()
			return nil, nil, fmt.Errorf("慢端 uid=%d 认证失败: %w", uid, err)
		}
		if ss.Color() != gw.domain.color || ss.SID() != gw.domain.sid {
			cancel()
			cleanup()
			return nil, nil, fmt.Errorf("慢端 uid=%d 认证域不符: got(%s,%d) want(%s,%d)", uid, ss.Color(), ss.SID(), gw.domain.color, gw.domain.sid)
		}
		if err := gw.svc.OnConnected(workerCtx, ss); err != nil {
			cancel()
			cleanup()
			return nil, nil, fmt.Errorf("慢端 uid=%d 建连失败: %w", uid, err)
		}
		if err := gw.svc.RegisterPublication(workerCtx, ss); err != nil {
			cancel()
			cleanup()
			return nil, nil, fmt.Errorf("慢端 uid=%d 发布登记失败: %w", uid, err)
		}
		w := newSlowQueueWorker(uint64(uid), ss)
		if err := gw.svc.RegisterBroadcastWorker(w); err != nil {
			cancel()
			cleanup()
			return nil, nil, fmt.Errorf("慢端 uid=%d 注册广播 Worker 失败: %w", uid, err)
		}
		entries = append(entries, registeredWorker{worker: w, cancel: cancel})
		workers = append(workers, w)
	}
	return workers, cleanup, nil
}

func callScopePush(
	ctx context.Context,
	grpcAddr, color string,
	sid int64,
	text string,
) (resp *pushv1pb.PushResponse, tr metadata.MD, callErr, closeErr error) {
	conn, err := grpcgo.NewClient(
		"passthrough:///"+grpcAddr,
		grpcgo.WithTransportCredentials(insecure.NewCredentials()),
		grpcgo.WithNoProxy(),
		grpcgo.WithDisableRetry(),
	)
	if err != nil {
		return nil, nil, err, nil
	}
	defer func() {
		if err := conn.Close(); err != nil {
			closeErr = fmt.Errorf("关闭错域网关 %s gRPC 连接失败: %w", grpcAddr, err)
		}
	}()

	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	callCtx = metadata.NewOutgoingContext(callCtx, metadata.Pairs(
		pushv1.MetadataColor, color,
		pushv1.MetadataSID, strconv.FormatInt(sid, 10),
	))

	resp, callErr = pushv1pb.NewPushServiceClient(conn).Push(callCtx, &pushv1pb.PushRequest{
		Body: &pushv1pb.PushBody{
			Mod:         service.PublicNoticeMod,
			Seq:         service.PublicNoticeSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte(text),
		},
	}, grpcgo.Trailer(&tr))
	return resp, tr, callErr, closeErr
}

func validateEmptyPushReceipt(grpcAddr string, resp *pushv1pb.PushResponse, tr metadata.MD, callErr error) error {
	if callErr != nil {
		return fmt.Errorf("同色异服网关 %s 未返回 empty 成功回执: %w", grpcAddr, callErr)
	}
	qVals := tr.Get(pushv1.TrailerQueued)
	fVals := tr.Get(pushv1.TrailerFailed)
	if resp == nil || resp.GetPushed() || len(qVals) != 1 || len(fVals) != 1 || qVals[0] != "0" || fVals[0] != "0" || len(tr.Get(pushv1.TrailerRejected)) != 0 {
		return fmt.Errorf("错域网关 %s 发生非预期投递: pushed=%t queued=%v failed=%v rejected=%v",
			grpcAddr, resp.GetPushed(), qVals, fVals, tr.Get(pushv1.TrailerRejected))
	}
	return nil
}

func validateWrongScopePushReceipt(grpcAddr string, resp *pushv1pb.PushResponse, tr metadata.MD, callErr error) error {
	if callErr != nil {
		code := status.Code(callErr)
		if (code == codes.PermissionDenied || code == codes.InvalidArgument) &&
			len(tr.Get(pushv1.TrailerRejected)) == 1 && tr.Get(pushv1.TrailerRejected)[0] == "1" {
			return nil
		}
		return fmt.Errorf("错域网关 %s 推送返回非预期错误: %w", grpcAddr, callErr)
	}
	return validateEmptyPushReceipt(grpcAddr, resp, tr, nil)
}

func verifyWrongScopePush(ctx context.Context, grpcAddr, color string, sid int64, text string) error {
	resp, tr, callErr, closeErr := callScopePush(ctx, grpcAddr, color, sid, text)
	return errors.Join(validateWrongScopePushReceipt(grpcAddr, resp, tr, callErr), closeErr)
}

func verifyEmptyScopePush(ctx context.Context, grpcAddr, color string, sid int64, text string) error {
	resp, tr, callErr, closeErr := callScopePush(ctx, grpcAddr, color, sid, text)
	return errors.Join(validateEmptyPushReceipt(grpcAddr, resp, tr, callErr), closeErr)
}

func runDownlink(ctx context.Context) error {
	invoker, err := siblingBroadcastInvoker()
	if err != nil {
		return err
	}
	creds, err := issueCredentials()
	if err != nil {
		return err
	}
	return runDownlinkTo(ctx, creds, invoker, os.Stdout)
}

type downlinkTopology struct {
	gw1            *downlinkGateway
	gw1Transports  *downlinkTransports
	gw2            *downlinkGateway
	gwWrongColor   *downlinkGateway
	gwWrongSID     *downlinkGateway
	c1             *downlinkClient
	cWS            *downlinkClient
	cKCP           *downlinkClient
	c2             *downlinkClient
	cWrongColor    *downlinkClient
	cWrongSID      *downlinkClient
	retiredClients []*downlinkClient
	cancelClients  context.CancelFunc
	drainTimeout   time.Duration
	closeWSOnce    func()
	closers        []func()
	closed         bool
}

func formatClientCloseError(client *downlinkClient, err error) error {
	var uid int64
	if client != nil && client.roomClient != nil {
		uid = client.uid
	}
	return fmt.Errorf("释放客户端底层传输(uid=%d)失败: %w", uid, err)
}

func (t *downlinkTopology) setWSClient(client *downlinkClient, cleanup func()) {
	if t.cWS != nil {
		t.retiredClients = append(t.retiredClients, t.cWS)
	}
	var once sync.Once
	closeOnce := func() {
		if cleanup != nil {
			once.Do(cleanup)
		}
	}
	t.cWS = client
	t.closeWSOnce = closeOnce
	t.closers = append(t.closers, closeOnce)
}

func (t *downlinkTopology) disconnectWS() error {
	ws := t.cWS
	if t.closeWSOnce != nil {
		t.closeWSOnce()
		t.closeWSOnce = nil
	}
	t.cWS = nil
	if err := ws.finalizeTransport(); err != nil {
		return formatClientCloseError(ws, err)
	}
	return nil
}

func (t *downlinkTopology) reconnectWS(ctx context.Context, creds *credentials) error {
	if t.gw1Transports == nil {
		return errors.New("网关 1 扩展传输未启动")
	}
	cWS, closeWS, err := dialDownlinkWS(ctx, t.gw1Transports.wsURL, downlinkWSUID, creds)
	if err != nil {
		return fmt.Errorf("重连网关 1 WS 客户端失败: %w", err)
	}
	t.setWSClient(cWS, closeWS)
	return nil
}

func (t *downlinkTopology) waitClientsDrained() error {
	timeout := t.drainTimeout
	if timeout <= 0 {
		timeout = downlinkDrainTimeout
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var err error
	for _, item := range []struct {
		label string
		gw    *downlinkGateway
	}{
		{label: "网关 1", gw: t.gw1},
		{label: "网关 2", gw: t.gw2},
		{label: "错色网关", gw: t.gwWrongColor},
		{label: "错服网关", gw: t.gwWrongSID},
	} {
		if item.gw == nil || item.gw.svc == nil {
			continue
		}
		if wErr := waitDownlinkBroadcastCount(waitCtx, item.gw.svc, item.gw.domain.color, item.gw.domain.sid, 0); wErr != nil {
			err = errors.Join(err, fmt.Errorf("等待%s广播会话归零失败: %w", item.label, wErr))
		}
	}
	return err
}

func (t *downlinkTopology) close() error {
	if t == nil || t.closed {
		return nil
	}
	t.closed = true
	clients := make([]*downlinkClient, 0, 6+len(t.retiredClients))
	clients = append(clients, t.cWS, t.cKCP, t.cWrongSID, t.cWrongColor, t.c2, t.c1)
	for i := len(t.retiredClients) - 1; i >= 0; i-- {
		clients = append(clients, t.retiredClients[i])
	}
	t.retiredClients = nil
	for i := len(t.closers) - 1; i >= 0; i-- {
		if t.closers[i] != nil {
			t.closers[i]()
		}
	}
	t.closers = nil
	t.closeWSOnce = nil
	t.cWS = nil

	var err error
	if drainErr := t.waitClientsDrained(); drainErr != nil {
		err = errors.Join(err, drainErr)
	}
	for _, item := range []struct {
		label string
		gw    *downlinkGateway
	}{
		{label: "错服网关", gw: t.gwWrongSID},
		{label: "错色网关", gw: t.gwWrongColor},
		{label: "网关 2", gw: t.gw2},
	} {
		if item.gw != nil {
			if stopErr := item.gw.stop(); stopErr != nil {
				err = errors.Join(err, fmt.Errorf("清理%s失败: %w", item.label, stopErr))
			}
		}
	}
	if t.gw1Transports != nil {
		if closeErr := t.gw1Transports.close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("清理网关 1 扩展传输(WS/KCP)失败: %w", closeErr))
		}
	}
	if t.gw1 != nil {
		if stopErr := t.gw1.stop(); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("清理网关 1 失败: %w", stopErr))
		}
	}
	for _, client := range clients {
		if closeErr := client.finalizeTransport(); closeErr != nil {
			err = errors.Join(err, formatClientCloseError(client, closeErr))
		}
	}
	if t.cancelClients != nil {
		t.cancelClients()
		t.cancelClients = nil
	}
	return err
}

func startDownlinkTopology(ctx context.Context, until time.Time, creds *credentials) (result *downlinkTopology, retErr error) {
	targetDomain := gatewayDomain{sid: downlinkTargetSID, color: downlinkTargetColor, zone: demoZone}
	wrongColorDomain := gatewayDomain{sid: downlinkTargetSID, color: downlinkWrongColor, zone: demoZone}
	wrongSIDDomain := gatewayDomain{sid: downlinkWrongSID, color: downlinkTargetColor, zone: demoZone}

	clientCtx, cancelClients := context.WithCancel(ctx)
	topo := &downlinkTopology{
		cancelClients: cancelClients,
	}
	ok := false
	defer func() {
		if !ok {
			retErr = errors.Join(retErr, topo.close())
			result = nil
		}
	}()

	var err error
	if topo.gw1, err = startDownlinkGatewayForDomain(ctx, until, targetDomain); err != nil {
		return nil, fmt.Errorf("启动网关 1 失败: %w", err)
	}
	if topo.gw1Transports, err = startDownlinkTransports(ctx, topo.gw1.svc); err != nil {
		return nil, fmt.Errorf("启动网关 1 扩展传输失败: %w", err)
	}
	if topo.gw2, err = startDownlinkGatewayForDomain(ctx, until, targetDomain); err != nil {
		return nil, fmt.Errorf("启动网关 2 失败: %w", err)
	}
	if topo.gwWrongColor, err = startDownlinkGatewayForDomain(ctx, until, wrongColorDomain); err != nil {
		return nil, fmt.Errorf("启动错色网关失败: %w", err)
	}
	if topo.gwWrongSID, err = startDownlinkGatewayForDomain(ctx, until, wrongSIDDomain); err != nil {
		return nil, fmt.Errorf("启动错服网关失败: %w", err)
	}

	// Cover both CSHandshake.ServerId=0 (authoritative ticket supplies SID) and matching CSHandshake.ServerId.
	specs := []struct {
		label string
		gw    *downlinkGateway
		uid   int64
		csSID int64
		dst   **downlinkClient
	}{
		{label: "网关 1 匹配客户端", gw: topo.gw1, uid: 17, csSID: 0, dst: &topo.c1},
		{label: "网关 2 匹配客户端", gw: topo.gw2, uid: 82, csSID: targetDomain.sid, dst: &topo.c2},
		{label: "错色客户端", gw: topo.gwWrongColor, uid: 101, csSID: 0, dst: &topo.cWrongColor},
		{label: "错区客户端", gw: topo.gwWrongSID, uid: 102, csSID: wrongSIDDomain.sid, dst: &topo.cWrongSID},
	}
	for _, spec := range specs {
		ticket, tErr := creds.issuePositiveTicket(spec.uid, spec.gw.domain.sid, spec.gw.domain.color)
		if tErr != nil {
			return nil, tErr
		}
		client, cleanup, dErr := dialDownlinkClient(clientCtx, spec.gw.tcpAddr, spec.uid, spec.csSID, ticket, creds.clientKey, creds.serverKey)
		if dErr != nil {
			return nil, fmt.Errorf("连接%s失败: %w", spec.label, dErr)
		}
		topo.closers = append(topo.closers, cleanup)
		*spec.dst = client
		if wErr := waitDownlinkBroadcastCount(ctx, spec.gw.svc, spec.gw.domain.color, spec.gw.domain.sid, 1); wErr != nil {
			return nil, wErr
		}
	}

	cWS, closeWS, err := dialDownlinkWS(clientCtx, topo.gw1Transports.wsURL, downlinkWSUID, creds)
	if err != nil {
		return nil, fmt.Errorf("连接网关 1 WS 客户端失败: %w", err)
	}
	topo.setWSClient(cWS, closeWS)
	if err := waitDownlinkBroadcastCount(ctx, topo.gw1.svc, targetDomain.color, targetDomain.sid, 2); err != nil {
		return nil, err
	}

	cKCP, closeKCP, err := dialDownlinkKCP(clientCtx, topo.gw1Transports.kcpAddr, downlinkKCPUID, creds)
	if err != nil {
		return nil, fmt.Errorf("连接网关 1 KCP 客户端失败: %w", err)
	}
	topo.cKCP = cKCP
	topo.closers = append(topo.closers, closeKCP)
	if err := waitDownlinkBroadcastCount(ctx, topo.gw1.svc, targetDomain.color, targetDomain.sid, 3); err != nil {
		return nil, err
	}

	ok = true
	return topo, nil
}

func runDownlinkTo(ctx context.Context, creds *credentials, invoke downlinkInvoker, out io.Writer) (err error) {
	return runDownlinkToWithCloser(ctx, creds, invoke, out, nil)
}

func runDownlinkToWithCloser(
	ctx context.Context,
	creds *credentials,
	invoke downlinkInvoker,
	out io.Writer,
	afterClose func() error,
) (err error) {
	profile.Init("janus.gate.service", profile.ProfileDev, downlinkTargetColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	until, ok := ctx.Deadline()
	if !ok {
		return errors.New("下行演示需要运行期限")
	}
	// NewLoopbackGate requires until within 20s of now.
	if maxUntil := time.Now().Add(19 * time.Second); until.After(maxUntil) {
		until = maxUntil
	}

	topo, err := startDownlinkTopology(ctx, until, creds)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, topo.close()) }()

	if err := executeDownlinkSteps(ctx, topo, creds, invoke); err != nil {
		return err
	}
	return finishDownlink(ctx, topo, out, afterClose)
}

func finishDownlink(ctx context.Context, topo *downlinkTopology, out io.Writer, afterClose func() error) error {
	closeErr := topo.close()
	if afterClose != nil {
		closeErr = errors.Join(closeErr, afterClose())
	}
	if closeErr != nil {
		return fmt.Errorf("下行演示收尾清理失败: %w", closeErr)
	}
	return writeDownlinkSuccessMarkers(ctx, out)
}

func writeDownlinkSuccessMarkers(ctx context.Context, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("下行演示输出成功标记前上下文已结束: %w", err)
	}
	if out == nil {
		return errors.New("下行演示输出目标为空")
	}
	payload := downlinkSlowOKLine + "\n" + downlinkTransportOKLine + "\n" + downlinkOKLine + "\n"
	n, err := io.WriteString(out, payload)
	if err != nil {
		return fmt.Errorf("输出下行成功标记失败: %w", err)
	}
	if n != len(payload) {
		return fmt.Errorf("输出下行成功标记短写: %w (%d/%d)", io.ErrShortWrite, n, len(payload))
	}
	return nil
}

func executeDownlinkSteps(ctx context.Context, topo *downlinkTopology, creds *credentials, invoke downlinkInvoker) error {
	closedAddr, err := reserveLoopbackAddr(ctx)
	if err != nil {
		return fmt.Errorf("预留未开端口失败: %w", err)
	}

	if got := topo.gw1.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID); got != 3 {
		return fmt.Errorf("步骤 1 前网关 1 活跃广播会话数不符: 得到 %d，预期 3", got)
	}

	// Step 1: dual-gateway public notice ("公告一") to blue SID 1 across TCP/WS/KCP on gw1 + TCP on gw2,
	// plus isolation checks on wrong color/SID gateways.
	bothGates := topo.gw1.grpcAddr + "," + topo.gw2.grpcAddr
	out1, err := invoke(ctx, "--downlink", bothGates)
	if err != nil {
		return fmt.Errorf("步骤 1 广播调用失败: %w", err)
	}
	if !hasStandaloneLine(out1, downlinkSentLine) {
		return fmt.Errorf("兄弟程序未输出独立行 %s: %q", downlinkSentLine, strings.TrimSpace(out1))
	}
	if err := verifyWrongScopePush(ctx, topo.gwWrongColor.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst); err != nil {
		return fmt.Errorf("步骤 1 错色隔离校验失败: %w", err)
	}
	if err := verifyWrongScopePush(ctx, topo.gwWrongSID.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst); err != nil {
		return fmt.Errorf("步骤 1 错服隔离校验失败: %w", err)
	}
	if err := topo.c1.readNotice(ctx, downlinkNoticeFirst); err != nil {
		return fmt.Errorf("步骤 1 网关 1 TCP 接收公告一失败: %w", err)
	}
	if err := topo.cWS.readNotice(ctx, downlinkNoticeFirst); err != nil {
		return fmt.Errorf("步骤 1 网关 1 WS 接收公告一失败: %w", err)
	}
	if err := topo.cKCP.readNotice(ctx, downlinkNoticeFirst); err != nil {
		return fmt.Errorf("步骤 1 网关 1 KCP 接收公告一失败: %w", err)
	}
	if err := topo.c2.readNotice(ctx, downlinkNoticeFirst); err != nil {
		return fmt.Errorf("步骤 1 网关 2 TCP 接收公告一失败: %w", err)
	}

	// Terminal quiet check on the retiring WS client before closing it, then wait for gw1 active sessions 3 -> 2.
	if err := topo.cWS.expectNoPacket(ctx, downlinkQuietWindow); err != nil {
		return fmt.Errorf("步骤 1 断连前旧 WS 静默校验失败: %w", err)
	}
	if err := topo.disconnectWS(); err != nil {
		return fmt.Errorf("步骤 1 关闭旧 WS 客户端失败: %w", err)
	}
	if err := waitDownlinkBroadcastCount(ctx, topo.gw1.svc, downlinkTargetColor, downlinkTargetSID, 2); err != nil {
		return fmt.Errorf("步骤 1 断连旧 WS 后等待会话数 3->2 失败: %w", err)
	}

	// Step 2: partial failure ("公告二") with gate2 replaced by unopened port; gw1 TCP + KCP both receive once.
	partialGates := topo.gw1.grpcAddr + "," + closedAddr
	out2, err := invoke(ctx, "--downlink-partial", partialGates)
	if err != nil {
		return fmt.Errorf("步骤 2 部分失败广播调用失败: %w", err)
	}
	if !hasStandaloneLine(out2, downlinkPartialLine) {
		return fmt.Errorf("兄弟程序未输出独立行 %s: %q", downlinkPartialLine, strings.TrimSpace(out2))
	}
	if err := topo.c1.readNotice(ctx, downlinkNoticeSecond); err != nil {
		return fmt.Errorf("步骤 2 网关 1 TCP 接收公告二失败: %w", err)
	}
	if err := topo.cKCP.readNotice(ctx, downlinkNoticeSecond); err != nil {
		return fmt.Errorf("步骤 2 网关 1 KCP 接收公告二失败: %w", err)
	}

	// Reconnect WS on gw1 and wait for active sessions 2 -> 3 before Step 3.
	if err := topo.reconnectWS(ctx, creds); err != nil {
		return fmt.Errorf("步骤 2 重连 WS 失败: %w", err)
	}
	if err := waitDownlinkBroadcastCount(ctx, topo.gw1.svc, downlinkTargetColor, downlinkTargetSID, 3); err != nil {
		return fmt.Errorf("步骤 2 重连 WS 后等待会话数 2->3 失败: %w", err)
	}

	// Step 3: same-gateway slow full-queue isolation ("公告三") on gw2 with 16 full-queue workers + real TCP c2,
	// while gw1 TCP + reconnected WS + KCP all receive once.
	return verifyDownlinkSlowIsolation(ctx, topo, creds, invoke, bothGates)
}

func verifyDownlinkSlowIsolation(
	ctx context.Context,
	topo *downlinkTopology,
	creds *credentials,
	invoke downlinkInvoker,
	bothGates string,
) error {
	slowWorkers, closeSlow, err := registerSlowBroadcastWorkers(ctx, topo.gw2, creds, downlinkSlowWorkerCount)
	if err != nil {
		return fmt.Errorf("步骤 3 注册慢端失败: %w", err)
	}
	slowClosed := false
	closeSlowOnce := func() {
		if !slowClosed {
			slowClosed = true
			closeSlow()
		}
	}
	defer closeSlowOnce()

	if got := topo.gw1.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID); got != 3 {
		return fmt.Errorf("网关 1 活跃广播会话数不符: 得到 %d，预期 3", got)
	}
	if got := topo.gw2.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID); got != 1+downlinkSlowWorkerCount {
		return fmt.Errorf("网关 2 活跃广播会话数不符: 得到 %d，预期 %d", got, 1+downlinkSlowWorkerCount)
	}

	out3, err := invoke(ctx, "--downlink-slow", bothGates)
	if err != nil {
		return fmt.Errorf("步骤 3 慢端隔离广播调用失败: %w", err)
	}
	if !hasStandaloneLine(out3, downlinkSlowPartialLine) {
		return fmt.Errorf("兄弟程序未输出独立行 %s: %q", downlinkSlowPartialLine, strings.TrimSpace(out3))
	}
	if err := topo.c1.readNotice(ctx, downlinkNoticeThird); err != nil {
		return fmt.Errorf("步骤 3 网关 1 TCP 接收公告三失败: %w", err)
	}
	if err := topo.cWS.readNotice(ctx, downlinkNoticeThird); err != nil {
		return fmt.Errorf("步骤 3 网关 1 WS 接收公告三失败: %w", err)
	}
	if err := topo.cKCP.readNotice(ctx, downlinkNoticeThird); err != nil {
		return fmt.Errorf("步骤 3 网关 1 KCP 接收公告三失败: %w", err)
	}
	if err := topo.c2.readNotice(ctx, downlinkNoticeThird); err != nil {
		return fmt.Errorf("步骤 3 网关 2 TCP 接收公告三失败: %w", err)
	}

	// Verify no resend on c1/cWS/cKCP/c2, zero packets on wrong color/SID, and exact 1 attempt per slow worker.
	// WS and KCP clients are never read again after this terminal quiet check.
	eg, quietCtx := errgroup.WithContext(ctx)
	for _, target := range []struct {
		label  string
		client *downlinkClient
	}{
		{label: "gw1-TCP", client: topo.c1},
		{label: "gw1-WS", client: topo.cWS},
		{label: "gw1-KCP", client: topo.cKCP},
		{label: "gw2-TCP", client: topo.c2},
		{label: "错色-TCP", client: topo.cWrongColor},
		{label: "错服-TCP", client: topo.cWrongSID},
	} {
		eg.Go(func() error {
			if qErr := target.client.expectNoPacket(quietCtx, downlinkQuietWindow); qErr != nil {
				return fmt.Errorf("步骤 3 终态静默校验(%s)失败: %w", target.label, qErr)
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}
	for _, w := range slowWorkers {
		if got := w.attempts.Load(); got != 1 {
			return fmt.Errorf("慢端 uid=%d 尝试次数不符: 得到 %d，预期 1", w.session.UID(), got)
		}
	}
	closeSlowOnce()
	if got := topo.gw2.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID); got != 1 {
		return fmt.Errorf("清理慢端后网关 2 活跃广播会话数不符: 得到 %d，预期 1", got)
	}
	return nil
}
