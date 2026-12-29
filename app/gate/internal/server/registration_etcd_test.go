package server

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	etcd "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// Count requests at the server, after both gRPC and clientv3 interceptors.
type testRegistry struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer
	mu                               sync.Mutex
	rows                             map[string]*mvccpb.KeyValue
	leases                           map[int64]int64
	next, revision, renewals         int64
	wrongID, loseReply, readError    bool
	fault                            string
	claims, deletes, revokes, checks int
}

func registryClient(t *testing.T) (*etcd.Client, *testRegistry) {
	t.Helper()
	store := &testRegistry{rows: make(map[string]*mvccpb.KeyValue), leases: make(map[int64]int64)}
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	pb.RegisterKVServer(s, store)
	pb.RegisterLeaseServer(s, store)
	t.Cleanup(s.Stop)
	go func() {
		if err := s.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("registry server: %v", err)
		}
	}()
	c, err := registrationClient(etcd.Config{
		Endpoints: []string{"127.0.0.1:0"}, DialTimeout: time.Second,
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		})},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return c, store
}

func (s *testRegistry) header(phase string) *pb.ResponseHeader {
	h := &pb.ResponseHeader{ClusterId: 42, Revision: s.revision}
	switch s.fault {
	case phase + " cluster":
		h.ClusterId++
	case phase + " zero":
		h.ClusterId = 0
	}
	return h
}

func (s *testRegistry) LeaseGrant(_ context.Context, req *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.leases[s.next] = req.TTL
	return &pb.LeaseGrantResponse{Header: s.header("grant"), ID: s.next, TTL: req.TTL}, nil
}

func (s *testRegistry) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	s.mu.Lock()
	resp := &pb.LeaseKeepAliveResponse{Header: s.header("renew"), ID: req.ID, TTL: s.leases[req.ID]}
	if s.wrongID {
		resp.ID++
	}
	s.renewals++
	s.mu.Unlock()
	return stream.Send(resp)
}

func (s *testRegistry) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks++
	out := &pb.LeaseTimeToLiveResponse{Header: s.header("ttl"), ID: req.ID, TTL: s.leases[req.ID]}
	if s.fault == "ttl id" {
		out.ID++
	}
	if req.Keys {
		for _, row := range s.rows {
			if row.Lease == req.ID {
				out.Keys = append(out.Keys, row.Key)
			}
		}
	}
	if s.deletes > 0 && s.fault == "recheck cluster" {
		out.Header.ClusterId++
	}
	return out, nil
}

func (s *testRegistry) LeaseRevoke(ctx context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revokes++
	if s.revokes == 1 {
		if err := s.interrupt(ctx, "revoke"); err != nil {
			return nil, err
		}
	}
	if _, ok := s.leases[req.ID]; !ok {
		return nil, status.Error(codes.NotFound, "unknown lease")
	}
	s.expire(req.ID)
	if s.fault == "revoke lost" {
		return nil, status.Error(codes.Unavailable, "revoke reply lost")
	}
	return &pb.LeaseRevokeResponse{Header: s.header("revoke")}, nil
}

func (s *testRegistry) expire(id int64) {
	delete(s.leases, id)
	for key, row := range s.rows {
		if row.Lease == id {
			delete(s.rows, key)
		}
	}
}

func (s *testRegistry) Txn(ctx context.Context, tx *pb.TxnRequest) (*pb.TxnResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bad := status.Error(codes.InvalidArgument, "unexpected registry transaction")
	if len(tx.Success) == 2 && len(tx.Failure) == 0 {
		return s.remove(ctx, tx)
	}
	if len(tx.Success) != 3 || len(tx.Failure) != 0 {
		return nil, bad
	}
	out := &pb.TxnResponse{Header: s.header("read"), Succeeded: true}
	if len(tx.Compare) == 0 {
		if s.readError {
			return nil, status.Error(codes.Internal, "read failed")
		}
		for _, op := range tx.Success {
			read := op.GetRequestRange()
			if read == nil || read.Serializable || read.Revision != 0 || len(read.RangeEnd) != 0 {
				return nil, bad
			}
			r := &pb.RangeResponse{}
			if row := s.rows[string(read.Key)]; row != nil {
				r.Kvs, r.Count = []*mvccpb.KeyValue{proto.CloneOf(row)}, 1
			}
			out.Responses = append(out.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseRange{ResponseRange: r}})
		}
		return out, nil
	}
	if len(tx.Compare) != 3 {
		return nil, bad
	}
	s.claims++
	out.Header = s.header("claim")
	for i, cmp := range tx.Compare {
		put := tx.Success[i].GetRequestPut()
		if cmp.Target != pb.Compare_CREATE || cmp.Result != pb.Compare_EQUAL || cmp.GetCreateRevision() != 0 ||
			len(cmp.RangeEnd) != 0 || put == nil || string(cmp.Key) != string(put.Key) || put.Lease != 0 && s.leases[put.Lease] == 0 {
			return nil, bad
		}
		if s.rows[string(cmp.Key)] != nil {
			out.Succeeded = false
			return out, nil
		}
	}
	s.revision++
	out.Header.Revision = s.revision
	for _, op := range tx.Success {
		p := op.GetRequestPut()
		s.rows[string(p.Key)] = &mvccpb.KeyValue{Key: p.Key, Value: p.Value, Lease: p.Lease,
			CreateRevision: s.revision, ModRevision: s.revision, Version: 1}
		out.Responses = append(out.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{}}})
	}
	if s.loseReply {
		return nil, status.Error(codes.Internal, "commit response lost")
	}
	if s.fault == "claim lost" {
		return nil, status.Error(codes.DeadlineExceeded, "commit response lost")
	}
	return out, nil
}

// Only the first call fails. A replay can therefore turn failure into success.
func (s *testRegistry) interrupt(ctx context.Context, phase string) error {
	switch s.fault {
	case phase + " transient":
		return status.Error(codes.Unavailable, "interrupted")
	case phase + " deadline":
		return status.Error(codes.DeadlineExceeded, "server timeout")
	case phase + " timeout":
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func matchesCompare(c *pb.Compare, row *mvccpb.KeyValue) bool {
	if row == nil || c.Result != pb.Compare_EQUAL || len(c.RangeEnd) != 0 {
		return false
	}
	switch c.Target {
	case pb.Compare_VALUE:
		return string(c.GetValue()) == string(row.Value)
	case pb.Compare_VERSION:
		return c.GetVersion() == row.Version
	case pb.Compare_CREATE:
		return c.GetCreateRevision() == row.CreateRevision
	case pb.Compare_MOD:
		return c.GetModRevision() == row.ModRevision
	case pb.Compare_LEASE:
		return c.GetLease() == row.Lease
	}
	return false
}

func (s *testRegistry) remove(ctx context.Context, tx *pb.TxnRequest) (*pb.TxnResponse, error) {
	s.deletes++
	if s.deletes == 1 {
		if err := s.interrupt(ctx, "delete"); err != nil {
			return nil, err
		}
	}
	out := &pb.TxnResponse{Header: s.header("delete")}
	seen := make(map[string]map[pb.Compare_CompareTarget]bool)
	for _, c := range tx.Compare {
		key := string(c.Key)
		if !matchesCompare(c, s.rows[key]) {
			return out, nil
		}
		if seen[key] == nil {
			seen[key] = make(map[pb.Compare_CompareTarget]bool)
		}
		seen[key][c.Target] = true
	}
	id := string(s.rows[pendingKey].GetValue())
	keys := []string{instancePrefix + id, slotKey}
	if len(tx.Compare) != 15 || len(seen[pendingKey]) != 5 {
		return nil, status.Error(codes.InvalidArgument, "missing identity comparisons")
	}
	for i, key := range keys {
		del := tx.Success[i].GetRequestDeleteRange()
		if len(seen[key]) != 5 || string(del.GetKey()) != key || len(del.GetRangeEnd()) != 0 {
			return nil, status.Error(codes.InvalidArgument, "unexpected deletion")
		}
	}
	s.revision++
	out.Header.Revision, out.Succeeded = s.revision, true
	for _, key := range keys {
		delete(s.rows, key)
		d := &pb.DeleteRangeResponse{Deleted: 1}
		out.Responses = append(out.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseDeleteRange{ResponseDeleteRange: d}})
	}
	switch s.fault {
	case "delete lost":
		return nil, status.Error(codes.DeadlineExceeded, "delete reply lost")
	case "delete stale":
		out.Header.Revision--
	case "delete short":
		out.Responses = out.Responses[:1]
	case "delete count":
		out.Responses[1].GetResponseDeleteRange().Deleted = 0
	case "delete nested":
		out.Responses[0].GetResponseDeleteRange().Header = &pb.ResponseHeader{ClusterId: 99}
	case "lease reused":
		s.rows["other"] = &mvccpb.KeyValue{Key: []byte("other"), Lease: s.next}
	}
	return out, nil
}

func TestRegistryReadSnapshot(t *testing.T) {
	t.Parallel()
	row := &mvccpb.KeyValue{Key: []byte(pendingKey), Value: []byte("boot"), ModRevision: 3}
	store := &testRegistry{rows: map[string]*mvccpb.KeyValue{pendingKey: row}}
	req := new(pb.TxnRequest)
	for _, key := range []string{instancePrefix + "boot", slotKey, pendingKey} {
		req.Success = append(req.Success, &pb.RequestOp{Request: &pb.RequestOp_RequestRange{RequestRange: &pb.RangeRequest{Key: []byte(key)}}})
	}
	reply, err := store.Txn(t.Context(), req)
	require.NoError(t, err)
	row.ModRevision++
	row.Value[0] = 'x'
	snapshot := reply.Responses[2].GetResponseRange().Kvs[0]
	require.Equal(t, int64(3), snapshot.ModRevision)
	require.Equal(t, "boot", string(snapshot.Value))
}
