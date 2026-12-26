package base

import (
	"testing"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/stretchr/testify/require"
)

func TestDrainFailsIfGuardRetiredBeforeWrite(t *testing.T) {
	t.Parallel()
	l := boundLink(t, tunnels.RoomTunnelType)
	g := admission.New()
	l.routes.Admission = g
	for _, k := range []admission.Check{admission.Registration, admission.Player, admission.Room} {
		g.Report(k, true)
	}
	request := l.PacketToTunnelMsg(detailPacket()).(Frame)
	require.True(t, l.markSent(request))
	require.True(t, l.accept(request))
	l.received = request
	_, guard, err := l.TunnelMsgToGuardedPack(t.Context(), request)
	require.NoError(t, err)
	s, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, 1, s.Inflight)
	l.cancel()
	require.False(t, guard.BeforeWrite())
	require.Equal(t, "failed", g.Status().State)
	require.Error(t, g.BeforeStop(t.Context()))
	require.NoError(t, l.OnStop(t.Context(), nil))
	require.Zero(t, g.Status().Inflight)
}
