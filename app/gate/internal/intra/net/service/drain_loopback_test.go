//go:build janus_loopback

package service

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-net/tcp/frame"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTCPDrainLoopback(t *testing.T) {
	t.Parallel()
	g := admission.New()
	rt := &router.RouteTable{RouteTable: routetable.NewMasterRouteTable(nil, "test", routetable.WithTTL(time.Hour))}
	svc, err := NewGatewayServiceForDomain(slog.New(slog.DiscardHandler), &conf.Label{}, rt, nil, nil, g, 1, "blue", 1)
	require.NoError(t, err)
	reserved, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := reserved.Addr().String()
	require.NoError(t, reserved.Close())
	srv, err := tcp.NewServer(addr, svc)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, srv.Start(ctx))
	defer func() { require.NoError(t, srv.Stop(ctx)) }()
	cipher, err := tokenCipher()
	require.NoError(t, err)
	token, err := cipher.Encrypt(encode(t, &gate.AuthToken{AccountId: 17, Color: "blue", ServerId: 1, Location: 1, Status: 1, Timeout: time.Now().Add(time.Minute).Unix()}))
	require.NoError(t, err)
	dial := func(allowed bool) (net.Conn, xnet.Codec) {
		t.Helper()
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		require.NoError(t, err)
		require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
		codec := frame.New(conn)
		body := encode(t, &msg.CSHandshake{Token: base64.URLEncoding.EncodeToString(token), Timestamp: time.Now().Unix()})
		require.NoError(t, codec.Encode(encode(t, &pkt.Packet{Seq: int32(seq.SystemSeq_Handshake), Data: body})))
		reply, release, err := codec.Decode()
		if release != nil {
			defer release()
		}
		if allowed {
			require.NoError(t, err)
			var p pkt.Packet
			require.NoError(t, proto.Unmarshal(reply, &p))
			require.Equal(t, int32(seq.SystemSeq_Handshake), p.Seq)
		} else {
			require.Error(t, err)
			require.False(t, errors.Is(err, os.ErrDeadlineExceeded))
			require.NoError(t, conn.Close())
		}
		return conn, codec
	}
	dial(false)
	for _, k := range []admission.Check{admission.Registration, admission.Room, admission.Player} {
		g.Report(k, true)
	}
	g.Report(admission.Publication, true)
	old, codec := dial(true)
	g.Report(admission.Publication, false)
	dial(false)
	require.True(t, g.Serving())
	g.Report(admission.Publication, true)
	require.Eventually(t, func() bool { return len(srv.WIDList()) == 1 }, time.Second, time.Millisecond)
	st, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, 1, st.Connections)
	dial(false)
	for _, index := range []int32{1, 2} {
		require.NoError(t, codec.Encode(encode(t, &pkt.Packet{Mod: int32(mod.ModuleID_User), Seq: int32(seq.UserSeq_Login), Index: index})))
		raw, release, err := codec.Decode()
		require.NoError(t, err)
		var reply pkt.Packet
		err = proto.Unmarshal(raw, &reply)
		release()
		require.NoError(t, err)
		require.Equal(t, int32(seq.SystemSeq_ServerUnexpectedErr), reply.Seq)
		require.Equal(t, index, reply.Index)
	}
	require.NoError(t, old.Close())
	require.Eventually(t, func() bool { return g.Status().State == "drained" && len(srv.WIDList()) == 0 }, time.Second, time.Millisecond)
}
