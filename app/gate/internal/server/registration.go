package server

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
)

// Kratos calls Endpoint before Run's server goroutines. HTTP and gRPC bind
// there, but Fabrica's TCP and WS endpoints are just configured addresses.
// Run registration as a server so a startup failure also stops its peers.
type Registration struct {
	gate      *admission.Gate
	registrar registry.Registrar
	ping      func(context.Context) bool
	valid     func(context.Context, *registry.ServiceInstance) bool
	ctx       context.Context
	cancel    context.CancelFunc
	listeners []*listener
}

func newRegistration(g *admission.Gate, rr registry.Registrar, ping func(context.Context) bool, valid func(context.Context, *registry.ServiceInstance) bool) *Registration {
	ctx, cancel := context.WithCancel(context.Background())
	return &Registration{gate: g, registrar: rr, ping: ping, valid: valid, ctx: ctx, cancel: cancel}
}

type network interface {
	transport.Server
	transport.Endpointer
	StopTriggered() <-chan struct{}
}

type listener struct {
	network
	gate    *admission.Gate
	bound   chan struct{}
	closing atomic.Bool
}

func (r *Registration) Listener(s network) transport.Server {
	l := &listener{network: s, gate: r.gate, bound: make(chan struct{})}
	r.listeners = append(r.listeners, l)
	return l
}

func (l *listener) Start(ctx context.Context) error {
	if err := l.network.Start(ctx); err != nil {
		l.gate.Fail(err)
		return err
	}
	close(l.bound)
	<-l.StopTriggered()
	if !l.closing.Load() {
		err := errors.New("gateway listener stopped unexpectedly")
		l.gate.Fail(err)
		return err
	}
	return nil
}

func (l *listener) Stop(ctx context.Context) error {
	l.closing.Store(true)
	return l.network.Stop(ctx)
}

func validEndpoints(endpoints []string) bool {
	if len(endpoints) == 0 {
		return false
	}
	for _, ep := range endpoints {
		u, err := url.Parse(ep)
		if err != nil || u.Scheme == "" || u.Hostname() == "" || net.ParseIP(u.Hostname()).IsUnspecified() {
			return false
		}
		if n, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || n == 0 {
			return false
		}
	}
	return true
}

func (r *Registration) wait(ctx context.Context) error {
	for _, l := range r.listeners {
		select {
		case <-l.bound:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if !r.ping(ctx) {
		return errors.New("gateway redis check failed")
	}
	for _, l := range r.listeners {
		select {
		case <-l.StopTriggered():
			return errors.New("gateway listener unavailable")
		default:
		}
	}
	return ctx.Err()
}

func (r *Registration) Start(ctx context.Context) (err error) {
	defer func() { r.gate.Fail(err) }()
	info, ok := kratos.FromContext(ctx)
	if !ok || info.ID() != r.gate.ID() || !validEndpoints(info.Endpoint()) {
		return errors.New("invalid gateway registration")
	}
	instance := &registry.ServiceInstance{ID: info.ID(), Name: info.Name(), Version: info.Version(), Metadata: info.Metadata(), Endpoints: info.Endpoint()}
	startup, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()
	if err = r.wait(startup); err != nil {
		return err
	}
	// A lost register response can still leave our unique key in etcd.
	defer func() {
		r.gate.Report(admission.Registration, false)
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		err = errors.Join(err, r.registrar.Deregister(cleanup, instance))
	}()
	if err = r.registrar.Register(startup, instance); err != nil {
		return err
	}
	cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		probe, stop := context.WithTimeout(r.ctx, time.Second)
		ok := r.ping(probe) && r.valid(probe, instance) && probe.Err() == nil
		stop()
		r.gate.Report(admission.Registration, ok)
		select {
		case <-r.ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (r *Registration) Stop(context.Context) error {
	r.cancel()
	return nil
}
