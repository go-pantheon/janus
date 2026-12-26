package routing

import (
	"context"
	"testing"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
)

const serviceName = "roma.room.service"

type roomDiscovery struct {
	registry.Discovery
	instances []*registry.ServiceInstance
}

func (d roomDiscovery) Watch(ctx context.Context, _ string) (registry.Watcher, error) {
	return &roomWatcher{ctx: ctx, instances: d.instances}, nil
}

type roomWatcher struct {
	ctx       context.Context
	instances []*registry.ServiceInstance
}

func (w *roomWatcher) Next() ([]*registry.ServiceInstance, error) { return w.instances, w.ctx.Err() }
func (*roomWatcher) Stop() error                                  { return nil }

func TestStoppedRoomWatcherCannotChangeOwners(t *testing.T) {
	t.Parallel()
	d := roomDiscovery{instances: []*registry.ServiceInstance{{
		Name: serviceName, Endpoints: []string{"grpc://127.0.0.1:21000"},
		Metadata: map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", "pantheon.boot": "old", "pantheon.shard": "0", "pantheon.shards": "2"},
	}}}
	routes := &discovery{Discovery: d, service: serviceName, total: 2, env: "dev"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	old, err := routes.Watch(ctx, serviceName)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Stop(); err != nil {
		t.Fatal(err)
	}
	// Simulate a snapshot and then an error returning after resolver shutdown.
	if _, err := old.Next(); err != nil {
		t.Fatal(err)
	}
	if len(routes.nodes) != 0 {
		t.Fatal("late snapshot restored stale owners")
	}
	current, err := routes.Watch(t.Context(), serviceName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := current.Next(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := old.Next(); err == nil || len(routes.nodes) != len(d.instances) {
		t.Fatal("late error removed current owners")
	}
	if err := current.Stop(); err != nil {
		t.Fatal(err)
	}
	if len(routes.nodes) != 0 {
		t.Fatal("stopped watcher retained owners")
	}
}
