package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	sidEnvName                       = "PANTHEON_SID"
	sidDefaultID               int64 = 1
	sidExpectedGameID          int64 = 17
	sidExpectedZone            uint8 = 1
	sidExpectedUID             int64 = 1114368
	sidExpectedColor                 = demoColor
	sidUpdatedName                   = "Nova73"
	sidOKPrefix                      = "SID_OK"
	sidWrongServerRejectReason       = "invalid player server identity"
	sidKeyLen                        = 32
	sidMaxInputBytes                 = 64 << 10
	sidCommandTimeout                = 18 * time.Second
)

type sidDomain struct {
	id       int64
	explicit bool
}

type sidInput struct {
	aesKey        string
	uid           int64
	color         string
	sid           int64
	loginToken    string
	reissuedToken string
}

type sidCredentials struct {
	clientKey ed25519.PrivateKey
	serverKey ed25519.PublicKey
	cipher    *aes.Cipher
}

func (c *sidCredentials) issueTicket(uid, sid int64, color string) (string, error) {
	raw, err := proto.Marshal(&gate.AuthToken{
		AccountId: uid,
		ServerId:  sid,
		Location:  int32(sidExpectedZone),
		Status:    1,
		Color:     color,
		Rand:      rand.Text(),
		Timeout:   time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	sealed, err := c.cipher.Encrypt(raw)
	if err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(sealed), nil
}

func sidRunCommand(flags *flag.FlagSet, good, wrong staticService, in io.Reader, out io.Writer) error {
	if err := sidValidateCommandFlags(flags, good, wrong); err != nil {
		return err
	}
	domain, err := sidParseServerID()
	if err != nil {
		return err
	}
	input, err := sidParseInput(in, domain.id)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, sidCommandTimeout)
	defer cancel()
	return sidRun(ctx, domain, good, wrong, input, out)
}

func sidValidateCommandFlags(flags *flag.FlagSet, good, wrong staticService) error {
	var mixErr error
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "sid", "addr", "boot", "wrong-addr", "wrong-boot":
		default:
			if mixErr == nil {
				mixErr = fmt.Errorf("--sid 不能与 --%s 同用", f.Name)
			}
		}
	})
	if mixErr != nil {
		return mixErr
	}
	if flags.NArg() != 0 {
		return errors.New("用法: janus-room --sid --addr 127.0.0.1:端口 --boot ID --wrong-addr 127.0.0.1:端口 --wrong-boot ID")
	}
	if err := good.validate(); err != nil {
		return fmt.Errorf("目标 Player: %w", err)
	}
	if err := wrong.validate(); err != nil {
		return fmt.Errorf("错服 Player: %w", err)
	}
	if good.addr == wrong.addr {
		return errors.New("--addr 与 --wrong-addr 不能相同")
	}
	if good.boot == wrong.boot {
		return errors.New("--boot 与 --wrong-boot 不能相同")
	}
	return nil
}

func sidParseServerID() (sidDomain, error) {
	cfg, err := service.ResolveServerIDFromEnv()
	if err != nil {
		return sidDomain{}, err
	}
	return sidDomain{id: cfg.ID, explicit: cfg.Explicit}, nil
}

func sidParseCanonicalPositiveInt64(raw string) (int64, error) {
	return service.ParseServerID(raw)
}

func sidValidLowerHexKey(raw string) bool {
	if len(raw) != sidKeyLen {
		return false
	}
	for i := range len(raw) {
		b := raw[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

func sidValidTokenString(raw string) bool {
	if raw == "" {
		return false
	}
	for i := range len(raw) {
		b := raw[i]
		if b <= 0x20 || b >= 0x7f {
			return false
		}
	}
	return true
}

func sidParseInput(in io.Reader, wantSID int64) (*sidInput, error) {
	if wantSID <= 0 {
		return nil, errors.New("预期服务域 ID 必须为正整数")
	}
	expectedUID, err := xid.BuildUID(sidExpectedGameID, sidExpectedZone)
	if err != nil || expectedUID != sidExpectedUID {
		return nil, errors.New("固定 UID 校验失败")
	}
	raw, err := io.ReadAll(io.LimitReader(in, sidMaxInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取 stdin 失败: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("stdin 输入为空")
	}
	if len(raw) > sidMaxInputBytes {
		return nil, errors.New("stdin 输入超过上限")
	}
	if bytes.IndexByte(raw, '\r') >= 0 {
		return nil, errors.New("stdin 不允许包含 CR 字符")
	}
	if raw[len(raw)-1] != '\n' {
		return nil, errors.New("stdin 必须以 LF 结尾")
	}
	body := raw[:len(raw)-1]
	split := bytes.IndexByte(body, '\n')
	if split < 0 {
		return nil, errors.New("stdin 必须包含两行（密钥与 JSON）")
	}
	if bytes.IndexByte(body[split+1:], '\n') >= 0 {
		return nil, errors.New("stdin 仅允许两行（密钥与 JSON）")
	}
	keyLine := string(body[:split])
	if !sidValidLowerHexKey(keyLine) {
		return nil, errors.New("stdin 第一行必须为 32 个小写十六进制字符")
	}
	jsonLine := body[split+1:]
	parsed, err := sidParseJSONLine(jsonLine)
	if err != nil {
		return nil, err
	}
	parsed.aesKey = keyLine
	if parsed.uid != sidExpectedUID {
		return nil, fmt.Errorf("stdin JSON uid 必须为 %d", sidExpectedUID)
	}
	if parsed.color != sidExpectedColor {
		return nil, fmt.Errorf("stdin JSON color 必须为 %s", sidExpectedColor)
	}
	if parsed.sid != wantSID {
		return nil, fmt.Errorf("stdin JSON sid (%d) 与服务域 %s (%d) 不一致", parsed.sid, sidEnvName, wantSID)
	}
	if !sidValidTokenString(parsed.loginToken) {
		return nil, errors.New("stdin JSON login_token 无效")
	}
	if !sidValidTokenString(parsed.reissuedToken) {
		return nil, errors.New("stdin JSON reissued_token 无效")
	}
	if parsed.reissuedToken == parsed.loginToken {
		return nil, errors.New("stdin JSON reissued_token 不能与 login_token 相同")
	}
	return parsed, nil
}

func sidParseJSONLine(line []byte) (*sidInput, error) {
	if len(line) == 0 || !json.Valid(line) {
		return nil, errors.New("stdin 第二行不是合法 JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("stdin 第二行必须为 JSON 对象")
	}
	out := new(sidInput)
	seen := make(map[string]struct{}, 5)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errors.New("stdin JSON 键解析失败")
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("stdin JSON 键必须为字符串")
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("stdin JSON 存在重复字段 %q", key)
		}
		seen[key] = struct{}{}
		if err := sidDecodeJSONField(dec, key, out); err != nil {
			return nil, err
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errors.New("stdin JSON 对象未正常结束")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("stdin JSON 后存在多余内容")
	}
	if len(seen) != 5 {
		return nil, errors.New("stdin JSON 缺少必需字段")
	}
	return out, nil
}

func sidDecodeJSONField(dec *json.Decoder, key string, out *sidInput) error {
	switch key {
	case "uid":
		v, err := sidDecodePositiveInt64(dec, key)
		if err != nil {
			return err
		}
		out.uid = v
	case "sid":
		v, err := sidDecodePositiveInt64(dec, key)
		if err != nil {
			return err
		}
		out.sid = v
	case "color":
		v, err := sidDecodeStringField(dec, key)
		if err != nil {
			return err
		}
		out.color = v
	case "login_token":
		v, err := sidDecodeStringField(dec, key)
		if err != nil {
			return err
		}
		out.loginToken = v
	case "reissued_token":
		v, err := sidDecodeStringField(dec, key)
		if err != nil {
			return err
		}
		out.reissuedToken = v
	default:
		return fmt.Errorf("stdin JSON 包含未知字段 %q", key)
	}
	return nil
}

func sidDecodePositiveInt64(dec *json.Decoder, key string) (int64, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, fmt.Errorf("stdin JSON 字段 %q 解析失败", key)
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, fmt.Errorf("stdin JSON 字段 %q 必须为正整数", key)
	}
	v, err := sidParseCanonicalPositiveInt64(num.String())
	if err != nil {
		return 0, fmt.Errorf("stdin JSON 字段 %q 必须为规范正整数", key)
	}
	return v, nil
}

func sidDecodeStringField(dec *json.Decoder, key string) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", fmt.Errorf("stdin JSON 字段 %q 解析失败", key)
	}
	s, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("stdin JSON 字段 %q 必须为字符串", key)
	}
	return s, nil
}

func sidInitCredentials(aesKey string) (*sidCredentials, error) {
	if !sidValidLowerHexKey(aesKey) {
		return nil, errors.New("AES 密钥格式无效")
	}
	client, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "roomdemo-sid-client"}, 1)
	if err != nil {
		return nil, err
	}
	server, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "roomdemo-sid-server"}, 1)
	if err != nil {
		return nil, err
	}
	pem, err := certificate.ExportPriToPEM(server.KeyPair.Pri)
	if err != nil {
		return nil, err
	}
	cipher, err := aes.NewAESCipher([]byte(aesKey))
	if err != nil {
		return nil, err
	}
	if err := security.Init(&conf.Secret{
		AccountAesKey:        aesKey,
		ServerCertPrivateKey: string(pem),
		ClientCert:           string(client.CertPEM),
	}); err != nil {
		return nil, err
	}
	return &sidCredentials{
		clientKey: client.KeyPair.Pri,
		serverKey: server.KeyPair.Pub,
		cipher:    cipher,
	}, nil
}

func sidTamperTicket(ticket string) (string, error) {
	raw, err := base64.URLEncoding.DecodeString(ticket)
	if err != nil {
		return "", errors.New("正票 base64url 解码失败")
	}
	if len(raw) == 0 {
		return "", errors.New("正票密文为空")
	}
	tampered := slices.Clone(raw)
	tampered[len(tampered)-1] ^= 0x01
	return base64.URLEncoding.EncodeToString(tampered), nil
}

func sidAlternateID(id int64) int64 {
	if id != 1 {
		return 1
	}
	return 2
}

type sidStreamRecord struct {
	sid          string
	uid          string
	color        string
	session      string
	activationID string
	bindSent     bool
	bindAccepted bool
	bindRejected bool
	bindErrCode  codes.Code
	bindErrMsg   string
	bindSendEOF  bool
	businessSent int
	closed       chan struct{}
	closeOnce    sync.Once
}

func (r *sidStreamRecord) markClosed() {
	r.closeOnce.Do(func() { close(r.closed) })
}

type sidStreamSnapshot struct {
	sid          string
	uid          string
	color        string
	session      string
	activationID string
	bindSent     bool
	bindAccepted bool
	bindRejected bool
	bindErrCode  codes.Code
	bindErrMsg   string
	bindSendEOF  bool
	businessSent int
}

type sidObservedPlayer struct {
	playerv1.TunnelServiceClient
	mu      sync.Mutex
	records []*sidStreamRecord
}

func (p *sidObservedPlayer) Tunnel(ctx context.Context, opts ...grpc.CallOption) (playerv1.TunnelService_TunnelClient, error) {
	stream, err := p.TunnelServiceClient.Tunnel(ctx, opts...)
	if err != nil {
		return nil, err
	}
	md, _ := grpcmd.FromOutgoingContext(ctx)
	rec := &sidStreamRecord{
		sid:    sidSingleMetadata(md, xcontext.CtxSID),
		uid:    sidSingleMetadata(md, xcontext.CtxUID),
		color:  sidSingleMetadata(md, xcontext.CtxColor),
		closed: make(chan struct{}),
	}
	p.mu.Lock()
	p.records = append(p.records, rec)
	p.mu.Unlock()
	context.AfterFunc(stream.Context(), rec.markClosed)
	return &sidObservedStream{
		TunnelService_TunnelClient: stream,
		parent:                     p,
		rec:                        rec,
	}, nil
}

func (p *sidObservedPlayer) snapshots() []sidStreamSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]sidStreamSnapshot, len(p.records))
	for i, r := range p.records {
		out[i] = sidStreamSnapshot{
			sid:          r.sid,
			uid:          r.uid,
			color:        r.color,
			session:      r.session,
			activationID: r.activationID,
			bindSent:     r.bindSent,
			bindAccepted: r.bindAccepted,
			bindRejected: r.bindRejected,
			bindErrCode:  r.bindErrCode,
			bindErrMsg:   r.bindErrMsg,
			bindSendEOF:  r.bindSendEOF,
			businessSent: r.businessSent,
		}
	}
	return out
}

func (p *sidObservedPlayer) waitClosed(ctx context.Context, idx int) error {
	p.mu.Lock()
	if idx < 0 || idx >= len(p.records) {
		p.mu.Unlock()
		return fmt.Errorf("未找到第 %d 条下游玩家流", idx+1)
	}
	closed := p.records[idx].closed
	p.mu.Unlock()
	select {
	case <-closed:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("等待第 %d 条下游玩家流关闭超时: %w", idx+1, ctx.Err())
	}
}

func sidSingleMetadata(md grpcmd.MD, key string) string {
	vals := md.Get(key)
	if len(vals) != 1 {
		return ""
	}
	return vals[0]
}

type sidObservedStream struct {
	playerv1.TunnelService_TunnelClient
	parent *sidObservedPlayer
	rec    *sidStreamRecord
}

func (s *sidObservedStream) SendMsg(m any) error {
	req, isReq := m.(*playerv1.TunnelRequest)
	isBind := isReq && req.GetEnvelope().GetBind()
	if isReq {
		s.parent.mu.Lock()
		if isBind {
			s.rec.bindSent = true
			s.rec.session = req.GetEnvelope().GetSession()
		} else if req.GetEnvelope().GetCommandId() != "" {
			s.rec.businessSent++
		}
		s.parent.mu.Unlock()
	}
	err := s.TunnelService_TunnelClient.SendMsg(m)
	if err != nil && isBind {
		s.parent.mu.Lock()
		if !s.rec.bindAccepted && !s.rec.bindRejected {
			if errors.Is(err, io.EOF) {
				s.rec.bindSendEOF = true
			} else if st, ok := status.FromError(err); ok {
				s.rec.bindErrCode = st.Code()
				s.rec.bindErrMsg = st.Message()
				if sidIsWrongServerReject(err) {
					s.rec.bindRejected = true
				}
			}
		}
		s.parent.mu.Unlock()
	}
	return err
}

func (s *sidObservedStream) RecvMsg(m any) error {
	err := s.TunnelService_TunnelClient.RecvMsg(m)
	s.parent.mu.Lock()
	defer s.parent.mu.Unlock()
	if s.rec.bindSent && !s.rec.bindAccepted && !s.rec.bindRejected {
		if err != nil {
			if st, ok := status.FromError(err); ok {
				s.rec.bindErrCode = st.Code()
				s.rec.bindErrMsg = st.Message()
				if sidIsWrongServerReject(err) {
					s.rec.bindRejected = true
				}
			}
		} else if resp, ok := m.(*playerv1.TunnelResponse); ok {
			env := resp.GetEnvelope()
			if env.GetBind() && env.GetRedirectBoot() == "" {
				s.rec.bindAccepted = true
				s.rec.activationID = env.GetActivationId()
			}
		}
	}
	return err
}

func sidIsWrongServerReject(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.PermissionDenied && st.Message() == sidWrongServerRejectReason
}

func sidStartGateway(
	ctx context.Context,
	domain sidDomain,
	players playerv1.TunnelServiceClient,
	g *admission.Gate,
) (*tcp.Server, string, error) {
	return startGatewayForDomain(
		ctx,
		nil,
		players,
		new(offlineDirectory),
		g,
		false,
		slog.New(slog.DiscardHandler),
		domain.id,
		sidExpectedColor,
		uint32(sidExpectedZone),
	)
}

func sidStopGateway(srv *tcp.Server) error {
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.RequestStop(); err != nil {
		return err
	}
	return srv.WaitCleanup(ctx)
}

func sidDialPlayer(ctx context.Context, svc staticService, g *admission.Gate, label string) (*grpc.ClientConn, *sidObservedPlayer, error) {
	conn, err := routing.Dial(svc, playerService, 0, g, grpc.WithNoProxy())
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
	if !ok {
		return nil, nil, fmt.Errorf("%s: 无法管理下游 gRPC 连接", label)
	}
	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitService(ready, cc); err != nil {
		_ = cc.Close()
		return nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	return cc, &sidObservedPlayer{TunnelServiceClient: playerv1.NewTunnelServiceClient(cc)}, nil
}

func sidRun(ctx context.Context, domain sidDomain, good, wrong staticService, input *sidInput, out io.Writer) error {
	creds, err := sidInitCredentials(input.aesKey)
	if err != nil {
		return err
	}
	return sidRunWithCredentials(ctx, domain, good, wrong, input, creds, out)
}

func sidRunWithCredentials(
	ctx context.Context,
	domain sidDomain,
	good, wrong staticService,
	input *sidInput,
	creds *sidCredentials,
	out io.Writer,
) (err error) {
	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	until, ok := ctx.Deadline()
	if !ok {
		return errors.New("SID 演示需要运行期限")
	}
	if maxUntil := time.Now().Add(19 * time.Second); until.After(maxUntil) {
		until = maxUntil
	}

	goodGate, withdrawGood := probe.NewLoopbackGate(good.boot, "", until)
	defer withdrawGood()
	wrongGate, withdrawWrong := probe.NewLoopbackGate(wrong.boot, "", until)
	defer withdrawWrong()

	goodCC, goodObs, err := sidDialPlayer(ctx, good, goodGate, "目标 Player")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, goodCC.Close()) }()

	wrongCC, wrongObs, err := sidDialPlayer(ctx, wrong, wrongGate, "错服 Player")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, wrongCC.Close()) }()

	goodSrv, goodAddr, err := sidStartGateway(ctx, domain, goodObs, goodGate)
	if err != nil {
		return err
	}
	goodStopped := false
	defer func() {
		if !goodStopped {
			err = errors.Join(err, sidStopGateway(goodSrv))
		}
	}()

	wrongSrv, wrongAddr, err := sidStartGateway(ctx, domain, wrongObs, wrongGate)
	if err != nil {
		return err
	}
	wrongStopped := false
	defer func() {
		if !wrongStopped {
			err = errors.Join(err, sidStopGateway(wrongSrv))
		}
	}()

	if err := sidVerifyScenario(ctx, goodAddr, wrongAddr, goodObs, wrongObs, domain, input, creds); err != nil {
		return err
	}
	goodStopped = true
	wrongStopped = true
	if stopErr := errors.Join(sidStopGateway(goodSrv), sidStopGateway(wrongSrv)); stopErr != nil {
		return stopErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s %d\n", sidOKPrefix, domain.id)
	return err
}

func sidVerifyScenario(
	ctx context.Context,
	goodAddr, wrongAddr string,
	goodObs, wrongObs *sidObservedPlayer,
	domain sidDomain,
	input *sidInput,
	creds *sidCredentials,
) error {
	first, closeFirst, err := dialRoomClientWithSID(ctx, goodAddr, input.uid, 0, 0, input.loginToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("首次加密 TCP 握手失败: %w", err)
	}
	defer closeFirst()

	if _, err := sidLogin(ctx, first, false); err != nil {
		return fmt.Errorf("首次登录失败: %w", err)
	}
	if err := sidRename(ctx, first); err != nil {
		return fmt.Errorf("改名 %s 失败: %w", sidUpdatedName, err)
	}
	if err := first.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("首次心跳失败: %w", err)
	}

	if err := sidVerifyAuthRejections(ctx, goodAddr, domain, input, creds); err != nil {
		return err
	}
	if err := sidVerifyWrongServer(ctx, wrongAddr, wrongObs, domain, input, creds); err != nil {
		return err
	}

	// Original valid connection must remain unaffected after all rejections.
	if err := first.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("错票与错服拒绝后原连接心跳失败: %w", err)
	}
	if got := len(goodObs.snapshots()); got != 1 {
		return fmt.Errorf("负例探测期间不应新增目标服玩家流，实际 %d 条", got)
	}

	closeFirst()
	if err := goodObs.waitClosed(ctx, 0); err != nil {
		return err
	}

	second, closeSecond, err := dialRoomClientWithSID(ctx, goodAddr, input.uid, domain.id, 0, input.reissuedToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("重取票 CS=%d 加密 TCP 重连握手失败: %w", domain.id, err)
	}
	defer closeSecond()

	reloaded, err := sidLogin(ctx, second, true)
	if err != nil {
		return fmt.Errorf("重取票重连登录失败: %w", err)
	}
	if got := reloaded.GetBasic().GetName(); got != sidUpdatedName {
		return fmt.Errorf("重连重读昵称应为 %s，实际为 %q", sidUpdatedName, got)
	}
	if err := second.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("重连后心跳失败: %w", err)
	}
	closeSecond()
	if err := goodObs.waitClosed(ctx, 1); err != nil {
		return err
	}

	return sidCheckGoodObserver(goodObs, domain.id, input)
}

func sidVerifyAuthRejections(
	ctx context.Context,
	goodAddr string,
	domain sidDomain,
	input *sidInput,
	creds *sidCredentials,
) error {
	tampered, err := sidTamperTicket(input.loginToken)
	if err != nil {
		return err
	}
	if err := sidExpectAuthRejected(ctx, goodAddr, input.uid, 0, tampered, creds, "篡改票据"); err != nil {
		return err
	}

	wrongSID := sidAlternateID(domain.id)
	if err := sidExpectAuthRejected(ctx, goodAddr, input.uid, wrongSID, input.loginToken, creds, "错客户端 SID"); err != nil {
		return err
	}

	wrongTicket, err := creds.issueTicket(input.uid, wrongSID, input.color)
	if err != nil {
		return err
	}
	if err := sidExpectAuthRejected(ctx, goodAddr, input.uid, 0, wrongTicket, creds, "错服票据 CS=0"); err != nil {
		return err
	}
	if err := sidExpectAuthRejected(ctx, goodAddr, input.uid, wrongSID, wrongTicket, creds, "错服票据 CS=错服"); err != nil {
		return err
	}

	zeroTicket, err := creds.issueTicket(input.uid, 0, input.color)
	if err != nil {
		return err
	}
	if domain.explicit || domain.id != sidDefaultID {
		if err := sidExpectAuthRejected(ctx, goodAddr, input.uid, 0, zeroTicket, creds, "旧零票 CS=0"); err != nil {
			return err
		}
		if err := sidExpectAuthRejected(ctx, goodAddr, input.uid, domain.id, zeroTicket, creds, "旧零票 CS=本服"); err != nil {
			return err
		}
	} else {
		if err := sidExpectAuthRejected(ctx, goodAddr, input.uid, wrongSID, zeroTicket, creds, "旧零票错客户端 SID"); err != nil {
			return err
		}
	}
	return nil
}

func sidExpectAuthRejected(
	ctx context.Context,
	addr string,
	uid, csSID int64,
	ticket string,
	creds *sidCredentials,
	label string,
) error {
	dialCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, cleanup, err := dialRoomClientWithSID(dialCtx, addr, uid, csSID, 0, ticket, creds.clientKey, creds.serverKey)
	if err == nil {
		cleanup()
		return fmt.Errorf("%s 预期握手被拒绝，实际成功", label)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s 握手检验被取消: %w", label, ctx.Err())
	}
	return nil
}

func sidVerifyWrongServer(
	ctx context.Context,
	wrongAddr string,
	wrongObs *sidObservedPlayer,
	domain sidDomain,
	input *sidInput,
	creds *sidCredentials,
) error {
	wrongCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	wrongClient, closeWrong, err := dialRoomClientWithSID(wrongCtx, wrongAddr, input.uid, 0, 0, input.loginToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("错服网关合法正票握手失败: %w", err)
	}
	defer closeWrong()

	if _, loginErr := sidLogin(wrongCtx, wrongClient, false); loginErr == nil {
		return errors.New("错服 Player 预期拒绝登录，实际成功")
	}
	closeWrong()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	records := wrongObs.snapshots()
	if len(records) == 0 {
		return errors.New("错服未观测到下游 Tunnel 绑定尝试")
	}
	wantSID := strconv.FormatInt(domain.id, 10)
	wantUID := strconv.FormatInt(input.uid, 10)
	rejectedCount := 0
	for i, rec := range records {
		if rec.sid != wantSID || rec.uid != wantUID || rec.color != input.color {
			return fmt.Errorf("错服第 %d 条下游流元数据不符: sid=%q uid=%q color=%q", i+1, rec.sid, rec.uid, rec.color)
		}
		if rec.bindAccepted || rec.businessSent != 0 {
			return fmt.Errorf("错服第 %d 条下游流不应接受绑定或接收业务命令", i+1)
		}
		if rec.bindSent && rec.bindRejected && rec.bindErrCode == codes.PermissionDenied && rec.bindErrMsg == sidWrongServerRejectReason {
			rejectedCount++
		}
	}
	if rejectedCount == 0 {
		return errors.New("错服未证明下游显式拒绝非法服身份绑定")
	}
	return nil
}

func sidCheckGoodObserver(goodObs *sidObservedPlayer, wantSID int64, input *sidInput) error {
	records := goodObs.snapshots()
	if len(records) != 2 {
		return fmt.Errorf("目标服预期 2 次独立流激活，实际 %d 次", len(records))
	}
	sidStr := strconv.FormatInt(wantSID, 10)
	uidStr := strconv.FormatInt(input.uid, 10)
	for i, rec := range records {
		if rec.sid != sidStr || rec.uid != uidStr || rec.color != input.color {
			return fmt.Errorf("目标服第 %d 次激活元数据不符: sid=%q uid=%q color=%q", i+1, rec.sid, rec.uid, rec.color)
		}
		if !rec.bindSent || !rec.bindAccepted || rec.bindRejected {
			return fmt.Errorf("目标服第 %d 次激活绑定状态异常", i+1)
		}
		if rec.businessSent == 0 {
			return fmt.Errorf("目标服第 %d 次激活未发送业务命令", i+1)
		}
	}
	if records[0].session == "" || records[1].session == "" || records[0].session == records[1].session {
		return errors.New("目标服两次激活必须使用独立会话")
	}
	if records[0].activationID != "" && records[1].activationID != "" && records[0].activationID == records[1].activationID {
		return errors.New("目标服两次激活返回了相同 activation_id")
	}
	return nil
}

func sidLogin(ctx context.Context, c *roomClient, reconnect bool) (*msg.UserProto, error) {
	var reply msg.SCLogin
	before := time.Now().Unix()
	if err := c.playerCall(ctx, mod.ModuleID_User, int32(seq.UserSeq_Login), &msg.CSLogin{Reconnect: reconnect}, &reply); err != nil {
		return nil, err
	}
	if reply.Code != msg.SCLogin_Succeeded {
		return nil, fmt.Errorf("玩家 Login 失败，返回 %s", reply.Code)
	}
	if err := checkSeconds("Login", reply.ServerTime, before, time.Now().Unix()); err != nil {
		return nil, err
	}
	expected, err := xid.EncodeID(c.uid)
	if err != nil {
		return nil, err
	}
	if reply.User.GetBasic().GetId() != expected {
		return nil, fmt.Errorf("玩家 %d Login 身份不符", c.uid)
	}
	c.playerPushLimit = maxPlayerPushes
	return reply.User, nil
}

func sidRename(ctx context.Context, c *roomClient) error {
	var reply msg.SCUpdateName
	if err := c.playerCall(ctx, mod.ModuleID_User, int32(seq.UserSeq_UpdateName), &msg.CSUpdateName{Name: sidUpdatedName}, &reply); err != nil {
		return err
	}
	if reply.Code != msg.SCUpdateName_Succeeded || reply.IsIllegal {
		return fmt.Errorf("玩家 UpdateName 失败，返回 %s，非法昵称 %t", reply.Code, reply.IsIllegal)
	}
	return nil
}
