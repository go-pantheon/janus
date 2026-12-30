package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-net/tcp/frame"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gatev1 "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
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

func TestMultiSIDRouteStoreAndPublicationCheck(t *testing.T) {
	t.Parallel()

	t.Run("shared_store_scoped_keys_and_renewal_isolation", func(t *testing.T) {
		t.Parallel()
		store := newMultiSIDRouteStore()
		now := time.Date(2026, 12, 30, 23, 0, 0, 0, time.UTC)
		store.nowFunc = func() time.Time { return now }

		rt1, err := multiSIDNewRouteTable(store, multiSIDPrimaryID, multiSIDGate1Endpoint)
		require.NoError(t, err)
		rt7, err := multiSIDNewRouteTable(store, multiSIDPeerID, multiSIDGate7Endpoint)
		require.NoError(t, err)

		pub := &multiSIDPublicationCheck{
			store: store,
			rt1:   rt1,
			rt7:   rt7,
			ep1:   multiSIDGate1Endpoint,
			ep7:   multiSIDGate7Endpoint,
		}
		key1, key7, legacyKey, err := pub.verifyScopedKeys(sidExpectedColor, sidExpectedUID)
		require.NoError(t, err)
		require.Equal(t, "r_janus.gate.interface.sid.1_{blue}_{1114368}", key1)
		require.Equal(t, "r_janus.gate.interface.sid.7_{blue}_{1114368}", key7)
		require.Equal(t, "r_janus.gate.interface_{blue}_{1114368}", legacyKey)

		// Formal AddRouteTable uses per-instance PublicationEndpoint without mutating global profile.
		require.NoError(t, router.AddRouteTable(t.Context(), rt1, sidExpectedColor, sidExpectedUID))
		require.NoError(t, router.AddRouteTable(t.Context(), rt7, sidExpectedColor, sidExpectedUID))
		require.NoError(t, pub.verifyConcurrentOnline(t.Context(), sidExpectedColor, sidExpectedUID, key1, key7, legacyKey, "init"))

		// Second publication (reconnect).
		require.NoError(t, router.AddRouteTable(t.Context(), rt1, sidExpectedColor, sidExpectedUID))
		require.NoError(t, router.AddRouteTable(t.Context(), rt7, sidExpectedColor, sidExpectedUID))

		// Advance past half TTL and trigger RenewSelf with each gateway's own endpoint.
		now = now.Add(multiSIDRouteTTL / 2)
		require.NoError(t, rt1.RenewSelf(t.Context(), sidExpectedColor, sidExpectedUID, multiSIDGate1Endpoint))
		require.NoError(t, rt7.RenewSelf(t.Context(), sidExpectedColor, sidExpectedUID, multiSIDGate7Endpoint))
		require.NoError(t, pub.verifyConcurrentOnline(t.Context(), sidExpectedColor, sidExpectedUID, key1, key7, legacyKey, "renewed"))

		// Advance past original TTL; renewed entries remain alive.
		now = now.Add(multiSIDRouteTTL / 2)
		require.NoError(t, pub.verifyConcurrentOnline(t.Context(), sidExpectedColor, sidExpectedUID, key1, key7, legacyKey, "after_orig_ttl"))
		require.NoError(t, multiSIDCheckRouteRecords(store, key1, multiSIDGate1Endpoint, key7, multiSIDGate7Endpoint, legacyKey, 2))

		// Mismatched endpoint on RenewSelf fails with ErrRouteTableValueNotSame and is caught by record check.
		rt1Wrong, err := multiSIDNewRouteTable(store, multiSIDPrimaryID, multiSIDGate7Endpoint)
		require.NoError(t, err)
		err = rt1Wrong.RenewSelf(t.Context(), sidExpectedColor, sidExpectedUID, multiSIDGate7Endpoint)
		require.ErrorIs(t, err, xerrors.ErrRouteTableValueNotSame)
		require.ErrorContains(t, multiSIDCheckRouteRecords(store, key1, multiSIDGate1Endpoint, key7, multiSIDGate7Endpoint, legacyKey, 2), "RenewSelf 失败")

		// Expiration removes entry cleanly.
		now = now.Add(multiSIDRouteTTL)
		_, err = store.Get(t.Context(), key1)
		require.ErrorIs(t, err, xerrors.ErrRouteTableNotFound)
	})

	t.Run("record_checker_rejects_missing_renewal_or_legacy_key", func(t *testing.T) {
		t.Parallel()
		key1 := multiSIDExpectedRouteKey(multiSIDPrimaryID, sidExpectedColor, sidExpectedUID)
		key7 := multiSIDExpectedRouteKey(multiSIDPeerID, sidExpectedColor, sidExpectedUID)
		legacyKey := multiSIDLegacyRouteKey(sidExpectedColor, sidExpectedUID)

		storeNoRenew := newMultiSIDRouteStore()
		require.NoError(t, storeNoRenew.Set(t.Context(), key1, multiSIDGate1Endpoint, multiSIDRouteTTL))
		require.NoError(t, storeNoRenew.Set(t.Context(), key7, multiSIDGate7Endpoint, multiSIDRouteTTL))
		require.ErrorContains(t, multiSIDCheckRouteRecords(storeNoRenew, key1, multiSIDGate1Endpoint, key7, multiSIDGate7Endpoint, legacyKey, 1), "正式续期")

		storeLegacy := newMultiSIDRouteStore()
		require.NoError(t, storeLegacy.Set(t.Context(), key1, multiSIDGate1Endpoint, multiSIDRouteTTL))
		require.NoError(t, storeLegacy.Set(t.Context(), legacyKey, multiSIDGate1Endpoint, multiSIDRouteTTL))
		require.ErrorContains(t, multiSIDCheckRouteRecords(storeLegacy, key1, multiSIDGate1Endpoint, key7, multiSIDGate7Endpoint, legacyKey, 1), "不得写入旧键")

		storeWrongEP := newMultiSIDRouteStore()
		require.NoError(t, storeWrongEP.Set(t.Context(), key1, multiSIDGate7Endpoint, multiSIDRouteTTL))
		require.ErrorContains(t, multiSIDCheckRouteRecords(storeWrongEP, key1, multiSIDGate1Endpoint, key7, multiSIDGate7Endpoint, legacyKey, 1), "1 服路由 Set 端点")
	})

	t.Run("wait_renewed_wakes_and_respects_timeout", func(t *testing.T) {
		t.Parallel()
		store := newMultiSIDRouteStore()
		key1 := multiSIDExpectedRouteKey(multiSIDPrimaryID, sidExpectedColor, sidExpectedUID)
		require.NoError(t, store.Set(t.Context(), key1, multiSIDGate1Endpoint, multiSIDRouteTTL))

		timeoutCtx, cancelTimeout := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancelTimeout()
		require.ErrorIs(t, store.waitRenewed(timeoutCtx, key1, multiSIDGate1Endpoint, 1), context.DeadlineExceeded)

		done := make(chan error, 1)
		go func() {
			done <- store.waitRenewed(t.Context(), key1, multiSIDGate1Endpoint, 1)
		}()
		require.NoError(t, store.ExpireIfSame(t.Context(), key1, multiSIDGate1Endpoint, multiSIDRouteTTL))
		require.NoError(t, <-done)
	})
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

	statusStr := strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10)
	uidStr := strconv.FormatInt(sidExpectedUID, 10)

	// 1. All 5 required metadata WITHOUT Referer must succeed (Referer is optional).
	ctxNoRef := grpcmd.NewOutgoingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxStatus, statusStr,
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxSID, strconv.FormatInt(multiSIDPrimaryID, 10),
		xcontext.CtxColor, sidExpectedColor,
	))
	resp, err := obs.ReadCrossServerSelfProfile(ctxNoRef, &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.NoError(t, err)
	require.Equal(t, multiSIDPeerID, resp.GetSid())
	require.Equal(t, multiSIDNamePeer, resp.GetName())

	// 2. All 5 required metadata WITH valid optional Referer must also succeed.
	ctxWithRef := grpcmd.NewOutgoingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxStatus, statusStr,
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxSID, strconv.FormatInt(multiSIDPrimaryID, 10),
		xcontext.CtxColor, sidExpectedColor,
		xcontext.CtxReferer, "127.0.0.1:19101#1",
		xcontext.CtxGateReferer, "127.0.0.1:19101#1",
	))
	resp2, err := obs.ReadCrossServerSelfProfile(ctxWithRef, &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.NoError(t, err)
	require.Equal(t, multiSIDNamePeer, resp2.GetName())

	snaps := obs.snapshots()
	require.Len(t, snaps, 2)
	for _, snap := range snaps {
		require.False(t, snap.failed)
		require.False(t, snap.invalidReferer)
		require.Equal(t, statusStr, snap.status)
		require.Equal(t, uidStr, snap.uid)
		require.Equal(t, uidStr, snap.oid)
		require.Equal(t, "1", snap.sourceSID)
		require.Equal(t, sidExpectedColor, snap.color)
		require.Equal(t, multiSIDPeerID, snap.targetSID)
		require.Equal(t, multiSIDPeerID, snap.respSID)
		require.Equal(t, multiSIDNamePeer, snap.respName)
	}
	require.Empty(t, snaps[0].gateReferer)
	require.Equal(t, "127.0.0.1:19101#1", snaps[1].gateReferer)

	// 3. Missing or invalid CtxStatus must fail.
	ctxNoStatus := grpcmd.NewOutgoingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxSID, "1",
		xcontext.CtxColor, sidExpectedColor,
	))
	_, err = obs.ReadCrossServerSelfProfile(ctxNoStatus, &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	ctxBadStatus := grpcmd.NewOutgoingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxStatus, "2",
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxSID, "1",
		xcontext.CtxColor, sidExpectedColor,
	))
	_, err = obs.ReadCrossServerSelfProfile(ctxBadStatus, &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	// 4. Malformed optional Referer (blank or multi-valued) must fail and be flagged.
	ctxMultiRef := grpcmd.NewOutgoingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxStatus, statusStr,
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxSID, "1",
		xcontext.CtxColor, sidExpectedColor,
		xcontext.CtxGateReferer, "127.0.0.1:19101#1",
		xcontext.CtxGateReferer, "127.0.0.1:19107#2",
	))
	_, err = obs.ReadCrossServerSelfProfile(ctxMultiRef, &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	snaps = obs.snapshots()
	require.True(t, snaps[len(snaps)-1].invalidReferer)
	require.True(t, snaps[len(snaps)-1].failed)

	ctxBlankRef := grpcmd.NewOutgoingContext(t.Context(), grpcmd.Pairs(
		xcontext.CtxStatus, statusStr,
		xcontext.CtxUID, uidStr,
		xcontext.CtxOID, uidStr,
		xcontext.CtxSID, "1",
		xcontext.CtxColor, sidExpectedColor,
		xcontext.CtxReferer, "   ",
	))
	_, err = obs.ReadCrossServerSelfProfile(ctxBlankRef, &playerv1.ReadCrossServerSelfProfileRequest{TargetSid: multiSIDPeerID})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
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
	wantStatus := strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10)
	if sidSingleMetadata(md, xcontext.CtxStatus) != wantStatus {
		return nil, status.Error(codes.PermissionDenied, "invalid gate status")
	}
	srcSIDRaw := sidSingleMetadata(md, xcontext.CtxSID)
	srcSID, err := service.ParseServerID(srcSIDRaw)
	if err != nil || !s.allowedSources[srcSID] {
		return nil, status.Error(codes.PermissionDenied, "source sid not allowed")
	}
	uidRaw := sidSingleMetadata(md, xcontext.CtxUID)
	uidVal, uidErr := service.ParseServerID(uidRaw)
	if uidErr != nil || uidVal <= 0 || sidSingleMetadata(md, xcontext.CtxOID) != uidRaw {
		return nil, status.Error(codes.InvalidArgument, "invalid uid/oid metadata")
	}
	if sidSingleMetadata(md, xcontext.CtxColor) != sidExpectedColor {
		return nil, status.Error(codes.PermissionDenied, "color mismatch")
	}
	if _, err := multiSIDOptionalSingleMetadata(md, xcontext.CtxReferer); err != nil {
		return nil, status.Error(codes.PermissionDenied, "invalid referer metadata")
	}
	if _, err := multiSIDOptionalSingleMetadata(md, xcontext.CtxGateReferer); err != nil {
		return nil, status.Error(codes.PermissionDenied, "invalid gate referer metadata")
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
	unscopedRouteTable bool
}

func runMultiSIDFormalScenarioWithOpts(t *testing.T, opts multiSIDFormalHarnessOpts) error {
	t.Helper()
	multiSIDEnsureProfileInit()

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

	sharedStore := newMultiSIDRouteStore()
	multiScope := !opts.unscopedRouteTable
	rt1, err := router.NewScopedRouteTable(sharedStore, multiSIDRouteServiceName, multiScope, multiSIDPrimaryID, multiSIDRouteTTL)
	require.NoError(t, err)
	rt1.PublicationEndpoint = multiSIDGate1Endpoint
	rt7, err := router.NewScopedRouteTable(sharedStore, multiSIDRouteServiceName, multiScope, multiSIDPeerID, multiSIDRouteTTL)
	require.NoError(t, err)
	rt7.PublicationEndpoint = multiSIDGate7Endpoint

	pub := &multiSIDPublicationCheck{
		store: sharedStore,
		rt1:   rt1,
		rt7:   rt7,
		ep1:   multiSIDGate1Endpoint,
		ep7:   multiSIDGate7Endpoint,
	}

	gw1Srv, gw1Addr, err := multiSIDStartGateway(ctx, multiSIDPrimaryID, rt1, obs1, gate1, service.CrossServerProfileConfig{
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
	gw7Srv, gw7Addr, err := multiSIDStartGateway(ctx, multiSIDPeerID, rt7, obs7, gate7, service.CrossServerProfileConfig{
		MultiSID: true,
		Targets:  gw7Targets,
		Client:   profObs7To1,
	})
	require.NoError(t, err)
	defer func() { _ = sidStopGateway(gw7Srv) }()

	return multiSIDVerifyScenario(ctx, gw1Addr, gw7Addr, obs1, obs7, profObs7To1, profObs1To7, pub, input, creds)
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

	t.Run("unscoped_route_table_rejected", func(t *testing.T) {
		t.Setenv(multiSIDEnvName, "1")
		err := runMultiSIDFormalScenarioWithOpts(t, multiSIDFormalHarnessOpts{unscopedRouteTable: true})
		require.ErrorContains(t, err, "1 服路由键应为")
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
