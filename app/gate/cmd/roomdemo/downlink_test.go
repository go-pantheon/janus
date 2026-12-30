package main

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	pushv1svc "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func pushOneDownlink(ctx context.Context, addr, text string) (status string, queued, failed int, err error) {
	return pushOneDownlinkScope(ctx, addr, downlinkTargetColor, downlinkTargetSID, text)
}

func pushOneDownlinkScope(ctx context.Context, addr, color string, sid int64, text string) (status string, queued, failed int, err error) {
	conn, err := grpc.NewClient(
		"passthrough:///"+addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithNoProxy(),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		return "unknown", 0, 0, err
	}
	defer func() { _ = conn.Close() }()

	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	callCtx = metadata.NewOutgoingContext(callCtx, metadata.Pairs(
		pushv1svc.MetadataColor, color,
		pushv1svc.MetadataSID, strconv.FormatInt(sid, 10),
	))

	var tr metadata.MD
	resp, err := pushv1.NewPushServiceClient(conn).Push(callCtx, &pushv1.PushRequest{
		Body: &pushv1.PushBody{
			Mod:         service.PublicNoticeMod,
			Seq:         service.PublicNoticeSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte(text),
		},
	}, grpc.Trailer(&tr))
	if err != nil {
		return "unknown", 0, 0, err
	}
	qVals := tr.Get(pushv1svc.TrailerQueued)
	fVals := tr.Get(pushv1svc.TrailerFailed)
	if len(qVals) != 1 || len(fVals) != 1 || len(tr.Get(pushv1svc.TrailerRejected)) != 0 {
		return "unknown", 0, 0, nil
	}
	q, qErr := strconv.Atoi(qVals[0])
	f, fErr := strconv.Atoi(fVals[0])
	if qErr != nil || fErr != nil || q < 0 || f < 0 {
		return "unknown", 0, 0, nil
	}
	switch {
	case q > 0 && f == 0 && resp.Pushed:
		return "queued", q, f, nil
	case q == 0 && f == 0 && !resp.Pushed:
		return "empty", q, f, nil
	case q > 0 && f > 0 && !resp.Pushed:
		return "partial", q, f, nil
	case q == 0 && f > 0 && !resp.Pushed:
		return "failed", q, f, nil
	default:
		return "unknown", q, f, nil
	}
}

//nolint:paralleltest // runDownlinkTo mutates process-wide profile endpoint
func TestDownlinkDualGatewayEndToEnd(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	var calls [][]string
	invoker := func(callCtx context.Context, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		require.Len(t, args, 2)
		gates := strings.Split(args[1], ",")
		require.Len(t, gates, 2)

		switch args[0] {
		case "--downlink":
			for _, gAddr := range gates {
				status, q, f, pushErr := pushOneDownlink(callCtx, gAddr, downlinkNoticeFirst)
				require.NoError(t, pushErr)
				require.Equal(t, "queued", status)
				require.Equal(t, 1, q)
				require.Zero(t, f)
			}
			return "DOWNLINK_SENT\n", nil
		case "--downlink-partial":
			s1, q1, f1, err1 := pushOneDownlink(callCtx, gates[0], downlinkNoticeSecond)
			require.NoError(t, err1)
			require.Equal(t, "queued", s1)
			require.Equal(t, 1, q1)
			require.Zero(t, f1)

			s2, _, _, err2 := pushOneDownlink(callCtx, gates[1], downlinkNoticeSecond)
			require.Error(t, err2)
			require.Equal(t, "unknown", s2)
			return "DOWNLINK_PARTIAL\n", nil
		case "--downlink-slow":
			s1, q1, f1, err1 := pushOneDownlink(callCtx, gates[0], downlinkNoticeThird)
			require.NoError(t, err1)
			require.Equal(t, "queued", s1)
			require.Equal(t, 1, q1)
			require.Zero(t, f1)

			s2, q2, f2, err2 := pushOneDownlink(callCtx, gates[1], downlinkNoticeThird)
			require.NoError(t, err2)
			require.Equal(t, "partial", s2)
			require.Equal(t, 1, q2)
			require.Equal(t, downlinkSlowWorkerCount, f2)
			return "DOWNLINK_SLOW_PARTIAL\n", nil
		default:
			t.Fatalf("unexpected subcommand %q", args[0])
			return "", nil
		}
	}

	var out bytes.Buffer
	require.NoError(t, runDownlinkTo(ctx, creds, invoker, &out))
	require.Len(t, calls, 3)
	require.Equal(t, "--downlink", calls[0][0])
	require.Equal(t, "--downlink-partial", calls[1][0])
	require.Equal(t, "--downlink-slow", calls[2][0])
	require.True(t, hasStandaloneLine(out.String(), downlinkSlowOKLine), "stdout=%q", out.String())
}

//nolint:paralleltest // startDownlinkGateway uses process-wide security credentials
func TestDownlinkSlowWorkerRegistrationAndCleanup(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	gw, err := startDownlinkGateway(ctx, time.Now().Add(8*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, gw.stop()) }()

	workers, cleanup, err := registerSlowBroadcastWorkers(ctx, gw, creds, downlinkSlowWorkerCount)
	require.NoError(t, err)
	require.Len(t, workers, downlinkSlowWorkerCount)
	require.Equal(t, downlinkSlowWorkerCount, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))

	// PushGuarded must reject missing write guard and otherwise wait on full queue until deadline.
	require.ErrorContains(t, workers[0].PushGuarded(ctx, xnet.Pack{1}, xnet.WriteGuard{}), "missing reply write guard")
	require.Zero(t, workers[0].attempts.Load())

	shortCtx, shortCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer shortCancel()
	err = workers[0].PushGuarded(shortCtx, xnet.Pack{1}, xnet.WriteGuard{BeforeWrite: func() bool { return true }})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), workers[0].attempts.Load())

	cleanup()
	require.Equal(t, 0, gw.svc.ActiveBroadcastSessions(downlinkTargetColor, downlinkTargetSID))
}

//nolint:paralleltest // runDownlinkTo mutates process-wide profile endpoint
func TestDownlinkSlowRejectsMissingMarker(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()

	invoker := func(callCtx context.Context, args ...string) (string, error) {
		require.Len(t, args, 2)
		gates := strings.Split(args[1], ",")
		require.Len(t, gates, 2)
		switch args[0] {
		case "--downlink":
			for _, gAddr := range gates {
				_, _, _, pushErr := pushOneDownlink(callCtx, gAddr, downlinkNoticeFirst)
				require.NoError(t, pushErr)
			}
			return "DOWNLINK_SENT\n", nil
		case "--downlink-partial":
			_, _, _, pushErr := pushOneDownlink(callCtx, gates[0], downlinkNoticeSecond)
			require.NoError(t, pushErr)
			return "DOWNLINK_PARTIAL\n", nil
		case "--downlink-slow":
			return "WRONG_MARKER\n", nil
		default:
			t.Fatalf("unexpected subcommand %q", args[0])
			return "", nil
		}
	}

	var out bytes.Buffer
	err = runDownlinkTo(ctx, creds, invoker, &out)
	require.ErrorContains(t, err, downlinkSlowPartialLine)
	require.False(t, hasStandaloneLine(out.String(), downlinkSlowOKLine))
}

func TestDownlinkStartRejectsInvalidDomain(t *testing.T) {
	t.Parallel()
	until := time.Now().Add(5 * time.Second)
	for _, bad := range []gatewayDomain{
		{sid: 0, color: demoColor, zone: demoZone},
		{sid: -2, color: demoColor, zone: demoZone},
		{sid: 1, color: "", zone: demoZone},
		{sid: 1, color: "BLUE", zone: demoZone},
		{sid: 1, color: demoColor, zone: 0},
	} {
		_, err := startDownlinkGatewayForDomain(t.Context(), until, bad)
		require.Error(t, err)
	}
}

//nolint:paralleltest // startDownlinkGatewayForDomain uses process-wide security credentials
func TestDownlinkGatewayDomainIsolationAndMatchingDelivery(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	until := time.Now().Add(8 * time.Second)

	wrongColorDomain := gatewayDomain{sid: downlinkTargetSID, color: downlinkWrongColor, zone: demoZone}
	wrongSIDDomain := gatewayDomain{sid: downlinkWrongSID, color: downlinkTargetColor, zone: demoZone}

	gwWrongColor, err := startDownlinkGatewayForDomain(ctx, until, wrongColorDomain)
	require.NoError(t, err)
	defer func() { require.NoError(t, gwWrongColor.stop()) }()

	gwWrongSID, err := startDownlinkGatewayForDomain(ctx, until, wrongSIDDomain)
	require.NoError(t, err)
	defer func() { require.NoError(t, gwWrongSID.stop()) }()

	tWrongColor, err := creds.issuePositiveTicket(101, wrongColorDomain.sid, wrongColorDomain.color)
	require.NoError(t, err)
	cWrongColor, closeWrongColor, err := dialDownlinkClient(ctx, gwWrongColor.tcpAddr, 101, 0, tWrongColor, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeWrongColor()

	tWrongSID, err := creds.issuePositiveTicket(102, wrongSIDDomain.sid, wrongSIDDomain.color)
	require.NoError(t, err)
	cWrongSID, closeWrongSID, err := dialDownlinkClient(ctx, gwWrongSID.tcpAddr, 102, wrongSIDDomain.sid, tWrongSID, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeWrongSID()

	require.NoError(t, waitBroadcastSession(ctx, gwWrongColor.svc, wrongColorDomain.color, wrongColorDomain.sid))
	require.NoError(t, waitBroadcastSession(ctx, gwWrongSID.svc, wrongSIDDomain.color, wrongSIDDomain.sid))

	// Target ("blue", 1) push must never deliver to ("green", 1) or ("blue", 2) gateways.
	require.NoError(t, verifyWrongScopePush(ctx, gwWrongColor.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst))
	require.NoError(t, verifyWrongScopePush(ctx, gwWrongSID.grpcAddr, downlinkTargetColor, downlinkTargetSID, downlinkNoticeFirst))
	require.NoError(t, cWrongColor.expectNoPacket(ctx, 100*time.Millisecond))
	require.NoError(t, cWrongSID.expectNoPacket(ctx, 100*time.Millisecond))

	// Negative check: verifyWrongScopePush must fail when a push actually delivers to a matching domain.
	require.ErrorContains(t, verifyWrongScopePush(ctx, gwWrongColor.grpcAddr, wrongColorDomain.color, wrongColorDomain.sid, "绿服公告"), "非预期投递")
	require.NoError(t, cWrongColor.readNotice(ctx, "绿服公告"))

	// Matching ("blue", 2) push delivers exclusively to cWrongSID on gwWrongSID.
	status, q, f, err := pushOneDownlinkScope(ctx, gwWrongSID.grpcAddr, wrongSIDDomain.color, wrongSIDDomain.sid, "二服公告")
	require.NoError(t, err)
	require.Equal(t, "queued", status)
	require.Equal(t, 1, q)
	require.Zero(t, f)
	require.NoError(t, cWrongSID.readNotice(ctx, "二服公告"))
}
