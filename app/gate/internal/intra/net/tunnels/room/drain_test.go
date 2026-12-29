package room

import (
	"log/slog"
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
)

func TestDrainKeepsPendingReplyAndRejectsCachedLink(t *testing.T) {
	t.Parallel()
	g := admission.New()
	for _, k := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.Report(k, true)
	}
	client := make(controlledClient, 1)
	l, err := NewTunnel(t.Context(), 1, client, xnet.NewSession(17, "blue", 0), slog.Default(), &base.Routes{Admission: g})
	require.NoError(t, err)
	p := roomPacket(seq.RoomSeq_RoomDetail)
	issued := issueAsync(l, p)
	s := <-client
	s.replies <- response(<-s.sent)
	sent := sendAsync(l, <-issued)
	req := <-s.sent
	require.NoError(t, <-sent)
	st, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, 1, st.Inflight)
	denied := l.PacketToTunnelMsg(p)
	require.ErrorIs(t, denied.(*base.Rejected).Err, admission.ErrClosed)
	require.NoError(t, s.ctx.Err())
	s.replies <- response(req)
	reply, err := l.SCHandle()
	require.NoError(t, err)
	_, guard, err := l.TunnelMsgToGuardedPack(t.Context(), reply)
	require.NoError(t, err)
	require.Equal(t, 1, g.Status().Inflight)
	require.True(t, guard.BeforeWrite())
	require.Equal(t, 1, g.Status().Inflight)
	require.Equal(t, "draining", g.Status().State)
	guard.AfterWrite(nil)
	require.Equal(t, "drained", g.Status().State)
	require.NoError(t, l.OnStop(t.Context(), nil))
}
