package base

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func readyGate(g *admission.Gate) {
	for _, check := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.Report(check, true)
	}
}

type roomBindStream struct {
	grpc.ClientStream
	hello *intra.TunnelRequest
	epoch int64
}

func (s *roomBindStream) SendMsg(v any) error {
	s.hello = v.(*intra.TunnelRequest)
	return nil
}

func (s *roomBindStream) RecvMsg(v any) error {
	out := v.(*intra.TunnelResponse)
	e := &bindingv1.Envelope{Bind: true, Uid: s.hello.Envelope.Uid, Session: s.hello.Envelope.Session}
	if s.hello.Seq != int32(seq.RoomSeq_RoomList) {
		e.Epoch, e.BootId, e.ActivationId = s.epoch, "boot", "act"
	}
	out.Obj, out.Envelope = s.hello.Obj, e
	return nil
}

func newTestRoomLink(
	t *testing.T, oid int64, g *admission.Gate,
	open func(context.Context) (grpc.ClientStream, error),
	onRequest func(),
) *Link {
	t.Helper()
	var epochs atomic.Int64
	if open == nil {
		open = func(context.Context) (grpc.ClientStream, error) {
			return &roomBindStream{epoch: epochs.Add(1)}, nil
		}
	}
	return NewLink(t.Context(), New(tunnels.RoomTunnelType, oid, xnet.NewSession(17, "blue", 0), slog.Default()), &Routes{Admission: g}, Protocol{
		Open: open,
		Hello: func(m, op int32, e *bindingv1.Envelope) Frame {
			return &intra.TunnelRequest{Obj: oid, Mod: m, Seq: op, Envelope: e}
		},
		Response: func() Frame { return new(intra.TunnelResponse) },
		Request: func(p xnet.PacketMessage, e *bindingv1.Envelope) Frame {
			if onRequest != nil {
				onRequest()
			}
			return &intra.TunnelRequest{
				Mod: p.GetMod(), Seq: p.GetSeq(), Obj: p.GetObj(), Index: p.GetIndex(),
				ConnId: p.GetConnId(), FragId: p.GetFragId(), FragCount: p.GetFragCount(), FragIndex: p.GetFragIndex(), Envelope: e,
			}
		},
	})
}

func roomOpPacket(oid int64, op seq.RoomSeq) *pkt.Packet {
	p := detailPacket()
	p.Obj, p.Seq = oid, int32(op)
	return p
}

func requireRejectedClosed(t *testing.T, msg xnet.TunnelMessage) {
	t.Helper()
	rej, ok := msg.(*Rejected)
	require.True(t, ok, "expected Rejected, got %T", msg)
	require.ErrorIs(t, rej.Err, admission.ErrClosed)
}

func TestRoomIdleAfterAdmissionClosedAndRebind(t *testing.T) {
	t.Parallel()
	t.Run("precheck_closed_then_rebind", func(t *testing.T) {
		t.Parallel()
		g := admission.New()
		l := newTestRoomLink(t, 17, g, nil, nil)
		t.Cleanup(func() { _ = l.OnStop(t.Context(), nil) })

		require.False(t, l.Idle())
		requireRejectedClosed(t, l.PacketToTunnelMsg(detailPacket()))
		require.NoError(t, l.ctx.Err())
		require.True(t, l.Idle())

		readyGate(g)
		msg := l.PacketToTunnelMsg(detailPacket())
		require.IsType(t, &intra.TunnelRequest{}, msg)
		require.False(t, l.Idle())
	})

	t.Run("first_bind_in_flight_then_boot_ineligible_and_rebind", func(t *testing.T) {
		t.Parallel()
		g := admission.New()
		readyGate(g)
		entered := make(chan struct{})
		release := make(chan struct{})
		var bootOK atomic.Bool
		var epochs atomic.Int64
		l := newTestRoomLink(t, 17, g, func(context.Context) (grpc.ClientStream, error) {
			if !bootOK.Load() {
				close(entered)
				<-release
				return nil, admission.ErrClosed
			}
			return &roomBindStream{epoch: epochs.Add(1)}, nil
		}, nil)
		t.Cleanup(func() { _ = l.OnStop(t.Context(), nil) })

		done := make(chan xnet.TunnelMessage, 1)
		go func() { done <- l.PacketToTunnelMsg(detailPacket()) }()
		<-entered
		require.False(t, l.Idle())
		close(release)

		requireRejectedClosed(t, <-done)
		require.True(t, g.Ready())
		require.NoError(t, l.ctx.Err())
		require.True(t, l.Idle())

		bootOK.Store(true)
		require.IsType(t, &intra.TunnelRequest{}, l.PacketToTunnelMsg(detailPacket()))
		require.False(t, l.Idle())
	})
}

func TestRoomSwitchIdleAfterAdmissionClosed(t *testing.T) {
	t.Parallel()
	g := admission.New()
	readyGate(g)
	var allowRoom atomic.Bool
	var opens atomic.Int64
	l := newTestRoomLink(t, 1, g, func(context.Context) (grpc.ClientStream, error) {
		n := opens.Add(1)
		if n == 2 && !allowRoom.Load() {
			return nil, admission.ErrClosed
		}
		return &roomBindStream{epoch: n}, nil
	}, nil)
	t.Cleanup(func() { _ = l.OnStop(t.Context(), nil) })

	listReq := l.PacketToTunnelMsg(roomOpPacket(1, seq.RoomSeq_RoomList)).(Frame)
	require.True(t, l.markSent(listReq))
	require.True(t, l.accept(listReq))
	l.mu.Lock()
	l.outstanding = 0
	l.mu.Unlock()
	g.Leave()
	require.False(t, l.Idle())

	// Switch from list to room 1 fails during bind with boot ineligible.
	requireRejectedClosed(t, l.PacketToTunnelMsg(roomOpPacket(1, seq.RoomSeq_RoomDetail)))
	require.NoError(t, l.ctx.Err())
	require.Nil(t, l.current)
	require.True(t, l.Idle())

	allowRoom.Store(true)
	require.IsType(t, &intra.TunnelRequest{}, l.PacketToTunnelMsg(roomOpPacket(1, seq.RoomSeq_RoomDetail)))
	require.False(t, l.Idle())
}

func TestRoomAdmissionClosedInstallToAdmitStartsIdleTimer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := admission.New()
		readyGate(g)
		var closeOnce sync.Once
		l := newTestRoomLink(t, 17, g, nil, func() {
			closeOnce.Do(func() { g.Report(admission.Room, false) })
		})
		t.Cleanup(func() { _ = l.OnStop(t.Context(), nil) })

		requireRejectedClosed(t, l.PacketToTunnelMsg(detailPacket()))
		require.NoError(t, l.ctx.Err())
		l.mu.Lock()
		bound := l.current
		hasTimer := l.idle != nil
		l.mu.Unlock()
		require.NotNil(t, bound)
		require.True(t, bound.live())
		require.True(t, hasTimer)
		require.False(t, l.Idle())

		time.Sleep(roomIdle - time.Millisecond)
		synctest.Wait()
		require.True(t, bound.live())
		require.False(t, l.Idle())

		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.False(t, bound.live())
		require.True(t, l.Idle())

		readyGate(g)
		require.IsType(t, &intra.TunnelRequest{}, l.PacketToTunnelMsg(detailPacket()))
		require.False(t, l.Idle())
	})
}

func TestRoomAdmissionClosedDoesNotExtendExistingIdleTimer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := admission.New()
		readyGate(g)
		l := newTestRoomLink(t, 17, g, nil, nil)
		t.Cleanup(func() { _ = l.OnStop(t.Context(), nil) })

		req := l.PacketToTunnelMsg(detailPacket()).(Frame)
		require.True(t, l.markSent(req))
		require.True(t, l.accept(req))
		l.mu.Lock()
		bound := l.current
		l.outstanding = 0
		l.progress(bound)
		l.mu.Unlock()
		g.Leave()

		time.Sleep(10 * time.Second)
		synctest.Wait()
		g.Report(admission.Room, false)
		requireRejectedClosed(t, l.PacketToTunnelMsg(detailPacket()))
		require.True(t, bound.live())
		require.False(t, l.Idle())

		// Must expire at original roomIdle (5s remaining), not 15s from rejection.
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.False(t, bound.live())
		require.True(t, l.Idle())
	})
}

func TestRoomAdmissionClosedPreservesActiveWork(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"pending", "sending", "received", "queued", "partial", "outstanding"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, g := admittedLink(t)
			l.current.ctx, l.current.cancel = context.WithCancel(l.ctx)
			t.Cleanup(func() { _ = l.OnStop(t.Context(), nil) })

			var guard xnet.WriteGuard
			switch name {
			case "pending":
				req := l.PacketToTunnelMsg(detailPacket())
				require.IsType(t, &intra.TunnelRequest{}, req)
			case "sending":
				l.mu.Lock()
				l.sending = 1
				l.mu.Unlock()
			case "received":
				l.mu.Lock()
				l.received = &intra.TunnelResponse{}
				l.mu.Unlock()
			case "queued":
				guard = drainGuard(t, l)
				t.Cleanup(func() { guard.AfterWrite(nil) })
			case "partial":
				l.mu.Lock()
				l.partial = "frag-0"
				l.mu.Unlock()
			case "outstanding":
				require.True(t, g.Enter())
				l.mu.Lock()
				l.outstanding = 1
				l.mu.Unlock()
			}

			g.Report(admission.Room, false)
			requireRejectedClosed(t, l.PacketToTunnelMsg(detailPacket()))
			l.mu.Lock()
			detached, idle, live := l.detached, l.idle, l.current.live()
			l.mu.Unlock()
			require.NoError(t, l.ctx.Err())
			require.True(t, live)
			require.False(t, detached)
			require.Nil(t, idle)
			require.False(t, l.Idle())
		})
	}
}

func TestPlayerUnaffectedByAdmissionClosed(t *testing.T) {
	t.Parallel()
	for _, bound := range []bool{false, true} {
		name := "unbound"
		if bound {
			name = "bound"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := boundLink(t, tunnels.PlayerTunnelType)
			g := admission.New()
			l.routes.Admission = g
			if !bound {
				l.current = nil
			} else {
				l.current.ctx, l.current.cancel = context.WithCancel(l.ctx)
			}
			t.Cleanup(func() { _ = l.OnStop(t.Context(), nil) })

			p := &pkt.Packet{Obj: 17, Mod: int32(mod.ModuleID_User), Seq: 1, Index: 1}
			requireRejectedClosed(t, l.PacketToTunnelMsg(p))
			l.mu.Lock()
			detached, idle, cur := l.detached, l.idle, l.current
			l.mu.Unlock()
			require.NoError(t, l.ctx.Err())
			require.False(t, detached)
			require.Nil(t, idle)
			require.False(t, l.Idle())
			if bound {
				require.NotNil(t, cur)
				require.True(t, cur.live())
			}
		})
	}
}

func TestRoomAdmissionClosedConcurrentOnStop(t *testing.T) {
	t.Parallel()
	for _, installBeforeClose := range []bool{false, true} {
		name := "unbound"
		if installBeforeClose {
			name = "install_to_admit"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 64 {
				g := admission.New()
				var onRequest func()
				if installBeforeClose {
					readyGate(g)
					onRequest = func() { g.Report(admission.Room, false) }
				}
				l := newTestRoomLink(t, 17, g, nil, onRequest)
				var wg sync.WaitGroup
				wg.Go(func() { _ = l.PacketToTunnelMsg(detailPacket()) })
				wg.Go(func() { _ = l.OnStop(t.Context(), context.Canceled) })
				wg.Wait()
				l.mu.Lock()
				stopped, idle := l.stopped, l.idle
				l.mu.Unlock()
				require.True(t, stopped)
				require.Error(t, l.ctx.Err())
				require.Nil(t, idle)
				require.True(t, l.Idle())
			}
		})
	}
}
