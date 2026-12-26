package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-kratos/kratos/v3/registry"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	etcd "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

func (r *gateRegistrar) Deregister(ctx context.Context, si *registry.ServiceInstance) error {
	if r.lease == 0 {
		return nil
	}
	if si == nil || si.ID != r.gate.ID() {
		return errors.New("gateway deregistration generation mismatch")
	}
	r.retire.Do(func() {
		if !r.owns(si) {
			r.result = errRegistrationLost
			return
		}
		r.result = r.withdraw(ctx)
	})
	return r.result
}

func (r *gateRegistrar) withdraw(ctx context.Context) error {
	// Only an unused grant can be released after a failed start. An unknown
	// commit or a failed drain must expire naturally, leaving pending intact.
	if !r.unused {
		if err := r.gate.Err(); err != nil {
			return err
		}
		if r.revision == 0 || r.gate.Status().State != "drained" {
			return errRegistrationLost
		}
		if err := r.checkLease(ctx, false); err != nil {
			return err
		}
		if err := r.remove(ctx); err != nil {
			return err
		}
	}
	if err := r.checkLease(ctx, true); err != nil {
		return err
	}
	resp, err := onceRPC(ctx, pb.NewLeaseClient(r.conn).LeaseRevoke, &pb.LeaseRevokeRequest{ID: int64(r.lease)})
	if err != nil {
		return fmt.Errorf("revoke gateway lease: %w", err)
	}
	if resp.GetHeader().GetClusterId() != r.cluster || !r.sameTarget() {
		return errors.New("unconfirmed gateway lease revocation")
	}
	return nil
}

func (r *gateRegistrar) checkLease(ctx context.Context, empty bool) error {
	if !r.sameTarget() {
		return errRegistrationLost
	}
	ttl, err := r.client.TimeToLive(ctx, r.lease, etcd.WithAttachedKeys())
	if err != nil {
		return fmt.Errorf("check gateway lease: %w", err)
	}
	if ttl == nil || ttl.GetClusterId() != r.cluster || ttl.ID != r.lease || ttl.TTL <= 0 ||
		empty && len(ttl.Keys) != 0 || !r.sameTarget() {
		return errRegistrationLost
	}
	if !r.unused {
		return r.gate.Err()
	}
	return nil
}

func (r *gateRegistrar) remove(ctx context.Context) error {
	tx := &pb.TxnRequest{}
	for _, row := range r.rows {
		for _, cmp := range []etcd.Cmp{
			etcd.Compare(etcd.Value(row.key), "=", row.value),
			etcd.Compare(etcd.Version(row.key), "=", 1),
			etcd.Compare(etcd.CreateRevision(row.key), "=", r.revision),
			etcd.Compare(etcd.ModRevision(row.key), "=", r.revision),
			etcd.Compare(etcd.LeaseValue(row.key), "=", row.lease),
		} {
			tx.Compare = append(tx.Compare, cmp.GetCompare())
		}
		// The unleased pending row is owned by the controller after exit.
		if row.lease != etcd.NoLease {
			tx.Success = append(tx.Success, &pb.RequestOp{Request: &pb.RequestOp_RequestDeleteRange{
				RequestDeleteRange: &pb.DeleteRangeRequest{Key: []byte(row.key)},
			}})
		}
	}
	resp, err := onceRPC(ctx, pb.NewKVClient(r.conn).Txn, tx)
	if err != nil {
		return fmt.Errorf("remove gateway registration: %w", err)
	}
	if !resp.GetSucceeded() || !r.sameTarget() || resp.GetHeader().GetClusterId() != r.cluster ||
		resp.Header.Revision <= r.revision || len(resp.Responses) != 2 {
		return errRegistrationLost
	}
	for _, op := range resp.Responses {
		del := op.GetResponseDeleteRange()
		if del.GetDeleted() != 1 || !r.consistent(del.Header, resp.Header.Revision) {
			return errRegistrationLost
		}
	}
	return nil
}

// Bypass clientv3's repeatable LeaseRevoke. End even the connection's
// deadline retry loop at the first completed RPC, without canceling cleanup.
func onceRPC[Req, Resp any](ctx context.Context, call func(context.Context, *Req, ...grpc.CallOption) (*Resp, error), req *Req) (*Resp, error) {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := call(child, req, grpc.OnFinish(func(error) { cancel() }))
	if err != nil {
		return nil, err
	}
	return resp, ctx.Err()
}
