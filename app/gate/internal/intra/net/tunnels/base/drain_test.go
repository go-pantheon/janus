package base

import (
	"context"
	"sync"
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/stretchr/testify/require"
)

func admittedLink(t *testing.T) (*Link, *admission.Gate) {
	t.Helper()
	l := boundLink(t, tunnels.RoomTunnelType)
	g := admission.New()
	l.routes.Admission = g
	for _, k := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.Report(k, true)
	}
	return l, g
}

func TestDrainFailsIfGuardRetiredBeforeWrite(t *testing.T) {
	t.Parallel()
	l, g := admittedLink(t)
	guard := drainGuard(t, l)
	s, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, 1, s.Inflight)
	l.cancel()
	require.False(t, guard.BeforeWrite())
	require.Equal(t, 1, g.Status().Inflight)
	guard.AfterWrite(context.Canceled)
	require.Equal(t, "failed", g.Status().State)
	require.Error(t, g.BeforeStop(t.Context()))
	require.NoError(t, l.OnStop(t.Context(), nil))
	require.Zero(t, g.Status().Inflight)
}

func drainGuard(t *testing.T, l *Link) xnet.WriteGuard {
	t.Helper()
	request := l.PacketToTunnelMsg(detailPacket()).(Frame)
	require.True(t, l.markSent(request))
	require.True(t, l.accept(request))
	l.received = request
	_, guard, err := l.TunnelMsgToGuardedPack(t.Context(), request)
	require.NoError(t, err)
	require.NotNil(t, guard.AfterWrite)
	return guard
}

func TestDrainWriteOwnership(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"stop-first", "callback-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			l, g := admittedLink(t)
			a, b := drainGuard(t, l), drainGuard(t, l)
			require.True(t, a.BeforeWrite())
			require.True(t, b.BeforeWrite())
			st, err := g.Drain(g.ID())
			require.NoError(t, err)
			require.Equal(t, 2, st.Inflight)
			stop := func() {
				if err := l.OnStop(t.Context(), nil); err != nil {
					t.Error(err)
				}
			}
			done := func() {
				a.AfterWrite(nil)
				a.AfterWrite(context.Canceled)
			}
			switch order {
			case "stop-first":
				stop()
				require.Equal(t, 2, g.Status().Inflight)
				done()
			case "callback-first":
				done()
				stop()
			case "concurrent":
				var wg sync.WaitGroup
				wg.Go(done)
				wg.Go(stop)
				wg.Wait()
			}
			require.Equal(t, 1, g.Status().Inflight)
			require.Equal(t, "draining", g.Status().State)
			b.AfterWrite(context.Canceled)
			b.AfterWrite(nil)
			require.Zero(t, g.Status().Inflight)
			require.Equal(t, "failed", g.Status().State)
			require.Zero(t, l.queued)
		})
	}
}

func TestStopSeparatesPendingFromHandedOff(t *testing.T) {
	t.Parallel()
	l, g := admittedLink(t)
	guard := drainGuard(t, l)
	issued := l.PacketToTunnelMsg(detailPacket()).(Frame)
	require.True(t, l.markSent(issued))
	st, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, 2, st.Inflight)
	require.NoError(t, l.OnStop(t.Context(), context.Canceled))
	require.Equal(t, 1, g.Status().Inflight)
	require.Equal(t, "failed", g.Status().State)
	first := g.Err()
	require.Error(t, first)
	// A canceled enqueue never reaches BeforeWrite.
	guard.AfterWrite(context.Canceled)
	require.NoError(t, l.OnStop(t.Context(), context.Canceled))
	require.Zero(t, g.Status().Inflight)
	require.ErrorIs(t, g.Err(), first)
}

func TestSynchronousPackCannotAcknowledgeAdmittedReply(t *testing.T) {
	t.Parallel()
	l, g := admittedLink(t)
	req := l.PacketToTunnelMsg(detailPacket()).(Frame)
	require.True(t, l.markSent(req))
	require.True(t, l.accept(req))
	l.received = req
	_, err := g.Drain(g.ID())
	require.NoError(t, err)
	pack, err := l.TunnelMsgToPack(t.Context(), req)
	require.Error(t, err)
	require.Nil(t, pack)
	require.Equal(t, "failed", g.Status().State)
	require.Zero(t, g.Status().Inflight)
	require.NoError(t, l.OnStop(t.Context(), nil))
}

func TestPublicationFailureDoesNotGrantRebind(t *testing.T) {
	t.Parallel()
	l, g := admittedLink(t)
	g.Report(admission.Publication, false)
	original := l.current
	_, err := l.ensure(0, 0, true)
	require.ErrorIs(t, err, admission.ErrClosed)
	require.Same(t, original, l.current)
	guard := drainGuard(t, l)
	require.True(t, guard.BeforeWrite())
	guard.AfterWrite(nil)
	require.Zero(t, g.Status().Inflight)
	b := new(binding)
	require.False(t, l.canBind(b))
	require.ErrorIs(t, l.commitBinding(b, func() error { t.Fatal("new binding during publication outage"); return nil }), admission.ErrClosed)
	g.Report(admission.Publication, true)
	require.True(t, l.canBind(b))
	require.NoError(t, l.OnStop(t.Context(), nil))
}
