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
	downlinkTargetColor     = demoColor
	downlinkTargetSID       = demoSID
	downlinkWrongColor      = "green"
	downlinkWrongSID        = int64(2)
	downlinkSlowWorkerCount = 16
	downlinkSlowBaseUID     = int64(201)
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

func startDownlinkGatewayForDomain(ctx context.Context, until time.Time, domain gatewayDomain) (*downlinkGateway, error) {
	if err := domain.validate(); err != nil {
		return nil, err
	}
	logger := slog.New(slog.DiscardHandler)
	g, withdraw := probe.NewLoopbackGate("", "downlink", until)

	tcpAddr, err := reserveLoopbackAddr(ctx)
	if err != nil {
		withdraw()
		return nil, err
	}
	grpcLis, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		withdraw()
		return nil, err
	}
	grpcAddr := grpcLis.Addr().String()

	directory := new(offlineDirectory)
	rt := &router.RouteTable{RouteTable: directory}
	svc, err := newDomainGatewayService(logger, domain, rt, nil, nil, g, false)
	if err != nil {
		_ = grpcLis.Close()
		withdraw()
		return nil, err
	}

	cfg := &conf.Server{
		Tcp:  &conf.Server_TCP{Addr: tcpAddr},
		Grpc: &conf.Server_GRPC{Network: "tcp4", Addr: grpcAddr},
	}
	tcpSrv, err := gateserver.NewTCPServer(cfg, logger, rt, svc)
	if err != nil {
		_ = grpcLis.Close()
		withdraw()
		return nil, err
	}
	ps, err := pushv1.NewPushServiceWithCallers(logger, svc, g, []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 1})})
	if err != nil {
		_ = grpcLis.Close()
		withdraw()
		return nil, err
	}
	grpcSrv := gateserver.NewGRPCServer(cfg, logger, ps, g)

	if err := tcpSrv.Start(ctx); err != nil {
		_ = grpcLis.Close()
		withdraw()
		return nil, errors.Join(err, stopGateway(tcpSrv))
	}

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
	gw.withdraw()
	var err error
	err = errors.Join(err, gw.grpcSrv.Stop(stopCtx))
	err = errors.Join(err, stopGateway(gw.tcpSrv))
	select {
	case serveErr := <-gw.serveErr:
		err = errors.Join(err, serveErr)
	case <-stopCtx.Done():
		err = errors.Join(err, stopCtx.Err())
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

type downlinkClient struct {
	*roomClient
	conn net.Conn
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
	closeConn := func() { _ = conn.Close() }
	stop := context.AfterFunc(ctx, closeConn)
	cleanup := func() {
		if stop() {
			closeConn()
		}
	}
	rc := &roomClient{uid: uid, codec: frame.New(conn), cipher: xnet.NewUnCryptor()}
	if err := handshakeWithSID(ctx, rc, sid, ticket, clientKey, serverKey); err != nil {
		cleanup()
		return nil, nil, err
	}
	return &downlinkClient{roomClient: rc, conn: conn}, cleanup, nil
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
	deadline := time.Now().Add(3 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return err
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
	deadline := time.Now().Add(quiet)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	var p pkt.Packet
	err := c.readPacket(&p)
	if err == nil {
		return fmt.Errorf("uid=%d 收到非预期下行包: mod=%d seq=%d data=%q", c.uid, p.Mod, p.Seq, string(p.Data))
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return nil
	}
	return fmt.Errorf("uid=%d 静默校验异常: %w", c.uid, err)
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

func verifyWrongScopePush(ctx context.Context, grpcAddr, color string, sid int64, text string) error {
	conn, err := grpcgo.NewClient(
		"passthrough:///"+grpcAddr,
		grpcgo.WithTransportCredentials(insecure.NewCredentials()),
		grpcgo.WithNoProxy(),
		grpcgo.WithDisableRetry(),
	)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	callCtx = metadata.NewOutgoingContext(callCtx, metadata.Pairs(
		pushv1.MetadataColor, color,
		pushv1.MetadataSID, strconv.FormatInt(sid, 10),
	))

	var tr metadata.MD
	resp, err := pushv1pb.NewPushServiceClient(conn).Push(callCtx, &pushv1pb.PushRequest{
		Body: &pushv1pb.PushBody{
			Mod:         service.PublicNoticeMod,
			Seq:         service.PublicNoticeSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte(text),
		},
	}, grpcgo.Trailer(&tr))
	if err != nil {
		code := status.Code(err)
		if (code == codes.PermissionDenied || code == codes.InvalidArgument) &&
			len(tr.Get(pushv1.TrailerRejected)) == 1 && tr.Get(pushv1.TrailerRejected)[0] == "1" {
			return nil
		}
		return fmt.Errorf("错域网关 %s 推送返回非预期错误: %w", grpcAddr, err)
	}
	qVals := tr.Get(pushv1.TrailerQueued)
	fVals := tr.Get(pushv1.TrailerFailed)
	if resp.GetPushed() || len(qVals) != 1 || len(fVals) != 1 || qVals[0] != "0" || fVals[0] != "0" || len(tr.Get(pushv1.TrailerRejected)) != 0 {
		return fmt.Errorf("错域网关 %s 发生非预期投递: pushed=%t queued=%v failed=%v rejected=%v",
			grpcAddr, resp.GetPushed(), qVals, fVals, tr.Get(pushv1.TrailerRejected))
	}
	return nil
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
	gw1          *downlinkGateway
	gw2          *downlinkGateway
	gwWrongColor *downlinkGateway
	gwWrongSID   *downlinkGateway
	c1           *downlinkClient
	c2           *downlinkClient
	cWrongColor  *downlinkClient
	cWrongSID    *downlinkClient
	closers      []func()
}

func (t *downlinkTopology) close() error {
	for i := len(t.closers) - 1; i >= 0; i-- {
		t.closers[i]()
	}
	var err error
	for _, gw := range []*downlinkGateway{t.gwWrongSID, t.gwWrongColor, t.gw2, t.gw1} {
		if gw != nil {
			err = errors.Join(err, gw.stop())
		}
	}
	return err
}

func startDownlinkTopology(ctx context.Context, until time.Time, creds *credentials) (*downlinkTopology, error) {
	targetDomain := gatewayDomain{sid: downlinkTargetSID, color: downlinkTargetColor, zone: demoZone}
	wrongColorDomain := gatewayDomain{sid: downlinkTargetSID, color: downlinkWrongColor, zone: demoZone}
	wrongSIDDomain := gatewayDomain{sid: downlinkWrongSID, color: downlinkTargetColor, zone: demoZone}

	topo := &downlinkTopology{}
	ok := false
	defer func() {
		if !ok {
			_ = topo.close()
		}
	}()

	var err error
	if topo.gw1, err = startDownlinkGatewayForDomain(ctx, until, targetDomain); err != nil {
		return nil, fmt.Errorf("启动网关 1 失败: %w", err)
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
		client, cleanup, dErr := dialDownlinkClient(ctx, spec.gw.tcpAddr, spec.uid, spec.csSID, ticket, creds.clientKey, creds.serverKey)
		if dErr != nil {
			return nil, fmt.Errorf("连接%s失败: %w", spec.label, dErr)
		}
		topo.closers = append(topo.closers, cleanup)
		*spec.dst = client
		if wErr := waitBroadcastSession(ctx, spec.gw.svc, spec.gw.domain.color, spec.gw.domain.sid); wErr != nil {
			return nil, wErr
		}
	}

	ok = true
	return topo, nil
}

func runDownlinkTo(ctx context.Context, creds *credentials, invoke downlinkInvoker, out io.Writer) (err error) {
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

	closedAddr, err := reserveLoopbackAddr(ctx)
	if err != nil {
		return fmt.Errorf("预留未开端口失败: %w", err)
	}

	// Step 1: dual-gateway public notice ("公告一") to blue SID 1, plus isolation checks on wrong color/SID gateways.
	bothGates := topo.gw1.grpcAddr + "," + topo.gw2.grpcAddr
	out1, err := invoke(ctx, "--downlink", bothGates)
	if err != nil {
		return err
	}
	if !hasStandaloneLine(out1, downlinkSentLine) {
		return fmt.Errorf("兄弟程序未输出独立行 %s: %q", downlinkSentLine, strings.TrimSpace(out1))
	}
	if err := verifyWrongScopePush(ctx, topo.gwWrongColor.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst); err != nil {
		return err
	}
	if err := verifyWrongScopePush(ctx, topo.gwWrongSID.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst); err != nil {
		return err
	}
	if err := topo.c1.readNotice(ctx, downlinkNoticeFirst); err != nil {
		return err
	}
	if err := topo.c2.readNotice(ctx, downlinkNoticeFirst); err != nil {
		return err
	}

	// Step 2: partial failure ("公告二") with gate2 replaced by unopened port.
	partialGates := topo.gw1.grpcAddr + "," + closedAddr
	out2, err := invoke(ctx, "--downlink-partial", partialGates)
	if err != nil {
		return err
	}
	if !hasStandaloneLine(out2, downlinkPartialLine) {
		return fmt.Errorf("兄弟程序未输出独立行 %s: %q", downlinkPartialLine, strings.TrimSpace(out2))
	}
	if err := topo.c1.readNotice(ctx, downlinkNoticeSecond); err != nil {
		return err
	}

	// Step 3: same-gateway slow full-queue isolation ("公告三") on gw2 with 16 full-queue workers + real TCP c2.
	return verifyDownlinkSlowIsolation(ctx, topo.gw2, creds, invoke, bothGates, topo.c1, topo.c2, topo.cWrongColor, topo.cWrongSID, out)
}

func verifyDownlinkSlowIsolation(
	ctx context.Context,
	gw2 *downlinkGateway,
	creds *credentials,
	invoke downlinkInvoker,
	bothGates string,
	c1, c2, cWrongColor, cWrongSID *downlinkClient,
	out io.Writer,
) error {
	slowWorkers, closeSlow, err := registerSlowBroadcastWorkers(ctx, gw2, creds, downlinkSlowWorkerCount)
	if err != nil {
		return err
	}
	defer closeSlow()
	if got := gw2.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID); got != 1+downlinkSlowWorkerCount {
		return fmt.Errorf("网关 2 活跃广播会话数不符: 得到 %d，预期 %d", got, 1+downlinkSlowWorkerCount)
	}

	out3, err := invoke(ctx, "--downlink-slow", bothGates)
	if err != nil {
		return err
	}
	if !hasStandaloneLine(out3, downlinkSlowPartialLine) {
		return fmt.Errorf("兄弟程序未输出独立行 %s: %q", downlinkSlowPartialLine, strings.TrimSpace(out3))
	}
	if err := c1.readNotice(ctx, downlinkNoticeThird); err != nil {
		return err
	}
	if err := c2.readNotice(ctx, downlinkNoticeThird); err != nil {
		return err
	}

	// Verify no resend on c1/c2, zero packets on wrong color/SID, and exact 1 attempt per slow worker.
	eg, quietCtx := errgroup.WithContext(ctx)
	for _, client := range []*downlinkClient{c1, c2, cWrongColor, cWrongSID} {
		eg.Go(func() error {
			return client.expectNoPacket(quietCtx, 250*time.Millisecond)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, downlinkSlowOKLine)
	return err
}
