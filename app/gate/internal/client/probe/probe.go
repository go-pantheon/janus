// Package probe samples registered Roma business listeners outside the message path.
package probe

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	playerpb "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roompb "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	player = "roma.player.service"
	room   = "roma.room.service"
	gate   = "janus.gate.interface"
)

type observer struct {
	client             *clientv3.Client
	discovery          registry.Discovery
	env, color, source string
}

// Start uses the deployment's stable NODE identity. Processes without NODE on
// the same host share a single vote, including during rolling restarts.
func Start(c *clientv3.Client, d registry.Discovery, g *admission.Gate) func() {
	o := observer{client: c, discovery: d, env: profile.Profile(), color: profile.Color(), source: profile.NodeName()}
	if o.source == "" {
		o.source, _ = os.Hostname()
	}
	if profile.ServiceName() != gate || !segment(o.env) || !segment(o.color) || !segment(o.source) {
		slog.Warn("gateway probes disabled: missing observer identity or scope")
		return func() {}
	}
	ctx, cancel := context.WithCancel(c.Ctx())
	var wg sync.WaitGroup
	for service, check := range map[string]admission.Check{player: admission.Player, room: admission.Room} {
		wg.Go(func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					g.Report(check, o.sweep(ctx, service))
				}
			}
		})
	}
	return func() { cancel(); wg.Wait() }
}

func segment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\x00")
}

func peers(list []*registry.ServiceInstance, env, color, service string) map[string]string {
	byBoot := make(map[string]string)
	byAddr := make(map[string]string)
	for _, in := range list {
		if in == nil || in.Name != service || in.Metadata[profile.ProfileKey] != env {
			continue
		}
		boot, addr := in.Metadata["pantheon.boot"], address(in.Endpoints)
		if !segment(boot) || addr == "" {
			continue
		}
		other, shared := byAddr[addr]
		byAddr[addr] = boot
		_, duplicate := byBoot[boot]
		if shared {
			byBoot[other] = ""
		}
		if shared || duplicate || in.Metadata[profile.ColorKey] != color {
			addr = ""
		}
		byBoot[boot] = addr
	}
	for id, addr := range byBoot {
		if addr == "" {
			delete(byBoot, id)
		}
	}
	return byBoot
}

func address(endpoints []string) string {
	for _, ep := range endpoints {
		u, err := url.Parse(ep)
		if err != nil {
			return ""
		}
		if u.Scheme == "grpc" {
			if host, port, err := net.SplitHostPort(u.Host); err == nil && host != "" && port != "" {
				return u.Host
			}
			return ""
		}
	}
	return ""
}

type outcome uint8

const (
	unknown outcome = iota
	failed
	healthy
)

type target struct {
	boot, addr, nonce string
	result            outcome
}

func (o observer) sweep(parent context.Context, service string) bool {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	list, err := o.discovery.GetService(ctx, service)
	if err != nil {
		return false
	}
	nodes := peers(list, o.env, o.color, service)
	if len(nodes) == 0 {
		return false
	}
	scope := o.env + "/" + service + "/" + o.color + "/"
	prefix := "/pantheon/challenges/" + scope
	challenges, err := o.client.Get(ctx, prefix, clientv3.WithPrefix())
	if err != nil {
		return false
	}
	batch := make([]target, 0, len(nodes))
	for _, row := range challenges.Kvs {
		id := strings.TrimPrefix(string(row.Key), prefix)
		if addr := nodes[id]; addr != "" && row.Lease != 0 && segment(string(row.Value)) {
			batch = append(batch, target{boot: id, addr: addr, nonce: string(row.Value)})
		}
	}
	if len(batch) == 0 || ctx.Err() != nil {
		return false
	}
	lease, err := o.client.Grant(ctx, 5)
	if err != nil || lease.ClusterId != challenges.Header.ClusterId {
		return false
	}
	// Keep the observer identity separately authorizable in etcd. The lease
	// is shared by its votes in this sweep and never renewed.
	identity := scope + o.source + "/" + strconv.FormatInt(int64(lease.ID), 10)
	if _, err := o.client.Put(ctx, "/pantheon/observers/"+identity, gate, clientv3.WithLease(lease.ID)); err != nil {
		return false
	}
	challenge(ctx, batch, service, o.color, identity)
	return reportBatch(ctx, batch, func(t target, evidence string) bool {
		return o.report(ctx, scope, t, evidence, lease.ID)
	})
}

// A negative vote can also commit. Only this observer's accepted success
// for the current boot and nonce is evidence of a usable downstream.
func reportBatch(ctx context.Context, batch []target, report func(target, string) bool) bool {
	ref := witness(batch)
	if ref == "" {
		return false
	}
	ok := false
	for _, t := range batch {
		if ctx.Err() != nil {
			return false
		}
		if evidence := t.evidence(ref); evidence != "" && report(t, evidence) && t.result == healthy {
			ok = true
		}
	}
	return ok && ctx.Err() == nil
}

// Workers share one sweep deadline. Never classify a local queue timeout
// as an unreachable business listener.
func challenge(ctx context.Context, batch []target, service, color, identity string, options ...grpc.DialOption) {
	ctx = metadata.AppendToOutgoingContext(ctx, xcontext.CtxStatus, "1", xcontext.CtxColor, color, "pantheon-probe", identity)
	const workers = 8
	var wg sync.WaitGroup
	for i := range min(workers, len(batch)) {
		wg.Go(func() {
			for j := i; j < len(batch) && ctx.Err() == nil; j += workers {
				batch[j].result = check(ctx, service, batch[j], options)
			}
		})
	}
	wg.Wait()
}

func check(parent context.Context, service string, t target, options []grpc.DialOption) outcome {
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	cc, err := grpc.NewClient("passthrough:///"+t.addr, append(opts, options...)...)
	if err != nil {
		return unknown
	}
	defer func() {
		if err := cc.Close(); err != nil {
			slog.Warn("closing gateway probe connection failed")
		}
	}()
	ctx, cancel := context.WithTimeout(parent, 400*time.Millisecond)
	defer cancel()
	data, want := []byte(t.nonce), []byte(t.boot+"/"+t.nonce)
	var valid bool
	switch service {
	case player:
		var reply *playerpb.TunnelResponse
		reply, err = exchange(ctx, playerpb.NewTunnelServiceClient(cc).Tunnel, &playerpb.TunnelRequest{Data: data})
		valid = proto.Equal(reply, &playerpb.TunnelResponse{Data: want})
	case room:
		var reply *roompb.TunnelResponse
		reply, err = exchange(ctx, roompb.NewTunnelServiceClient(cc).Tunnel, &roompb.TunnelRequest{Data: data})
		valid = proto.Equal(reply, &roompb.TunnelResponse{Data: want})
	}
	if parent.Err() != nil {
		return unknown
	}
	if err == nil && valid {
		return healthy
	}
	// An expired nonce or inconclusive registry check is not a tunnel outage.
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Unimplemented, codes.PermissionDenied, codes.ResourceExhausted, codes.Internal:
		return failed
	default:
		return unknown
	}
}

// Require one response and a clean final status. gRPC can report a rejected
// stream on Recv even when the initial Send has already returned EOF.
func exchange[Req, Resp any](ctx context.Context, open func(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[Req, Resp], error), req *Req) (*Resp, error) {
	stream, err := open(ctx)
	if err != nil {
		return nil, err
	}
	if err = stream.Send(req); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err = stream.CloseSend(); err != nil {
		return nil, err
	}
	out, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if _, err = stream.Recv(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, status.Error(codes.Internal, "multiple probe replies")
		}
		return nil, err
	}
	return out, nil
}

func witness(batch []target) string {
	for _, t := range batch {
		if t.result == healthy {
			return t.boot
		}
	}
	return ""
}

func (t target) evidence(ref string) string {
	if t.result == healthy {
		return t.boot
	}
	if t.result == failed && ref != t.boot {
		return ref
	}
	return ""
}

// Only Janus may write reports. A success supersedes a failure, never the
// reverse. A late RPC cannot write into a newer round or another boot.
func (o observer) report(ctx context.Context, scope string, t target, evidence string, lease clientv3.LeaseID) bool {
	key := "/pantheon/probes/" + scope + t.boot + "/" + t.nonce + "/" + o.source
	observerKey := "/pantheon/observers/" + scope + o.source + "/" + strconv.FormatInt(int64(lease), 10)
	guards := []clientv3.Cmp{
		clientv3.Compare(clientv3.LeaseValue(observerKey), "=", lease),
		clientv3.Compare(clientv3.LeaseValue("/pantheon/challenges/"+scope+t.boot), "!=", int64(0)),
		clientv3.Compare(clientv3.LeaseValue("/pantheon/boots/"+scope+evidence), "!=", int64(0)),
		clientv3.Compare(clientv3.Value("/pantheon/challenges/"+scope+t.boot), "=", t.nonce),
		clientv3.Compare(clientv3.Value("/pantheon/boots/"+scope+evidence), "=", evidence),
	}
	if evidence != t.boot {
		guards = append(guards, clientv3.Compare(clientv3.Version(key), "=", 0))
	}
	result, err := o.client.Txn(ctx).If(guards...).Then(clientv3.OpPut(key, evidence, clientv3.WithLease(lease))).Commit()
	if err != nil && ctx.Err() == nil {
		slog.Warn("gateway probe report unavailable", "boot", t.boot)
	}
	return err == nil && result.Succeeded
}
