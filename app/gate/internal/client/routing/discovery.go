package routing

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/selector"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/conn"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const bootKey = "pantheon.boot"

func Dial(r registry.Discovery, service string, total uint64, g *admission.Gate, opts ...grpc.DialOption) (*conn.Conn, error) {
	env := profile.Profile()
	if env == "" {
		return nil, fmt.Errorf("%s routing requires a profile", service)
	}
	d := &discovery{Discovery: r, service: service, env: env, total: total, gate: g}
	cc, err := kgrpc.NewClient(context.Background(),
		kgrpc.WithEndpoint("discovery:///"+service),
		kgrpc.WithDiscovery(d), kgrpc.WithSubset(0),
		kgrpc.WithNodeFilter(pickNode),
		kgrpc.WithStreamInterceptor(d.bind),
		kgrpc.WithOptions(opts...))
	if err != nil {
		return nil, err
	}
	return &conn.Conn{ClientConnInterface: cc}, nil
}

type node struct {
	id, address, color, boot string
	shard                    uint64
	ctx                      context.Context
	cancel                   context.CancelFunc
}

// Keep the complete snapshot. The gRPC resolver drops empty updates and
// deduplicates endpoints before the picker sees them.
type discovery struct {
	registry.Discovery
	gate         *admission.Gate
	env, service string
	total        uint64
	mu           sync.RWMutex
	nodes        map[string]*node
	byColor      map[string][]*node
	active       *watcher
	waking       atomic.Bool
}

func (d *discovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	w, err := d.Discovery.Watch(ctx, name)
	if err != nil {
		return nil, err
	}
	next := &watcher{Watcher: w, routes: d}
	d.mu.Lock()
	d.replace(nil)
	d.active = next
	d.mu.Unlock()
	return next, nil
}

type watcher struct {
	registry.Watcher
	routes *discovery
}

func (w *watcher) Stop() error {
	d := w.routes
	d.mu.Lock()
	if d.active == w {
		d.replace(nil)
		d.active = nil
	}
	d.mu.Unlock()
	return w.Watcher.Stop()
}

func (w *watcher) Next() ([]*registry.ServiceInstance, error) {
	instances, err := w.Watcher.Next()
	d := w.routes
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active != w {
		return nil, err
	}
	if err != nil {
		d.replace(nil)
		return nil, err
	}
	local := make([]*registry.ServiceInstance, 0, len(instances))
	next := make(map[string]*node)
	addresses := make(map[string]string)
	for _, in := range instances {
		if in == nil || in.Name != d.service || in.Metadata[profile.ProfileKey] != d.env {
			continue
		}
		boot, addr := in.Metadata[bootKey], grpcAddress(in)
		if boot == "" || addr == "" {
			continue
		}
		other, shared := addresses[addr]
		addresses[addr] = boot
		if _, duplicate := next[boot]; duplicate || shared {
			if shared {
				next[other] = nil
			}
			next[boot] = nil
			continue
		}
		next[boot] = &node{id: in.ID, address: addr, color: in.Metadata[profile.ColorKey], boot: boot, shard: shardIndex(in.Metadata, d.total)}
	}
	d.replace(next)
	for _, in := range instances {
		if in != nil && in.Name == d.service && in.Metadata[profile.ProfileKey] == d.env && next[in.Metadata[bootKey]] != nil {
			local = append(local, in)
		}
	}
	return local, nil
}

func shardIndex(md map[string]string, total uint64) uint64 {
	count, err := strconv.ParseUint(md["pantheon.shards"], 10, 31)
	if err != nil || count != total {
		return total
	}
	index, err := strconv.ParseUint(md["pantheon.shard"], 10, 31)
	if err != nil || index >= total {
		return total
	}
	return index
}

func grpcAddress(in *registry.ServiceInstance) string {
	for _, ep := range in.Endpoints {
		u, err := url.Parse(ep)
		if err != nil {
			return ""
		}
		if u.Scheme == "grpc" {
			return u.Host
		}
	}
	return ""
}

func (d *discovery) replace(next map[string]*node) {
	for boot, n := range next {
		if n == nil {
			delete(next, boot)
			continue
		}
		prev := d.nodes[boot]
		if prev != nil && prev.id == n.id && prev.address == n.address && prev.color == n.color {
			n.ctx, n.cancel = prev.ctx, prev.cancel
		} else {
			n.ctx, n.cancel = context.WithCancel(context.Background())
		}
	}
	for boot, prev := range d.nodes {
		if n := next[boot]; n == nil || n.ctx != prev.ctx {
			prev.cancel()
		}
	}
	d.nodes = next
	d.byColor = make(map[string][]*node)
	for _, n := range next {
		d.byColor[n.color] = append(d.byColor[n.color], n)
	}
	for _, nodes := range d.byColor {
		slices.SortFunc(nodes, func(a, b *node) int { return cmp.Compare(a.boot, b.boot) })
	}
}

// Attempt belongs to one synchronous stream open. The interceptor supplies
// Selected, Alive and the boot-only check safe to call under Gate.Commit.
type Attempt struct {
	Gate                          *admission.Gate
	Preferred, Redirect, Selected string
	Tried                         map[string]bool
	Alive                         context.Context
	Eligible                      func() bool
}

type attemptKey struct{}

func (a *Attempt) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, attemptKey{}, a)
}

// Expiring admission prevents new streams without retiring the discovery
// context used by established streams.
func (d *discovery) eligible(boot string) bool {
	return d.gate == nil || probe.Eligible(d.gate, d.service, boot)
}

func (d *discovery) choose(color string, oid uint64, a *Attempt) *node {
	d.mu.RLock()
	defer d.mu.RUnlock()
	nodes := d.byColor[color]
	var fallback *node
	// Rotate the sorted candidates by entity ID. Equal preferences must
	// neither depend on watch order nor send every cold player to one boot.
	for i := range nodes {
		n := nodes[(oid+uint64(i))%uint64(len(nodes))]
		if a.Tried[n.boot] || !d.eligible(n.boot) {
			continue
		}
		if a.Redirect != "" {
			if a.Redirect == n.boot {
				return n
			}
			continue
		}
		if n.boot == a.Preferred {
			return n
		}
		if fallback == nil || (d.total != 0 && n.shard == oid%d.total && fallback.shard != n.shard) {
			fallback = n
		}
	}
	return fallback
}

type selection struct {
	env      string
	node     *node
	eligible func() bool
}

type selectionKey struct{}

func (d *discovery) bind(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	ids, colors := md.Get(xcontext.CtxOID), md.Get(xcontext.CtxColor)
	if len(ids) != 1 || len(colors) != 1 {
		return nil, status.Error(codes.InvalidArgument, "expected one OID and color")
	}
	oid, err := strconv.ParseUint(ids[0], 10, 63)
	if err != nil || oid == 0 {
		return nil, status.Error(codes.InvalidArgument, "expected positive OID")
	}
	if cc.GetState() == connectivity.Idle {
		if d.waking.CompareAndSwap(false, true) {
			go func() { defer d.waking.Store(false); cc.Connect() }()
		}
		return nil, status.Error(codes.Unavailable, "discovery idle")
	}
	a, _ := ctx.Value(attemptKey{}).(*Attempt)
	if a == nil {
		a = &Attempt{}
	}
	// A managed link must not borrow a standalone client or another generation.
	if a.Gate != nil && a.Gate != d.gate {
		return nil, admission.ErrClosed
	}
	if d.gate != nil && !d.gate.Ready() {
		return nil, admission.ErrClosed
	}
	n := d.choose(colors[0], oid, a)
	if n == nil {
		if d.gate != nil {
			return nil, admission.ErrClosed
		}
		return nil, status.Error(codes.Unavailable, "no eligible boot")
	}
	a.Selected, a.Alive = n.boot, n.ctx
	a.Eligible = func() bool { return d.eligible(n.boot) }
	ctx, cancel := context.WithCancel(context.WithValue(ctx, selectionKey{}, selection{d.env, n, a.Eligible}))
	stop := context.AfterFunc(n.ctx, cancel)
	cleanup := func(error) { stop(); cancel() }
	stream, err := streamer(ctx, desc, cc, method, append(opts, grpc.OnFinish(cleanup))...)
	if err != nil {
		cleanup(err)
	}
	return stream, err
}

func pickNode(ctx context.Context, nodes []selector.Node) []selector.Node {
	b, ok := ctx.Value(selectionKey{}).(selection)
	if !ok || b.node.ctx.Err() != nil || !b.eligible() {
		return nil
	}
	for i, n := range nodes {
		md := n.Metadata()
		if md[profile.ProfileKey] == b.env && md[profile.ColorKey] == b.node.color && md[bootKey] == b.node.boot && n.Address() == b.node.address {
			return nodes[i : i+1]
		}
	}
	return nil
}
