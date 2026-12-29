package main

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestRoomOnly(t *testing.T) {
	t.Parallel()
	svc := demoGateway{Service: new(service.Service)}
	for _, m := range []int32{0, int32(mod.ModuleID_System), -1, 9999} {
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
