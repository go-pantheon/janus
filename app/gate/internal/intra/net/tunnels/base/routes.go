package base

import (
	"container/list"
	"context"
	"errors"
	"sync"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
)

// Each gateway service owns its own table. Keep live bindings pinned and
// retain a bounded set of last-known boots for reconnects.
type Routes struct {
	Admission   *admission.Gate
	mu          sync.Mutex
	entries     map[routeKey]*route
	connections map[principal]*connections
	idle        list.List
}

type routeKey struct {
	color string
	sid   int64
	kind  int32
	oid   int64
}

type route struct {
	key      routeKey
	gate     chan struct{}
	users    int
	idle     *list.Element
	token    token
	sessions map[int64]*binding
}

type token struct {
	epoch            int64
	boot, activation string
}

func tokenOf(e *bindingv1.Envelope) token {
	return token{e.Epoch, e.BootId, e.ActivationId}
}

func (r *Routes) acquire(ctx context.Context, k routeKey) (*route, error) {
	r.mu.Lock()
	if r.entries == nil {
		r.entries = make(map[routeKey]*route)
	}
	v := r.entries[k]
	if v == nil {
		v = &route{key: k, gate: make(chan struct{}, 1), sessions: make(map[int64]*binding)}
		r.entries[k] = v
	}
	if v.idle != nil {
		r.idle.Remove(v.idle)
		v.idle = nil
	}
	v.users++
	r.mu.Unlock()
	select {
	case v.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-v.gate
			r.release(v, nil)
			return nil, err
		}
		return v, nil
	case <-ctx.Done():
		r.release(v, nil)
		return nil, ctx.Err()
	}
}

// Only the holder of gate may change the token. A binding pointer is a
// unique revision even when the same UID reconnects to the same token.
func (r *Routes) publish(v *route, b *binding) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A newer connection can retire this stream after checkBind and before
	// publication. Never advance the route token or evict peers in that case.
	if !b.live() {
		return errors.New("retired connection during bind")
	}
	t := tokenOf(b.envelope)
	if t.epoch < v.token.epoch || (t.epoch == v.token.epoch && t != v.token) {
		return errors.New("stale or conflicting binding")
	}
	// Gate.Commit already holds the gate. Only recheck the boot after waiting for mu.
	if !b.eligible() {
		return admission.ErrClosed
	}
	if t != v.token {
		for _, old := range v.sessions {
			old.cancel()
		}
		clear(v.sessions)
		v.token = t
	}
	if old := v.sessions[b.envelope.Uid]; old != nil {
		old.cancel()
	}
	v.sessions[b.envelope.Uid] = b
	return nil
}

func (r *Routes) release(v *route, b *binding) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b != nil && v.sessions[b.envelope.Uid] == b {
		delete(v.sessions, b.envelope.Uid)
	}
	v.users--
	if v.users != 0 {
		return
	}
	if v.token.boot == "" {
		delete(r.entries, v.key)
		return
	}
	v.idle = r.idle.PushBack(v.key)
	const maxIdleRoutes = 4096
	if r.idle.Len() > maxIdleRoutes {
		delete(r.entries, r.idle.Remove(r.idle.Front()).(routeKey))
	}
}
