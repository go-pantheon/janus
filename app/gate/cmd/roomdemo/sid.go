package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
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
	"golang.org/x/sys/unix"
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
	sidPollSliceMS                   = 25
)

var (
	sidCommandTimeout = 18 * time.Second

	errSIDStdinTimeout        = errors.New("stdin 读取超时")
	errSIDStdinCanceled       = errors.New("stdin 读取已取消")
	errSIDStdinRead           = errors.New("stdin 读取失败")
	errSIDStdinInvalidFormat  = errors.New("stdin 格式非法")
	errSIDStdinDomainMismatch = errors.New("stdin 域不匹配")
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, sidCommandTimeout)
	defer cancel()
	input, err := sidParseInputContext(ctx, in, domain.id)
	if err != nil {
		return err
	}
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
	return sidParseInputContext(context.Background(), in, wantSID)
}

func sidParseInputContext(ctx context.Context, in io.Reader, wantSID int64) (*sidInput, error) {
	if wantSID <= 0 {
		return nil, errSIDStdinDomainMismatch
	}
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
	return sidParseInputBytes(raw, wantSID)
}

func sidContextReadErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errSIDStdinTimeout
	}
	return errSIDStdinCanceled
}

func sidReadInputContext(ctx context.Context, in io.Reader) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, sidContextReadErr(ctx)
	}
	if f, ok := in.(*os.File); ok {
		return sidReadFileContext(ctx, f)
	}
	return sidReadSync(ctx, in)
}

func sidReadFileContext(ctx context.Context, f *os.File) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, sidContextReadErr(ctx)
	}
	fi, err := f.Stat()
	if err != nil {
		return nil, errSIDStdinRead
	}
	if fi.Mode().IsRegular() || ctx.Done() == nil {
		return sidReadSync(ctx, f)
	}
	return sidReadPollFile(ctx, f)
}

func sidPollTimeoutMS(ctx context.Context) int {
	deadline, ok := ctx.Deadline()
	if !ok {
		return sidPollSliceMS
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return 0
	}
	ms := int(rem / time.Millisecond)
	if ms <= 0 {
		return 1
	}
	if ms > sidPollSliceMS {
		return sidPollSliceMS
	}
	return ms
}

func sidAppendInputChunk(out *bytes.Buffer, chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	if len(chunk) > sidMaxInputBytes-out.Len() {
		return errSIDStdinInvalidFormat
	}
	out.Write(chunk)
	return nil
}

func sidPollWaitReadable(ctx context.Context, fd int) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // fd range verified by caller
	for {
		if ctx.Err() != nil {
			return false, sidContextReadErr(ctx)
		}
		fds[0].Revents = 0
		n, err := unix.Poll(fds, sidPollTimeoutMS(ctx))
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return false, errSIDStdinRead
		}
		if n == 0 {
			continue
		}
		revents := fds[0].Revents
		if revents&unix.POLLNVAL != 0 {
			return false, errSIDStdinRead
		}
		if revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0 {
			return true, nil
		}
	}
}

func sidReadPollFD(ctx context.Context, fd int) ([]byte, error) {
	var out bytes.Buffer
	var chunk [4096]byte
	for {
		ready, err := sidPollWaitReadable(ctx, fd)
		if err != nil {
			return nil, err
		}
		if !ready {
			continue
		}
		nr, rErr := unix.Read(fd, chunk[:])
		if nr > 0 {
			if err := sidAppendInputChunk(&out, chunk[:nr]); err != nil {
				return nil, err
			}
			continue
		}
		if rErr == nil {
			return out.Bytes(), nil
		}
		if errors.Is(rErr, unix.EINTR) || errors.Is(rErr, unix.EAGAIN) || errors.Is(rErr, unix.EWOULDBLOCK) {
			continue
		}
		return nil, errSIDStdinRead
	}
}

func sidReadPollFile(ctx context.Context, f *os.File) ([]byte, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return nil, errSIDStdinRead
	}
	var (
		data  []byte
		readE error
	)
	if ctrlErr := rc.Control(func(rawFD uintptr) {
		if rawFD > math.MaxInt32 {
			readE = errSIDStdinRead
			return
		}
		data, readE = sidReadPollFD(ctx, int(rawFD))
	}); ctrlErr != nil {
		return nil, errSIDStdinRead
	}
	if readE != nil {
		return nil, readE
	}
	return data, nil
}

func sidReadSync(ctx context.Context, r io.Reader) ([]byte, error) {
	var out bytes.Buffer
	var chunk [4096]byte
	zeroReads := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, sidContextReadErr(ctx)
		}
		n, err := r.Read(chunk[:])
		if n > 0 {
			zeroReads = 0
			remaining := sidMaxInputBytes + 1 - out.Len()
			if n > remaining {
				return nil, errSIDStdinInvalidFormat
			}
			out.Write(chunk[:n])
			if out.Len() > sidMaxInputBytes {
				return nil, errSIDStdinInvalidFormat
			}
		} else if err == nil {
			zeroReads++
			if zeroReads > 100 {
				return nil, errSIDStdinRead
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out.Bytes(), nil
			}
			if ctx.Err() != nil {
				return nil, sidContextReadErr(ctx)
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return nil, errSIDStdinTimeout
			}
			return nil, errSIDStdinRead
		}
	}
}

func sidParseInputBytes(raw []byte, wantSID int64) (*sidInput, error) {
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
	split := bytes.IndexByte(body, '\n')
	if split < 0 || bytes.IndexByte(body[split+1:], '\n') >= 0 {
		return nil, errSIDStdinInvalidFormat
	}
	keyLine := string(body[:split])
	if !sidValidLowerHexKey(keyLine) {
		return nil, errSIDStdinInvalidFormat
	}
	jsonLine := body[split+1:]
	parsed, err := sidParseJSONLine(jsonLine)
	if err != nil {
		return nil, err
	}
	parsed.aesKey = keyLine
	if parsed.uid != sidExpectedUID || parsed.color != sidExpectedColor || parsed.sid != wantSID {
		return nil, errSIDStdinDomainMismatch
	}
	if !sidValidTokenString(parsed.loginToken) || !sidValidTokenString(parsed.reissuedToken) || parsed.reissuedToken == parsed.loginToken {
		return nil, errSIDStdinInvalidFormat
	}
	return parsed, nil
}

func sidParseJSONLine(line []byte) (*sidInput, error) {
	if len(line) == 0 || !json.Valid(line) {
		return nil, errSIDStdinInvalidFormat
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errSIDStdinInvalidFormat
	}
	out := new(sidInput)
	seen := make(map[string]struct{}, 5)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errSIDStdinInvalidFormat
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errSIDStdinInvalidFormat
		}
		if _, dup := seen[key]; dup {
			return nil, errSIDStdinInvalidFormat
		}
		seen[key] = struct{}{}
		if err := sidDecodeJSONField(dec, key, out); err != nil {
			return nil, err
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errSIDStdinInvalidFormat
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errSIDStdinInvalidFormat
	}
	if len(seen) != 5 {
		return nil, errSIDStdinInvalidFormat
	}
	return out, nil
}

func sidDecodeJSONField(dec *json.Decoder, key string, out *sidInput) error {
	switch key {
	case "uid":
		v, err := sidDecodePositiveInt64(dec)
		if err != nil {
			return err
		}
		out.uid = v
	case "sid":
		v, err := sidDecodePositiveInt64(dec)
		if err != nil {
			return err
		}
		out.sid = v
	case "color":
		v, err := sidDecodeStringField(dec)
		if err != nil {
			return err
		}
		out.color = v
	case "login_token":
		v, err := sidDecodeStringField(dec)
		if err != nil {
			return err
		}
		out.loginToken = v
	case "reissued_token":
		v, err := sidDecodeStringField(dec)
		if err != nil {
			return err
		}
		out.reissuedToken = v
	default:
		return errSIDStdinInvalidFormat
	}
	return nil
}

func sidDecodePositiveInt64(dec *json.Decoder) (int64, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, errSIDStdinInvalidFormat
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, errSIDStdinInvalidFormat
	}
	v, err := sidParseCanonicalPositiveInt64(num.String())
	if err != nil {
		return 0, errSIDStdinInvalidFormat
	}
	return v, nil
}

func sidDecodeStringField(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", errSIDStdinInvalidFormat
	}
	s, ok := tok.(string)
	if !ok {
		return "", errSIDStdinInvalidFormat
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

type sidAuthRejectKind uint8

const (
	sidAuthRejectNone sidAuthRejectKind = iota
	sidAuthRejectAccepted
	sidAuthRejectTokenDecrypt
	sidAuthRejectTokenSIDMismatch
	sidAuthRejectClientSIDMismatch
	sidAuthRejectLegacyZeroSID
	sidAuthRejectLegacyClientSIDMismatch
	sidAuthRejectOther
)

func (k sidAuthRejectKind) String() string {
	switch k {
	case sidAuthRejectNone:
		return "none"
	case sidAuthRejectAccepted:
		return "accepted"
	case sidAuthRejectTokenDecrypt:
		return "token_decrypt_failed"
	case sidAuthRejectTokenSIDMismatch:
		return "token_sid_mismatch"
	case sidAuthRejectClientSIDMismatch:
		return "client_sid_mismatch"
	case sidAuthRejectLegacyZeroSID:
		return "legacy_zero_sid_forbidden"
	case sidAuthRejectLegacyClientSIDMismatch:
		return "legacy_client_sid_mismatch"
	default:
		return "other"
	}
}

func classifySIDAuthError(err error) sidAuthRejectKind {
	if err == nil {
		return sidAuthRejectAccepted
	}
	errMsg := err.Error()
	switch {
	case strings.Contains(errMsg, "token decrypt failed"):
		return sidAuthRejectTokenDecrypt
	case errMsg == "[net.auth] token server id does not match gateway domain":
		return sidAuthRejectTokenSIDMismatch
	case errMsg == "[net.auth] client server id does not match token server id":
		return sidAuthRejectClientSIDMismatch
	case errMsg == "[net.auth] legacy zero server id ticket is forbidden":
		return sidAuthRejectLegacyZeroSID
	case errMsg == "[net.auth] client server id does not match legacy default server":
		return sidAuthRejectLegacyClientSIDMismatch
	default:
		return sidAuthRejectOther
	}
}

type sidAuthProbeResult struct {
	matched bool
	count   int
	kind    sidAuthRejectKind
}

// sidAuthObserver records only the matched flag, hit count, and classified enum
// for the currently armed serial handshake probe using an ephemeral frame digest.
// It never stores tickets, keys, raw packets, or raw errors.
type sidAuthObserver struct {
	mu         sync.Mutex
	armed      bool
	wantDigest [32]byte
	matched    bool
	count      int
	kind       sidAuthRejectKind
}

func (o *sidAuthObserver) arm(digest [32]byte) error {
	if o == nil {
		return errors.New("未配置鉴权旁观器")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.armed {
		return errors.New("鉴权旁观器已存在未结束的串行探针")
	}
	o.armed = true
	o.wantDigest = digest
	o.matched = false
	o.count = 0
	o.kind = sidAuthRejectNone
	return nil
}

func (o *sidAuthObserver) observe(in xnet.Pack, err error) {
	if o == nil {
		return
	}
	digest := sha256.Sum256(in)
	kind := classifySIDAuthError(err)
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.armed || digest != o.wantDigest {
		return
	}
	o.matched = true
	o.count++
	o.kind = kind
}

func (o *sidAuthObserver) finish(digest [32]byte) sidAuthProbeResult {
	if o == nil {
		return sidAuthProbeResult{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.armed || o.wantDigest != digest {
		return sidAuthProbeResult{}
	}
	res := sidAuthProbeResult{
		matched: o.matched,
		count:   o.count,
		kind:    o.kind,
	}
	o.armed = false
	o.wantDigest = [32]byte{}
	o.matched = false
	o.count = 0
	o.kind = sidAuthRejectNone
	return res
}

func sidStartGateway(
	ctx context.Context,
	domain sidDomain,
	players playerv1.TunnelServiceClient,
	g *admission.Gate,
	authObserver *sidAuthObserver,
) (*tcp.Server, string, error) {
	if domain.explicit {
		return startGatewayForDomainWithAuthObserver(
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
			authObserver,
		)
	}
	if domain.id != sidDefaultID {
		return nil, "", fmt.Errorf("未显式配置 %s 时仅允许默认域 %d，收到 %d", sidEnvName, sidDefaultID, domain.id)
	}
	return startEnvGatewayWithAuthObserver(
		ctx,
		nil,
		players,
		new(offlineDirectory),
		g,
		false,
		slog.New(slog.DiscardHandler),
		sidExpectedColor,
		uint32(sidExpectedZone),
		domain.id,
		authObserver,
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

func sidDialDiscovery(svc staticService, targetSID int64) (registry.Discovery, error) {
	if targetSID <= 0 || targetSID == sidDefaultID {
		return svc, nil
	}
	return newMultiSIDPlayerDiscovery([]multiSIDNode{{
		service: playerService,
		addr:    svc.addr,
		boot:    svc.boot,
		sid:     targetSID,
	}})
}

func sidDialPlayer(ctx context.Context, svc staticService, g *admission.Gate, label string) (*grpc.ClientConn, *sidObservedPlayer, error) {
	targetSID := sidDefaultID
	if domain, err := sidParseServerID(); err == nil {
		targetSID = domain.id
	}
	return sidDialPlayerForSID(ctx, svc, targetSID, g, label)
}

func sidDialPlayerForSID(ctx context.Context, svc staticService, targetSID int64, g *admission.Gate, label string) (*grpc.ClientConn, *sidObservedPlayer, error) {
	disc, err := sidDialDiscovery(svc, targetSID)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	conn, err := routing.Dial(disc, playerService, 0, g, grpc.WithNoProxy())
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

	goodCC, goodObs, err := sidDialPlayerForSID(ctx, good, domain.id, goodGate, "目标 Player")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, goodCC.Close()) }()

	wrongCC, wrongObs, err := sidDialPlayerForSID(ctx, wrong, domain.id, wrongGate, "错服 Player")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, wrongCC.Close()) }()

	goodAuthObs := new(sidAuthObserver)
	goodSrv, goodAddr, err := sidStartGateway(ctx, domain, goodObs, goodGate, goodAuthObs)
	if err != nil {
		return err
	}
	goodStopped := false
	defer func() {
		if !goodStopped {
			err = errors.Join(err, sidStopGateway(goodSrv))
		}
	}()

	wrongAuthObs := new(sidAuthObserver)
	wrongSrv, wrongAddr, err := sidStartGateway(ctx, domain, wrongObs, wrongGate, wrongAuthObs)
	if err != nil {
		return err
	}
	wrongStopped := false
	defer func() {
		if !wrongStopped {
			err = errors.Join(err, sidStopGateway(wrongSrv))
		}
	}()

	if err := sidVerifyScenario(ctx, goodAddr, wrongAddr, goodAuthObs, goodObs, wrongObs, domain, input, creds); err != nil {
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
	goodAuthObs *sidAuthObserver,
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

	if err := sidVerifyAuthRejections(ctx, goodAddr, goodAuthObs, domain, input, creds); err != nil {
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
	authObs *sidAuthObserver,
	domain sidDomain,
	input *sidInput,
	creds *sidCredentials,
) error {
	tampered, err := sidTamperTicket(input.loginToken)
	if err != nil {
		return err
	}
	if err := sidExpectAuthRejected(ctx, goodAddr, authObs, input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "篡改票据"); err != nil {
		return err
	}

	wrongSID := sidAlternateID(domain.id)
	if err := sidExpectAuthRejected(ctx, goodAddr, authObs, input.uid, wrongSID, input.loginToken, creds, sidAuthRejectClientSIDMismatch, "错客户端 SID"); err != nil {
		return err
	}

	wrongTicket, err := creds.issueTicket(input.uid, wrongSID, input.color)
	if err != nil {
		return err
	}
	if err := sidExpectAuthRejected(ctx, goodAddr, authObs, input.uid, 0, wrongTicket, creds, sidAuthRejectTokenSIDMismatch, "错服票据 CS=0"); err != nil {
		return err
	}
	if err := sidExpectAuthRejected(ctx, goodAddr, authObs, input.uid, wrongSID, wrongTicket, creds, sidAuthRejectTokenSIDMismatch, "错服票据 CS=错服"); err != nil {
		return err
	}

	zeroTicket, err := creds.issueTicket(input.uid, 0, input.color)
	if err != nil {
		return err
	}
	if domain.explicit || domain.id != sidDefaultID {
		if err := sidExpectAuthRejected(ctx, goodAddr, authObs, input.uid, 0, zeroTicket, creds, sidAuthRejectLegacyZeroSID, "旧零票 CS=0"); err != nil {
			return err
		}
		if err := sidExpectAuthRejected(ctx, goodAddr, authObs, input.uid, domain.id, zeroTicket, creds, sidAuthRejectLegacyZeroSID, "旧零票 CS=本服"); err != nil {
			return err
		}
	} else {
		if err := sidExpectAuthRejected(ctx, goodAddr, authObs, input.uid, wrongSID, zeroTicket, creds, sidAuthRejectLegacyClientSIDMismatch, "旧零票错客户端 SID"); err != nil {
			return err
		}
	}
	return nil
}

func sidExpectAuthRejected(
	ctx context.Context,
	addr string,
	authObs *sidAuthObserver,
	uid, csSID int64,
	ticket string,
	creds *sidCredentials,
	wantKind sidAuthRejectKind,
	label string,
) error {
	return sidExpectAuthRejectedWithTimeout(ctx, addr, authObs, uid, csSID, ticket, creds, wantKind, label, 3*time.Second)
}

func sidExpectAuthRejectedWithTimeout(
	ctx context.Context,
	addr string,
	authObs *sidAuthObserver,
	uid, csSID int64,
	ticket string,
	creds *sidCredentials,
	wantKind sidAuthRejectKind,
	label string,
	timeout time.Duration,
) error {
	if authObs == nil {
		return fmt.Errorf("%s 缺少网关鉴权旁观器", label)
	}
	if wantKind == sidAuthRejectNone || wantKind == sidAuthRejectAccepted || wantKind == sidAuthRejectOther {
		return fmt.Errorf("%s 预期拒绝类别无效: %s", label, wantKind)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s 握手检验被取消: %w", label, err)
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		armed       bool
		probeDigest [32]byte
	)
	defer func() {
		if armed {
			_ = authObs.finish(probeDigest)
		}
	}()

	_, cleanup, err := dialRoomClientWithSIDHook(dialCtx, addr, uid, csSID, 0, ticket, creds.clientKey, creds.serverKey, func(wire []byte) error {
		digest := sha256.Sum256(wire)
		if armErr := authObs.arm(digest); armErr != nil {
			return armErr
		}
		probeDigest = digest
		armed = true
		return nil
	})
	if err == nil {
		cleanup()
		return fmt.Errorf("%s 预期握手被拒绝，实际成功", label)
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s 握手检验被取消: %w", label, ctx.Err())
	}
	if dialCtx.Err() != nil {
		return fmt.Errorf("%s 握手超时或被取消: %w", label, dialCtx.Err())
	}
	if !armed {
		return fmt.Errorf("%s 未进入正式鉴权阶段（拨号或初始化失败）: %w", label, err)
	}
	res := authObs.finish(probeDigest)
	armed = false
	if !res.matched {
		return fmt.Errorf("%s 未观测到匹配的正式 Auth 拒绝（客户端错误=%w）", label, err)
	}
	if res.count != 1 {
		return fmt.Errorf("%s 观测到异常次数 %d 次正式 Auth 判定", label, res.count)
	}
	if res.kind == sidAuthRejectAccepted {
		return fmt.Errorf("%s 正式 Auth 已放行，不允许将客户端后续失败视为错票拒绝", label)
	}
	if res.kind != wantKind {
		return fmt.Errorf("%s 正式 Auth 拒绝类别不符: 期望 %s，实际 %s", label, wantKind, res.kind)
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
