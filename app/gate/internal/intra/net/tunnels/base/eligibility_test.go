package base

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	room "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type listHandshake struct {
	grpc.ClientStream
	hello *room.TunnelRequest
	delay time.Duration
}

func (s *listHandshake) SendMsg(v any) error {
	s.hello = v.(*room.TunnelRequest)
	return nil
}

func (s *listHandshake) RecvMsg(v any) error {
	time.Sleep(s.delay)
	out := v.(*room.TunnelResponse)
	out.Obj, out.Envelope = s.hello.Obj, s.hello.Envelope
	return nil
}

func TestListBootExpiresWhileGateReady(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"open", "reply", "publish"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				l := boundLink(t, tunnels.RoomTunnelType)
				l.oid = 1
				g := admission.New()
				l.routes.Admission = g
				for _, check := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
					g.Report(check, true)
				}
				s := new(listHandshake)
				if stage == "reply" {
					s.delay = time.Second
				}
				l.protocol.Open = func(context.Context) (grpc.ClientStream, error) {
					if stage == "open" {
						time.Sleep(time.Second)
					}
					return s, nil
				}
				l.protocol.Hello = func(m, op int32, e *bindingv1.Envelope) Frame {
					return &room.TunnelRequest{Obj: 1, Mod: m, Seq: op, Envelope: e}
				}
				l.protocol.Response = func() Frame { return new(room.TunnelResponse) }
				until := time.Now().Add(time.Second)
				a := &routing.Attempt{Selected: "b", Eligible: func() bool { return time.Now().Before(until) }}
				b, sendAttempted, err := l.handshake(a, int32(mod.ModuleID_Room), int32(seq.RoomSeq_RoomList), true)
				require.Equal(t, s.hello != nil, sendAttempted)
				require.Equal(t, stage == "open", s.hello == nil)
				if stage == "publish" {
					require.NoError(t, err)
					defer b.cancel()
					require.NoError(t, checkBind(b, a.Selected))
					require.Empty(t, b.envelope.BootId)
					time.Sleep(time.Second - time.Nanosecond)
					require.True(t, b.eligible())
					time.Sleep(time.Nanosecond)
					err = l.commitBinding(b, func() error {
						t.Fatal("published an expired list boot")
						return nil
					})
				}
				require.ErrorIs(t, err, admission.ErrClosed)
				require.True(t, g.Ready())
			})
		})
	}
}

func TestEstablishedBindingSurvivesBootIneligibility(t *testing.T) {
	t.Parallel()
	l := boundLink(t, tunnels.RoomTunnelType)
	b := l.current
	request := l.PacketToTunnelMsg(detailPacket()).(Frame)
	require.True(t, l.markSent(request))
	b.checkBoot = func() bool { return false }
	require.True(t, b.matches(request))
	require.True(t, l.accept(request))
}

func TestInstallRechecksBootAfterWaitingForGate(t *testing.T) {
	t.Parallel()
	l, g := admittedLink(t)
	l.current = nil
	l.pushIndex = 7
	ready := l.ready
	var granted atomic.Bool
	granted.Store(true)
	ctx, cancel := context.WithCancel(l.ctx)
	defer cancel()
	b := &binding{ctx: ctx, cancel: cancel, list: true, checkBoot: granted.Load}
	done := make(chan error, 1)
	// Hold the gate until the installer owns the link lock. Only the selected
	// boot loses admission while the gateway as a whole remains ready.
	err := g.Commit(func() error {
		go func() {
			_, err := l.install(b)
			done <- err
		}()
		require.Eventually(t, func() bool {
			if !l.mu.TryLock() {
				return true
			}
			l.mu.Unlock()
			return false
		}, time.Second, time.Millisecond)
		granted.Store(false)
		return nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, <-done, admission.ErrClosed)
	require.True(t, g.Ready())
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Nil(t, l.current)
	require.Equal(t, int32(7), l.pushIndex)
	select {
	case <-ready:
		t.Fatal("rejected list bind woke readers")
	default:
	}

	granted.Store(true)
	// A fresh grant cannot resurrect the canceled stream.
	_, err = l.install(b)
	require.ErrorContains(t, err, "retired tunnel")
	next := &binding{ctx: l.ctx, list: true, checkBoot: granted.Load}
	got, err := l.install(next)
	require.NoError(t, err)
	require.Same(t, next, got)
	require.Same(t, next, l.current)
	require.Zero(t, l.pushIndex)
	select {
	case <-ready:
	default:
		t.Fatal("accepted list bind did not wake readers")
	}
}

func TestRouteRechecksBootAfterWaitingForLock(t *testing.T) {
	t.Parallel()
	l, g := admittedLink(t)
	r := l.routes
	v, err := r.acquire(l.ctx, routeKey{color: l.Color(), sid: l.routeSID(), kind: l.Type(), oid: l.OID()})
	require.NoError(t, err)
	defer func() { <-v.gate; r.release(v, nil) }()
	old := l.current
	old.ctx, old.cancel = context.WithCancel(l.ctx)
	defer old.cancel()
	require.NoError(t, l.commitBinding(old, func() error { return r.publish(v, old) }))

	var granted atomic.Bool
	granted.Store(true)
	next := &binding{ctx: l.ctx, checkBoot: granted.Load, envelope: &bindingv1.Envelope{
		Uid: old.envelope.Uid, BootId: "next", Epoch: old.envelope.Epoch + 1, ActivationId: "new",
	}}
	entered := make(chan struct{})
	done := make(chan error, 1)
	r.mu.Lock()
	go func() {
		done <- l.commitBinding(next, func() error {
			close(entered)
			return r.publish(v, next)
		})
	}()
	// The outer eligibility check passed, but publication cannot yet mutate v.
	select {
	case <-entered:
	case err := <-done:
		r.mu.Unlock()
		t.Fatalf("did not enter route publication: %v", err)
	}
	granted.Store(false)
	r.mu.Unlock()
	require.ErrorIs(t, <-done, admission.ErrClosed)
	require.True(t, g.Ready())
	require.Equal(t, tokenOf(old.envelope), v.token)
	require.Same(t, old, v.sessions[old.envelope.Uid])
	require.True(t, old.live())

	granted.Store(true)
	require.NoError(t, l.commitBinding(next, func() error { return r.publish(v, next) }))
	require.Equal(t, tokenOf(next.envelope), v.token)
	require.Same(t, next, v.sessions[next.envelope.Uid])
	require.False(t, old.live())
}
