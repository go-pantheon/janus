package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"math"
	"net"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestRoomOnly(t *testing.T) {
	t.Parallel()
	svc := demoGateway{Service: new(service.Service)}
	for _, m := range []int32{0, int32(mod.ModuleID_System), base.GuildMod, -1, 9999} {
		raw, err := proto.Marshal(&pkt.Packet{Mod: m, Seq: 1})
		require.NoError(t, err)
		require.ErrorContains(t, svc.Handle(t.Context(), nil, nil, raw), "仅支持 Room")
	}
	require.Error(t, svc.Handle(t.Context(), nil, nil, []byte{0xff}))
	ctx, cancel := context.WithCancel(t.Context())
	require.Error(t, svc.Tick(ctx, nil), "a tick must reject an unbound session")
	cancel()
	require.ErrorIs(t, svc.Tick(ctx, nil), context.Canceled)
}

func TestDemoGatewayPlayerGuildGate(t *testing.T) {
	t.Parallel()

	guildRaw, err := proto.Marshal(&pkt.Packet{
		Mod:     base.GuildMod,
		Seq:     base.GuildSeqDetail,
		RouteId: 72,
		Data:    []byte{base.GuildWireVersion},
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		room  bool
		guild bool
	}{
		{name: "player_only", room: false, guild: false},
		{name: "player_room_no_guild", room: true, guild: false},
		{name: "player_guild_no_room", room: false, guild: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gw := demoGateway{Service: new(service.Service), player: true, room: tc.room, guild: tc.guild}
			require.ErrorContains(t, gw.Handle(t.Context(), nil, nil, guildRaw), "玩家演示不支持模块")
		})
	}

	// Only combined player+room+guild passes the demoGateway module gate into Service.Handle.
	inner := new(service.Service)
	inner.SetGuildEnabled(true)
	combined := demoGateway{Service: inner, player: true, room: true, guild: true}
	err = combined.Handle(t.Context(), nil, nil, guildRaw)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "玩家演示不支持模块")
}

func TestGatewayListener(t *testing.T) {
	t.Parallel()
	creds, err := testCredentials()
	require.NoError(t, err)
	run, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	g, withdraw := probe.NewLoopbackGate("", "listener", time.Now().Add(5*time.Second))
	defer withdraw()
	srv, addr, err := startGateway(run, nil, nil, new(offlineDirectory), g)
	require.NoError(t, err)
	func() {
		defer func() { require.NoError(t, stopGateway(srv)) }()
		for i, uid := range [...]int64{17, 82} {
			_, closeClient, err := dialRoomClient(run, addr, uid, 72, creds.tickets[i], creds.clientKey, creds.serverKey)
			require.NoError(t, err)
			defer closeClient()
		}
	}()
	require.Regexp(t, "^127[.]0[.]0[.]1:[1-9][0-9]*$", addr)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", addr)
	require.NoError(t, err)
	require.NoError(t, l.Close())
}

func TestGatewayDomainValidation(t *testing.T) {
	t.Parallel()
	for _, valid := range []gatewayDomain{
		{sid: demoSID, color: demoColor, zone: demoZone},
		{sid: 5, color: "green", zone: 1},
		{sid: 7, color: "prod-blue-1", zone: 2},
		{sid: 9, color: demoColor, zone: math.MaxInt32},
	} {
		require.NoError(t, valid.validate())
	}

	g, withdraw := probe.NewLoopbackGate("", "domain", time.Now().Add(5*time.Second))
	defer withdraw()
	logger := slog.New(slog.DiscardHandler)
	rt := &router.RouteTable{RouteTable: new(offlineDirectory)}

	for _, invalid := range []gatewayDomain{
		{sid: 0, color: demoColor, zone: demoZone},
		{sid: -7, color: demoColor, zone: demoZone},
		{sid: 1, color: "", zone: demoZone},
		{sid: 1, color: "BLUE", zone: demoZone},
		{sid: 1, color: "bad color", zone: demoZone},
		{sid: 1, color: demoColor, zone: 0},
		{sid: 1, color: demoColor, zone: math.MaxInt32 + 1},
		{sid: 1, color: demoColor, zone: math.MaxUint32},
	} {
		require.Error(t, invalid.validate())
		_, err := newDomainGatewayService(logger, invalid, rt, nil, nil, g, false)
		require.Error(t, err)
		_, _, err = startGatewayForDomain(t.Context(), nil, nil, new(offlineDirectory), g, false, logger, invalid.sid, invalid.color, invalid.zone)
		require.Error(t, err)
	}

	// Preserve compatibility wrapper startGuildGateway.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	srv, addr, err := startGuildGateway(canceled, nil, new(offlineDirectory), g)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, srv)
	require.Empty(t, addr)
}

func TestGatewayDomainServiceStrictAuth(t *testing.T) {
	t.Parallel()
	creds, err := testCredentials()
	require.NoError(t, err)

	g, withdraw := probe.NewLoopbackGate("p-boot", "r-boot", time.Now().Add(5*time.Second))
	defer withdraw()
	logger := slog.New(slog.DiscardHandler)
	rt := &router.RouteTable{RouteTable: new(offlineDirectory)}

	issueCustom := func(uid, sid int64, color string, location int32) string {
		raw, mErr := proto.Marshal(&gate.AuthToken{
			AccountId: uid,
			ServerId:  sid,
			Location:  location,
			Status:    1,
			Color:     color,
			Rand:      rand.Text(),
			Timeout:   time.Now().Add(time.Minute).Unix(),
		})
		require.NoError(t, mErr)
		sealed, eErr := creds.cipher.Encrypt(raw)
		require.NoError(t, eErr)
		return base64.URLEncoding.EncodeToString(sealed)
	}

	for _, dom := range []gatewayDomain{
		{sid: 1, color: demoColor, zone: demoZone},
		{sid: 7, color: demoColor, zone: demoZone},
	} {
		svc, err := newDomainGatewayService(logger, dom, rt, nil, nil, g, false)
		require.NoError(t, err)
		require.Equal(t, dom.sid, svc.ServerID())
		require.Equal(t, dom.color, svc.AuthColor())
		require.Equal(t, dom.zone, svc.AuthZone())

		validTicket, err := creds.issuePositiveTicket(1114368, dom.sid, dom.color)
		require.NoError(t, err)
		for _, csSID := range []int64{0, dom.sid} {
			pack, pErr := buildSignedHandshakePack(csSID, validTicket, creds.clientKey)
			require.NoError(t, pErr)
			_, ss, aErr := svc.Auth(t.Context(), pack)
			require.NoError(t, aErr)
			require.Equal(t, int64(1114368), ss.UID())
			require.Equal(t, dom.sid, ss.SID())
			require.Equal(t, dom.color, ss.Color())
		}

		wrongSID := sidAlternateID(dom.sid)
		tampered, err := sidTamperTicket(validTicket)
		require.NoError(t, err)
		for _, bad := range []struct {
			name   string
			csSID  int64
			ticket string
		}{
			{name: "tampered", csSID: 0, ticket: tampered},
			{name: "wrong_cs_sid", csSID: wrongSID, ticket: validTicket},
			{name: "wrong_ticket_sid", csSID: 0, ticket: issueCustom(1114368, wrongSID, dom.color, demoLocation)},
			{name: "legacy_zero_sid_cs0", csSID: 0, ticket: issueCustom(1114368, 0, dom.color, demoLocation)},
			{name: "legacy_zero_sid_cs_match", csSID: dom.sid, ticket: issueCustom(1114368, 0, dom.color, demoLocation)},
			{name: "wrong_color", csSID: 0, ticket: issueCustom(1114368, dom.sid, "green", demoLocation)},
			{name: "wrong_location", csSID: 0, ticket: issueCustom(1114368, dom.sid, dom.color, 2)},
			{name: "zero_location", csSID: 0, ticket: issueCustom(1114368, dom.sid, dom.color, 0)},
		} {
			pack, pErr := buildSignedHandshakePack(bad.csSID, bad.ticket, creds.clientKey)
			require.NoError(t, pErr)
			_, _, aErr := svc.Auth(t.Context(), pack)
			require.Error(t, aErr, "domain=%+v case=%s", dom, bad.name)
		}
	}
}

func TestGatewayForDomainListener(t *testing.T) {
	t.Parallel()
	creds, err := testCredentials()
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		domain gatewayDomain
		uid    int64
		csSID  int64
	}{
		{name: "blue_sid1_cs0", domain: gatewayDomain{sid: 1, color: demoColor, zone: demoZone}, uid: 17, csSID: 0},
		{name: "blue_sid2_cs2", domain: gatewayDomain{sid: 2, color: demoColor, zone: demoZone}, uid: 18, csSID: 2},
		{name: "green_sid5_cs0", domain: gatewayDomain{sid: 5, color: "green", zone: demoZone}, uid: 21, csSID: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			g, withdraw := probe.NewLoopbackGate("", "domain-listener-"+tc.name, time.Now().Add(5*time.Second))
			defer withdraw()

			srv, addr, err := startGatewayForDomain(run, nil, nil, new(offlineDirectory), g, false, slog.New(slog.DiscardHandler), tc.domain.sid, tc.domain.color, tc.domain.zone)
			require.NoError(t, err)
			func() {
				defer func() { require.NoError(t, stopGateway(srv)) }()

				ticket, err := creds.issuePositiveTicket(tc.uid, tc.domain.sid, tc.domain.color)
				require.NoError(t, err)
				_, closeClient, err := dialRoomClientWithSID(run, addr, tc.uid, tc.csSID, 72, ticket, creds.clientKey, creds.serverKey)
				require.NoError(t, err)
				defer closeClient()

				wrongSIDTicket, err := creds.issuePositiveTicket(tc.uid, sidAlternateID(tc.domain.sid), tc.domain.color)
				require.NoError(t, err)
				wrongCtx, wrongCancel := context.WithTimeout(run, time.Second)
				defer wrongCancel()
				_, closeWrong, err := dialRoomClientWithSID(wrongCtx, addr, tc.uid, 0, 72, wrongSIDTicket, creds.clientKey, creds.serverKey)
				if closeWrong != nil {
					defer closeWrong()
				}
				require.Error(t, err)
			}()
			require.Regexp(t, "^127[.]0[.]0[.]1:[1-9][0-9]*$", addr)
			checkCtx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			l, err := (&net.ListenConfig{}).Listen(checkCtx, "tcp4", addr)
			require.NoError(t, err)
			require.NoError(t, l.Close())
		})
	}
}
