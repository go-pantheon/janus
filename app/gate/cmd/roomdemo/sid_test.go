package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var sidTestHexKey = strings.Repeat("01ab", 8)

func sidTestCreds(t *testing.T) *sidCredentials {
	t.Helper()
	base, err := testCredentials()
	require.NoError(t, err)
	return &sidCredentials{
		clientKey: base.clientKey,
		serverKey: base.serverKey,
		cipher:    base.cipher,
	}
}

func TestSIDCLIArgs(t *testing.T) {
	t.Parallel()

	require.NoError(t, run([]string{"--help"}))

	validBase := []string{
		"--sid",
		"--addr", "127.0.0.1:10001",
		"--boot", "player-7",
		"--wrong-addr", "127.0.0.1:10002",
		"--wrong-boot", "player-1",
	}

	for _, mix := range [][]string{
		{"--room", "72"},
		{"--resume"},
		{"--player-journey"},
		{"--downlink"},
		{"--guild", "setup"},
		{"--guild-health"},
		{"--client-frames"},
		{"--room-addr", "127.0.0.1:10003"},
		{"--room-boot", "room-1"},
	} {
		args := append(append([]string(nil), validBase...), mix...)
		require.Error(t, run(args), "mix=%v", mix)
	}

	require.ErrorContains(t, run(append(append([]string(nil), validBase...), "extra")), "用法")
	require.ErrorContains(t, run(append(append([]string(nil), validBase...), "--unknown-flag")), "unknown-flag")

	// Missing or invalid endpoints/boots.
	require.ErrorContains(t, run([]string{"--sid", "--boot", "p7", "--wrong-addr", "127.0.0.1:2", "--wrong-boot", "p1"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--sid", "--addr", "192.0.2.1:1", "--boot", "p7", "--wrong-addr", "127.0.0.1:2", "--wrong-boot", "p1"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--sid", "--addr", "127.0.0.1:1", "--wrong-addr", "127.0.0.1:2", "--wrong-boot", "p1"}), "boot")
	require.ErrorContains(t, run([]string{"--sid", "--addr", "127.0.0.1:1", "--boot", "p7", "--wrong-addr", "192.0.2.2:2", "--wrong-boot", "p1"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--sid", "--addr", "127.0.0.1:1", "--boot", "p7", "--wrong-addr", "127.0.0.1:2"}), "boot")
	require.ErrorContains(t, run([]string{"--sid", "--addr", "127.0.0.1:1", "--boot", "p7", "--wrong-addr", "127.0.0.1:1", "--wrong-boot", "p1"}), "不能相同")
	require.ErrorContains(t, run([]string{"--sid", "--addr", "127.0.0.1:1", "--boot", "same", "--wrong-addr", "127.0.0.1:2", "--wrong-boot", "same"}), "不能相同")

	// --wrong-addr / --wrong-boot / --sid=false rejected outside --sid.
	require.ErrorContains(t, run([]string{"--wrong-addr", "127.0.0.1:2", "--wrong-boot", "p1", "--addr", "127.0.0.1:1", "--boot", "p7"}), "仅用于 --sid")
	require.ErrorContains(t, run([]string{"--sid=false", "--addr", "127.0.0.1:1", "--boot", "p7"}), "--sid")
}

func TestSIDParseServerID(t *testing.T) {
	t.Setenv(sidEnvName, "7")
	dom, err := sidParseServerID()
	require.NoError(t, err)
	require.Equal(t, sidDomain{id: 7, explicit: true}, dom)

	t.Setenv(sidEnvName, "1")
	dom, err = sidParseServerID()
	require.NoError(t, err)
	require.Equal(t, sidDomain{id: 1, explicit: true}, dom)

	t.Setenv(sidEnvName, strconv.FormatInt(math.MaxInt64, 10))
	dom, err = sidParseServerID()
	require.NoError(t, err)
	require.Equal(t, sidDomain{id: math.MaxInt64, explicit: true}, dom)

	t.Setenv(sidEnvName, "1")
	require.NoError(t, os.Unsetenv(sidEnvName))
	dom, err = sidParseServerID()
	require.NoError(t, err)
	require.Equal(t, sidDomain{id: 1, explicit: false}, dom)

	for _, bad := range []string{"", "0", "-1", "+1", "01", "07", " 7", "7 ", "7\n", "9223372036854775808", "secret-invalid-sid"} {
		t.Setenv(sidEnvName, bad)
		_, err := sidParseServerID()
		require.Error(t, err, "bad=%q", bad)
		require.NotContains(t, err.Error(), "secret-invalid-sid")
	}
}

func TestSIDParseInput(t *testing.T) {
	t.Parallel()

	uid, err := xid.BuildUID(17, 1)
	require.NoError(t, err)
	require.Equal(t, sidExpectedUID, uid)

	const (
		loginTok    = "SECRET_LOGIN_TOKEN_VALUE"
		reissuedTok = "SECRET_REISSUED_TOKEN_VALUE"
	)
	validJSON := fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, reissuedTok)
	validStdin := sidTestHexKey + "\n" + validJSON + "\n"

	parsed, err := sidParseInput(strings.NewReader(validStdin), 7)
	require.NoError(t, err)
	require.Equal(t, sidTestHexKey, parsed.aesKey)
	require.Equal(t, sidExpectedUID, parsed.uid)
	require.Equal(t, "blue", parsed.color)
	require.Equal(t, int64(7), parsed.sid)
	require.Equal(t, loginTok, parsed.loginToken)
	require.Equal(t, reissuedTok, parsed.reissuedToken)

	// Any valid key order in JSON is accepted.
	reordered := fmt.Sprintf(`{"reissued_token":%q,"sid":7,"login_token":%q,"color":"blue","uid":%d}`, reissuedTok, loginTok, sidExpectedUID)
	parsed2, err := sidParseInput(strings.NewReader(sidTestHexKey+"\n"+reordered+"\n"), 7)
	require.NoError(t, err)
	require.Equal(t, parsed, parsed2)

	badCases := []struct {
		name    string
		input   string
		sid     int64
		wantErr error
		noEcho  string
	}{
		{"empty", "", 7, errSIDStdinInvalidFormat, ""},
		{"no_trailing_lf", sidTestHexKey + "\n" + validJSON, 7, errSIDStdinInvalidFormat, ""},
		{"crlf", sidTestHexKey + "\r\n" + validJSON + "\r\n", 7, errSIDStdinInvalidFormat, ""},
		{"single_line", sidTestHexKey + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"three_lines", sidTestHexKey + "\n" + validJSON + "\nextra\n", 7, errSIDStdinInvalidFormat, "extra"},
		{"uppercase_hex_key", strings.ToUpper(sidTestHexKey) + "\n" + validJSON + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"short_key", sidTestHexKey[:31] + "\n" + validJSON + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"long_key", sidTestHexKey + "0\n" + validJSON + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"non_hex_key", strings.Replace(sidTestHexKey, "b", "g", 1) + "\n" + validJSON + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"invalid_json", sidTestHexKey + "\n{bad}\n", 7, errSIDStdinInvalidFormat, "bad"},
		{"array_json", sidTestHexKey + "\n[]\n", 7, errSIDStdinInvalidFormat, ""},
		{"trailing_json", sidTestHexKey + "\n" + validJSON + "{}\n", 7, errSIDStdinInvalidFormat, ""},
		{"duplicate_field", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"uid":%d,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, sidExpectedUID, loginTok, reissuedTok) + "\n", 7, errSIDStdinInvalidFormat, "uid"},
		{"duplicate_sensitive_key", sidTestHexKey + "\n" + fmt.Sprintf(`{"SECRET_DUP_KEY":1,"SECRET_DUP_KEY":2,"uid":%d,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, reissuedTok) + "\n", 7, errSIDStdinInvalidFormat, "SECRET_DUP_KEY"},
		{"unknown_field", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q,"SECRET_UNKNOWN_KEY":1}`, sidExpectedUID, loginTok, reissuedTok) + "\n", 7, errSIDStdinInvalidFormat, "SECRET_UNKNOWN_KEY"},
		{"missing_reissued", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":%q}`, sidExpectedUID, loginTok) + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"wrong_uid", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":17,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q}`, loginTok, reissuedTok) + "\n", 7, errSIDStdinDomainMismatch, "17"},
		{"wrong_color", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"red","sid":7,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, reissuedTok) + "\n", 7, errSIDStdinDomainMismatch, "red"},
		{"sid_mismatch", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":987654321,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, reissuedTok) + "\n", 7, errSIDStdinDomainMismatch, "987654321"},
		{"float_sid", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7.0,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, reissuedTok) + "\n", 7, errSIDStdinInvalidFormat, "7.0"},
		{"zero_sid", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":0,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, reissuedTok) + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"empty_login_token", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":"","reissued_token":%q}`, sidExpectedUID, reissuedTok) + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"whitespace_token", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":"bad token","reissued_token":%q}`, sidExpectedUID, reissuedTok) + "\n", 7, errSIDStdinInvalidFormat, "bad token"},
		{"identical_tokens", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, loginTok) + "\n", 7, errSIDStdinInvalidFormat, ""},
		{"invalid_want_sid", validStdin, 0, errSIDStdinDomainMismatch, ""},
		{"oversized", sidTestHexKey + "\n" + strings.Repeat("a", sidMaxInputBytes) + "\n", 7, errSIDStdinInvalidFormat, ""},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := sidParseInput(strings.NewReader(tc.input), tc.sid)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantErr.Error(), err.Error())
			require.NotContains(t, err.Error(), sidTestHexKey)
			require.NotContains(t, err.Error(), loginTok)
			require.NotContains(t, err.Error(), reissuedTok)
			if tc.noEcho != "" {
				require.NotContains(t, err.Error(), tc.noEcho)
			}
		})
	}
}

type sidTestErrReader struct {
	err error
}

func (r sidTestErrReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestSIDStdinSafetyAndInterruptibility(t *testing.T) {
	t.Parallel()

	const (
		loginTok    = "SECRET_LOGIN_TOKEN_PIPE"
		reissuedTok = "SECRET_REISSUED_TOKEN_PIPE"
	)
	validJSON := fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, loginTok, reissuedTok)
	validStdin := sidTestHexKey + "\n" + validJSON + "\n"

	t.Run("underlying_read_error_converged", func(t *testing.T) {
		t.Parallel()
		_, err := sidParseInput(sidTestErrReader{err: errors.New("secret-io-path: permission denied")}, 7)
		require.ErrorIs(t, err, errSIDStdinRead)
		require.Equal(t, errSIDStdinRead.Error(), err.Error())
		require.NotContains(t, err.Error(), "secret-io-path")
		require.NotContains(t, err.Error(), "permission denied")
	})

	t.Run("regular_file_compat", func(t *testing.T) {
		t.Parallel()
		f, err := os.CreateTemp(t.TempDir(), "sid-stdin-*")
		require.NoError(t, err)
		defer func() { require.NoError(t, f.Close()) }()
		_, err = f.WriteString(validStdin)
		require.NoError(t, err)
		_, err = f.Seek(0, io.SeekStart)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		parsed, err := sidParseInputContext(ctx, f, 7)
		require.NoError(t, err)
		require.Equal(t, int64(7), parsed.sid)
		require.Equal(t, loginTok, parsed.loginToken)
	})

	t.Run("pre_canceled_ctx", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := sidParseInputContext(ctx, strings.NewReader(validStdin), 7)
		require.ErrorIs(t, err, errSIDStdinCanceled)
		require.Equal(t, errSIDStdinCanceled.Error(), err.Error())
	})

	t.Run("pipe_unclosed_writer_timeout_no_residual_reader", func(t *testing.T) {
		t.Parallel()
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			_ = pw.Close()
			_ = pr.Close()
		}()
		_, err = pw.WriteString(validStdin)
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()
		_, err = sidParseInputContext(ctx, pr, 7)
		require.ErrorIs(t, err, errSIDStdinTimeout)
		require.Equal(t, errSIDStdinTimeout.Error(), err.Error())

		// Verify no residual reader is still draining pr after timeout returns.
		const proof = "NO_RESIDUAL_READER_PROOF"
		_, err = pw.WriteString(proof)
		require.NoError(t, err)
		buf := make([]byte, len(proof))
		require.NoError(t, pr.SetReadDeadline(time.Now().Add(time.Second)))
		_, err = io.ReadFull(pr, buf)
		require.NoError(t, err)
		require.Equal(t, proof, string(buf))
	})

	t.Run("pipe_eof_and_cancel_no_residual_reader", func(t *testing.T) {
		t.Parallel()
		// Cancel mid-wait on an unclosed pipe must interrupt promptly without leaving a residual reader.
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			_ = pw.Close()
			_ = pr.Close()
		}()
		_, err = pw.WriteString(validStdin)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(60 * time.Millisecond)
			cancel()
		}()
		_, err = sidParseInputContext(ctx, pr, 7)
		require.ErrorIs(t, err, errSIDStdinCanceled)
		require.Equal(t, errSIDStdinCanceled.Error(), err.Error())

		const proof = "CANCEL_PROOF"
		_, err = pw.WriteString(proof)
		require.NoError(t, err)
		buf := make([]byte, len(proof))
		require.NoError(t, pr.SetReadDeadline(time.Now().Add(time.Second)))
		_, err = io.ReadFull(pr, buf)
		require.NoError(t, err)
		require.Equal(t, proof, string(buf))

		// Valid two lines + EOF through pipe poll path succeeds.
		pr2, pw2, err := os.Pipe()
		require.NoError(t, err)
		defer func() { _ = pr2.Close() }()
		_, err = pw2.WriteString(validStdin)
		require.NoError(t, err)
		require.NoError(t, pw2.Close())

		ctx2, cancel2 := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel2()
		parsed, err := sidParseInputContext(ctx2, pr2, 7)
		require.NoError(t, err)
		require.Equal(t, int64(7), parsed.sid)
		require.Equal(t, loginTok, parsed.loginToken)
	})
}

func TestSIDTamperTicket(t *testing.T) {
	t.Parallel()
	creds := sidTestCreds(t)
	tok, err := creds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	_, err = security.DecryptAccountToken(tok)
	require.NoError(t, err)

	tampered, err := sidTamperTicket(tok)
	require.NoError(t, err)
	require.NotEqual(t, tok, tampered)
	_, err = security.DecryptAccountToken(tampered)
	require.Error(t, err)

	_, err = sidTamperTicket("%%%SECRET_NOT_BASE64%%%")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "SECRET_NOT_BASE64")

	_, err = sidTamperTicket("")
	require.Error(t, err)
}

func TestSIDStartGatewayRejectsInvalidDomain(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	g, withdraw := probe.NewLoopbackGate("p7", "", time.Now().Add(5*time.Second))
	defer withdraw()
	_, _, err := sidStartGateway(ctx, sidDomain{id: 0, explicit: true}, nil, g, new(sidAuthObserver))
	require.Error(t, err)
	_, _, err = sidStartGateway(ctx, sidDomain{id: -1, explicit: true}, nil, g, new(sidAuthObserver))
	require.Error(t, err)
	_, _, err = sidStartGateway(ctx, sidDomain{id: 7, explicit: false}, nil, g, new(sidAuthObserver))
	require.Error(t, err)
}

// sidTestPlayerServer simulates a Roma Player gRPC Tunnel service for loopback tests.
type sidTestPlayerServer struct {
	playerv1.UnimplementedTunnelServiceServer
	wantSID          int64
	boot             string
	rejectCode       codes.Code
	rejectMsg        string
	acceptWrongSID   bool
	loseNameOnReload bool
	reuseActivation  bool

	mu          sync.Mutex
	activations int
	writes      int
	savedName   string
}

func (s *sidTestPlayerServer) snapshot() (activations, writes int, savedName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activations, s.writes, s.savedName
}

func (s *sidTestPlayerServer) Tunnel(stream playerv1.TunnelService_TunnelServer) error {
	md, _ := grpcmd.FromIncomingContext(stream.Context())
	gotSID := sidSingleMetadata(md, xcontext.CtxSID)

	req, err := stream.Recv()
	if err != nil {
		return err
	}
	if !req.GetEnvelope().GetBind() {
		return status.Error(codes.InvalidArgument, "missing bind")
	}

	if !s.acceptWrongSID && gotSID != strconv.FormatInt(s.wantSID, 10) {
		code := s.rejectCode
		if code == codes.OK {
			code = codes.PermissionDenied
		}
		rejectMsg := s.rejectMsg
		if rejectMsg == "" {
			rejectMsg = sidWrongServerRejectReason
		}
		return status.Error(code, rejectMsg)
	}

	s.mu.Lock()
	s.activations++
	actNum := s.activations
	s.mu.Unlock()

	actID := fmt.Sprintf("%s-act-%d", s.boot, actNum)
	if s.reuseActivation {
		actID = s.boot + "-act-static"
	}

	bindEnv := &bindingv1.Envelope{
		Bind:         true,
		Uid:          req.GetEnvelope().GetUid(),
		Session:      req.GetEnvelope().GetSession(),
		Epoch:        int64(actNum),
		BootId:       s.boot,
		ActivationId: actID,
	}
	if err := stream.Send(&playerv1.TunnelResponse{
		Mod: req.Mod, Seq: req.Seq, Obj: req.Obj, Envelope: bindEnv,
	}); err != nil {
		return err
	}

	for {
		in, err := stream.Recv()
		if err != nil {
			return err
		}
		data, err := s.handleCommand(in)
		if err != nil {
			return err
		}
		if err := stream.Send(&playerv1.TunnelResponse{
			Mod: in.Mod, Seq: in.Seq, Obj: in.Obj, Index: in.Index,
			Data: data,
			Envelope: &bindingv1.Envelope{
				Uid:          bindEnv.Uid,
				Session:      bindEnv.Session,
				Epoch:        bindEnv.Epoch,
				BootId:       bindEnv.BootId,
				ActivationId: bindEnv.ActivationId,
				CommandId:    in.GetEnvelope().GetCommandId(),
			},
		}); err != nil {
			return err
		}
	}
}

func (s *sidTestPlayerServer) handleCommand(in *playerv1.TunnelRequest) ([]byte, error) {
	switch {
	case in.Mod == int32(mod.ModuleID_User) && in.Seq == int32(seq.UserSeq_Login):
		var cs msg.CSLogin
		if err := proto.Unmarshal(in.Data, &cs); err != nil {
			return nil, err
		}
		encoded, err := xid.EncodeID(in.Obj)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		name := s.savedName
		if cs.Reconnect && s.loseNameOnReload {
			name = "LostName"
		}
		s.writes++
		s.mu.Unlock()
		return proto.Marshal(&msg.SCLogin{
			Code:       msg.SCLogin_Succeeded,
			ServerTime: time.Now().Unix(),
			User: &msg.UserProto{
				Basic: &msg.UserBasicProto{Id: encoded, Name: name},
				HeroList: &msg.UserHeroListProto{
					Heroes: map[int64]*msg.HeroProto{1: {Id: 1}},
				},
			},
		})
	case in.Mod == int32(mod.ModuleID_User) && in.Seq == int32(seq.UserSeq_UpdateName):
		var cs msg.CSUpdateName
		if err := proto.Unmarshal(in.Data, &cs); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.savedName = cs.Name
		s.writes++
		s.mu.Unlock()
		return proto.Marshal(&msg.SCUpdateName{Code: msg.SCUpdateName_Succeeded})
	case in.Mod == int32(mod.ModuleID_System) && in.Seq == int32(seq.SystemSeq_Heartbeat):
		return proto.Marshal(&msg.SCHeartbeat{Code: msg.SCHeartbeat_Succeeded, ServerTime: time.Now().Unix()})
	default:
		return nil, status.Errorf(codes.Unimplemented, "unexpected mod=%d seq=%d", in.Mod, in.Seq)
	}
}

func sidTestStartPlayerGRPC(t *testing.T, srv *sidTestPlayerServer) (staticService, func()) {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	playerv1.RegisterTunnelServiceServer(gs, srv)
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(gs, hs)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = gs.Serve(lis)
	}()
	return staticService{name: playerService, addr: lis.Addr().String(), boot: srv.boot}, func() {
		gs.Stop()
		_ = lis.Close()
		<-done
	}
}

func sidTestStartRealGateway(
	t *testing.T,
	ctx context.Context,
	domain sidDomain,
	players playerv1.TunnelServiceClient,
	g *admission.Gate,
) (string, *sidAuthObserver, func()) {
	t.Helper()
	authObs := new(sidAuthObserver)
	srv, addr, err := sidStartGateway(ctx, domain, players, g, authObs)
	require.NoError(t, err)
	return addr, authObs, func() {
		require.NoError(t, sidStopGateway(srv))
	}
}

func TestSIDFormalGatewayLoopback(t *testing.T) {
	t.Setenv(sidEnvName, "7")
	creds := sidTestCreds(t)
	domain, err := sidParseServerID()
	require.NoError(t, err)
	require.Equal(t, sidDomain{id: 7, explicit: true}, domain)

	loginTok, err := creds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	reissuedTok, err := creds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	input := &sidInput{
		aesKey:        sidTestHexKey,
		uid:           sidExpectedUID,
		color:         sidExpectedColor,
		sid:           7,
		loginToken:    loginTok,
		reissuedToken: reissuedTok,
	}

	goodBackend := &sidTestPlayerServer{wantSID: 7, boot: "player-sid7"}
	wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: "player-sid1"}
	goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
	defer stopGoodRPC()
	wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
	defer stopWrongRPC()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var out bytes.Buffer
	require.NoError(t, sidRunWithCredentials(ctx, domain, goodSvc, wrongSvc, input, creds, &out))
	require.Equal(t, "SID_OK 7\n", out.String())
	goodActs, _, goodName := goodBackend.snapshot()
	wrongActs, wrongWrites, _ := wrongBackend.snapshot()
	require.Equal(t, 2, goodActs)
	require.Equal(t, sidUpdatedName, goodName)
	require.Zero(t, wrongActs)
	require.Zero(t, wrongWrites)
}

func TestSIDScenarioFullEnforcementAndNegatives(t *testing.T) {
	t.Setenv(sidEnvName, "7")
	creds := sidTestCreds(t)
	domain := sidDomain{id: 7, explicit: true}

	loginTok, err := creds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	reissuedTok, err := creds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	input := &sidInput{
		aesKey:        sidTestHexKey,
		uid:           sidExpectedUID,
		color:         sidExpectedColor,
		sid:           7,
		loginToken:    loginTok,
		reissuedToken: reissuedTok,
	}

	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	t.Run("full_pass", func(t *testing.T) {
		t.Setenv(sidEnvName, "7")
		goodBackend := &sidTestPlayerServer{wantSID: 7, boot: "p7-full"}
		wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: "p1-full"}
		goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
		defer stopGoodRPC()
		wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
		defer stopWrongRPC()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		goodGate, withdrawGood := probe.NewLoopbackGate(goodSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawGood()
		wrongGate, withdrawWrong := probe.NewLoopbackGate(wrongSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawWrong()

		goodCC, goodObs, err := sidDialPlayer(ctx, goodSvc, goodGate, "good")
		require.NoError(t, err)
		defer func() { require.NoError(t, goodCC.Close()) }()
		wrongCC, wrongObs, err := sidDialPlayer(ctx, wrongSvc, wrongGate, "wrong")
		require.NoError(t, err)
		defer func() { require.NoError(t, wrongCC.Close()) }()

		goodAddr, goodAuthObs, stopGoodGW := sidTestStartRealGateway(t, ctx, domain, goodObs, goodGate)
		defer stopGoodGW()
		wrongAddr, _, stopWrongGW := sidTestStartRealGateway(t, ctx, domain, wrongObs, wrongGate)
		defer stopWrongGW()

		require.NoError(t, sidVerifyScenario(ctx, goodAddr, wrongAddr, goodAuthObs, goodObs, wrongObs, domain, input, creds))
		goodActs, _, goodName := goodBackend.snapshot()
		wrongActs, wrongWrites, _ := wrongBackend.snapshot()
		require.Equal(t, 2, goodActs)
		require.Equal(t, sidUpdatedName, goodName)
		require.Zero(t, wrongActs)
		require.Zero(t, wrongWrites)
	})

	t.Run("wrong_server_accepts_fails", func(t *testing.T) {
		t.Setenv(sidEnvName, "7")
		wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: "p1-accept", acceptWrongSID: true}
		wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
		defer stopWrongRPC()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		wrongGate, withdrawWrong := probe.NewLoopbackGate(wrongSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawWrong()
		wrongCC, wrongObs, err := sidDialPlayer(ctx, wrongSvc, wrongGate, "wrong")
		require.NoError(t, err)
		defer func() { require.NoError(t, wrongCC.Close()) }()

		wrongAddr, _, stopWrongGW := sidTestStartRealGateway(t, ctx, domain, wrongObs, wrongGate)
		defer stopWrongGW()

		require.ErrorContains(t, sidVerifyWrongServer(ctx, wrongAddr, wrongObs, domain, input, creds), "预期拒绝登录")
	})

	t.Run("wrong_server_unavailable_not_proof", func(t *testing.T) {
		t.Setenv(sidEnvName, "7")
		wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: "p1-unavail", rejectCode: codes.Unavailable}
		wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
		defer stopWrongRPC()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		wrongGate, withdrawWrong := probe.NewLoopbackGate(wrongSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawWrong()
		wrongCC, wrongObs, err := sidDialPlayer(ctx, wrongSvc, wrongGate, "wrong")
		require.NoError(t, err)
		defer func() { require.NoError(t, wrongCC.Close()) }()

		wrongAddr, _, stopWrongGW := sidTestStartRealGateway(t, ctx, domain, wrongObs, wrongGate)
		defer stopWrongGW()

		require.ErrorContains(t, sidVerifyWrongServer(ctx, wrongAddr, wrongObs, domain, input, creds), "未证明下游显式拒绝")
	})

	for _, tc := range []struct {
		name      string
		boot      string
		code      codes.Code
		rejectMsg string
	}{
		{name: "wrong_server_other_permission_denied_not_proof", boot: "p1-perm-other", code: codes.PermissionDenied, rejectMsg: "player banned"},
		{name: "wrong_server_gate_identity_reason_not_proof", boot: "p1-gate-id", code: codes.PermissionDenied, rejectMsg: "invalid player gate identity"},
		{name: "wrong_server_failed_precondition_not_proof", boot: "p1-precond", code: codes.FailedPrecondition, rejectMsg: sidWrongServerRejectReason},
		{name: "wrong_server_invalid_argument_not_proof", boot: "p1-invarg", code: codes.InvalidArgument, rejectMsg: sidWrongServerRejectReason},
		{name: "wrong_server_unauthenticated_not_proof", boot: "p1-unauth", code: codes.Unauthenticated, rejectMsg: sidWrongServerRejectReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(sidEnvName, "7")
			wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: tc.boot, rejectCode: tc.code, rejectMsg: tc.rejectMsg}
			wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
			defer stopWrongRPC()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			wrongGate, withdrawWrong := probe.NewLoopbackGate(wrongSvc.boot, "", time.Now().Add(10*time.Second))
			defer withdrawWrong()
			wrongCC, wrongObs, err := sidDialPlayer(ctx, wrongSvc, wrongGate, "wrong")
			require.NoError(t, err)
			defer func() { require.NoError(t, wrongCC.Close()) }()

			wrongAddr, _, stopWrongGW := sidTestStartRealGateway(t, ctx, domain, wrongObs, wrongGate)
			defer stopWrongGW()

			require.ErrorContains(t, sidVerifyWrongServer(ctx, wrongAddr, wrongObs, domain, input, creds), "未证明下游显式拒绝")
		})
	}

	t.Run("reload_lost_name_fails", func(t *testing.T) {
		t.Setenv(sidEnvName, "7")
		goodBackend := &sidTestPlayerServer{wantSID: 7, boot: "p7-lost", loseNameOnReload: true}
		wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: "p1-lost"}
		goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
		defer stopGoodRPC()
		wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
		defer stopWrongRPC()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		goodGate, withdrawGood := probe.NewLoopbackGate(goodSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawGood()
		wrongGate, withdrawWrong := probe.NewLoopbackGate(wrongSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawWrong()

		goodCC, goodObs, err := sidDialPlayer(ctx, goodSvc, goodGate, "good")
		require.NoError(t, err)
		defer func() { require.NoError(t, goodCC.Close()) }()
		wrongCC, wrongObs, err := sidDialPlayer(ctx, wrongSvc, wrongGate, "wrong")
		require.NoError(t, err)
		defer func() { require.NoError(t, wrongCC.Close()) }()

		goodAddr, goodAuthObs, stopGoodGW := sidTestStartRealGateway(t, ctx, domain, goodObs, goodGate)
		defer stopGoodGW()
		wrongAddr, _, stopWrongGW := sidTestStartRealGateway(t, ctx, domain, wrongObs, wrongGate)
		defer stopWrongGW()

		require.ErrorContains(t, sidVerifyScenario(ctx, goodAddr, wrongAddr, goodAuthObs, goodObs, wrongObs, domain, input, creds), "重连重读昵称")
	})

	t.Run("same_activation_id_fails", func(t *testing.T) {
		t.Setenv(sidEnvName, "7")
		goodBackend := &sidTestPlayerServer{wantSID: 7, boot: "p7-sameact", reuseActivation: true}
		wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: "p1-sameact"}
		goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
		defer stopGoodRPC()
		wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
		defer stopWrongRPC()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		goodGate, withdrawGood := probe.NewLoopbackGate(goodSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawGood()
		wrongGate, withdrawWrong := probe.NewLoopbackGate(wrongSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawWrong()

		goodCC, goodObs, err := sidDialPlayer(ctx, goodSvc, goodGate, "good")
		require.NoError(t, err)
		defer func() { require.NoError(t, goodCC.Close()) }()
		wrongCC, wrongObs, err := sidDialPlayer(ctx, wrongSvc, wrongGate, "wrong")
		require.NoError(t, err)
		defer func() { require.NoError(t, wrongCC.Close()) }()

		goodAddr, goodAuthObs, stopGoodGW := sidTestStartRealGateway(t, ctx, domain, goodObs, goodGate)
		defer stopGoodGW()
		wrongAddr, _, stopWrongGW := sidTestStartRealGateway(t, ctx, domain, wrongObs, wrongGate)
		defer stopWrongGW()

		require.ErrorContains(t, sidVerifyScenario(ctx, goodAddr, wrongAddr, goodAuthObs, goodObs, wrongObs, domain, input, creds), "相同 activation_id")
	})

	t.Run("verifier_detects_accepted_bad_auth", func(t *testing.T) {
		t.Setenv(sidEnvName, "7")
		goodBackend := &sidTestPlayerServer{wantSID: 7, boot: "p7-perm"}
		goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
		defer stopGoodRPC()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		goodGate, withdrawGood := probe.NewLoopbackGate(goodSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawGood()
		goodCC, goodObs, err := sidDialPlayer(ctx, goodSvc, goodGate, "good")
		require.NoError(t, err)
		defer func() { require.NoError(t, goodCC.Close()) }()

		// A valid token with CS=0 succeeds; sidExpectAuthRejected MUST fail when handshake succeeds.
		goodAddr, goodAuthObs, stopGoodGW := sidTestStartRealGateway(t, ctx, domain, goodObs, goodGate)
		defer stopGoodGW()
		require.ErrorContains(t, sidExpectAuthRejected(ctx, goodAddr, goodAuthObs, input.uid, 0, input.loginToken, creds, sidAuthRejectTokenSIDMismatch, "放行检测"), "预期握手被拒绝")
	})

	t.Run("auth_observer_rejects_false_positives", func(t *testing.T) {
		t.Setenv(sidEnvName, "7")
		tampered, err := sidTamperTicket(input.loginToken)
		require.NoError(t, err)
		wrongColorTok, err := creds.issueTicket(input.uid, 7, "green")
		require.NoError(t, err)

		checkNoLeak := func(checkErr error) {
			require.Error(t, checkErr)
			require.NotContains(t, checkErr.Error(), sidTestHexKey)
			require.NotContains(t, checkErr.Error(), input.loginToken)
			require.NotContains(t, checkErr.Error(), tampered)
		}

		// 1. Dial refused (closed port) must not pass.
		closedProbe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		closedAddr := closedProbe.Addr().String()
		require.NoError(t, closedProbe.Close())
		dialErr := sidExpectAuthRejected(t.Context(), closedAddr, new(sidAuthObserver), input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "拨号失败")
		checkNoLeak(dialErr)
		require.ErrorContains(t, dialErr, "未进入正式鉴权阶段")

		// 2. Handshake timeout (accept then stall silently) must not pass.
		stallLis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		stallDone := make(chan struct{})
		go func() {
			defer close(stallDone)
			conn, aErr := stallLis.Accept()
			if aErr == nil {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(io.Discard, conn)
			}
		}()
		defer func() {
			_ = stallLis.Close()
			<-stallDone
		}()
		stallErr := sidExpectAuthRejectedWithTimeout(t.Context(), stallLis.Addr().String(), new(sidAuthObserver), input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "握手挂起", 150*time.Millisecond)
		checkNoLeak(stallErr)
		require.ErrorIs(t, stallErr, context.DeadlineExceeded)

		// 3. Premature TCP disconnect without calling formal Service.Auth must not pass.
		eofLis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		eofDone := make(chan struct{})
		go func() {
			defer close(eofDone)
			for {
				conn, aErr := eofLis.Accept()
				if aErr != nil {
					return
				}
				_ = conn.Close()
			}
		}()
		defer func() {
			_ = eofLis.Close()
			<-eofDone
		}()
		eofErr := sidExpectAuthRejected(t.Context(), eofLis.Addr().String(), new(sidAuthObserver), input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "提前断连")
		checkNoLeak(eofErr)
		require.ErrorContains(t, eofErr, "未观测到匹配的正式 Auth 拒绝")

		// 4. Canceled context must not pass.
		canceledCtx, cancelNow := context.WithCancel(t.Context())
		cancelNow()
		cancelErr := sidExpectAuthRejected(canceledCtx, eofLis.Addr().String(), new(sidAuthObserver), input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "上下文取消")
		checkNoLeak(cancelErr)
		require.ErrorIs(t, cancelErr, context.Canceled)

		// Start real gateway instances for formal-auth negative checks.
		goodBackend := &sidTestPlayerServer{wantSID: 7, boot: "p7-obs"}
		goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
		defer stopGoodRPC()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		goodGate, withdrawGood := probe.NewLoopbackGate(goodSvc.boot, "", time.Now().Add(10*time.Second))
		defer withdrawGood()
		goodCC, goodObs, err := sidDialPlayer(ctx, goodSvc, goodGate, "good")
		require.NoError(t, err)
		defer func() { require.NoError(t, goodCC.Close()) }()

		goodAddr, goodAuthObs, stopGoodGW := sidTestStartRealGateway(t, ctx, domain, goodObs, goodGate)
		defer stopGoodGW()

		// 5. Unexpected formal auth rejection kind (tampered != TokenSIDMismatch; wrong color -> other) must not pass.
		wrongKindErr := sidExpectAuthRejected(ctx, goodAddr, goodAuthObs, input.uid, 0, tampered, creds, sidAuthRejectTokenSIDMismatch, "错因拒绝")
		checkNoLeak(wrongKindErr)
		require.ErrorContains(t, wrongKindErr, "拒绝类别不符")

		wrongColorErr := sidExpectAuthRejected(ctx, goodAddr, goodAuthObs, input.uid, 0, wrongColorTok, creds, sidAuthRejectTokenSIDMismatch, "错色非预期拒绝")
		checkNoLeak(wrongColorErr)
		require.ErrorContains(t, wrongColorErr, "拒绝类别不符")

		// 6. Cross-instance observer isolation: armed observer belongs to another gateway instance.
		otherAddr, otherAuthObs, stopOtherGW := sidTestStartRealGateway(t, ctx, domain, goodObs, goodGate)
		defer stopOtherGW()
		crossErr := sidExpectAuthRejected(ctx, otherAddr, goodAuthObs, input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "跨实例旁观器")
		checkNoLeak(crossErr)
		require.ErrorContains(t, crossErr, "未观测到匹配的正式 Auth 拒绝")

		// 7. Stale/late event from previous round must not satisfy a subsequent probe.
		require.NoError(t, sidExpectAuthRejected(ctx, goodAddr, goodAuthObs, input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "前序有效拒绝"))
		staleErr := sidExpectAuthRejected(ctx, eofLis.Addr().String(), goodAuthObs, input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "旧事件不可复用")
		checkNoLeak(staleErr)
		require.ErrorContains(t, staleErr, "未观测到匹配的正式 Auth 拒绝")

		// 8. Formal Service.Auth accepts, but client handshake fails (wrong serverKey) -> MUST NOT pass.
		wrongSvrPub, _, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		badClientCreds := &sidCredentials{
			clientKey: creds.clientKey,
			serverKey: wrongSvrPub,
			cipher:    creds.cipher,
		}
		acceptClientFailErr := sidExpectAuthRejected(ctx, goodAddr, goodAuthObs, input.uid, 0, input.loginToken, badClientCreds, sidAuthRejectTokenSIDMismatch, "正式放行但客户端失败")
		checkNoLeak(acceptClientFailErr)
		require.ErrorContains(t, acceptClientFailErr, "正式 Auth 已放行")

		// 9. Admission closed (gate withdrawn -> admission.ErrClosed -> other) must not pass.
		withdrawGood()
		closedGateErr := sidExpectAuthRejected(ctx, otherAddr, otherAuthObs, input.uid, 0, tampered, creds, sidAuthRejectTokenDecrypt, "准入关闭")
		checkNoLeak(closedGateErr)
		require.ErrorContains(t, closedGateErr, "拒绝类别不符")

		// 10. Serial observer rejects concurrent arm and ignores late mismatched digest.
		obs := new(sidAuthObserver)
		d1 := sha256.Sum256([]byte("frame-1"))
		require.NoError(t, obs.arm(d1))
		require.Error(t, obs.arm(sha256.Sum256([]byte("frame-2"))))
		obs.observe([]byte("stale-frame"), status.Error(codes.PermissionDenied, "irrelevant"))
		res := obs.finish(d1)
		require.False(t, res.matched)
		require.Zero(t, res.count)
	})
}

func TestSIDDefaultDomainLegacyZeroTicketRules(t *testing.T) {
	t.Setenv(sidEnvName, "1")
	require.NoError(t, os.Unsetenv(sidEnvName))
	creds := sidTestCreds(t)
	domain, err := sidParseServerID()
	require.NoError(t, err)
	require.Equal(t, sidDomain{id: 1, explicit: false}, domain)

	loginTok, err := creds.issueTicket(sidExpectedUID, 1, sidExpectedColor)
	require.NoError(t, err)
	reissuedTok, err := creds.issueTicket(sidExpectedUID, 1, sidExpectedColor)
	require.NoError(t, err)
	input := &sidInput{
		aesKey:        sidTestHexKey,
		uid:           sidExpectedUID,
		color:         sidExpectedColor,
		sid:           1,
		loginToken:    loginTok,
		reissuedToken: reissuedTok,
	}

	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	goodBackend := &sidTestPlayerServer{wantSID: 1, boot: "p1-def"}
	goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
	defer stopGoodRPC()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	goodGate, withdrawGood := probe.NewLoopbackGate(goodSvc.boot, "", time.Now().Add(10*time.Second))
	defer withdrawGood()
	goodCC, goodObs, err := sidDialPlayer(ctx, goodSvc, goodGate, "good")
	require.NoError(t, err)
	defer func() { require.NoError(t, goodCC.Close()) }()

	goodAddr, goodAuthObs, stopGoodGW := sidTestStartRealGateway(t, ctx, domain, goodObs, goodGate)
	defer stopGoodGW()

	// Unset PANTHEON_SID uses service.NewGatewayServiceFromEnv: legacy zero-SID ticket
	// succeeds for CS=0 and CS=1 over real encrypted TCP, and fails with legacy-client-SID mismatch for CS=2.
	zeroTicket, err := creds.issueTicket(sidExpectedUID, 0, sidExpectedColor)
	require.NoError(t, err)
	for _, csSID := range []int64{0, 1} {
		client, closeClient, dialErr := dialRoomClientWithSID(ctx, goodAddr, sidExpectedUID, csSID, 0, zeroTicket, creds.clientKey, creds.serverKey)
		require.NoError(t, dialErr, "default domain zero ticket csSID=%d", csSID)
		require.NoError(t, client.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded))
		closeClient()
	}

	require.NoError(t, sidVerifyAuthRejections(ctx, goodAddr, goodAuthObs, domain, input, creds))
	// Confirm default domain rejects CS=2 with legacy_client_sid_mismatch, NOT strict legacy_zero_sid_forbidden.
	require.ErrorContains(t, sidExpectAuthRejected(ctx, goodAddr, goodAuthObs, sidExpectedUID, 2, zeroTicket, creds, sidAuthRejectLegacyZeroSID, "默认域原因区分"), "拒绝类别不符")
}

func TestSIDInitCredentialsSubprocess(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Build real AES-encrypted tickets using the 32 raw ASCII bytes of sidTestHexKey (no hex decode).
	cipher, err := aes.NewAESCipher([]byte(sidTestHexKey))
	require.NoError(t, err)
	tmpCreds := &sidCredentials{cipher: cipher}
	loginTok, err := tmpCreds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	reissuedTok, err := tmpCreds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)

	stdinPayload := fmt.Sprintf("%s\n{\"uid\":%d,\"color\":\"blue\",\"sid\":7,\"login_token\":%q,\"reissued_token\":%q}\n",
		sidTestHexKey, sidExpectedUID, loginTok, reissuedTok)

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSIDInitCredentialsHelper$") //nolint:gosec // test re-execs its own compiled binary
	cmd.Env = append(os.Environ(), "GO_WANT_SID_INIT_HELPER=1", sidEnvName+"=7")
	cmd.Stdin = strings.NewReader(stdinPayload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	require.NoError(t, err, "stdout=%q stderr=%q", stdout.String(), stderr.String())
	require.NotContains(t, stdout.String(), sidTestHexKey)
	require.NotContains(t, stdout.String(), loginTok)
	require.NotContains(t, stderr.String(), sidTestHexKey)
	require.NotContains(t, stderr.String(), loginTok)
}

func TestSIDInitCredentialsHelper(t *testing.T) {
	t.Parallel()
	if os.Getenv("GO_WANT_SID_INIT_HELPER") != "1" {
		return
	}
	domain, err := sidParseServerID()
	require.NoError(t, err)
	require.Equal(t, sidDomain{id: 7, explicit: true}, domain)

	input, err := sidParseInput(os.Stdin, domain.id)
	require.NoError(t, err)

	creds, err := sidInitCredentials(input.aesKey)
	require.NoError(t, err)
	require.NotNil(t, creds)

	// Verify formal security.DecryptAccountToken decrypts both piped tickets using raw 32-byte ASCII key.
	for _, tok := range []string{input.loginToken, input.reissuedToken} {
		raw, decErr := security.DecryptAccountToken(tok)
		require.NoError(t, decErr)
		var auth gate.AuthToken
		require.NoError(t, proto.Unmarshal(raw, &auth))
		require.Equal(t, sidExpectedUID, auth.AccountId)
		require.Equal(t, int64(7), auth.ServerId)
		require.Equal(t, int32(sidExpectedZone), auth.Location)
		require.Equal(t, sidExpectedColor, auth.Color)
	}
}

func sidTestBuildCLISubprocess(ctx context.Context, cliArgs []string, timeoutMS int) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSIDCLISubprocessHelper$") //nolint:gosec // test re-execs its own compiled binary
	env := append(os.Environ(),
		"GO_WANT_SID_CLI_HELPER=1",
		sidEnvName+"=7",
		"GO_SID_CLI_ARGS="+strings.Join(cliArgs, "\n"),
	)
	if timeoutMS > 0 {
		env = append(env, "GO_SID_TEST_TIMEOUT_MS="+strconv.Itoa(timeoutMS))
	}
	cmd.Env = env
	return cmd
}

func TestSIDCLISubprocessStdinSafety(t *testing.T) {
	t.Parallel()

	cipher, err := aes.NewAESCipher([]byte(sidTestHexKey))
	require.NoError(t, err)
	tmpCreds := &sidCredentials{cipher: cipher}
	loginTok, err := tmpCreds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	reissuedTok, err := tmpCreds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)

	baseArgs := []string{
		"--sid",
		"--addr", "127.0.0.1:10001",
		"--boot", "player-7",
		"--wrong-addr", "127.0.0.1:10002",
		"--wrong-boot", "player-1",
	}

	const sensitiveField = "SENSITIVE_UNKNOWN_FIELD_9F3A"
	const wrongSIDStr = "987654321"

	cases := []struct {
		name         string
		payload      string
		closeWriter  bool
		timeoutMS    int
		wantStderr   string
		forbiddenOut []string
	}{
		{
			name:        "unknown_sensitive_field",
			payload:     fmt.Sprintf("%s\n{\"uid\":%d,\"color\":\"blue\",\"sid\":7,\"login_token\":%q,\"reissued_token\":%q,%q:1}\n", sidTestHexKey, sidExpectedUID, loginTok, reissuedTok, sensitiveField),
			closeWriter: true,
			timeoutMS:   2000,
			wantStderr:  "janus-room: " + errSIDStdinInvalidFormat.Error() + "\n",
			forbiddenOut: []string{
				sensitiveField,
				sidTestHexKey,
				loginTok,
				reissuedTok,
			},
		},
		{
			name:        "wrong_sid",
			payload:     fmt.Sprintf("%s\n{\"uid\":%d,\"color\":\"blue\",\"sid\":%s,\"login_token\":%q,\"reissued_token\":%q}\n", sidTestHexKey, sidExpectedUID, wrongSIDStr, loginTok, reissuedTok),
			closeWriter: true,
			timeoutMS:   2000,
			wantStderr:  "janus-room: " + errSIDStdinDomainMismatch.Error() + "\n",
			forbiddenOut: []string{
				wrongSIDStr,
				sidTestHexKey,
				loginTok,
				reissuedTok,
			},
		},
		{
			name:        "complete_two_lines_writer_stays_open",
			payload:     fmt.Sprintf("%s\n{\"uid\":%d,\"color\":\"blue\",\"sid\":7,\"login_token\":%q,\"reissued_token\":%q}\n", sidTestHexKey, sidExpectedUID, loginTok, reissuedTok),
			closeWriter: false,
			timeoutMS:   250,
			wantStderr:  "janus-room: " + errSIDStdinTimeout.Error() + "\n",
			forbiddenOut: []string{
				sidTestHexKey,
				loginTok,
				reissuedTok,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cmd := sidTestBuildCLISubprocess(ctx, baseArgs, tc.timeoutMS)
			stdinPipe, pipeErr := cmd.StdinPipe()
			require.NoError(t, pipeErr)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			require.NoError(t, cmd.Start())
			_, writeErr := io.WriteString(stdinPipe, tc.payload)
			require.NoError(t, writeErr)
			if tc.closeWriter {
				require.NoError(t, stdinPipe.Close())
			} else {
				defer func() { _ = stdinPipe.Close() }()
			}

			waitErr := cmd.Wait()
			require.Error(t, waitErr)
			var exitErr *exec.ExitError
			require.ErrorAs(t, waitErr, &exitErr)
			require.NotZero(t, exitErr.ExitCode())
			require.NoError(t, ctx.Err(), "child must exit on its own timeout, not parent deadline")
			stdoutText := stdout.String()
			stderrText := stderr.String()
			require.True(t, stdoutText == "", "failure stdout must be empty")
			require.True(t, stderrText == tc.wantStderr, "failure stderr must match exact fixed safe classification")
			for _, secret := range tc.forbiddenOut {
				require.False(t, strings.Contains(stderrText, secret), "stderr must not leak sensitive input")
				require.False(t, strings.Contains(stdoutText, secret), "stdout must not leak sensitive input")
			}
		})
	}
}

func TestSIDCLISubprocessNormalEOF(t *testing.T) {
	t.Parallel()

	cipher, err := aes.NewAESCipher([]byte(sidTestHexKey))
	require.NoError(t, err)
	tmpCreds := &sidCredentials{cipher: cipher}
	loginTok, err := tmpCreds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	reissuedTok, err := tmpCreds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)

	goodBackend := &sidTestPlayerServer{wantSID: 7, boot: "cli-p7"}
	wrongBackend := &sidTestPlayerServer{wantSID: 1, boot: "cli-p1"}
	goodSvc, stopGoodRPC := sidTestStartPlayerGRPC(t, goodBackend)
	defer stopGoodRPC()
	wrongSvc, stopWrongRPC := sidTestStartPlayerGRPC(t, wrongBackend)
	defer stopWrongRPC()

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	args := []string{
		"--sid",
		"--addr", goodSvc.addr,
		"--boot", goodSvc.boot,
		"--wrong-addr", wrongSvc.addr,
		"--wrong-boot", wrongSvc.boot,
	}
	cmd := sidTestBuildCLISubprocess(ctx, args, 0)
	stdinPipe, err := cmd.StdinPipe()
	require.NoError(t, err)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	require.NoError(t, cmd.Start())
	payload := fmt.Sprintf("%s\n{\"uid\":%d,\"color\":\"blue\",\"sid\":7,\"login_token\":%q,\"reissued_token\":%q}\n",
		sidTestHexKey, sidExpectedUID, loginTok, reissuedTok)
	_, err = io.WriteString(stdinPipe, payload)
	require.NoError(t, err)
	require.NoError(t, stdinPipe.Close())

	err = cmd.Wait()
	require.NoError(t, err)
	stdoutText := stdout.String()
	stderrText := stderr.String()
	require.True(t, stdoutText == "SID_OK 7\n", "normal EOF stdout must be exact single SID_OK 7 line")
	require.False(t, strings.Contains(stderrText, sidTestHexKey), "stderr must not leak AES key")
	require.False(t, strings.Contains(stderrText, loginTok), "stderr must not leak login token")
	require.False(t, strings.Contains(stderrText, reissuedTok), "stderr must not leak reissued token")
	require.False(t, strings.Contains(stderrText, "panic:"), "stderr must not contain panic")
	require.False(t, strings.Contains(stderrText, "DATA RACE"), "stderr must not contain data race")
	require.False(t, strings.Contains(stderrText, "janus-room:"), "stderr must not contain CLI error")

	goodActs, _, goodName := goodBackend.snapshot()
	wrongActs, wrongWrites, _ := wrongBackend.snapshot()
	require.Equal(t, 2, goodActs)
	require.Equal(t, sidUpdatedName, goodName)
	require.Zero(t, wrongActs)
	require.Zero(t, wrongWrites)
}

func TestSIDCLISubprocessHelper(t *testing.T) {
	t.Parallel()
	if os.Getenv("GO_WANT_SID_CLI_HELPER") != "1" {
		return
	}
	if rawMS := os.Getenv("GO_SID_TEST_TIMEOUT_MS"); rawMS != "" {
		ms, err := strconv.Atoi(rawMS)
		require.NoError(t, err)
		sidCommandTimeout = time.Duration(ms) * time.Millisecond
	}
	rawArgs := os.Getenv("GO_SID_CLI_ARGS")
	var args []string
	if rawArgs != "" {
		args = strings.Split(rawArgs, "\n")
	}
	if err := run(args); err != nil {
		fmt.Fprintln(os.Stderr, "janus-room:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

type sidTestStubClient struct {
	playerv1.TunnelServiceClient
	newStream func(context.Context) playerv1.TunnelService_TunnelClient
}

func (c *sidTestStubClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (playerv1.TunnelService_TunnelClient, error) {
	return c.newStream(ctx), nil
}

type sidTestStubStream struct {
	playerv1.TunnelService_TunnelClient
	ctx     context.Context
	sendErr error
	recvErr error
	resp    *playerv1.TunnelResponse
}

func (s *sidTestStubStream) Context() context.Context { return s.ctx }
func (s *sidTestStubStream) SendMsg(any) error        { return s.sendErr }
func (s *sidTestStubStream) RecvMsg(m any) error {
	if s.recvErr != nil {
		return s.recvErr
	}
	if s.resp != nil {
		proto.Merge(m.(*playerv1.TunnelResponse), s.resp)
	}
	return nil
}

func TestSIDObservedPlayerAndChecks(t *testing.T) {
	t.Parallel()

	input := &sidInput{uid: sidExpectedUID, color: sidExpectedColor, sid: 7}
	md := grpcmd.Pairs(
		xcontext.CtxSID, "7",
		xcontext.CtxUID, strconv.FormatInt(sidExpectedUID, 10),
		xcontext.CtxColor, sidExpectedColor,
	)

	// Good observer: two independent activations with distinct sessions and activation IDs.
	var seqNum int
	goodObs := &sidObservedPlayer{
		TunnelServiceClient: &sidTestStubClient{
			newStream: func(ctx context.Context) playerv1.TunnelService_TunnelClient {
				seqNum++
				return &sidTestStubStream{
					ctx: ctx,
					resp: &playerv1.TunnelResponse{
						Envelope: &bindingv1.Envelope{
							Bind:         true,
							ActivationId: fmt.Sprintf("act-%d", seqNum),
						},
					},
				}
			},
		},
	}

	for i, sess := range []string{"sess-1", "sess-2"} {
		sCtx, cancel := context.WithCancel(grpcmd.NewOutgoingContext(t.Context(), md))
		st, err := goodObs.Tunnel(sCtx)
		require.NoError(t, err)
		require.NoError(t, st.SendMsg(&playerv1.TunnelRequest{
			Envelope: &bindingv1.Envelope{Bind: true, Session: sess},
		}))
		var resp playerv1.TunnelResponse
		require.NoError(t, st.RecvMsg(&resp))
		require.NoError(t, st.SendMsg(&playerv1.TunnelRequest{
			Envelope: &bindingv1.Envelope{CommandId: "cmd-1"},
		}))
		cancel()
		require.NoError(t, goodObs.waitClosed(t.Context(), i))
	}
	require.NoError(t, sidCheckGoodObserver(goodObs, 7, input))
	require.Error(t, sidCheckGoodObserver(goodObs, 1, input))

	// Duplicate activation ID must fail.
	dupObs := &sidObservedPlayer{
		records: []*sidStreamRecord{
			{sid: "7", uid: strconv.FormatInt(sidExpectedUID, 10), color: sidExpectedColor, session: "s1", activationID: "same", bindSent: true, bindAccepted: true, businessSent: 1},
			{sid: "7", uid: strconv.FormatInt(sidExpectedUID, 10), color: sidExpectedColor, session: "s2", activationID: "same", bindSent: true, bindAccepted: true, businessSent: 1},
		},
	}
	require.ErrorContains(t, sidCheckGoodObserver(dupObs, 7, input), "相同 activation_id")

	// Exact Roma wrong-server rejection vs generic/other business rejections.
	require.True(t, sidIsWrongServerReject(status.Error(codes.PermissionDenied, sidWrongServerRejectReason)))
	require.False(t, sidIsWrongServerReject(status.Error(codes.PermissionDenied, "invalid player gate identity")))
	require.False(t, sidIsWrongServerReject(status.Error(codes.PermissionDenied, "player banned")))
	require.False(t, sidIsWrongServerReject(status.Error(codes.FailedPrecondition, sidWrongServerRejectReason)))
	require.False(t, sidIsWrongServerReject(status.Error(codes.InvalidArgument, sidWrongServerRejectReason)))
	require.False(t, sidIsWrongServerReject(status.Error(codes.Unauthenticated, sidWrongServerRejectReason)))
	require.False(t, sidIsWrongServerReject(status.Error(codes.Unavailable, sidWrongServerRejectReason)))
	require.False(t, sidIsWrongServerReject(status.Error(codes.DeadlineExceeded, sidWrongServerRejectReason)))
	require.False(t, sidIsWrongServerReject(status.Error(codes.Canceled, sidWrongServerRejectReason)))
	require.False(t, sidIsWrongServerReject(nil))

	// SendMsg io.EOF must not count as wrong-server rejection until RecvMsg delivers the exact Roma error.
	eofOtherObs := &sidObservedPlayer{
		TunnelServiceClient: &sidTestStubClient{
			newStream: func(ctx context.Context) playerv1.TunnelService_TunnelClient {
				return &sidTestStubStream{
					ctx:     ctx,
					sendErr: io.EOF,
					recvErr: status.Error(codes.PermissionDenied, "other business rejection"),
				}
			},
		},
	}
	sCtx1, cancel1 := context.WithCancel(grpcmd.NewOutgoingContext(t.Context(), md))
	defer cancel1()
	st1, err := eofOtherObs.Tunnel(sCtx1)
	require.NoError(t, err)
	require.ErrorIs(t, st1.SendMsg(&playerv1.TunnelRequest{Envelope: &bindingv1.Envelope{Bind: true, Session: "s-eof-1"}}), io.EOF)
	var resp1 playerv1.TunnelResponse
	require.Error(t, st1.RecvMsg(&resp1))
	snaps1 := eofOtherObs.snapshots()
	require.Len(t, snaps1, 1)
	require.True(t, snaps1[0].bindSendEOF)
	require.False(t, snaps1[0].bindRejected)

	eofExactObs := &sidObservedPlayer{
		TunnelServiceClient: &sidTestStubClient{
			newStream: func(ctx context.Context) playerv1.TunnelService_TunnelClient {
				return &sidTestStubStream{
					ctx:     ctx,
					sendErr: io.EOF,
					recvErr: status.Error(codes.PermissionDenied, sidWrongServerRejectReason),
				}
			},
		},
	}
	sCtx2, cancel2 := context.WithCancel(grpcmd.NewOutgoingContext(t.Context(), md))
	defer cancel2()
	st2, err := eofExactObs.Tunnel(sCtx2)
	require.NoError(t, err)
	require.ErrorIs(t, st2.SendMsg(&playerv1.TunnelRequest{Envelope: &bindingv1.Envelope{Bind: true, Session: "s-eof-2"}}), io.EOF)
	var resp2 playerv1.TunnelResponse
	require.Error(t, st2.RecvMsg(&resp2))
	snaps2 := eofExactObs.snapshots()
	require.Len(t, snaps2, 1)
	require.True(t, snaps2[0].bindSendEOF)
	require.True(t, snaps2[0].bindRejected)
	require.Equal(t, codes.PermissionDenied, snaps2[0].bindErrCode)
	require.Equal(t, sidWrongServerRejectReason, snaps2[0].bindErrMsg)
}

func TestSIDLoginAndRenameInMemory(t *testing.T) {
	t.Parallel()

	encoded, err := xid.EncodeID(sidExpectedUID)
	require.NoError(t, err)
	now := time.Now().Unix()

	loginOK := packFrame(t, mod.ModuleID_User, int32(seq.UserSeq_Login), 1, &msg.SCLogin{
		Code:       msg.SCLogin_Succeeded,
		ServerTime: now,
		User:       &msg.UserProto{Basic: &msg.UserBasicProto{Id: encoded, Name: sidUpdatedName}},
	})
	loginOK.RouteId, loginOK.Obj = sidExpectedUID, sidExpectedUID

	renameOK := packFrame(t, mod.ModuleID_User, int32(seq.UserSeq_UpdateName), 2, &msg.SCUpdateName{
		Code: msg.SCUpdateName_Succeeded,
	})
	renameOK.RouteId, renameOK.Obj = sidExpectedUID, sidExpectedUID

	codec := &packCodec{replies: []*pkt.Packet{loginOK, renameOK}}
	c := &roomClient{uid: sidExpectedUID, index: 1, codec: codec, cipher: xnet.NewUnCryptor()}

	user, err := sidLogin(t.Context(), c, false)
	require.NoError(t, err)
	require.Equal(t, sidUpdatedName, user.GetBasic().GetName())
	require.NoError(t, sidRename(t.Context(), c))

	// Illegal rename must fail.
	renameIllegal := packFrame(t, mod.ModuleID_User, int32(seq.UserSeq_UpdateName), 3, &msg.SCUpdateName{
		Code: msg.SCUpdateName_Succeeded, IsIllegal: true,
	})
	renameIllegal.RouteId, renameIllegal.Obj = sidExpectedUID, sidExpectedUID
	codec.replies = []*pkt.Packet{renameIllegal}
	require.ErrorContains(t, sidRename(t.Context(), c), "非法昵称")

	// Login with mismatched user ID must fail.
	badLogin := packFrame(t, mod.ModuleID_User, int32(seq.UserSeq_Login), 4, &msg.SCLogin{
		Code:       msg.SCLogin_Succeeded,
		ServerTime: now,
		User:       &msg.UserProto{Basic: &msg.UserBasicProto{Id: "wrong-id"}},
	})
	badLogin.RouteId, badLogin.Obj = sidExpectedUID, sidExpectedUID
	codec.replies = []*pkt.Packet{badLogin}
	require.ErrorContains(t, func() error { _, e := sidLogin(t.Context(), c, true); return e }(), "身份不符")
}

func TestSIDRealServiceAuthEnforcement(t *testing.T) {
	t.Setenv(sidEnvName, "7")
	creds := sidTestCreds(t)
	g, withdraw := probe.NewLoopbackGate("p-auth", "", time.Now().Add(5*time.Second))
	defer withdraw()
	logger := slog.New(slog.DiscardHandler)
	rt := &router.RouteTable{RouteTable: new(offlineDirectory)}

	authCall := func(svc *service.Service, csSID int64, ticket string) (xnet.Session, error) {
		pack, err := buildSignedHandshakePack(csSID, ticket, creds.clientKey)
		require.NoError(t, err)
		_, ss, err := svc.Auth(t.Context(), pack)
		return ss, err
	}

	// Explicit strict SID=7 via newDomainGatewayService (service.NewGatewayServiceForDomain).
	svc7, err := newDomainGatewayService(logger, gatewayDomain{sid: 7, color: sidExpectedColor, zone: uint32(sidExpectedZone)}, rt, nil, nil, g, false)
	require.NoError(t, err)
	tok7, err := creds.issueTicket(sidExpectedUID, 7, sidExpectedColor)
	require.NoError(t, err)
	tok1, err := creds.issueTicket(sidExpectedUID, 1, sidExpectedColor)
	require.NoError(t, err)
	tok0, err := creds.issueTicket(sidExpectedUID, 0, sidExpectedColor)
	require.NoError(t, err)
	tokGreen, err := creds.issueTicket(sidExpectedUID, 7, "green")
	require.NoError(t, err)

	ss, err := authCall(svc7, 0, tok7)
	require.NoError(t, err)
	require.Equal(t, int64(7), ss.SID())
	ss, err = authCall(svc7, 7, tok7)
	require.NoError(t, err)
	require.Equal(t, int64(7), ss.SID())

	tampered7, err := sidTamperTicket(tok7)
	require.NoError(t, err)
	_, err = authCall(svc7, 0, tampered7)
	require.Equal(t, sidAuthRejectTokenDecrypt, classifySIDAuthError(err))

	_, err = authCall(svc7, 1, tok7)
	require.Equal(t, sidAuthRejectClientSIDMismatch, classifySIDAuthError(err))
	_, err = authCall(svc7, 0, tok1)
	require.Equal(t, sidAuthRejectTokenSIDMismatch, classifySIDAuthError(err))
	_, err = authCall(svc7, 0, tok0)
	require.Equal(t, sidAuthRejectLegacyZeroSID, classifySIDAuthError(err))
	_, err = authCall(svc7, 7, tok0)
	require.Equal(t, sidAuthRejectLegacyZeroSID, classifySIDAuthError(err))
	_, err = authCall(svc7, 0, tokGreen)
	require.Equal(t, sidAuthRejectOther, classifySIDAuthError(err))

	// Unset PANTHEON_SID defaults to non-explicit 1: legacy zero ticket allowed only for CS=0/1 -> SID=1.
	require.NoError(t, os.Unsetenv(sidEnvName))
	svcDefault, err := service.NewGatewayServiceFromEnv(logger, &conf.Label{Color: sidExpectedColor, Zone: uint32(sidExpectedZone), Encrypted: true}, rt, nil, nil, g)
	require.NoError(t, err)
	ss, err = authCall(svcDefault, 0, tok0)
	require.NoError(t, err)
	require.Equal(t, sidAuthRejectAccepted, classifySIDAuthError(err))
	require.Equal(t, int64(1), ss.SID())
	ss, err = authCall(svcDefault, 1, tok0)
	require.NoError(t, err)
	require.Equal(t, int64(1), ss.SID())
	_, err = authCall(svcDefault, 2, tok0)
	require.Equal(t, sidAuthRejectLegacyClientSIDMismatch, classifySIDAuthError(err))

	// Explicit PANTHEON_SID=1 forbids legacy zero tickets.
	t.Setenv(sidEnvName, "1")
	svcExplicit1, err := service.NewGatewayServiceFromEnv(logger, &conf.Label{Color: sidExpectedColor, Zone: uint32(sidExpectedZone), Encrypted: true}, rt, nil, nil, g)
	require.NoError(t, err)
	_, err = authCall(svcExplicit1, 0, tok0)
	require.Equal(t, sidAuthRejectLegacyZeroSID, classifySIDAuthError(err))
	_, err = authCall(svcExplicit1, 1, tok0)
	require.Equal(t, sidAuthRejectLegacyZeroSID, classifySIDAuthError(err))
	ss, err = authCall(svcExplicit1, 0, tok1)
	require.NoError(t, err)
	require.Equal(t, int64(1), ss.SID())

	// Verify demoGateway.Auth forwards formal Service.Auth verbatim and feeds sidAuthObserver
	// with exact frame digest correlation, cross-instance isolation, and no stale reuse.
	obs1 := new(sidAuthObserver)
	obs2 := new(sidAuthObserver)
	gw1 := demoGateway{Service: svc7, player: true, authObserver: obs1}
	gw2 := demoGateway{Service: svc7, player: true, authObserver: obs2}

	packOK, err := buildSignedHandshakePack(0, tok7, creds.clientKey)
	require.NoError(t, err)
	dOK := sha256.Sum256(packOK)
	require.NoError(t, obs1.arm(dOK))
	out1, ss1, err := gw1.Auth(t.Context(), packOK)
	require.NoError(t, err)
	require.NotEmpty(t, out1)
	require.Equal(t, int64(7), ss1.SID())
	resOK := obs1.finish(dOK)
	require.True(t, resOK.matched)
	require.Equal(t, 1, resOK.count)
	require.Equal(t, sidAuthRejectAccepted, resOK.kind)

	packBad, err := buildSignedHandshakePack(0, tok1, creds.clientKey)
	require.NoError(t, err)
	dBad := sha256.Sum256(packBad)
	require.NoError(t, obs1.arm(dBad))
	// Event on a different gateway/observer instance or different frame digest must not satisfy obs1.
	_, _, _ = gw2.Auth(t.Context(), packBad)
	_, _, _ = gw1.Auth(t.Context(), packOK)
	resCross := obs1.finish(dBad)
	require.False(t, resCross.matched)
	require.Zero(t, resCross.count)

	require.NoError(t, obs1.arm(dBad))
	_, _, err = gw1.Auth(t.Context(), packBad)
	require.Error(t, err)
	resBad := obs1.finish(dBad)
	require.True(t, resBad.matched)
	require.Equal(t, 1, resBad.count)
	require.Equal(t, sidAuthRejectTokenSIDMismatch, resBad.kind)

	// Withdrawn admission gate yields admission.ErrClosed -> classified as Other.
	withdraw()
	_, err = authCall(svc7, 0, tok7)
	require.ErrorIs(t, err, admission.ErrClosed)
	require.Equal(t, sidAuthRejectOther, classifySIDAuthError(err))
}
