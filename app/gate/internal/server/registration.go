package server

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"sync"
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
	gate         *admission.Gate
	registrar    registry.Registrar
	ping         func(context.Context) bool
	valid        func(context.Context, *registry.ServiceInstance) bool
	ctx          context.Context
	cancel       context.CancelFunc
	listeners    []*listener
	onRegistered func() error
}

func newRegistration(g *admission.Gate, rr registry.Registrar, ping func(context.Context) bool, valid func(context.Context, *registry.ServiceInstance) bool) *Registration {
	ctx, cancel := context.WithCancel(context.Background())
	return &Registration{gate: g, registrar: rr, ping: ping, valid: valid, ctx: ctx, cancel: cancel}
}

// OnRegistered sets a hook invoked once inside Start immediately after
// registrar.Register succeeds and before the startup context is canceled.
func (r *Registration) OnRegistered(fn func() error) {
	if r != nil {
		r.onRegistered = fn
	}
}

var errRegistrationAborted = errors.New("gateway registration aborted")

func (r *Registration) notifyRegistered(ctx, startup context.Context) error {
	if r.onRegistered == nil {
		return nil
	}
	if startup.Err() != nil || r.ctx.Err() != nil || ctx.Err() != nil {
		return errRegistrationAborted
	}
	state := r.gate.Status().State
	if r.gate.Err() != nil || r.gate.MonitorError() != nil ||
		state == "draining" || state == "drained" || state == "failed" {
		return errRegistrationAborted
	}
	return r.onRegistered()
}

type endpointServer interface {
	transport.Server
	transport.Endpointer
}

// Kratos keeps only the first server error, and suppresses it if it
// contains cancellation. Capture peer failures before that reduction.
type peer struct {
	endpointServer
	gate *admission.Gate
}

func (r *Registration) Peer(s endpointServer) transport.Server {
	return &peer{endpointServer: s, gate: r.gate}
}

func (p *peer) Start(ctx context.Context) error {
	err := p.endpointServer.Start(ctx)
	if onlyCanceled(err) && p.gate.Status().State == "drained" {
		return nil
	}
	p.gate.RecordExit(err)
	return err
}

func (p *peer) Stop(ctx context.Context) error {
	err := p.endpointServer.Stop(ctx)
	if onlyCanceled(err) {
		err = nil
	}
	p.gate.RecordExit(err)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		p.gate.RecordExit(ctx.Err())
	}
	return err
}

func onlyCanceled(err error) bool {
	if !errors.Is(err, context.Canceled) {
		return false
	}
	if list, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range list.Unwrap() {
			if !onlyCanceled(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyCanceled(cause)
	}
	return true
}

type network interface {
	endpointServer
	StopTriggered() <-chan struct{}
}

type listener struct {
	network
	bound   chan struct{}
	closing atomic.Bool
}

func (r *Registration) Listener(s network) transport.Server {
	l := &listener{network: s, bound: make(chan struct{})}
	r.listeners = append(r.listeners, l)
	return r.Peer(l)
}

func (l *listener) Start(ctx context.Context) error {
	if err := l.network.Start(ctx); err != nil {
		return err
	}
	close(l.bound)
	<-l.StopTriggered()
	if !l.closing.Load() {
		return errors.New("gateway listener stopped unexpectedly")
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

var (
	gateBoot = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	gateSlot = regexp.MustCompile(`^gate-[a-d]$`)
)

// Match the local deployment's complete Gate record before claiming its slot.
func validGateInstance(si *registry.ServiceInstance) bool {
	if si == nil || !gateBoot.MatchString(si.ID) || si.Name != "janus.gate.interface" || si.Version != "v0.0.1" {
		return false
	}
	node := si.Metadata["node"]
	if !gateSlot.MatchString(node) || !maps.Equal(si.Metadata, map[string]string{
		"svc": si.Name, "ver": si.Version, "profile": "DEV", "color": "local",
		"node": node, "pantheon.boot": si.ID,
	}) || len(si.Endpoints) != 6 {
		return false
	}
	first, err := url.Parse(si.Endpoints[0])
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(first.Hostname())
	if err != nil || !ip.IsGlobalUnicast() || ip.Zone() != "" || ip.Is4In6() {
		return false
	}
	host := ip.String()
	if ip.Is6() {
		host = "[" + host + "]"
	}
	expected := map[string]bool{
		"http://" + host + ":8000": true, "http://" + host + ":8100": true,
		"grpc://" + host + ":9100": true, "tcp://" + host + ":7001": true,
		"ws://" + host + ":7002/ws": true, "kcp://" + host + ":7003": true,
	}
	for _, ep := range si.Endpoints {
		if !expected[ep] {
			return false
		}
		delete(expected, ep)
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

func (r *Registration) monitorPublication(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		deadline := started.Add(time.Second)
		probe, stop := context.WithDeadline(ctx, deadline)
		ok := r.ping(probe) && probe.Err() == nil && time.Now().Before(deadline)
		stop()
		var until time.Time
		if ok {
			until = started.Add(admission.Freshness)
		}
		if ctx.Err() != nil {
			return
		}
		r.gate.ReportUntil(admission.Publication, until, nil)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Registration) Start(ctx context.Context) (err error) {
	var instance *registry.ServiceInstance
	var monitors sync.WaitGroup
	// The lease monitor runs inline while Redis ping runs in a bounded
	// serial goroutine. Only Start can withdraw, after both monitors stop,
	// even if Kratos has already canceled all its peers.
	defer func() {
		r.gate.RecordExit(err)
		if instance != nil {
			r.gate.Report(admission.Registration, false)
		}
		r.cancel()
		monitors.Wait()
		r.gate.Report(admission.Publication, false)
		if instance != nil {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			r.gate.RecordExit(r.registrar.Deregister(cleanup, instance))
		}
		err = r.gate.Err()
	}()
	info, ok := kratos.FromContext(ctx)
	if !ok || info.ID() != r.gate.ID() || !validEndpoints(info.Endpoint()) {
		return errors.New("invalid gateway registration")
	}
	startup, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()
	if err = r.wait(startup); err != nil {
		return err
	}
	instance = &registry.ServiceInstance{ID: info.ID(), Name: info.Name(), Version: info.Version(), Metadata: info.Metadata(), Endpoints: info.Endpoint()}
	if err = r.registrar.Register(startup, instance); err != nil {
		return err
	}
	if err = r.notifyRegistered(ctx, startup); err != nil {
		return err
	}
	cancel()
	monitors.Go(func() { r.monitorPublication(r.ctx) })
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		probe, stop := context.WithTimeout(r.ctx, time.Second)
		// Redis outages pause publication but must not starve our lease renewal.
		ok := r.valid(probe, instance) && probe.Err() == nil
		stop()
		r.gate.Report(admission.Registration, ok)
		if err := r.gate.MonitorError(); err != nil {
			return err
		}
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
