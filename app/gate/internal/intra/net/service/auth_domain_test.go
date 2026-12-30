package service

import (
	"context"
	"encoding/base64"
	"log/slog"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
)

func buildHandshakePack(t *testing.T, tok *gate.AuthToken, csSID int64, encrypted bool) xnet.Pack {
	t.Helper()
	c, err := tokenCipher()
	require.NoError(t, err)
	raw, err := c.Encrypt(encode(t, tok))
	require.NoError(t, err)
	cs := &msg.CSHandshake{
		Token:     base64.URLEncoding.EncodeToString(raw),
		Timestamp: time.Now().Unix(),
		ServerId:  csSID,
	}
	if encrypted {
		_, pub, err := ecdh.GenKeyPair()
		require.NoError(t, err)
		sig, err := security.SignECDHSvrPubKey(pub[:])
		require.NoError(t, err)
		cs.Pub = pub[:]
		cs.Sign = sig
	}
	return encode(t, &pkt.Packet{
		Mod:    int32(mod.ModuleID_System),
		Seq:    int32(seq.SystemSeq_Handshake),
		ConnId: 7,
		Data:   encode(t, cs),
	})
}

func validTestToken(uid, sid int64, color string, location int32) *gate.AuthToken {
	return &gate.AuthToken{
		AccountId: uid,
		ServerId:  sid,
		Color:     color,
		Location:  location,
		Status:    gate.OnlineStatus_ONLINE_STATUS_GATE,
		Timeout:   time.Now().Add(time.Minute).Unix(),
	}
}

//nolint:paralleltest // mutates process-wide PANTHEON_SID env
func TestParseAndResolveServerID(t *testing.T) {
	t.Setenv(ServerIDEnv, "1")
	require.NoError(t, os.Unsetenv(ServerIDEnv))
	cfg, err := ResolveServerIDFromEnv()
	require.NoError(t, err)
	require.Equal(t, ServerIDConfig{ID: DefaultServerID, Explicit: false}, cfg)

	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"1", 1},
		{"7", 7},
		{strconv.FormatInt(math.MaxInt64, 10), math.MaxInt64},
	} {
		t.Setenv(ServerIDEnv, tc.raw)
		cfg, err := ResolveServerIDFromEnv()
		require.NoError(t, err, "raw=%q", tc.raw)
		require.Equal(t, ServerIDConfig{ID: tc.want, Explicit: true}, cfg)
	}

	const rawInvalidSID = "INVALID_RAW_SID_9988"
	for _, bad := range []string{
		"", "0", "-1", "-7", "+1", "+7", "01", "07", " 1", "1 ", "1\n", "1\t",
		"1_0", "1.0", "9223372036854775808", "abc", rawInvalidSID,
	} {
		t.Setenv(ServerIDEnv, bad)
		_, err := ResolveServerIDFromEnv()
		require.Error(t, err, "bad=%q", bad)
		require.NotContains(t, err.Error(), rawInvalidSID)
	}
}

//nolint:paralleltest // mutates process-wide PANTHEON_SID and PANTHEON_GUILD env
func TestNewGatewayServiceForDomainAndFromEnvValidation(t *testing.T) {
	t.Setenv(ServerIDEnv, "1")
	require.NoError(t, os.Unsetenv(ServerIDEnv))
	t.Setenv(GuildEnabledEnv, "0")
	require.NoError(t, os.Unsetenv(GuildEnabledEnv))

	logger := slog.New(slog.DiscardHandler)

	// Valid strict domains succeed.
	for _, tc := range []struct {
		sid   int64
		color string
		zone  uint32
	}{
		{1, "blue", 1},
		{7, "blue", 1},
		{5, "green", 2},
		{math.MaxInt64, "prod-blue-1", math.MaxInt32},
	} {
		svc, err := NewGatewayServiceForDomain(logger, &conf.Label{Encrypted: true}, nil, nil, nil, nil, tc.sid, tc.color, tc.zone)
		require.NoError(t, err)
		require.Equal(t, tc.sid, svc.ServerID())
		require.Equal(t, tc.color, svc.AuthColor())
		require.Equal(t, tc.zone, svc.AuthZone())
	}

	// Invalid strict domains fail construction.
	for _, tc := range []struct {
		sid   int64
		color string
		zone  uint32
	}{
		{0, "blue", 1},
		{-7, "blue", 1},
		{math.MinInt64, "blue", 1},
		{1, "", 1},
		{1, "BLUE", 1},
		{1, "1blue", 1},
		{1, "-blue", 1},
		{1, "blue_1", 1},
		{1, "bad color", 1},
		{1, "a01234567890123456789012345678901", 1},
		{1, "blue", 0},
		{1, "blue", uint32(math.MaxInt32) + 1},
		{1, "blue", math.MaxUint32},
	} {
		_, err := NewGatewayServiceForDomain(logger, &conf.Label{}, nil, nil, nil, nil, tc.sid, tc.color, tc.zone)
		require.Error(t, err, "tc=%+v", tc)
	}

	// NewGatewayServiceFromEnv validates label, zone (allowing baseline 0..MaxInt32), and PANTHEON_SID.
	_, err := NewGatewayServiceFromEnv(logger, nil, nil, nil, nil, nil)
	require.Error(t, err)
	_, err = NewGatewayServiceFromEnv(logger, &conf.Label{Color: "", Zone: 1}, nil, nil, nil, nil)
	require.Error(t, err)
	_, err = NewGatewayServiceFromEnv(logger, &conf.Label{Color: "BLUE", Zone: 1}, nil, nil, nil, nil)
	require.Error(t, err)
	_, err = NewGatewayServiceFromEnv(logger, &conf.Label{Color: "local", Zone: uint32(math.MaxInt32) + 1}, nil, nil, nil, nil)
	require.Error(t, err)

	// Baseline default color="local" and zone=0 with unset PANTHEON_SID succeeds.
	svcBaseline, err := NewGatewayServiceFromEnv(logger, &conf.Label{Color: "local", Zone: 0}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(1), svcBaseline.ServerID())
	require.Equal(t, "local", svcBaseline.AuthColor())
	require.Equal(t, uint32(0), svcBaseline.AuthZone())

	// Fixed at construction: changing PANTHEON_SID later does not mutate an existing Service instance.
	t.Setenv(ServerIDEnv, "7")
	svc7, err := NewGatewayServiceFromEnv(logger, &conf.Label{Color: "blue", Zone: 1}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(7), svc7.ServerID())
	t.Setenv(ServerIDEnv, "99")
	require.Equal(t, int64(7), svc7.ServerID())
	_, ss, err := svc7.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 7, "blue", 1), 0, false))
	require.NoError(t, err)
	require.Equal(t, int64(7), ss.SID())

	// Invalid PANTHEON_SID fails NewGatewayServiceFromEnv and causes legacy NewGatewayService to fail closed on Auth.
	t.Setenv(ServerIDEnv, "01")
	_, err = NewGatewayServiceFromEnv(logger, &conf.Label{Color: "blue", Zone: 1}, nil, nil, nil, nil)
	require.Error(t, err)
	legacyBadEnv := NewGatewayService(logger, &conf.Label{Color: "blue", Zone: 1}, nil, nil, nil, nil)
	_, _, err = legacyBadEnv.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 1, "blue", 1), 0, false))
	require.Error(t, err)

	// Legacy NewGatewayService with empty Label fails closed on Auth.
	t.Setenv(ServerIDEnv, "1")
	require.NoError(t, os.Unsetenv(ServerIDEnv))
	legacyEmpty := NewGatewayService(logger, &conf.Label{}, nil, nil, nil, nil)
	_, _, err = legacyEmpty.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 1, "blue", 1), 0, false))
	require.Error(t, err)

	// Invalid PANTHEON_GUILD fails both strict and env constructors.
	t.Setenv(GuildEnabledEnv, "bad")
	_, err = NewGatewayServiceForDomain(logger, &conf.Label{}, nil, nil, nil, nil, 7, "blue", 1)
	require.Error(t, err)
	_, err = NewGatewayServiceFromEnv(logger, &conf.Label{Color: "blue", Zone: 1}, nil, nil, nil, nil)
	require.Error(t, err)
}

func TestAuthDomainStrictMatrixAndMetadata(t *testing.T) {
	t.Parallel()

	uid, err := xid.BuildUID(17, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1114368), uid)

	roomCli := new(captureClient)
	svc, err := NewGatewayServiceForDomain(
		slog.New(slog.DiscardHandler),
		&conf.Label{Encrypted: true},
		nil,
		new(sessionClient),
		roomCli,
		nil,
		7, "blue", 1,
	)
	require.NoError(t, err)

	// Positive ticket CS=0 and CS=7 succeed with encrypted handshake and propagate CtxSID=7.
	for _, csSID := range []int64{0, 7} {
		out, ss, err := svc.Auth(t.Context(), buildHandshakePack(t, validTestToken(uid, 7, "blue", 1), csSID, true))
		require.NoError(t, err, "csSID=%d", csSID)
		require.NotEmpty(t, out)
		require.Equal(t, uid, ss.UID())
		require.Equal(t, int64(7), ss.SID())
		require.Equal(t, "blue", ss.Color())
		require.Equal(t, int64(gate.OnlineStatus_ONLINE_STATUS_GATE), ss.Status())
		require.NoError(t, svc.OnConnected(t.Context(), ss))

		link, err := svc.CreateAppTunnel(t.Context(), ss, int32(tunnels.RoomTunnelType), 72, routeWorker{})
		require.NoError(t, err)
		first := link.PacketToTunnelMsg(&pkt.Packet{Obj: 72, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail)})
		require.NoError(t, link.CSHandle(first))
		require.Equal(t, []string{"7"}, roomCli.md.Get(xcontext.CtxSID))
		require.Equal(t, []string{strconv.FormatInt(uid, 10)}, roomCli.md.Get(xcontext.CtxUID))
		require.Equal(t, []string{"blue"}, roomCli.md.Get(xcontext.CtxColor))
		require.Equal(t, []string{"1"}, roomCli.md.Get(xcontext.CtxStatus))
	}

	// Negative matrix: every invalid token / domain / client SID combination is rejected.
	negatives := []struct {
		name  string
		tok   *gate.AuthToken
		csSID int64
	}{
		{"wrong_cs_sid", validTestToken(uid, 7, "blue", 1), 1},
		{"negative_cs_sid", validTestToken(uid, 7, "blue", 1), -7},
		{"wrong_ticket_sid_cs0", validTestToken(uid, 1, "blue", 1), 0},
		{"wrong_ticket_sid_cs1", validTestToken(uid, 1, "blue", 1), 1},
		{"legacy_zero_ticket_cs0", validTestToken(uid, 0, "blue", 1), 0},
		{"legacy_zero_ticket_cs1", validTestToken(uid, 0, "blue", 1), 1},
		{"legacy_zero_ticket_cs7", validTestToken(uid, 0, "blue", 1), 7},
		{"negative_ticket_sid", validTestToken(uid, -7, "blue", 1), 0},
		{"wrong_color_red", validTestToken(uid, 7, "red", 1), 0},
		{"empty_color", validTestToken(uid, 7, "", 1), 0},
		{"uppercase_color", validTestToken(uid, 7, "BLUE", 1), 0},
		{"wrong_location_0", validTestToken(uid, 7, "blue", 0), 0},
		{"wrong_location_2", validTestToken(uid, 7, "blue", 2), 0},
		{"negative_location", validTestToken(uid, 7, "blue", -1), 0},
		{"zero_uid", validTestToken(0, 7, "blue", 1), 0},
		{"negative_uid", validTestToken(-1, 7, "blue", 1), 0},
		{"status_unspecified", &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus_ONLINE_STATUS_UNSPECIFIED, Timeout: time.Now().Add(time.Minute).Unix()}, 0},
		{"status_dev", &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus_ONLINE_STATUS_DEV, Timeout: time.Now().Add(time.Minute).Unix()}, 0},
		{"status_admin", &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus_ONLINE_STATUS_ADMIN, Timeout: time.Now().Add(time.Minute).Unix()}, 0},
		{"status_svc", &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus_ONLINE_STATUS_SVC, Timeout: time.Now().Add(time.Minute).Unix()}, 0},
		{"status_unknown", &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus(99), Timeout: time.Now().Add(time.Minute).Unix()}, 0},
		{"expired_timeout", &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus_ONLINE_STATUS_GATE, Timeout: time.Now().Add(-time.Minute).Unix()}, 0},
		{"zero_timeout", &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus_ONLINE_STATUS_GATE, Timeout: 0}, 0},
	}
	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, ss, err := svc.Auth(t.Context(), buildHandshakePack(t, tc.tok, tc.csSID, true))
			require.Error(t, err)
			require.Nil(t, out)
			require.Nil(t, ss)
		})
	}
}

//nolint:paralleltest // mutates process-wide PANTHEON_SID env
func TestAuthDomainLegacyDefaultAndExplicitOne(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	// 1. Unset PANTHEON_SID -> default 1 (non-explicit): allows legacy zero ticket ONLY for CS=0/1 and maps session SID to 1.
	t.Setenv(ServerIDEnv, "1")
	require.NoError(t, os.Unsetenv(ServerIDEnv))

	roomCli := new(captureClient)
	defaultSvc, err := NewGatewayServiceFromEnv(logger, &conf.Label{Color: "blue", Zone: 1}, nil, nil, roomCli, nil)
	require.NoError(t, err)

	for _, csSID := range []int64{0, 1} {
		// Legacy zero ticket maps to session SID=1.
		_, ss, err := defaultSvc.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 0, "blue", 1), csSID, false))
		require.NoError(t, err, "legacy zero csSID=%d", csSID)
		require.Equal(t, int64(1), ss.SID())
		require.NoError(t, defaultSvc.OnConnected(t.Context(), ss))
		link, err := defaultSvc.CreateAppTunnel(t.Context(), ss, int32(tunnels.RoomTunnelType), 72, routeWorker{})
		require.NoError(t, err)
		first := link.PacketToTunnelMsg(&pkt.Packet{Obj: 72, Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail)})
		require.NoError(t, link.CSHandle(first))
		require.Equal(t, []string{"1"}, roomCli.md.Get(xcontext.CtxSID))

		// Positive ticket SID=1 also succeeds.
		_, ss2, err := defaultSvc.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 1, "blue", 1), csSID, false))
		require.NoError(t, err, "positive sid=1 csSID=%d", csSID)
		require.Equal(t, int64(1), ss2.SID())
	}

	// Legacy default rejects wrong CS, wrong ticket SID, wrong color, wrong location, bad UID/status.
	for _, tc := range []struct {
		tok   *gate.AuthToken
		csSID int64
	}{
		{validTestToken(17, 0, "blue", 1), 2},
		{validTestToken(17, 0, "blue", 1), -1},
		{validTestToken(17, 1, "blue", 1), 2},
		{validTestToken(17, 7, "blue", 1), 0},
		{validTestToken(17, 0, "red", 1), 0},
		{validTestToken(17, 0, "blue", 0), 0},
		{validTestToken(17, 0, "blue", 2), 0},
		{validTestToken(0, 0, "blue", 1), 0},
	} {
		_, ss, err := defaultSvc.Auth(t.Context(), buildHandshakePack(t, tc.tok, tc.csSID, false))
		require.Error(t, err)
		require.Nil(t, ss)
	}

	// Baseline default config (color="local", zone=0, unset PANTHEON_SID) matches Location=0 only.
	baselineSvc, err := NewGatewayServiceFromEnv(logger, &conf.Label{Color: "local", Zone: 0}, nil, nil, nil, nil)
	require.NoError(t, err)
	_, ss, err := baselineSvc.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 0, "local", 0), 0, false))
	require.NoError(t, err)
	require.Equal(t, int64(1), ss.SID())
	_, _, err = baselineSvc.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 0, "local", 1), 0, false))
	require.Error(t, err)
	_, _, err = baselineSvc.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 0, "blue", 0), 0, false))
	require.Error(t, err)

	// 2. Explicit PANTHEON_SID=1 AND NewGatewayServiceForDomain(..., 1, "blue", 1) BOTH forbid legacy zero ticket!
	t.Setenv(ServerIDEnv, "1")
	explicitEnv1, err := NewGatewayServiceFromEnv(logger, &conf.Label{Color: "blue", Zone: 1}, nil, nil, nil, nil)
	require.NoError(t, err)
	explicitDomain1, err := NewGatewayServiceForDomain(logger, &conf.Label{}, nil, nil, nil, nil, 1, "blue", 1)
	require.NoError(t, err)

	for _, svc := range []*Service{explicitEnv1, explicitDomain1} {
		for _, csSID := range []int64{0, 1} {
			_, ss, err := svc.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 1, "blue", 1), csSID, false))
			require.NoError(t, err)
			require.Equal(t, int64(1), ss.SID())

			// Legacy zero ticket MUST be rejected in explicit SID=1 mode.
			_, badSS, err := svc.Auth(t.Context(), buildHandshakePack(t, validTestToken(17, 0, "blue", 1), csSID, false))
			require.Error(t, err)
			require.Nil(t, badSS)
		}
	}
}

func TestAuthRejectionDoesNotAuthenticateOrAffectLiveConnection(t *testing.T) {
	t.Parallel()

	uid, err := xid.BuildUID(17, 1)
	require.NoError(t, err)

	svc, err := NewGatewayServiceForDomain(
		slog.New(slog.DiscardHandler),
		&conf.Label{Encrypted: true},
		nil,
		new(sessionClient),
		new(captureClient),
		nil,
		7, "blue", 1,
	)
	require.NoError(t, err)
	g := qualified(svc)

	liveCtx, cancelLive := context.WithCancel(t.Context())
	defer cancelLive()
	_, live, err := svc.Auth(liveCtx, buildHandshakePack(t, validTestToken(uid, 7, "blue", 1), 0, true))
	require.NoError(t, err)
	require.NoError(t, svc.OnConnected(liveCtx, live))
	link := openSession(t, svc, live)
	require.Equal(t, 1, g.Status().Connections)

	// Tampered ticket pack (bit-flipped ciphertext).
	c, err := tokenCipher()
	require.NoError(t, err)
	rawTok, err := c.Encrypt(encode(t, validTestToken(uid, 7, "blue", 1)))
	require.NoError(t, err)
	tamperedRaw := append([]byte(nil), rawTok...)
	tamperedRaw[len(tamperedRaw)-1] ^= 0x01
	tamperedCS := encode(t, &msg.CSHandshake{Token: base64.URLEncoding.EncodeToString(tamperedRaw), Timestamp: time.Now().Unix()})
	tamperedPack := encode(t, &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Handshake), Data: tamperedCS})

	// Bad ECDH signature with valid token.
	badSigCS := encode(t, &msg.CSHandshake{
		Token:     base64.URLEncoding.EncodeToString(rawTok),
		Timestamp: time.Now().Unix(),
		Pub:       make([]byte, 32),
		Sign:      make([]byte, 64),
	})
	badSigPack := encode(t, &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Handshake), Data: badSigCS})

	badPacks := []xnet.Pack{
		tamperedPack,
		badSigPack,
		buildHandshakePack(t, validTestToken(uid, 7, "blue", 1), 1, true),
		buildHandshakePack(t, validTestToken(uid, 1, "blue", 1), 0, true),
		buildHandshakePack(t, validTestToken(uid, 0, "blue", 1), 0, true),
		buildHandshakePack(t, validTestToken(uid, 7, "red", 1), 0, true),
		buildHandshakePack(t, validTestToken(uid, 7, "blue", 2), 0, true),
		buildHandshakePack(t, validTestToken(0, 7, "blue", 1), 0, true),
		buildHandshakePack(t, &gate.AuthToken{AccountId: uid, ServerId: 7, Color: "blue", Location: 1, Status: gate.OnlineStatus_ONLINE_STATUS_ADMIN, Timeout: time.Now().Add(time.Minute).Unix()}, 0, true),
	}

	for i, pack := range badPacks {
		out, ss, err := svc.Auth(t.Context(), pack)
		require.Error(t, err, "bad pack %d must be rejected", i)
		require.Nil(t, out)
		require.Nil(t, ss)
	}

	// Admission connection count and live session must be completely unaffected.
	require.Equal(t, 1, g.Status().Connections)
	require.NoError(t, svc.checkSession(live))
	require.NoError(t, issue(link))

	// Legitimate reconnect after rejections still succeeds cleanly.
	nextCtx, cancelNext := context.WithCancel(t.Context())
	defer cancelNext()
	_, next, err := svc.Auth(nextCtx, buildHandshakePack(t, validTestToken(uid, 7, "blue", 1), 7, true))
	require.NoError(t, err)
	require.NoError(t, svc.OnConnected(nextCtx, next))
	require.Error(t, svc.checkSession(live))
	require.NoError(t, svc.checkSession(next))
	require.Equal(t, int64(7), next.SID())
}
