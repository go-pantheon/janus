package base

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/go-pantheon/fabrica-net/xnet"
)

// NewGatewayRoutes requires an authenticated connection from the first tunnel.
func NewGatewayRoutes() Routes {
	return Routes{connections: make(map[principal]*connections)}
}

type principal struct {
	color string
	uid   int64
}

type connections struct {
	next, latest uint64
	count        int
	current      *connection
}

type connection struct {
	xnet.Session
	owner      *Routes
	generation uint64
	ctx        context.Context
	cancel     context.CancelFunc
	connected  atomic.Bool
}

var (
	errRetired = errors.New("inactive gateway connection")
	closedDone = func() chan struct{} {
		ch := make(chan struct{})
		close(ch)
		return ch
	}()
)

// Authenticated reserves an order, not the right to send. Handshake writes
// can finish out of order. Keep the watermark while any candidate is alive.
func (r *Routes) Authenticated(parent context.Context, ss xnet.Session) xnet.Session {
	key := principal{ss.Color(), ss.UID()}
	ctx, cancel := context.WithCancel(parent)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connections == nil {
		r.connections = make(map[principal]*connections)
	}
	group := r.connections[key]
	if group == nil {
		group = &connections{}
		r.connections[key] = group
	}
	group.next++
	group.count++
	c := &connection{Session: ss, owner: r, generation: group.next, ctx: ctx, cancel: cancel}
	// The per-worker context also ends on a failed handshake write, where
	// Fabrica deliberately skips OnDisconnect.
	context.AfterFunc(ctx, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if group.current == c {
			group.current = nil
		}
		group.count--
		if group.count == 0 {
			delete(r.connections, key)
		}
	})
	return c
}

func (r *Routes) Connect(ss xnet.Session) error {
	c, ok := ss.(*connection)
	if !ok || c.owner != r {
		return errRetired
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.ctx.Err() != nil {
		return errRetired
	}
	group := r.connections[principal{c.Color(), c.UID()}]
	if group.current == c {
		return nil
	}
	if c.generation <= group.latest {
		c.cancel()
		return errRetired
	}
	if group.current != nil {
		// All Player, Room and list links inherit this cancellation, even
		// if they have not yet entered the route table.
		group.current.cancel()
	}
	group.latest = c.generation
	group.current = c
	c.connected.Store(true)
	return nil
}

func (r *Routes) CheckSession(ss xnet.Session) error {
	c, ok := ss.(*connection)
	if !ok || c.owner != r || !c.connected.Load() || c.ctx.Err() != nil {
		return errRetired
	}
	return nil
}

// SessionDone returns a channel that closes when ss is retired or disconnected.
func (r *Routes) SessionDone(ss xnet.Session) <-chan struct{} {
	c, ok := ss.(*connection)
	if !ok || c.owner != r || !c.connected.Load() {
		return closedDone
	}
	return c.ctx.Done()
}

// TunnelContext makes connection retirement synchronous with route publication.
// The worker may also stop a tunnel before the connection context ends.
func (r *Routes) TunnelContext(worker context.Context, ss xnet.Session) (context.Context, context.CancelFunc, error) {
	if err := worker.Err(); err != nil {
		return nil, nil, err
	}
	c, ok := ss.(*connection)
	if !ok {
		return nil, nil, errRetired
	}
	if err := r.CheckSession(ss); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(c.ctx)
	stop := context.AfterFunc(worker, cancel)
	return ctx, func() { stop(); cancel() }, nil
}
