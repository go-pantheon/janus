package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	pushv1svc "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func pushOneDownlink(ctx context.Context, addr, text string) (string, error) {
	conn, err := grpc.NewClient(
		"passthrough:///"+addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithNoProxy(),
		grpc.WithDisableRetry(),
	)
	if err != nil {
		return "unknown", err
	}
	defer func() { _ = conn.Close() }()

	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	callCtx = metadata.NewOutgoingContext(callCtx, metadata.Pairs(
		pushv1svc.MetadataColor, downlinkTargetColor,
		pushv1svc.MetadataSID, "1",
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
		return "unknown", err
	}
	if resp.Pushed && len(tr.Get(pushv1svc.TrailerQueued)) == 1 && tr.Get(pushv1svc.TrailerQueued)[0] == "1" &&
		len(tr.Get(pushv1svc.TrailerFailed)) == 1 && tr.Get(pushv1svc.TrailerFailed)[0] == "0" {
		return "queued", nil
	}
	return "unknown", nil
}

//nolint:paralleltest // runDownlinkWith mutates process-wide profile endpoint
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
				status, pushErr := pushOneDownlink(callCtx, gAddr, downlinkNoticeFirst)
				require.NoError(t, pushErr)
				require.Equal(t, "queued", status)
			}
			return "DOWNLINK_SENT\n", nil
		case "--downlink-partial":
			s1, err1 := pushOneDownlink(callCtx, gates[0], downlinkNoticeSecond)
			require.NoError(t, err1)
			require.Equal(t, "queued", s1)

			s2, err2 := pushOneDownlink(callCtx, gates[1], downlinkNoticeSecond)
			require.Error(t, err2)
			require.Equal(t, "unknown", s2)
			return "DOWNLINK_PARTIAL\n", nil
		default:
			t.Fatalf("unexpected subcommand %q", args[0])
			return "", nil
		}
	}

	require.NoError(t, runDownlinkWith(ctx, creds, invoker))
	require.Len(t, calls, 2)
	require.Equal(t, "--downlink", calls[0][0])
	require.Equal(t, "--downlink-partial", calls[1][0])
}
