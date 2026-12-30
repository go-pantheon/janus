package base

import (
	"context"
	"log/slog"
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	"github.com/stretchr/testify/require"
)

func TestRouteCacheIsolatesBySID(t *testing.T) {
	t.Parallel()

	var routes Routes
	k1 := routeKey{color: "blue", sid: 1, kind: int32(tunnels.PlayerTunnelType), oid: 17}
	k7 := routeKey{color: "blue", sid: 7, kind: int32(tunnels.PlayerTunnelType), oid: 17}

	v1, err := routes.acquire(t.Context(), k1)
	require.NoError(t, err)
	ctx1, cancel1 := context.WithCancel(t.Context())
	t.Cleanup(cancel1)
	b1 := &binding{ctx: ctx1, cancel: cancel1, envelope: &bindingv1.Envelope{Uid: 17, Session: "s1", Epoch: 1, BootId: "boot-1", ActivationId: "a1"}}
	require.NoError(t, routes.publish(v1, b1))
	<-v1.gate

	v7, err := routes.acquire(t.Context(), k7)
	require.NoError(t, err)
	require.NotSame(t, v1, v7)
	require.Empty(t, v7.token.boot, "SID 7 must not inherit SID 1 preferred boot")
	ctx7, cancel7 := context.WithCancel(t.Context())
	t.Cleanup(cancel7)
	b7 := &binding{ctx: ctx7, cancel: cancel7, envelope: &bindingv1.Envelope{Uid: 17, Session: "s7", Epoch: 1, BootId: "boot-7", ActivationId: "a7"}}
	require.NoError(t, routes.publish(v7, b7))
	<-v7.gate

	require.True(t, b1.live(), "publishing SID 7 must not cancel SID 1 binding")
	require.True(t, b7.live())
	require.Equal(t, "boot-1", v1.token.boot)
	require.Equal(t, "boot-7", v7.token.boot)
}

func TestLinkRejectsCrossServerProfilePacket(t *testing.T) {
	t.Parallel()

	ss := xnet.NewSession(17, "blue", 1, xnet.WithSID(1))
	l := NewLink(t.Context(), New(tunnels.PlayerTunnelType, 17, ss, slog.New(slog.DiscardHandler)), new(Routes), Protocol{})
	p := &clipkt.Packet{
		Mod: int32(climod.ModuleID_User),
		Seq: int32(cliseq.UserSeq_CrossServerProfile),
		Obj: 17,
	}
	rejected, ok := l.PacketToTunnelMsg(p).(*Rejected)
	require.True(t, ok)
	require.ErrorContains(t, rejected.Err, "cross-server profile cannot use tunnel")
}
