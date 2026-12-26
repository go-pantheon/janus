package base

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/go-pantheon/fabrica-net/xnet"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
)

func TestRetiredPublishCannotAdvanceRoute(t *testing.T) {
	t.Parallel()
	r := NewGatewayRoutes()
	old := r.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1))
	if err := r.Connect(old); err != nil {
		t.Fatal(err)
	}
	ctx, release, err := r.TunnelContext(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	v, err := r.acquire(ctx, routeKey{color: "blue", oid: 72})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { <-v.gate; r.release(v, nil) }()
	otherCtx, stop := context.WithCancel(t.Context())
	defer stop()
	other := &binding{ctx: otherCtx, cancel: stop, envelope: &bindingv1.Envelope{Uid: 82, Epoch: 1, BootId: "A"}}
	if err := r.publish(v, other); err != nil {
		t.Fatal(err)
	}
	late := &binding{ctx: ctx, cancel: release, envelope: &bindingv1.Envelope{Uid: 17, Epoch: 2, BootId: "B"}}
	next := r.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1))
	if err := r.Connect(next); err != nil {
		t.Fatal(err)
	}
	if r.publish(v, late) == nil || v.token.epoch != 1 || !other.live() || v.sessions[82] != other {
		t.Fatal("late old publication changed the route or retired another UID")
	}
}

func TestPendingHandshakeOutlivesWinner(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := NewGatewayRoutes()
		auth := func(ctx context.Context) xnet.Session {
			return r.Authenticated(ctx, xnet.NewSession(17, "blue", 1))
		}
		late := auth(t.Context())
		ctx, disconnect := context.WithCancel(t.Context())
		if err := r.Connect(auth(ctx)); err != nil {
			t.Fatal(err)
		}
		disconnect()
		synctest.Wait()
		if r.Connect(late) == nil {
			t.Fatal("cleanup forgot the newer handshake")
		}
		synctest.Wait()
		if len(r.connections) != 0 {
			t.Fatal("retired candidates leaked")
		}
		if err := r.Connect(auth(t.Context())); err != nil {
			t.Fatal("fresh login rejected after cleanup", err)
		}
	})
}

func TestConcurrentConnectionGenerations(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := NewGatewayRoutes()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		candidates := make([]xnet.Session, 0, 32)
		for range 32 {
			candidates = append(candidates, r.Authenticated(ctx, xnet.NewSession(17, "blue", 1)))
		}
		var wg sync.WaitGroup
		for _, ss := range candidates {
			wg.Go(func() {
				if err := r.Connect(ss); err == nil {
					if _, stop, err := r.TunnelContext(ctx, ss); err == nil {
						stop()
					}
				}
			})
		}
		wg.Wait()
		for i, ss := range candidates {
			if (r.CheckSession(ss) == nil) != (i == len(candidates)-1) {
				t.Fatalf("wrong winner at %d", i)
			}
		}
		cancel()
		synctest.Wait()
		if len(r.connections) != 0 {
			t.Fatal("disconnected generation retained")
		}
	})
}

func BenchmarkConnectionCheck(b *testing.B) {
	r := NewGatewayRoutes()
	ss := r.Authenticated(b.Context(), xnet.NewSession(17, "blue", 1))
	if err := r.Connect(ss); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := r.CheckSession(ss); err != nil {
			b.Fatal(err)
		}
	}
}
