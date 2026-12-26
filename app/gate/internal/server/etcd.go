package server

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	ketcd "github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	etcd "go.etcd.io/etcd/client/v3"
)

func NewRegistrar(conf *conf.Registry, d *data.Data, g *admission.Gate) (*Registration, func(), error) {
	client, err := etcd.New(etcd.Config{
		Endpoints: conf.Etcd.Endpoints,
		Username:  conf.Etcd.Username,
		Password:  conf.Etcd.Password,
	})
	if err != nil {
		return nil, nil, errors.Wrap(err, "create etcd client failed")
	}
	ping := func(ctx context.Context) bool { return d.Rdb.Ping(ctx).Err() == nil }
	valid := func(ctx context.Context, si *registry.ServiceInstance) bool {
		return registered(ctx, client, si)
	}
	r := newRegistration(g, ketcd.New(client), ping, valid)
	return r, func() {
		r.cancel()
		g.Fail(client.Close())
	}, nil
}

type registrationReader interface {
	Get(context.Context, string, ...etcd.OpOption) (*etcd.GetResponse, error)
	TimeToLive(context.Context, etcd.LeaseID, ...etcd.LeaseOption) (*etcd.LeaseTimeToLiveResponse, error)
}

// The pinned etcd registrar stores json.Marshal(si) under this key. Verify
// the exact instance, not another Gate in the same service or slot.
func registered(ctx context.Context, client registrationReader, si *registry.ServiceInstance) bool {
	expected, err := json.Marshal(si)
	if err != nil {
		return false
	}
	resp, err := client.Get(ctx, "/microservices/"+si.Name+"/"+si.ID)
	if err != nil || len(resp.Kvs) != 1 {
		return false
	}
	row := resp.Kvs[0]
	if row.Lease == 0 || !bytes.Equal(row.Value, expected) {
		return false
	}
	id := etcd.LeaseID(row.Lease)
	ttl, err := client.TimeToLive(ctx, id)
	// Allow for the one-second probe deadline as well as the local cache.
	return err == nil && ttl.ID == id && ttl.TTL > int64(admission.Freshness/time.Second)
}
