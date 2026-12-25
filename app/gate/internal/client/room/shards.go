package room

import (
	"context"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/selector"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type shardKey struct {
	color string
	index uint64
}

type owner struct {
	id, address string
	ctx         context.Context
	cancel      context.CancelFunc
}

// Kratos deduplicates addresses, ignores empty updates and only passes ready
// nodes to filters. Check ownership against the full discovery snapshot first.
type shardDiscovery struct {
	registry.Discovery
	env    string
	total  uint64
	mu     sync.RWMutex
	owners map[shardKey]*owner
	waking atomic.Bool
}

func (d *shardDiscovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	w, err := d.Discovery.Watch(ctx, name)
	if err != nil {
		return nil, err
	}
	return &shardWatcher{Watcher: w, routes: d}, nil
}

type shardWatcher struct {
	registry.Watcher
	routes  *shardDiscovery
	stopped bool // protected by routes.mu
}

// Resolver shutdown can race a final Next result. Revoke ownership before
// gRPC starts a new resolver and ignore late results from this watcher.
func (w *shardWatcher) Stop() error {
	d := w.routes
	d.mu.Lock()
	w.stopped = true
	for _, prev := range d.owners {
		prev.cancel()
	}
	d.owners = nil
	d.mu.Unlock()
	return w.Watcher.Stop()
}

func (w *shardWatcher) Next() ([]*registry.ServiceInstance, error) {
	instances, err := w.Watcher.Next()
	if err != nil {
		w.update(nil)
		return nil, err
	}
	local := make([]*registry.ServiceInstance, 0, len(instances))
	for _, instance := range instances {
		if instance != nil && instance.Metadata[profile.ProfileKey] == w.routes.env {
			local = append(local, instance)
		}
	}
	w.update(local)
	return local, nil
}

func shardIndex(md map[string]string, total uint64) (uint64, bool) {
	count, err := strconv.ParseUint(md["pantheon.shards"], 10, 31)
	if err != nil || count != total {
		return 0, false
	}
	index, err := strconv.ParseUint(md["pantheon.shard"], 10, 31)
	return index, err == nil && index < total
}

func grpcAddress(instance *registry.ServiceInstance) string {
	for _, ep := range instance.Endpoints {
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

func (w *shardWatcher) update(instances []*registry.ServiceInstance) {
	d := w.routes
	next := make(map[shardKey]*owner, len(instances))
	invalid := make(map[string]bool)
	addresses := make(map[string]shardKey)
	for _, instance := range instances {
		color := instance.Metadata[profile.ColorKey]
		index, ok := shardIndex(instance.Metadata, d.total)
		if !ok || instance.Name != serviceName {
			invalid[color] = true
			continue
		}
		key := shardKey{color, index}
		addr := grpcAddress(instance)
		if other, exists := addresses[addr]; exists {
			next[other] = nil
			next[key] = nil
		}
		addresses[addr] = key
		if _, duplicate := next[key]; duplicate || addr == "" {
			next[key] = nil
			continue
		}
		next[key] = &owner{id: instance.ID, address: addr}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if w.stopped {
		return
	}
	for key, o := range next {
		if invalid[key.color] || o == nil {
			delete(next, key)
			continue
		}
		if prev := d.owners[key]; prev != nil && prev.id == o.id && prev.address == o.address {
			next[key] = prev
		} else {
			o.ctx, o.cancel = context.WithCancel(context.Background())
		}
	}
	for key, prev := range d.owners {
		if next[key] != prev {
			prev.cancel()
		}
	}
	d.owners = next
}

type binding struct {
	key   shardKey
	total uint64
	env   string
	node  *owner
}

type bindingKey struct{}

func (d *shardDiscovery) bind(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	ids, colors := md.Get(xcontext.CtxOID), md.Get(xcontext.CtxColor)
	if len(ids) != 1 || len(colors) != 1 {
		return nil, status.Error(codes.InvalidArgument, "room requires one OID and color")
	}
	oid, err := strconv.ParseUint(ids[0], 10, 63)
	if err != nil || oid == 0 {
		return nil, status.Error(codes.InvalidArgument, "room requires positive OID")
	}
	// Rejected calls never reach gRPC's idle exit. Wake discovery once in
	// the background so resolver creation cannot delay a rejection.
	if cc.GetState() == connectivity.Idle {
		if d.waking.CompareAndSwap(false, true) {
			go func() {
				defer d.waking.Store(false)
				cc.Connect()
			}()
		}
		return nil, status.Error(codes.Unavailable, "room discovery idle")
	}
	key := shardKey{colors[0], oid % d.total}
	d.mu.RLock()
	node := d.owners[key]
	d.mu.RUnlock()
	if node == nil {
		return nil, status.Errorf(codes.Unavailable, "no unique room owner for color=%q shard=%d", key.color, key.index)
	}

	// A cached tunnel outlives the picker that created it. Revoke its stream
	// when this shard loses its unique owner, even on an empty watch update.
	ctx, cancel := context.WithCancel(context.WithValue(ctx, bindingKey{}, binding{key, d.total, d.env, node}))
	stop := context.AfterFunc(node.ctx, cancel)
	cleanup := func(error) { stop(); cancel() }
	stream, err := streamer(ctx, desc, cc, method, append(opts, grpc.OnFinish(cleanup))...)
	if err != nil {
		cleanup(err)
	}
	return stream, err
}

func pickRoomNode(ctx context.Context, nodes []selector.Node) []selector.Node {
	b, ok := ctx.Value(bindingKey{}).(binding)
	if !ok || b.node.ctx.Err() != nil {
		return nil
	}
	for i, n := range nodes {
		index, valid := shardIndex(n.Metadata(), b.total)
		if valid && n.Metadata()[profile.ProfileKey] == b.env && index == b.key.index && n.Address() == b.node.address && n.Metadata()[profile.ColorKey] == b.key.color {
			return nodes[i : i+1]
		}
	}
	return nil
}
