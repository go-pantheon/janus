package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"syscall"
	"testing"
	"time"

	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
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

// Serialized in-process so immediate post-stop original-address rebind checks
// do not race with sibling listener tests in the same package run.
// Note: in-process serialization cannot prevent another host process from
// claiming the released ephemeral port.
//
//nolint:paralleltest // immediate post-stop original-address rebind check requires in-process serialization
func TestGatewayListener(t *testing.T) {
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

// Serialized in-process (including domain subtests) to keep immediate
// post-stop original-address rebind assertions free of in-process contention
// without adding retry to the leak check.
//
//nolint:paralleltest // immediate post-stop original-address rebind check requires in-process serialization
func TestGatewayForDomainListener(t *testing.T) {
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

func newTestBindService(t *testing.T, name string) (*service.Service, func()) {
	t.Helper()
	g, withdraw := probe.NewLoopbackGate("", name, time.Now().Add(5*time.Second))
	svc, err := newDomainGatewayService(slog.New(slog.DiscardHandler), defaultGatewayDomain(), &router.RouteTable{RouteTable: new(offlineDirectory)}, nil, nil, g, false)
	require.NoError(t, err)
	return svc, withdraw
}

func openPlaceholderListener(t *testing.T, ctx context.Context) (string, func()) {
	t.Helper()
	placeholder, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = placeholder.Close()
		}
	})
	return placeholder.Addr().String(), func() {
		closed = true
		require.NoError(t, placeholder.Close())
	}
}

func assertPlaceholderHeld(t *testing.T, ctx context.Context, addr string) {
	t.Helper()
	second, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", addr)
	if second != nil {
		_ = second.Close()
	}
	require.ErrorIs(t, err, syscall.EADDRINUSE)
}

func TestGatewayBindRetryWithPlaceholder(t *testing.T) {
	t.Parallel()

	t.Run("placeholder_retry_switches_port", func(t *testing.T) {
		t.Parallel()
		run, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()

		placeholderAddr, closePlaceholder := openPlaceholderListener(t, run)
		svc, withdraw := newTestBindService(t, "bind-retry-switch")
		defer withdraw()

		baseOps := newGatewayBindOps(svc, false, false, false, slog.New(slog.DiscardHandler), nil)
		var probeCalls int
		var created []*tcp.Server
		var stopped []*tcp.Server
		ops := gatewayBindOps{
			probeAddr: func(ctx context.Context) (string, error) {
				probeCalls++
				if probeCalls == 1 {
					return placeholderAddr, nil
				}
				return baseOps.probeAddr(ctx)
			},
			newServer: func(addr string) (*tcp.Server, error) {
				srv, err := baseOps.newServer(addr)
				if err == nil {
					created = append(created, srv)
				}
				return srv, err
			},
			start: baseOps.start,
			stop: func(srv *tcp.Server) error {
				stopped = append(stopped, srv)
				return baseOps.stop(srv)
			},
		}

		srv, addr, err := startGatewayWithOps(run, ops)
		require.NoError(t, err)
		require.NotNil(t, srv)
		defer func() { require.NoError(t, stopGateway(srv)) }()

		require.Regexp(t, "^127[.]0[.]0[.]1:[1-9][0-9]*$", addr)
		require.NotEqual(t, placeholderAddr, addr)
		require.GreaterOrEqual(t, probeCalls, 2)
		require.LessOrEqual(t, probeCalls, maxGatewayBindAttempts)
		require.Len(t, created, probeCalls)
		require.Len(t, stopped, probeCalls-1)
		require.Same(t, created[0], stopped[0])
		require.NotSame(t, created[0], srv)

		assertPlaceholderHeld(t, run, placeholderAddr)
		closePlaceholder()
	})

	t.Run("persistent_occupancy_exhausts_attempts", func(t *testing.T) {
		t.Parallel()
		run, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()

		placeholderAddr, closePlaceholder := openPlaceholderListener(t, run)
		svc, withdraw := newTestBindService(t, "bind-retry-exhaust")
		defer withdraw()

		baseOps := newGatewayBindOps(svc, false, false, false, slog.New(slog.DiscardHandler), nil)
		var probeCalls int
		var created []*tcp.Server
		var stopped []*tcp.Server
		ops := gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				probeCalls++
				return placeholderAddr, nil
			},
			newServer: func(addr string) (*tcp.Server, error) {
				srv, err := baseOps.newServer(addr)
				if err == nil {
					created = append(created, srv)
				}
				return srv, err
			},
			start: baseOps.start,
			stop: func(srv *tcp.Server) error {
				stopped = append(stopped, srv)
				return baseOps.stop(srv)
			},
		}

		srv, addr, err := startGatewayWithOps(run, ops)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Equal(t, maxGatewayBindAttempts, probeCalls)
		require.Len(t, created, maxGatewayBindAttempts)
		require.Len(t, stopped, maxGatewayBindAttempts)
		for i := range created {
			require.Same(t, created[i], stopped[i])
		}
		require.NotSame(t, created[0], created[1])
		require.NotSame(t, created[1], created[2])
		require.NotSame(t, created[0], created[2])

		assertPlaceholderHeld(t, run, placeholderAddr)
		closePlaceholder()
	})
}

func TestGatewayBindRetryFailureBranches(t *testing.T) {
	t.Parallel()

	t.Run("non_eaddrinuse_does_not_retry", func(t *testing.T) {
		t.Parallel()
		wantErr := fmt.Errorf("permission denied: %w", syscall.EACCES)
		var attempts, stops int
		ops := gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:41001", nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start:     func(context.Context, *tcp.Server) error { return wantErr },
			stop: func(*tcp.Server) error {
				stops++
				return nil
			},
		}

		srv, addr, err := startGatewayWithOps(t.Context(), ops)
		require.ErrorIs(t, err, syscall.EACCES)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, stops)
	})

	t.Run("cleanup_failure_stops_retry_and_joins_errors", func(t *testing.T) {
		t.Parallel()
		stopErr := errors.New("cleanup failed")
		var attempts, stops int
		ops := gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:41002", nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start: func(context.Context, *tcp.Server) error {
				return fmt.Errorf("listen failed: %w", syscall.EADDRINUSE)
			},
			stop: func(*tcp.Server) error {
				stops++
				return stopErr
			},
		}

		srv, addr, err := startGatewayWithOps(t.Context(), ops)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.ErrorIs(t, err, stopErr)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, stops)
	})

	t.Run("cleanup_eaddrinuse_does_not_trigger_retry_for_other_start_err", func(t *testing.T) {
		t.Parallel()
		startErr := errors.New("start failed")
		var attempts, stops int
		ops := gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:41003", nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start:     func(context.Context, *tcp.Server) error { return startErr },
			stop: func(*tcp.Server) error {
				stops++
				return syscall.EADDRINUSE
			},
		}

		srv, addr, err := startGatewayWithOps(t.Context(), ops)
		require.ErrorIs(t, err, startErr)
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, stops)
	})

	t.Run("canceled_context_stops_retry", func(t *testing.T) {
		t.Parallel()

		preCanceled, cancelPre := context.WithCancel(t.Context())
		cancelPre()
		var preAttempts int
		srv, addr, err := startGatewayWithOps(preCanceled, gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				preAttempts++
				return "127.0.0.1:41004", nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start:     func(context.Context, *tcp.Server) error { return syscall.EADDRINUSE },
			stop:      func(*tcp.Server) error { return nil },
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Zero(t, preAttempts)

		ctx, cancel := context.WithCancel(t.Context())
		var attempts, stops int
		srv, addr, err = startGatewayWithOps(ctx, gatewayBindOps{
			probeAddr: func(context.Context) (string, error) {
				attempts++
				return "127.0.0.1:41005", nil
			},
			newServer: func(string) (*tcp.Server, error) { return new(tcp.Server), nil },
			start: func(context.Context, *tcp.Server) error {
				cancel()
				return fmt.Errorf("listen failed: %w", syscall.EADDRINUSE)
			},
			stop: func(*tcp.Server) error {
				stops++
				return nil
			},
		})
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, srv)
		require.Empty(t, addr)
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, stops)
	})
}
