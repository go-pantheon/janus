package base

import (
	"context"
	"errors"
	"testing"

	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
)

func TestExactBindingInvalidation(t *testing.T) {
	t.Parallel()
	var routes Routes
	key := routeKey{color: "blue", oid: 72}
	publish := func(uid, epoch int64, session string) (*route, *binding) {
		t.Helper()
		v, err := routes.acquire(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		b := &binding{ctx: ctx, cancel: cancel, envelope: &bindingv1.Envelope{Uid: uid, Session: session, Epoch: epoch, BootId: "A", ActivationId: session[:1]}}
		if err := routes.publish(v, b); err != nil {
			t.Fatal(err)
		}
		<-v.gate
		return v, b
	}
	v, old := publish(17, 1, "a1")
	_, neighbor := publish(82, 1, "a2")
	_, fresh := publish(17, 1, "a3")
	routes.release(v, old)
	if old.live() || !neighbor.live() || !fresh.live() || v.sessions[17] != fresh || v.sessions[82] != neighbor {
		t.Fatal("old same-token error removed a newer binding or another user")
	}
	_, next := publish(17, 2, "b1")
	routes.release(v, fresh)
	routes.release(v, neighbor)
	if neighbor.live() || fresh.live() || !next.live() || v.sessions[17] != next || v.token.epoch != 2 {
		t.Fatal("takeover did not isolate generations")
	}
	routes.release(v, next)
	if routes.idle.Len() != 1 || len(v.sessions) != 0 {
		t.Fatal("idle binding retained a session")
	}
}

func TestBindGateOnlyBlocksSameEntity(t *testing.T) {
	t.Parallel()
	var r Routes
	k := routeKey{color: "blue", oid: 17}
	first, err := r.acquire(t.Context(), k)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.acquire(ctx, k); !errors.Is(err, context.Canceled) {
		t.Fatalf("same entity bypassed gate: %v", err)
	}
	for _, other := range []routeKey{{color: "green", oid: 17}, {color: "blue", oid: 17, kind: 1}, {color: "blue", oid: 72}} {
		v, err := r.acquire(t.Context(), other)
		if err != nil || v == first {
			t.Fatalf("blocked unrelated key %v: %v", other, err)
		}
		<-v.gate
		r.release(v, nil)
	}
	<-first.gate
	r.release(first, nil)
	if len(r.entries) != 0 {
		t.Fatal("failed or canceled bind retained an empty entry")
	}
}
