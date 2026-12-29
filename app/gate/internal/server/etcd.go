package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	etcd "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

func registrationClient(cfg etcd.Config) (*etcd.Client, error) {
	// In clientv3 v3.7.5 this counts attempts, including the first one.
	cfg.MaxUnaryRetries = 1
	cfg.DialOptions = append(cfg.DialOptions, grpc.WithDisableRetry())
	// The retry logger includes the target, peer and raw RPC error.
	cfg.Logger = zap.NewNop()
	return etcd.New(cfg)
}

func NewRegistrar(conf *conf.Registry, d *data.Data, g *admission.Gate, plan *Deployment) (*Registration, func(), error) {
	client, err := registrationClient(etcd.Config{
		Endpoints: conf.Etcd.Endpoints,
		Username:  conf.Etcd.Username,
		Password:  conf.Etcd.Password,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create etcd client failed: %w", err)
	}
	ping := func(ctx context.Context) bool { return d.Rdb.Ping(ctx).Err() == nil }
	rr := &gateRegistrar{client: client, gate: g, plan: plan}
	r := newRegistration(g, rr, ping, rr.valid)
	return r, func() {
		r.cancel()
		g.RecordExit(client.Close())
	}, nil
}

var errRegistrationLost = errors.New("gateway registration ownership lost")

type registrationRow struct {
	key, value string
	lease      etcd.LeaseID
}

// Registration.Start owns one boot and serializes acquisition, probes and
// withdrawal. Stop only cancels its context. Never reacquire a lost slot.
type gateRegistrar struct {
	client    *etcd.Client
	gate      *admission.Gate
	endpoints []string
	plan      *Deployment
	conn      *grpc.ClientConn
	cluster   uint64
	lease     etcd.LeaseID
	revision  int64
	rows      [3]registrationRow
	unused    bool
	retire    sync.Once
	result    error
}

func (r *gateRegistrar) sameTarget() bool {
	eps := r.client.Endpoints()
	return len(eps) > 0 && slices.Equal(eps, r.endpoints) && r.client.ActiveConnection() == r.conn
}

// etcd can omit a nested header. Any identity it supplies must agree
// with the enclosing transaction's verified header.
func (r *gateRegistrar) consistent(h *pb.ResponseHeader, revision int64) bool {
	return (h.GetClusterId() == 0 || h.ClusterId == r.cluster) &&
		(h.GetRevision() == 0 || h.Revision == revision)
}

func (r *gateRegistrar) Register(ctx context.Context, si *registry.ServiceInstance) error {
	if r.conn != nil || !r.plan.matches(si) || si.ID != r.gate.ID() {
		return errors.New("invalid gateway registration identity")
	}
	if err := r.pinTarget(ctx); err != nil {
		return err
	}
	value, err := json.Marshal(si)
	if err != nil {
		return err
	}
	grant, err := r.client.Grant(ctx, 15)
	if err != nil {
		return err
	}
	if grant == nil || grant.ID <= 0 || grant.Error != "" || grant.GetClusterId() == 0 ||
		(r.plan != nil && grant.GetClusterId() != r.plan.cluster) || !r.sameTarget() {
		return errors.New("invalid gateway lease grant")
	}
	r.lease, r.cluster = grant.ID, grant.GetClusterId()
	node := si.Metadata["node"]
	r.rows = [3]registrationRow{
		{"/microservices/" + si.Name + "/" + si.ID, string(value), r.lease},
		{"/pantheon-local/slots/" + node, si.ID, r.lease},
		{"/pantheon-local/pending/" + node, si.ID, etcd.NoLease},
	}
	if grant.TTL <= int64(admission.Freshness/time.Second) {
		r.unused = true
		return errors.New("gateway lease too short")
	}
	var absent [3]etcd.Cmp
	var writes [3]etcd.Op
	for i, row := range r.rows {
		absent[i] = etcd.Compare(etcd.CreateRevision(row.key), "=", 0)
		writes[i] = etcd.OpPut(row.key, row.value, etcd.WithLease(row.lease))
	}
	resp, err := r.client.Txn(ctx).If(absent[:]...).Then(writes[:]...).Commit()
	if err != nil {
		return err
	}
	if resp == nil || resp.Header.GetClusterId() != r.cluster || !r.sameTarget() || ctx.Err() != nil {
		return errors.New("unconfirmed gateway registration")
	}
	if !resp.Succeeded {
		r.unused = len(resp.Responses) == 0
		return errors.New("gateway registration or slot occupied")
	}
	if resp.Header.GetRevision() <= grant.GetRevision() || len(resp.Responses) != len(r.rows) {
		return errors.New("invalid gateway registration revision")
	}
	for _, op := range resp.Responses {
		if put := op.GetResponsePut(); put == nil || !r.consistent(put.Header, resp.Header.Revision) {
			return errors.New("invalid gateway registration response")
		}
	}
	r.revision = resp.Header.Revision
	return nil
}

func (r *gateRegistrar) owns(si *registry.ServiceInstance) bool {
	current, err := json.Marshal(si)
	return err == nil && string(current) == r.rows[0].value && r.sameTarget()
}

func (r *gateRegistrar) valid(ctx context.Context, si *registry.ServiceInstance) bool {
	if r.revision == 0 || r.gate.MonitorError() != nil {
		return false
	}
	if !r.owns(si) {
		r.gate.Fail(errRegistrationLost)
		return false
	}
	renewed, err := r.client.KeepAliveOnce(ctx, r.lease)
	if errors.Is(err, rpctypes.ErrLeaseNotFound) || err == nil && (renewed == nil || renewed.GetClusterId() != r.cluster || renewed.ID != r.lease || !r.sameTarget()) {
		r.gate.Fail(errRegistrationLost)
		return false
	}
	if err != nil || renewed.TTL <= int64(admission.Freshness/time.Second) {
		return false
	}
	// One linearizable snapshot detects replacement even with identical bytes.
	var reads [3]etcd.Op
	for i, row := range r.rows {
		reads[i] = etcd.OpGet(row.key)
	}
	resp, err := r.client.Txn(ctx).Then(reads[:]...).Commit()
	if err != nil {
		return false
	}
	if !r.matches(resp) {
		r.gate.Fail(errRegistrationLost)
		return false
	}
	return true
}

func (r *gateRegistrar) matches(resp *etcd.TxnResponse) bool {
	if resp == nil || !resp.Succeeded || !r.sameTarget() || resp.Header.GetClusterId() != r.cluster ||
		resp.Header.GetRevision() < r.revision || len(resp.Responses) != len(r.rows) {
		return false
	}
	for i, want := range r.rows {
		got := resp.Responses[i].GetResponseRange()
		if got == nil || got.More || got.Count != 1 || len(got.Kvs) != 1 || !r.consistent(got.Header, resp.Header.Revision) {
			return false
		}
		kv := got.Kvs[0]
		if kv == nil || string(kv.Key) != want.key || string(kv.Value) != want.value || kv.Lease != int64(want.lease) ||
			kv.Version != 1 || kv.CreateRevision != r.revision || kv.ModRevision != r.revision {
			return false
		}
	}
	return true
}

// Check the configured topology before acquiring any lease. The
// deployment must keep each address on this cluster for the boot lifetime.
func (r *gateRegistrar) pinTarget(ctx context.Context) error {
	eps := r.client.Endpoints()
	if r.plan == nil {
		if len(eps) != 1 || eps[0] == "" {
			return errors.New("gateway requires one registry endpoint")
		}
	} else {
		if !slices.Equal(eps, r.plan.endpoints) {
			return errors.New("gateway registry endpoints changed")
		}
		for i, ep := range eps {
			resp, err := r.client.Status(ctx, ep)
			if err != nil || resp == nil || resp.Header.GetClusterId() != r.plan.cluster {
				return fmt.Errorf("gateway registry endpoint %d: cannot confirm configured cluster", i+1)
			}
		}
	}
	r.endpoints, r.conn = slices.Clone(eps), r.client.ActiveConnection()
	if !r.sameTarget() || ctx.Err() != nil {
		return errors.New("gateway registry target changed")
	}
	return nil
}
