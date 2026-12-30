package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/tcp/frame"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func multiSIDTestJSON(uid, sid int64, color, loginTok, reissuedTok string) string {
	return fmt.Sprintf(
		`{"uid":%d,"color":%q,"sid":%d,"login_token":%q,"reissued_token":%q}`,
		uid, color, sid, loginTok, reissuedTok,
	)
}

func multiSIDTestStdin(key, login1, reissued1, login7, reissued7 string) string {
	return key + "\n" +
		multiSIDTestJSON(sidExpectedUID, multiSIDPrimaryID, sidExpectedColor, login1, reissued1) + "\n" +
		multiSIDTestJSON(sidExpectedUID, multiSIDPeerID, sidExpectedColor, login7, reissued7) + "\n"
}

func TestMultiSIDCLIArgs(t *testing.T) {
	t.Parallel()

	require.NoError(t, run([]string{"--help"}))

	validBase := []string{
		"--multi-sid",
		"--addr", "127.0.0.1:11001",
		"--boot", "player-1",
		"--peer-addr", "127.0.0.1:11007",
		"--peer-boot", "player-7",
	}

	for _, mix := range [][]string{
		{"--room", "72"},
		{"--resume"},
		{"--player-journey"},
		{"--downlink"},
		{"--guild", "setup"},
		{"--guild-health"},
		{"--client-frames"},
		{"--sid"},
		{"--room-addr", "127.0.0.1:11003"},
		{"--room-boot", "room-1"},
		{"--wrong-addr", "127.0.0.1:11004"},
		{"--wrong-boot", "wrong-1"},
	} {
		args := append(append([]string(nil), validBase...), mix...)
		require.Error(t, run(args), "mix=%v", mix)
	}

	require.ErrorContains(t, run(append(append([]string(nil), validBase...), "extra")), "用法")
	require.ErrorContains(t, run(append(append([]string(nil), validBase...), "--unknown-flag")), "unknown-flag")

	// Missing or invalid endpoints/boots.
	require.ErrorContains(t, run([]string{"--multi-sid", "--boot", "p1", "--peer-addr", "127.0.0.1:2", "--peer-boot", "p7"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--multi-sid", "--addr", "192.0.2.1:1", "--boot", "p1", "--peer-addr", "127.0.0.1:2", "--peer-boot", "p7"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--multi-sid", "--addr", "127.0.0.1:1", "--peer-addr", "127.0.0.1:2", "--peer-boot", "p7"}), "boot")
	require.ErrorContains(t, run([]string{"--multi-sid", "--addr", "127.0.0.1:1", "--boot", "p1", "--peer-addr", "192.0.2.2:2", "--peer-boot", "p7"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--multi-sid", "--addr", "127.0.0.1:1", "--boot", "p1", "--peer-addr", "127.0.0.1:2"}), "boot")
	require.ErrorContains(t, run([]string{"--multi-sid", "--addr", "127.0.0.1:1", "--boot", "p1", "--peer-addr", "127.0.0.1:1", "--peer-boot", "p7"}), "不能相同")
	require.ErrorContains(t, run([]string{"--multi-sid", "--addr", "127.0.0.1:1", "--boot", "same", "--peer-addr", "127.0.0.1:2", "--peer-boot", "same"}), "不能相同")

	// --peer-addr / --peer-boot / --multi-sid=false rejected outside --multi-sid.
	require.ErrorContains(t, run([]string{"--peer-addr", "127.0.0.1:2", "--peer-boot", "p7", "--addr", "127.0.0.1:1", "--boot", "p1"}), "仅用于 --multi-sid")
	require.ErrorContains(t, run([]string{"--multi-sid=false", "--addr", "127.0.0.1:1", "--boot", "p1"}), "--multi-sid")

	// Old --sid mode rejects --peer-addr / --peer-boot.
	require.ErrorContains(t, run([]string{
		"--sid", "--addr", "127.0.0.1:1", "--boot", "p7", "--wrong-addr", "127.0.0.1:2", "--wrong-boot", "p1", "--peer-addr", "127.0.0.1:3",
	}), "--sid")
}

func TestMultiSIDCheckEnv(t *testing.T) {
	t.Setenv(multiSIDEnvName, "1")
	require.NoError(t, multiSIDCheckEnv())

	t.Setenv(multiSIDEnvName, "1")
	require.NoError(t, os.Unsetenv(multiSIDEnvName))
	err := multiSIDCheckEnv()
	require.ErrorIs(t, err, errMultiSIDEnvRequired)

	for _, bad := range []string{"", "0", "01", " 1", "1 ", "1\n", "true", "2", "secret-multi-sid-value"} {
		t.Setenv(multiSIDEnvName, bad)
		err := multiSIDCheckEnv()
		require.ErrorIs(t, err, errMultiSIDEnvRequired, "bad=%q", bad)
		require.Equal(t, errMultiSIDEnvRequired.Error(), err.Error())
		require.NotContains(t, err.Error(), "secret-multi-sid-value")
	}
}

func TestMultiSIDParseInput(t *testing.T) {
	t.Parallel()

	const (
		login1    = "SECRET_S1_LOGIN_TOKEN"
		reissued1 = "SECRET_S1_REISSUED_TOKEN"
		login7    = "SECRET_S7_LOGIN_TOKEN"
		reissued7 = "SECRET_S7_REISSUED_TOKEN"
	)
	validStdin := multiSIDTestStdin(sidTestHexKey, login1, reissued1, login7, reissued7)

	parsed, err := multiSIDParseInput(strings.NewReader(validStdin))
	require.NoError(t, err)
	require.Equal(t, sidTestHexKey, parsed.aesKey)
	require.Equal(t, sidExpectedUID, parsed.sid1.uid)
	require.Equal(t, sidExpectedColor, parsed.sid1.color)
	require.Equal(t, multiSIDPrimaryID, parsed.sid1.sid)
	require.Equal(t, login1, parsed.sid1.loginToken)
	require.Equal(t, reissued1, parsed.sid1.reissuedToken)
	require.Equal(t, sidExpectedUID, parsed.sid7.uid)
	require.Equal(t, sidExpectedColor, parsed.sid7.color)
	require.Equal(t, multiSIDPeerID, parsed.sid7.sid)
	require.Equal(t, login7, parsed.sid7.loginToken)
	require.Equal(t, reissued7, parsed.sid7.reissuedToken)

	// Any valid JSON key order is accepted.
	reordered1 := fmt.Sprintf(`{"reissued_token":%q,"sid":1,"login_token":%q,"color":"blue","uid":%d}`, reissued1, login1, sidExpectedUID)
	reordered7 := fmt.Sprintf(`{"color":"blue","uid":%d,"reissued_token":%q,"login_token":%q,"sid":7}`, sidExpectedUID, reissued7, login7)
	parsed2, err := multiSIDParseInput(strings.NewReader(sidTestHexKey + "\n" + reordered1 + "\n" + reordered7 + "\n"))
	require.NoError(t, err)
	require.Equal(t, parsed, parsed2)

	json1 := multiSIDTestJSON(sidExpectedUID, multiSIDPrimaryID, sidExpectedColor, login1, reissued1)
	json7 := multiSIDTestJSON(sidExpectedUID, multiSIDPeerID, sidExpectedColor, login7, reissued7)

	badCases := []struct {
		name    string
		input   string
		wantErr error
		noEcho  string
	}{
		{"empty", "", errSIDStdinInvalidFormat, ""},
		{"single_line", sidTestHexKey + "\n", errSIDStdinInvalidFormat, ""},
		{"two_lines", sidTestHexKey + "\n" + json1 + "\n", errSIDStdinInvalidFormat, ""},
		{"four_lines", validStdin + "extra\n", errSIDStdinInvalidFormat, "extra"},
		{"no_trailing_lf", strings.TrimSuffix(validStdin, "\n"), errSIDStdinInvalidFormat, ""},
		{"crlf", strings.ReplaceAll(validStdin, "\n", "\r\n"), errSIDStdinInvalidFormat, ""},
		{"uppercase_hex_key", strings.ToUpper(sidTestHexKey) + "\n" + json1 + "\n" + json7 + "\n", errSIDStdinInvalidFormat, ""},
		{"short_key", sidTestHexKey[:31] + "\n" + json1 + "\n" + json7 + "\n", errSIDStdinInvalidFormat, ""},
		{"swapped_order_7_then_1", sidTestHexKey + "\n" + json7 + "\n" + json1 + "\n", errSIDStdinDomainMismatch, ""},
		{"both_sid_1", sidTestHexKey + "\n" + json1 + "\n" + multiSIDTestJSON(sidExpectedUID, 1, sidExpectedColor, login7, reissued7) + "\n", errSIDStdinDomainMismatch, ""},
		{"both_sid_7", sidTestHexKey + "\n" + multiSIDTestJSON(sidExpectedUID, 7, sidExpectedColor, login1, reissued1) + "\n" + json7 + "\n", errSIDStdinDomainMismatch, ""},
		{"wrong_uid_line1", sidTestHexKey + "\n" + multiSIDTestJSON(17, 1, sidExpectedColor, login1, reissued1) + "\n" + json7 + "\n", errSIDStdinDomainMismatch, "17"},
		{"wrong_color_line2", sidTestHexKey + "\n" + json1 + "\n" + multiSIDTestJSON(sidExpectedUID, 7, "green", login7, reissued7) + "\n", errSIDStdinDomainMismatch, "green"},
		{"unknown_field", sidTestHexKey + "\n" + json1 + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7,"login_token":%q,"reissued_token":%q,"SECRET_EXTRA":1}`, sidExpectedUID, login7, reissued7) + "\n", errSIDStdinInvalidFormat, "SECRET_EXTRA"},
		{"duplicate_key", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"uid":%d,"color":"blue","sid":1,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, sidExpectedUID, login1, reissued1) + "\n" + json7 + "\n", errSIDStdinInvalidFormat, "uid"},
		{"missing_field", sidTestHexKey + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":1,"login_token":%q}`, sidExpectedUID, login1) + "\n" + json7 + "\n", errSIDStdinInvalidFormat, ""},
		{"float_sid", sidTestHexKey + "\n" + json1 + "\n" + fmt.Sprintf(`{"uid":%d,"color":"blue","sid":7.0,"login_token":%q,"reissued_token":%q}`, sidExpectedUID, login7, reissued7) + "\n", errSIDStdinInvalidFormat, "7.0"},
		{"empty_token", sidTestHexKey + "\n" + multiSIDTestJSON(sidExpectedUID, 1, sidExpectedColor, "", reissued1) + "\n" + json7 + "\n", errSIDStdinInvalidFormat, ""},
		{"whitespace_token", sidTestHexKey + "\n" + json1 + "\n" + multiSIDTestJSON(sidExpectedUID, 7, sidExpectedColor, "bad token", reissued7) + "\n", errSIDStdinInvalidFormat, "bad token"},
		{"same_tokens_on_sid1", sidTestHexKey + "\n" + multiSIDTestJSON(sidExpectedUID, 1, sidExpectedColor, login1, login1) + "\n" + json7 + "\n", errSIDStdinInvalidFormat, ""},
		{"same_tokens_on_sid7", sidTestHexKey + "\n" + json1 + "\n" + multiSIDTestJSON(sidExpectedUID, 7, sidExpectedColor, login7, login7) + "\n", errSIDStdinInvalidFormat, ""},
		{"reused_token_across_sids", sidTestHexKey + "\n" + json1 + "\n" + multiSIDTestJSON(sidExpectedUID, 7, sidExpectedColor, login1, reissued7) + "\n", errSIDStdinInvalidFormat, ""},
		{"oversized", sidTestHexKey + "\n" + json1 + "\n" + strings.Repeat("a", sidMaxInputBytes) + "\n", errSIDStdinInvalidFormat, ""},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := multiSIDParseInput(strings.NewReader(tc.input))
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantErr.Error(), err.Error())
			for _, secret := range []string{sidTestHexKey, login1, reissued1, login7, reissued7} {
				require.NotContains(t, err.Error(), secret)
			}
			if tc.noEcho != "" {
				require.NotContains(t, err.Error(), tc.noEcho)
			}
		})
	}
}

func TestMultiSIDStdinPipeAndErrorConvergence(t *testing.T) {
	t.Parallel()

	const (
		login1    = "SECRET_PIPE_S1_LOGIN"
		reissued1 = "SECRET_PIPE_S1_REISSUE"
		login7    = "SECRET_PIPE_S7_LOGIN"
		reissued7 = "SECRET_PIPE_S7_REISSUE"
	)
	validStdin := multiSIDTestStdin(sidTestHexKey, login1, reissued1, login7, reissued7)

	t.Run("read_error_converged", func(t *testing.T) {
		t.Parallel()
		_, err := multiSIDParseInput(sidTestErrReader{err: errors.New("secret-path: denied")})
		require.ErrorIs(t, err, errSIDStdinRead)
		require.Equal(t, errSIDStdinRead.Error(), err.Error())
		require.NotContains(t, err.Error(), "secret-path")
	})

	t.Run("pipe_reads_cleanly", func(t *testing.T) {
		t.Parallel()
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer func() { _ = r.Close() }()
		go func() {
			defer func() { _ = w.Close() }()
			_, _ = io.WriteString(w, validStdin)
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		parsed, err := multiSIDParseInputContext(ctx, r)
		require.NoError(t, err)
		require.Equal(t, multiSIDPrimaryID, parsed.sid1.sid)
		require.Equal(t, multiSIDPeerID, parsed.sid7.sid)
	})

	t.Run("stalled_pipe_times_out", func(t *testing.T) {
		t.Parallel()
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer func() {
			_ = r.Close()
			_ = w.Close()
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		_, err = multiSIDParseInputContext(ctx, r)
		require.ErrorIs(t, err, errSIDStdinTimeout)
	})
}

func TestMultiSIDDiscovery(t *testing.T) {
	t.Parallel()

	p1 := staticService{name: playerService, addr: "127.0.0.1:21001", boot: "boot-s1"}
	p7 := staticService{name: playerService, addr: "127.0.0.1:21007", boot: "boot-s7"}

	disc, err := newMultiSIDDiscovery(p1, p7)
	require.NoError(t, err)

	_, err = disc.Watch(t.Context(), roomService)
	require.Error(t, err)

	w, err := disc.Watch(t.Context(), playerService)
	require.NoError(t, err)
	nodes, err := w.Next()
	require.NoError(t, err)
	require.Len(t, nodes, 2)

	require.Equal(t, "boot-s1", nodes[0].ID)
	require.Equal(t, []string{"grpc://127.0.0.1:21001"}, nodes[0].Endpoints)
	require.Equal(t, map[string]string{
		profile.ProfileKey:     profile.ProfileDev,
		profile.ColorKey:       demoColor,
		"pantheon.boot":        "boot-s1",
		routing.SIDMetadataKey: "1",
		"pantheon.shard":       "0",
		"pantheon.shards":      "1",
	}, nodes[0].Metadata)

	require.Equal(t, "boot-s7", nodes[1].ID)
	require.Equal(t, []string{"grpc://127.0.0.1:21007"}, nodes[1].Endpoints)
	require.Equal(t, map[string]string{
		profile.ProfileKey:     profile.ProfileDev,
		profile.ColorKey:       demoColor,
		"pantheon.boot":        "boot-s7",
		routing.SIDMetadataKey: "7",
		"pantheon.shard":       "0",
		"pantheon.shards":      "1",
	}, nodes[1].Metadata)

	require.NoError(t, w.Stop())
	_, err = w.Next()
	require.ErrorIs(t, err, context.Canceled)

	// Invalid discovery configurations fail closed.
	_, err = newMultiSIDDiscovery(staticService{name: playerService, addr: "192.0.2.1:1", boot: "b1"}, p7)
	require.Error(t, err)
	_, err = newMultiSIDDiscovery(p1, staticService{name: playerService, addr: p1.addr, boot: "b7"})
	require.Error(t, err)
	_, err = newMultiSIDDiscovery(p1, staticService{name: playerService, addr: p7.addr, boot: p1.boot})
	require.Error(t, err)
	_, err = newMultiSIDPlayerDiscovery([]multiSIDNode{{service: playerService, addr: p1.addr, boot: p1.boot, sid: 0}})
	require.Error(t, err)
	_, err = newMultiSIDPlayerDiscovery([]multiSIDNode{
		{service: playerService, addr: p1.addr, boot: p1.boot, sid: 1},
		{service: playerService, addr: p7.addr, boot: p7.boot, sid: 1},
	})
	require.Error(t, err)
}

func TestSIDDialDiscoveryLegacyCompat(t *testing.T) {
	t.Parallel()

	p := staticService{name: playerService, addr: "127.0.0.1:21007", boot: "boot-s7"}

	discDefault, err := sidDialDiscovery(p, 1)
	require.NoError(t, err)
	nodesDefault, err := discDefault.GetService(t.Context(), playerService)
	require.NoError(t, err)
	require.Len(t, nodesDefault, 1)
	_, hasSID := nodesDefault[0].Metadata[routing.SIDMetadataKey]
	require.False(t, hasSID)

	discSID7, err := sidDialDiscovery(p, 7)
	require.NoError(t, err)
	nodesSID7, err := discSID7.GetService(t.Context(), playerService)
	require.NoError(t, err)
	require.Len(t, nodesSID7, 1)
	require.Equal(t, "7", nodesSID7[0].Metadata[routing.SIDMetadataKey])
}

func TestMultiSIDNoTunnelSideEffectsCheck(t *testing.T) {
	t.Parallel()

	base := []sidStreamSnapshot{
		{sid: "7", businessSent: 3},
		{sid: "7", businessSent: 1},
	}
	require.NoError(t, multiSIDAssertNoTunnelSideEffects(base, []sidStreamSnapshot{
		{sid: "7", businessSent: 3},
		{sid: "7", businessSent: 1},
	}, "7 服"))
	require.ErrorContains(t, multiSIDAssertNoTunnelSideEffects(base, append(append([]sidStreamSnapshot(nil), base...), sidStreamSnapshot{sid: "7"}), "7 服"), "额外激活流")
	require.ErrorContains(t, multiSIDAssertNoTunnelSideEffects(base, []sidStreamSnapshot{
		{sid: "7", businessSent: 3},
		{sid: "7", businessSent: 2},
	}, "7 服"), "额外业务写入")
}

func TestMultiSIDObservedProfileClient(t *testing.T) {
	t.Parallel()

	p7 := &sidTestPlayerServer{wantSID: multiSIDPeerID, boot: "obs-p7", savedName: multiSIDNamePeer}
	profSrv := &multiSIDTestProfileServer{player: p7, allowedSources: map[int64]bool{multiSIDPrimaryID: true}}
	obs := &multiSIDObservedProfileClient{
		CrossServerProfileServiceClient: multiSIDLocalProfileClient{srv: profSrv},
	}

	outCtx := grpcmd.NewOutgoingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxUID, strconv.FormatInt(sidExpectedUID, 10),
		xcontext.CtxOID, strconv.FormatInt(sidExpectedUID, 10),
		xcontext.CtxSID, strconv.FormatInt(multiSIDPrimaryID, 10),
		xcontext.CtxColor, sidExpectedColor,
		xcontext.CtxGateReferer, "grpc://127.0.0.1:0#1",
	))
	resp, err := obs.ReadCrossServerSelfProfile(outCtx, &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.NoError(t, err)
	require.Equal(t, multiSIDPeerID, resp.GetSid())
	require.Equal(t, multiSIDNamePeer, resp.GetName())

	snaps := obs.snapshots()
	require.Len(t, snaps, 1)
	require.False(t, snaps[0].failed)
	require.Equal(t, strconv.FormatInt(sidExpectedUID, 10), snaps[0].uid)
	require.Equal(t, strconv.FormatInt(sidExpectedUID, 10), snaps[0].oid)
	require.Equal(t, "1", snaps[0].sourceSID)
	require.Equal(t, sidExpectedColor, snaps[0].color)
	require.Equal(t, multiSIDPeerID, snaps[0].targetSID)
	require.Equal(t, multiSIDPeerID, snaps[0].respSID)
	require.Equal(t, multiSIDNamePeer, snaps[0].respName)

	// Missing metadata must be recorded as failed.
	_, err = obs.ReadCrossServerSelfProfile(t.Context(), &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.Error(t, err)
	snaps = obs.snapshots()
	require.Len(t, snaps, 2)
	require.True(t, snaps[1].failed)
	require.Equal(t, codes.PermissionDenied, snaps[1].errCode)
}

type multiSIDLocalProfileClient struct {
	srv playerv1.CrossServerProfileServiceServer
}

func (c multiSIDLocalProfileClient) ReadCrossServerSelfProfile(
	ctx context.Context,
	in *playerv1.ReadCrossServerSelfProfileRequest,
	_ ...grpc.CallOption,
) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
	md, _ := grpcmd.FromOutgoingContext(ctx)
	return c.srv.ReadCrossServerSelfProfile(grpcmd.NewIncomingContext(ctx, md), in)
}

func TestMultiSIDCommandFailsBeforeStdinWithoutEnv(t *testing.T) {
	t.Setenv(multiSIDEnvName, "1")
	require.NoError(t, os.Unsetenv(multiSIDEnvName))

	fs := flag.NewFlagSet("janus-room", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ms := fs.Bool("multi-sid", false, "")
	p1 := staticService{name: playerService}
	p7 := staticService{name: playerService}
	fs.StringVar(&p1.addr, "addr", "", "")
	fs.StringVar(&p1.boot, "boot", "", "")
	fs.StringVar(&p7.addr, "peer-addr", "", "")
	fs.StringVar(&p7.boot, "peer-boot", "", "")
	require.NoError(t, fs.Parse([]string{
		"--multi-sid",
		"--addr", "127.0.0.1:22001",
		"--boot", "player-1",
		"--peer-addr", "127.0.0.1:22007",
		"--peer-boot", "player-7",
	}))
	require.True(t, *ms)

	var out bytes.Buffer
	err := multiSIDRunCommand(fs, p1, p7, sidTestErrReader{err: errors.New("should-not-read")}, &out)
	require.ErrorIs(t, err, errMultiSIDEnvRequired)
	require.Empty(t, out.String())
}

// multiSIDTestProfileServer is a test-only CrossServerProfileService backend
// that reads the committed name from its paired sidTestPlayerServer without
// triggering any Tunnel activation or write.
type multiSIDTestProfileServer struct {
	playerv1.UnimplementedCrossServerProfileServiceServer
	player         *sidTestPlayerServer
	allowedSources map[int64]bool
	overrideName   string
	forceNotFound  bool
	extraSideEff   func()

	mu    sync.Mutex
	calls int
}

func (s *multiSIDTestProfileServer) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *multiSIDTestProfileServer) ReadCrossServerSelfProfile(
	ctx context.Context,
	req *playerv1.ReadCrossServerSelfProfileRequest,
) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()

	if s.extraSideEff != nil {
		s.extraSideEff()
	}
	if req.GetTargetSid() != s.player.wantSID {
		return nil, status.Error(codes.PermissionDenied, "target sid mismatch")
	}
	md, _ := grpcmd.FromIncomingContext(ctx)
	srcSIDRaw := sidSingleMetadata(md, xcontext.CtxSID)
	srcSID, err := strconv.ParseInt(srcSIDRaw, 10, 64)
	if err != nil || !s.allowedSources[srcSID] {
		return nil, status.Error(codes.PermissionDenied, "source sid not allowed")
	}
	if sidSingleMetadata(md, xcontext.CtxUID) == "" || sidSingleMetadata(md, xcontext.CtxOID) != sidSingleMetadata(md, xcontext.CtxUID) {
		return nil, status.Error(codes.InvalidArgument, "invalid uid/oid metadata")
	}
	if sidSingleMetadata(md, xcontext.CtxColor) != sidExpectedColor {
		return nil, status.Error(codes.PermissionDenied, "color mismatch")
	}
	if sidSingleMetadata(md, xcontext.CtxGateReferer) == "" {
		return nil, status.Error(codes.PermissionDenied, "missing gate identity")
	}
	if s.forceNotFound {
		return nil, status.Error(codes.NotFound, "profile not found")
	}

	_, _, name := s.player.snapshot()
	if s.overrideName != "" {
		name = s.overrideName
	}
	if name == "" {
		return nil, status.Error(codes.NotFound, "profile not found")
	}
	return &playerv1.ReadCrossServerSelfProfileResponse{
		Sid:  s.player.wantSID,
		Name: name,
	}, nil
}

func multiSIDTestStartPlayerNode(t *testing.T, p *sidTestPlayerServer, prof *multiSIDTestProfileServer) (staticService, func()) {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	playerv1.RegisterTunnelServiceServer(gs, p)
	playerv1.RegisterCrossServerProfileServiceServer(gs, prof)
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(gs, hs)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = gs.Serve(lis)
	}()
	return staticService{name: playerService, addr: lis.Addr().String(), boot: p.boot}, func() {
		gs.Stop()
		_ = lis.Close()
		<-done
	}
}

func multiSIDTestIssueInput(t *testing.T, creds *sidCredentials) *multiSIDInput {
	t.Helper()
	login1, err := creds.issueTicket(sidExpectedUID, multiSIDPrimaryID, sidExpectedColor)
	require.NoError(t, err)
	reissued1, err := creds.issueTicket(sidExpectedUID, multiSIDPrimaryID, sidExpectedColor)
	require.NoError(t, err)
	login7, err := creds.issueTicket(sidExpectedUID, multiSIDPeerID, sidExpectedColor)
	require.NoError(t, err)
	reissued7, err := creds.issueTicket(sidExpectedUID, multiSIDPeerID, sidExpectedColor)
	require.NoError(t, err)
	return &multiSIDInput{
		aesKey: sidTestHexKey,
		sid1: &sidInput{
			aesKey: sidTestHexKey, uid: sidExpectedUID, color: sidExpectedColor, sid: multiSIDPrimaryID,
			loginToken: login1, reissuedToken: reissued1,
		},
		sid7: &sidInput{
			aesKey: sidTestHexKey, uid: sidExpectedUID, color: sidExpectedColor, sid: multiSIDPeerID,
			loginToken: login7, reissuedToken: reissued7,
		},
	}
}

func TestMultiSIDFormalGatewayLoopback(t *testing.T) {
	t.Setenv(multiSIDEnvName, "1")
	creds := sidTestCreds(t)
	input := multiSIDTestIssueInput(t, creds)

	p1Backend := &sidTestPlayerServer{wantSID: multiSIDPrimaryID, boot: "ms-formal-p1"}
	p7Backend := &sidTestPlayerServer{wantSID: multiSIDPeerID, boot: "ms-formal-p7"}
	prof1Srv := &multiSIDTestProfileServer{player: p1Backend, allowedSources: map[int64]bool{}}
	prof7Srv := &multiSIDTestProfileServer{player: p7Backend, allowedSources: map[int64]bool{multiSIDPrimaryID: true}}

	svc1, stop1 := multiSIDTestStartPlayerNode(t, p1Backend, prof1Srv)
	defer stop1()
	svc7, stop7 := multiSIDTestStartPlayerNode(t, p7Backend, prof7Srv)
	defer stop7()

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	var out bytes.Buffer
	require.NoError(t, multiSIDRunWithCredentials(ctx, svc1, svc7, input, creds, &out))
	require.Equal(t, multiSIDOKLine+"\n", out.String())

	acts1, _, name1 := p1Backend.snapshot()
	acts7, _, name7 := p7Backend.snapshot()
	require.Equal(t, 2, acts1)
	require.Equal(t, multiSIDNamePrimary, name1)
	require.Equal(t, 2, acts7)
	require.Equal(t, multiSIDNamePeer, name7)
	require.Zero(t, prof1Srv.callCount())
	require.Equal(t, 1, prof7Srv.callCount())
}

type multiSIDFormalHarnessOpts struct {
	overridePeerName   string
	forceNotFound      bool
	losePrimaryOnCold  bool
	losePeerOnCold     bool
	reusePeerActID     bool
	allowReverseOnGW7  bool
	allowReverseOnSrv1 bool
	injectTargetCmd    bool
}

func runMultiSIDFormalScenarioWithOpts(t *testing.T, opts multiSIDFormalHarnessOpts) error {
	t.Helper()
	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	creds := sidTestCreds(t)
	input := multiSIDTestIssueInput(t, creds)

	p1Backend := &sidTestPlayerServer{wantSID: multiSIDPrimaryID, boot: "ms-neg-p1", loseNameOnReload: opts.losePrimaryOnCold}
	p7Backend := &sidTestPlayerServer{wantSID: multiSIDPeerID, boot: "ms-neg-p7", loseNameOnReload: opts.losePeerOnCold, reuseActivation: opts.reusePeerActID}
	prof1Sources := map[int64]bool{}
	if opts.allowReverseOnSrv1 {
		prof1Sources[multiSIDPeerID] = true
	}
	prof1Srv := &multiSIDTestProfileServer{player: p1Backend, allowedSources: prof1Sources}
	prof7Srv := &multiSIDTestProfileServer{
		player:         p7Backend,
		allowedSources: map[int64]bool{multiSIDPrimaryID: true},
		overrideName:   opts.overridePeerName,
		forceNotFound:  opts.forceNotFound,
	}

	svc1, stopRPC1 := multiSIDTestStartPlayerNode(t, p1Backend, prof1Srv)
	defer stopRPC1()
	svc7, stopRPC7 := multiSIDTestStartPlayerNode(t, p7Backend, prof7Srv)
	defer stopRPC7()

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	disc, err := newMultiSIDDiscovery(svc1, svc7)
	require.NoError(t, err)
	boots := []string{svc1.boot, svc7.boot}
	until := time.Now().Add(12 * time.Second)
	gate1, withdraw1 := probe.NewLoopbackGateWithBoots(boots, nil, until)
	defer withdraw1()
	gate7, withdraw7 := probe.NewLoopbackGateWithBoots(boots, nil, until)
	defer withdraw7()

	cc1, obs1, profObs1To7, err := multiSIDDialPlayer(ctx, disc, gate1, "gw1")
	require.NoError(t, err)
	defer func() { _ = cc1.Close() }()
	cc7, obs7, profObs7To1, err := multiSIDDialPlayer(ctx, disc, gate7, "gw7")
	require.NoError(t, err)
	defer func() { _ = cc7.Close() }()

	if opts.injectTargetCmd {
		prof7Srv.extraSideEff = func() {
			obs7.mu.Lock()
			if len(obs7.records) > 0 {
				obs7.records[len(obs7.records)-1].businessSent++
			}
			obs7.mu.Unlock()
		}
	}

	gw1Srv, gw1Addr, err := multiSIDStartGateway(ctx, multiSIDPrimaryID, obs1, gate1, service.CrossServerProfileConfig{
		MultiSID: true,
		Targets:  []int64{multiSIDPeerID},
		Client:   profObs1To7,
	})
	require.NoError(t, err)
	defer func() { _ = sidStopGateway(gw1Srv) }()

	var gw7Targets []int64
	if opts.allowReverseOnGW7 {
		gw7Targets = []int64{multiSIDPrimaryID}
	}
	gw7Srv, gw7Addr, err := multiSIDStartGateway(ctx, multiSIDPeerID, obs7, gate7, service.CrossServerProfileConfig{
		MultiSID: true,
		Targets:  gw7Targets,
		Client:   profObs7To1,
	})
	require.NoError(t, err)
	defer func() { _ = sidStopGateway(gw7Srv) }()

	return multiSIDVerifyScenario(ctx, gw1Addr, gw7Addr, obs1, obs7, profObs7To1, profObs1To7, input, creds)
}

func TestMultiSIDFormalScenarioNegatives(t *testing.T) {
	t.Setenv(multiSIDEnvName, "1")

	t.Run("wrong_cross_server_name_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{overridePeerName: "WrongPeerName"})
		require.ErrorContains(t, err, "跨服只读回包昵称")
	})

	t.Run("target_not_found_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{forceNotFound: true})
		require.ErrorContains(t, err, "ErrNotFound")
	})

	t.Run("target_tunnel_side_effect_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{injectTargetCmd: true})
		require.ErrorContains(t, err, "额外业务写入")
	})

	t.Run("reverse_read_allowed_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{allowReverseOnGW7: true, allowReverseOnSrv1: true})
		require.ErrorContains(t, err, "预期 ErrForbidden")
	})

	t.Run("reverse_read_reaches_server1_rejected_still_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{allowReverseOnGW7: true, allowReverseOnSrv1: false})
		require.ErrorContains(t, err, "不应触达 1 服 Unary 服务")
	})

	t.Run("cold_read_lost_primary_name_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{losePrimaryOnCold: true})
		require.ErrorContains(t, err, "1 服冷读昵称")
	})

	t.Run("cold_read_lost_peer_name_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{losePeerOnCold: true})
		require.ErrorContains(t, err, "7 服冷读昵称")
	})

	t.Run("same_activation_id_fails", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{reusePeerActID: true})
		require.ErrorContains(t, err, "相同 activation_id")
	})
}

func TestMultiSIDReadCrossServerProfileWire(t *testing.T) {
	t.Parallel()

	runExchange := func(t *testing.T, buildReply func(req *pkt.Packet) *pkt.Packet) (*msg.SCCrossServerProfile, int32, error) {
		t.Helper()
		clientConn, serverConn := net.Pipe()
		defer func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		}()
		srvCodec := frame.New(serverConn)
		errCh := make(chan error, 1)
		go func() {
			raw, release, err := srvCodec.Decode()
			if err != nil {
				errCh <- err
				return
			}
			var req pkt.Packet
			uErr := proto.Unmarshal(raw, &req)
			release()
			if uErr != nil {
				errCh <- uErr
				return
			}
			if req.Mod != int32(mod.ModuleID_User) || req.Seq != int32(seq.UserSeq_CrossServerProfile) || req.RouteId != 0 || req.DataVersion != 0 {
				errCh <- fmt.Errorf("unexpected request packet: %+v", &req)
				return
			}
			var cs msg.CSCrossServerProfile
			if err := proto.Unmarshal(req.Data, &cs); err != nil {
				errCh <- err
				return
			}
			if cs.GetTargetSid() != multiSIDPeerID {
				errCh <- fmt.Errorf("unexpected target_sid=%d", cs.GetTargetSid())
				return
			}
			reply := buildReply(&req)
			wire, err := proto.Marshal(reply)
			if err != nil {
				errCh <- err
				return
			}
			errCh <- srvCodec.Encode(wire)
		}()

		cli := &roomClient{
			uid:    sidExpectedUID,
			codec:  frame.New(clientConn),
			cipher: xnet.NewUnCryptor(),
			index:  4,
		}
		reply, err := multiSIDReadCrossServerProfile(t.Context(), cli, multiSIDPeerID)
		require.NoError(t, <-errCh)
		return reply, cli.index, err
	}

	t.Run("valid_reply_matches_formal_route_id_zero", func(t *testing.T) {
		t.Parallel()
		reply, nextIdx, err := runExchange(t, func(req *pkt.Packet) *pkt.Packet {
			body, mErr := proto.Marshal(&msg.SCCrossServerProfile{
				Code:      msg.SCCrossServerProfile_Succeeded,
				TargetSid: multiSIDPeerID,
				Name:      multiSIDNamePeer,
			})
			require.NoError(t, mErr)
			return &pkt.Packet{
				Mod: req.Mod, Seq: req.Seq, Index: req.Index, ConnId: req.ConnId,
				Obj: sidExpectedUID, RouteId: 0, Data: body,
			}
		})
		require.NoError(t, err)
		require.Equal(t, int32(5), nextIdx)
		require.Equal(t, msg.SCCrossServerProfile_Succeeded, reply.GetCode())
		require.Equal(t, multiSIDPeerID, reply.GetTargetSid())
		require.Equal(t, multiSIDNamePeer, reply.GetName())
	})

	t.Run("nonzero_route_id_rejected", func(t *testing.T) {
		t.Parallel()
		_, nextIdx, err := runExchange(t, func(req *pkt.Packet) *pkt.Packet {
			body, mErr := proto.Marshal(&msg.SCCrossServerProfile{
				Code: msg.SCCrossServerProfile_Succeeded, TargetSid: multiSIDPeerID, Name: multiSIDNamePeer,
			})
			require.NoError(t, mErr)
			return &pkt.Packet{
				Mod: req.Mod, Seq: req.Seq, Index: req.Index,
				Obj: sidExpectedUID, RouteId: sidExpectedUID, Data: body,
			}
		})
		require.ErrorContains(t, err, "回包不匹配")
		require.Equal(t, int32(4), nextIdx)
	})

	t.Run("unknown_protobuf_field_rejected", func(t *testing.T) {
		t.Parallel()
		_, nextIdx, err := runExchange(t, func(req *pkt.Packet) *pkt.Packet {
			body, mErr := proto.Marshal(&msg.SCCrossServerProfile{
				Code: msg.SCCrossServerProfile_Succeeded, TargetSid: multiSIDPeerID, Name: multiSIDNamePeer,
			})
			require.NoError(t, mErr)
			body = protowire.AppendTag(body, 99, protowire.VarintType)
			body = protowire.AppendVarint(body, 1)
			return &pkt.Packet{
				Mod: req.Mod, Seq: req.Seq, Index: req.Index,
				Obj: sidExpectedUID, RouteId: 0, Data: body,
			}
		})
		require.ErrorContains(t, err, "未知字段")
		require.Equal(t, int32(4), nextIdx)
	})
}
