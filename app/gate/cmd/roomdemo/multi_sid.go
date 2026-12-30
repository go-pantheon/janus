package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	multiSIDEnvName           = service.MultiSIDEnv
	multiSIDPrimaryID   int64 = 1
	multiSIDPeerID      int64 = 7
	multiSIDNamePrimary       = "NovaOne"
	multiSIDNamePeer          = "NovaSeven"
	multiSIDOKLine            = "MULTI_SID_OK 1 7"
)

var (
	multiSIDCommandTimeout = 20 * time.Second

	errMultiSIDEnvRequired = errors.New("multi-sid 模式必须显式设置 PANTHEON_MULTI_SID=1")
)

type multiSIDInput struct {
	aesKey string
	sid1   *sidInput
	sid7   *sidInput
}

type multiSIDNode struct {
	service string
	addr    string
	boot    string
	sid     int64
}

func (n multiSIDNode) validate() error {
	if n.service == "" {
		return errors.New("服务名不能为空")
	}
	if err := (staticService{name: n.service, addr: n.addr, boot: n.boot}).validate(); err != nil {
		return err
	}
	if n.sid <= 0 {
		return fmt.Errorf("节点 SID 必须为正整数: %d", n.sid)
	}
	return nil
}

type multiSIDDiscovery struct {
	service string
	nodes   []multiSIDNode
}

func newMultiSIDDiscovery(primary, peer staticService) (*multiSIDDiscovery, error) {
	nodes := []multiSIDNode{
		{service: playerService, addr: primary.addr, boot: primary.boot, sid: multiSIDPrimaryID},
		{service: playerService, addr: peer.addr, boot: peer.boot, sid: multiSIDPeerID},
	}
	return newMultiSIDPlayerDiscovery(nodes)
}

func newMultiSIDPlayerDiscovery(nodes []multiSIDNode) (*multiSIDDiscovery, error) {
	if len(nodes) == 0 {
		return nil, errors.New("多服静态发现至少需要一个有效节点")
	}
	seenAddr := make(map[string]struct{}, len(nodes))
	seenBoot := make(map[string]struct{}, len(nodes))
	seenSID := make(map[int64]struct{}, len(nodes))
	copied := make([]multiSIDNode, len(nodes))
	for i, n := range nodes {
		if n.service != playerService {
			return nil, fmt.Errorf("节点服务名不匹配: 期望 %q，实际 %q", playerService, n.service)
		}
		if err := n.validate(); err != nil {
			return nil, err
		}
		if _, dup := seenAddr[n.addr]; dup {
			return nil, errors.New("多服发现地址不能重复")
		}
		if _, dup := seenBoot[n.boot]; dup {
			return nil, errors.New("多服发现 boot ID 不能重复")
		}
		if _, dup := seenSID[n.sid]; dup {
			return nil, errors.New("多服发现 SID 不能重复")
		}
		seenAddr[n.addr] = struct{}{}
		seenBoot[n.boot] = struct{}{}
		seenSID[n.sid] = struct{}{}
		copied[i] = n
	}
	return &multiSIDDiscovery{service: playerService, nodes: copied}, nil
}

func (d *multiSIDDiscovery) GetService(ctx context.Context, name string) ([]*registry.ServiceInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name != d.service {
		return nil, fmt.Errorf("未知服务 %q", name)
	}
	instances := make([]*registry.ServiceInstance, 0, len(d.nodes))
	for _, n := range d.nodes {
		instances = append(instances, &registry.ServiceInstance{
			ID:        n.boot,
			Name:      name,
			Endpoints: []string{"grpc://" + n.addr},
			Metadata: map[string]string{
				profile.ProfileKey:     profile.ProfileDev,
				profile.ColorKey:       demoColor,
				"pantheon.boot":        n.boot,
				routing.SIDMetadataKey: strconv.FormatInt(n.sid, 10),
				"pantheon.shard":       "0",
				"pantheon.shards":      "1",
			},
		})
	}
	return instances, nil
}

func (d *multiSIDDiscovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	instances, err := d.GetService(ctx, name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &roomWatch{ctx: ctx, cancel: cancel, initial: instances}, nil
}

type multiSIDProfileCallRecord struct {
	uid       string
	oid       string
	sourceSID string
	color     string
	targetSID int64
	respSID   int64
	respName  string
	errCode   codes.Code
	failed    bool
}

type multiSIDObservedProfileClient struct {
	playerv1.CrossServerProfileServiceClient
	mu      sync.Mutex
	records []multiSIDProfileCallRecord
}

func (c *multiSIDObservedProfileClient) ReadCrossServerSelfProfile(
	ctx context.Context,
	in *playerv1.ReadCrossServerSelfProfileRequest,
	opts ...grpc.CallOption,
) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
	md, _ := grpcmd.FromOutgoingContext(ctx)
	rec := multiSIDProfileCallRecord{
		uid:       sidSingleMetadata(md, xcontext.CtxUID),
		oid:       sidSingleMetadata(md, xcontext.CtxOID),
		sourceSID: sidSingleMetadata(md, xcontext.CtxSID),
		color:     sidSingleMetadata(md, xcontext.CtxColor),
		targetSID: in.GetTargetSid(),
	}
	resp, err := c.CrossServerProfileServiceClient.ReadCrossServerSelfProfile(ctx, in, opts...)
	if err != nil {
		rec.failed = true
		if st, ok := status.FromError(err); ok {
			rec.errCode = st.Code()
		}
	} else if resp != nil {
		rec.respSID = resp.GetSid()
		rec.respName = resp.GetName()
	}
	c.mu.Lock()
	c.records = append(c.records, rec)
	c.mu.Unlock()
	return resp, err
}

func (c *multiSIDObservedProfileClient) snapshots() []multiSIDProfileCallRecord {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]multiSIDProfileCallRecord, len(c.records))
	copy(out, c.records)
	return out
}

func multiSIDRunCommand(flags *flag.FlagSet, primary, peer staticService, in io.Reader, out io.Writer) error {
	if err := multiSIDValidateCommandFlags(flags, primary, peer); err != nil {
		return err
	}
	if err := multiSIDCheckEnv(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, multiSIDCommandTimeout)
	defer cancel()
	input, err := multiSIDParseInputContext(ctx, in)
	if err != nil {
		return err
	}
	return multiSIDRun(ctx, primary, peer, input, out)
}

func multiSIDValidateCommandFlags(flags *flag.FlagSet, primary, peer staticService) error {
	var mixErr error
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "multi-sid", "addr", "boot", "peer-addr", "peer-boot":
		default:
			if mixErr == nil {
				mixErr = fmt.Errorf("--multi-sid 不能与 --%s 同用", f.Name)
			}
		}
	})
	if mixErr != nil {
		return mixErr
	}
	if flags.NArg() != 0 {
		return errors.New("用法: janus-room --multi-sid --addr 127.0.0.1:端口 --boot ID --peer-addr 127.0.0.1:端口 --peer-boot ID")
	}
	if err := primary.validate(); err != nil {
		return fmt.Errorf("1 服 Player: %w", err)
	}
	if err := peer.validate(); err != nil {
		return fmt.Errorf("7 服 Player: %w", err)
	}
	if primary.addr == peer.addr {
		return errors.New("--addr 与 --peer-addr 不能相同")
	}
	if primary.boot == peer.boot {
		return errors.New("--boot 与 --peer-boot 不能相同")
	}
	return nil
}

func multiSIDCheckEnv() error {
	enabled, err := service.MultiSIDEnabled()
	if err != nil || !enabled {
		return errMultiSIDEnvRequired
	}
	return nil
}

func multiSIDParseInput(in io.Reader) (*multiSIDInput, error) {
	return multiSIDParseInputContext(context.Background(), in)
}

func multiSIDParseInputContext(ctx context.Context, in io.Reader) (*multiSIDInput, error) {
	expectedUID, err := xid.BuildUID(sidExpectedGameID, sidExpectedZone)
	if err != nil || expectedUID != sidExpectedUID {
		return nil, errSIDStdinDomainMismatch
	}
	if in == nil {
		return nil, errSIDStdinRead
	}
	raw, err := sidReadInputContext(ctx, in)
	if err != nil {
		return nil, err
	}
	return multiSIDParseInputBytes(raw)
}

func multiSIDParseInputBytes(raw []byte) (*multiSIDInput, error) {
	if len(raw) == 0 || len(raw) > sidMaxInputBytes {
		return nil, errSIDStdinInvalidFormat
	}
	if bytes.IndexByte(raw, '\r') >= 0 {
		return nil, errSIDStdinInvalidFormat
	}
	if raw[len(raw)-1] != '\n' {
		return nil, errSIDStdinInvalidFormat
	}
	body := raw[:len(raw)-1]
	firstSplit := bytes.IndexByte(body, '\n')
	if firstSplit < 0 {
		return nil, errSIDStdinInvalidFormat
	}
	rest := body[firstSplit+1:]
	secondSplit := bytes.IndexByte(rest, '\n')
	if secondSplit < 0 || bytes.IndexByte(rest[secondSplit+1:], '\n') >= 0 {
		return nil, errSIDStdinInvalidFormat
	}

	keyLine := string(body[:firstSplit])
	if !sidValidLowerHexKey(keyLine) {
		return nil, errSIDStdinInvalidFormat
	}

	sid1, err := multiSIDParseAccountLine(rest[:secondSplit], keyLine, multiSIDPrimaryID)
	if err != nil {
		return nil, err
	}
	sid7, err := multiSIDParseAccountLine(rest[secondSplit+1:], keyLine, multiSIDPeerID)
	if err != nil {
		return nil, err
	}

	seenTokens := map[string]struct{}{
		sid1.loginToken:    {},
		sid1.reissuedToken: {},
		sid7.loginToken:    {},
		sid7.reissuedToken: {},
	}
	if len(seenTokens) != 4 {
		return nil, errSIDStdinInvalidFormat
	}
	return &multiSIDInput{
		aesKey: keyLine,
		sid1:   sid1,
		sid7:   sid7,
	}, nil
}

func multiSIDParseAccountLine(line []byte, aesKey string, wantSID int64) (*sidInput, error) {
	parsed, err := sidParseJSONLine(line)
	if err != nil {
		return nil, err
	}
	parsed.aesKey = aesKey
	if parsed.uid != sidExpectedUID || parsed.color != sidExpectedColor || parsed.sid != wantSID {
		return nil, errSIDStdinDomainMismatch
	}
	if !sidValidTokenString(parsed.loginToken) || !sidValidTokenString(parsed.reissuedToken) || parsed.reissuedToken == parsed.loginToken {
		return nil, errSIDStdinInvalidFormat
	}
	return parsed, nil
}

func multiSIDDialPlayer(
	ctx context.Context,
	disc registry.Discovery,
	g *admission.Gate,
	label string,
) (*grpc.ClientConn, *sidObservedPlayer, *multiSIDObservedProfileClient, error) {
	conn, err := routing.Dial(disc, playerService, 0, g, grpc.WithNoProxy())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
	if !ok {
		return nil, nil, nil, fmt.Errorf("%s: 无法管理下游 gRPC 连接", label)
	}
	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitService(ready, cc); err != nil {
		_ = cc.Close()
		return nil, nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	tunnelObs := &sidObservedPlayer{TunnelServiceClient: playerv1.NewTunnelServiceClient(cc)}
	profileObs := &multiSIDObservedProfileClient{CrossServerProfileServiceClient: playerv1.NewCrossServerProfileServiceClient(cc)}
	return cc, tunnelObs, profileObs, nil
}

func multiSIDStartGateway(
	ctx context.Context,
	sid int64,
	players playerv1.TunnelServiceClient,
	g *admission.Gate,
	cfg service.CrossServerProfileConfig,
) (*tcp.Server, string, error) {
	logger := slog.New(slog.DiscardHandler)
	label := &conf.Label{Color: sidExpectedColor, Zone: uint32(sidExpectedZone), Encrypted: true}
	svc, err := service.NewGatewayServiceForDomainWithCrossProfile(
		logger,
		label,
		&router.RouteTable{RouteTable: new(offlineDirectory)},
		players,
		nil,
		g,
		sid,
		sidExpectedColor,
		uint32(sidExpectedZone),
		cfg,
	)
	if err != nil {
		return nil, "", err
	}
	svc.SetGuildEnabled(false)
	return startGatewayWithService(ctx, svc, true, false, false, logger, nil)
}

func multiSIDRun(ctx context.Context, primary, peer staticService, input *multiSIDInput, out io.Writer) error {
	if input == nil || input.sid1 == nil || input.sid7 == nil || out == nil {
		return errSIDStdinInvalidFormat
	}
	creds, err := sidInitCredentials(input.aesKey)
	if err != nil {
		return err
	}
	return multiSIDRunWithCredentials(ctx, primary, peer, input, creds, out)
}

func multiSIDRunWithCredentials(
	ctx context.Context,
	primary, peer staticService,
	input *multiSIDInput,
	creds *sidCredentials,
	out io.Writer,
) (err error) {
	if input == nil || input.sid1 == nil || input.sid7 == nil || creds == nil || out == nil {
		return errSIDStdinInvalidFormat
	}
	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	until, ok := ctx.Deadline()
	if !ok {
		return errors.New("multi-sid 演示需要运行期限")
	}
	if maxUntil := time.Now().Add(19 * time.Second); until.After(maxUntil) {
		until = maxUntil
	}

	disc, err := newMultiSIDDiscovery(primary, peer)
	if err != nil {
		return err
	}
	boots := []string{primary.boot, peer.boot}
	gate1, withdraw1 := probe.NewLoopbackGateWithBoots(boots, nil, until)
	defer withdraw1()
	gate7, withdraw7 := probe.NewLoopbackGateWithBoots(boots, nil, until)
	defer withdraw7()

	cc1, obs1, profObs1To7, err := multiSIDDialPlayer(ctx, disc, gate1, "1 服网关下游")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cc1.Close()) }()

	cc7, obs7, profObs7To1, err := multiSIDDialPlayer(ctx, disc, gate7, "7 服网关下游")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cc7.Close()) }()

	gw1Srv, gw1Addr, err := multiSIDStartGateway(ctx, multiSIDPrimaryID, obs1, gate1, service.CrossServerProfileConfig{
		MultiSID: true,
		Targets:  []int64{multiSIDPeerID},
		Client:   profObs1To7,
	})
	if err != nil {
		return err
	}
	gw1Stopped := false
	defer func() {
		if !gw1Stopped {
			err = errors.Join(err, sidStopGateway(gw1Srv))
		}
	}()

	gw7Srv, gw7Addr, err := multiSIDStartGateway(ctx, multiSIDPeerID, obs7, gate7, service.CrossServerProfileConfig{
		MultiSID: true,
		Targets:  nil,
		Client:   profObs7To1,
	})
	if err != nil {
		return err
	}
	gw7Stopped := false
	defer func() {
		if !gw7Stopped {
			err = errors.Join(err, sidStopGateway(gw7Srv))
		}
	}()

	if err := multiSIDVerifyScenario(ctx, gw1Addr, gw7Addr, obs1, obs7, profObs7To1, profObs1To7, input, creds); err != nil {
		return err
	}

	gw1Stopped = true
	gw7Stopped = true
	if stopErr := errors.Join(sidStopGateway(gw1Srv), sidStopGateway(gw7Srv)); stopErr != nil {
		return stopErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, multiSIDOKLine)
	return err
}

func multiSIDRunInitialPhase(
	ctx context.Context,
	gw1Addr, gw7Addr string,
	obs1, obs7 *sidObservedPlayer,
	input *multiSIDInput,
	creds *sidCredentials,
) error {
	c1First, close1First, err := dialRoomClientWithSID(ctx, gw1Addr, input.sid1.uid, 0, 0, input.sid1.loginToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("1 服首次加密 TCP 握手失败: %w", err)
	}
	defer close1First()

	c7First, close7First, err := dialRoomClientWithSID(ctx, gw7Addr, input.sid7.uid, 0, 0, input.sid7.loginToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("7 服首次加密 TCP 握手失败: %w", err)
	}
	defer close7First()

	if _, err := sidLogin(ctx, c1First, false); err != nil {
		return fmt.Errorf("1 服首次登录失败: %w", err)
	}
	if _, err := sidLogin(ctx, c7First, false); err != nil {
		return fmt.Errorf("7 服首次登录失败: %w", err)
	}
	if err := multiSIDRename(ctx, c1First, multiSIDNamePrimary); err != nil {
		return fmt.Errorf("1 服改名 %s 失败: %w", multiSIDNamePrimary, err)
	}
	if err := multiSIDRename(ctx, c7First, multiSIDNamePeer); err != nil {
		return fmt.Errorf("7 服改名 %s 失败: %w", multiSIDNamePeer, err)
	}
	if err := c1First.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("1 服首次心跳失败: %w", err)
	}
	if err := c7First.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("7 服首次心跳失败: %w", err)
	}

	close1First()
	close7First()
	if err := obs1.waitClosed(ctx, 0); err != nil {
		return fmt.Errorf("1 服首连关闭失败: %w", err)
	}
	if err := obs7.waitClosed(ctx, 0); err != nil {
		return fmt.Errorf("7 服首连关闭失败: %w", err)
	}
	return nil
}

func multiSIDVerifyScenario(
	ctx context.Context,
	gw1Addr, gw7Addr string,
	obs1, obs7 *sidObservedPlayer,
	profObs7To1, profObs1To7 *multiSIDObservedProfileClient,
	input *multiSIDInput,
	creds *sidCredentials,
) error {
	if obs1 == nil || obs7 == nil || input == nil || input.sid1 == nil || input.sid7 == nil || creds == nil {
		return errors.New("multi-sid 联调参数不完整")
	}
	if err := multiSIDRunInitialPhase(ctx, gw1Addr, gw7Addr, obs1, obs7, input, creds); err != nil {
		return err
	}

	c1Second, close1Second, err := dialRoomClientWithSID(ctx, gw1Addr, input.sid1.uid, multiSIDPrimaryID, 0, input.sid1.reissuedToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("1 服重取票 CS=%d 重连握手失败: %w", multiSIDPrimaryID, err)
	}
	defer close1Second()

	c7Second, close7Second, err := dialRoomClientWithSID(ctx, gw7Addr, input.sid7.uid, multiSIDPeerID, 0, input.sid7.reissuedToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("7 服重取票 CS=%d 重连握手失败: %w", multiSIDPeerID, err)
	}
	defer close7Second()

	reloaded1, err := sidLogin(ctx, c1Second, true)
	if err != nil {
		return fmt.Errorf("1 服重连冷读登录失败: %w", err)
	}
	if got := reloaded1.GetBasic().GetName(); got != multiSIDNamePrimary {
		return fmt.Errorf("1 服冷读昵称应为 %s，实际为 %q", multiSIDNamePrimary, got)
	}

	reloaded7, err := sidLogin(ctx, c7Second, true)
	if err != nil {
		return fmt.Errorf("7 服重连冷读登录失败: %w", err)
	}
	if got := reloaded7.GetBasic().GetName(); got != multiSIDNamePeer {
		return fmt.Errorf("7 服冷读昵称应为 %s，实际为 %q", multiSIDNamePeer, got)
	}

	if err := multiSIDVerifyCrossReadAllowed(ctx, c1Second, obs7, profObs1To7, input.sid1); err != nil {
		return err
	}
	if err := multiSIDVerifyCrossReadForbidden(ctx, c7Second, obs1, profObs7To1); err != nil {
		return err
	}

	if err := c1Second.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("跨服读后 1 服心跳失败: %w", err)
	}
	if err := c7Second.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("逆向拒绝后 7 服心跳失败: %w", err)
	}

	close1Second()
	close7Second()
	if err := obs1.waitClosed(ctx, 1); err != nil {
		return fmt.Errorf("1 服重连关闭失败: %w", err)
	}
	if err := obs7.waitClosed(ctx, 1); err != nil {
		return fmt.Errorf("7 服重连关闭失败: %w", err)
	}

	if err := sidCheckGoodObserver(obs1, multiSIDPrimaryID, input.sid1); err != nil {
		return fmt.Errorf("1 服流核对失败: %w", err)
	}
	if err := sidCheckGoodObserver(obs7, multiSIDPeerID, input.sid7); err != nil {
		return fmt.Errorf("7 服流核对失败: %w", err)
	}
	return nil
}

func multiSIDVerifyCrossReadAllowed(
	ctx context.Context,
	c1 *roomClient,
	obs7 *sidObservedPlayer,
	profObs1To7 *multiSIDObservedProfileClient,
	src *sidInput,
) error {
	beforeTunnel7 := obs7.snapshots()
	beforeProf7 := len(profObs1To7.snapshots())

	reply, err := multiSIDReadCrossServerProfile(ctx, c1, multiSIDPeerID)
	if err != nil {
		return fmt.Errorf("1→7 跨服只读本人昵称请求失败: %w", err)
	}
	if reply.GetCode() != msg.SCCrossServerProfile_Succeeded {
		return fmt.Errorf("1→7 跨服只读预期 Succeeded，实际返回 %s", reply.GetCode())
	}
	if reply.GetTargetSid() != multiSIDPeerID {
		return fmt.Errorf("1→7 跨服只读回包 target_sid 应为 %d，实际为 %d", multiSIDPeerID, reply.GetTargetSid())
	}
	if reply.GetName() != multiSIDNamePeer {
		return fmt.Errorf("1→7 跨服只读回包昵称应为 %s，实际为 %q", multiSIDNamePeer, reply.GetName())
	}

	if err := multiSIDAssertNoTunnelSideEffects(beforeTunnel7, obs7.snapshots(), "7 服"); err != nil {
		return err
	}
	if profObs1To7 != nil {
		records := profObs1To7.snapshots()
		if len(records) != beforeProf7+1 {
			return fmt.Errorf("1→7 跨服只读预期 7 服收到 1 次 Unary 请求，实际新增 %d 次", len(records)-beforeProf7)
		}
		rec := records[len(records)-1]
		wantUID := strconv.FormatInt(src.uid, 10)
		wantSrcSID := strconv.FormatInt(multiSIDPrimaryID, 10)
		if rec.failed || rec.targetSID != multiSIDPeerID || rec.respSID != multiSIDPeerID || rec.respName != multiSIDNamePeer {
			return fmt.Errorf("1→7 跨服只读 7 服 Unary 响应异常: failed=%t target=%d resp_sid=%d", rec.failed, rec.targetSID, rec.respSID)
		}
		if rec.uid != wantUID || rec.oid != wantUID || rec.sourceSID != wantSrcSID || rec.color != src.color {
			return fmt.Errorf("1→7 跨服只读 7 服 Unary 元数据不符: uid=%q oid=%q sid=%q color=%q", rec.uid, rec.oid, rec.sourceSID, rec.color)
		}
	}
	return nil
}

func multiSIDVerifyCrossReadForbidden(
	ctx context.Context,
	c7 *roomClient,
	obs1 *sidObservedPlayer,
	profObs7To1 *multiSIDObservedProfileClient,
) error {
	beforeTunnel1 := obs1.snapshots()
	beforeProf1 := len(profObs7To1.snapshots())

	reply, err := multiSIDReadCrossServerProfile(ctx, c7, multiSIDPrimaryID)
	if err != nil {
		return fmt.Errorf("7→1 逆向跨服只读应原连接返回拒绝而非断连: %w", err)
	}
	if reply.GetCode() != msg.SCCrossServerProfile_ErrForbidden {
		return fmt.Errorf("7→1 逆向跨服只读预期 ErrForbidden，实际返回 %s", reply.GetCode())
	}
	if reply.GetTargetSid() != multiSIDPrimaryID {
		return fmt.Errorf("7→1 逆向拒绝回包 target_sid 应为 %d，实际为 %d", multiSIDPrimaryID, reply.GetTargetSid())
	}
	if reply.GetName() != "" {
		return errors.New("7→1 逆向拒绝回包不得返回昵称")
	}

	if err := multiSIDAssertNoTunnelSideEffects(beforeTunnel1, obs1.snapshots(), "1 服"); err != nil {
		return err
	}
	if profObs7To1 != nil && len(profObs7To1.snapshots()) != beforeProf1 {
		return fmt.Errorf("7→1 逆向跨服只读不应触达 1 服 Unary 服务，实际新增 %d 次", len(profObs7To1.snapshots())-beforeProf1)
	}
	return nil
}

func multiSIDAssertNoTunnelSideEffects(before, after []sidStreamSnapshot, label string) error {
	if len(after) != len(before) {
		return fmt.Errorf("%s 跨服读期间发生额外激活流: 原 %d 条，现 %d 条", label, len(before), len(after))
	}
	for i := range before {
		if after[i].businessSent != before[i].businessSent {
			return fmt.Errorf("%s 跨服读期间第 %d 条流发生额外业务写入: 原 %d 次，现 %d 次", label, i+1, before[i].businessSent, after[i].businessSent)
		}
	}
	return nil
}

func multiSIDRename(ctx context.Context, c *roomClient, name string) error {
	var reply msg.SCUpdateName
	if err := c.playerCall(ctx, mod.ModuleID_User, int32(seq.UserSeq_UpdateName), &msg.CSUpdateName{Name: name}, &reply); err != nil {
		return err
	}
	if reply.Code != msg.SCUpdateName_Succeeded || reply.IsIllegal {
		return fmt.Errorf("玩家 UpdateName(%s) 失败，返回 %s，非法昵称 %t", name, reply.Code, reply.IsIllegal)
	}
	return nil
}

func multiSIDReadCrossServerProfile(ctx context.Context, c *roomClient, targetSID int64) (*msg.SCCrossServerProfile, error) {
	q := &pkt.Packet{
		Mod:   int32(mod.ModuleID_User),
		Seq:   int32(seq.UserSeq_CrossServerProfile),
		Index: c.index,
	}
	if err := c.sendPacket(ctx, q, &msg.CSCrossServerProfile{TargetSid: targetSID}); err != nil {
		return nil, fmt.Errorf("玩家 %d 跨服只读 target=%d 发送失败: %w", c.uid, targetSID, err)
	}
	remaining := c.playerPushLimit
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var reply pkt.Packet
		if err := c.readPacket(&reply); err != nil {
			return nil, fmt.Errorf("玩家 %d 跨服只读 target=%d 序号 %d 读取回包失败，停止且不重试：%w", c.uid, targetSID, q.Index, err)
		}
		if remaining > 0 && reply.Index == 0 {
			if err := checkPlayerPush(&reply, c.uid); err != nil {
				return nil, err
			}
			remaining--
			continue
		}
		if reply.Mod != q.Mod || reply.Seq != q.Seq || reply.Index != q.Index || reply.ConnId != q.ConnId ||
			reply.Obj != c.uid || reply.RouteId != 0 || reply.DataVersion != 0 || reply.Compress ||
			reply.FragId != 0 || reply.FragCount != 0 || reply.FragIndex != 0 {
			return nil, fmt.Errorf("跨服只读回包不匹配，mod=%d seq=%d index=%d conn=%d route_id=%d obj=%d dv=%d compress=%t frag=%d/%d/%d",
				reply.Mod, reply.Seq, reply.Index, reply.ConnId, reply.RouteId, reply.Obj, reply.DataVersion, reply.Compress,
				reply.FragId, reply.FragIndex, reply.FragCount)
		}
		var out msg.SCCrossServerProfile
		if err := proto.Unmarshal(reply.Data, &out); err != nil {
			return nil, fmt.Errorf("跨服只读回包解码失败: %w", err)
		}
		if len(out.ProtoReflect().GetUnknown()) > 0 {
			return nil, errors.New("跨服只读回包包含未知字段")
		}
		c.index++
		return &out, nil
	}
}
