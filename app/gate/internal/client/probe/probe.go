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
	player        = "roma.player.service"
	room          = "roma.room.service"
	gate          = "janus.gate.interface"
	sidKey        = "pantheon.sid"
	sidEnv        = "PANTHEON_SID"
	defaultSIDVal = int64(1)
)

type observer struct {
	client             *clientv3.Client
	discovery          registry.Discovery
	env, color, source string
	sid                int64
}

type scopeKey struct {
	gate    *admission.Gate
	service string
}

// One writer per Gate and service replaces the entire immutable snapshot.
// A failed sweep or disappearing boot must not leave a previous grant behind.
var grants sync.Map // scopeKey -> map[boot]expiry

// Eligible checks only the downstream boot. New binds must also pass Gate
// admission. Callers may hold Gate.Commit; existing streams keep their lifetime.
func Eligible(g *admission.Gate, service, boot string) bool {
	v, ok := grants.Load(scopeKey{g, service})
	return ok && time.Now().Before(v.(map[string]time.Time)[boot])
}

func (k scopeKey) publish(check admission.Check, boots map[string]time.Time) {
	k.publishScoped(check, boots, nil)
}

func (k scopeKey) publishScoped(check admission.Check, boots map[string]time.Time, ownBoots map[string]bool) {
	now := time.Now()
	var latest time.Time
	for boot, until := range boots {
		if !now.Before(until) {
			delete(boots, boot)
			continue
		}
		if ownBoots != nil && !ownBoots[boot] {
			continue
		}
		if latest.Before(until) {
			latest = until
		}
	}
	k.gate.ReportUntil(check, latest, func() {
		if len(boots) == 0 {
			grants.Delete(k)
		} else {
			grants.Store(k, boots)
		}
	})
}

func parseCanonicalSID(raw string) (int64, bool) {
	if raw == "" || raw[0] < '1' || raw[0] > '9' {
		return 0, false
	}
	sid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sid <= 0 || strconv.FormatInt(sid, 10) != raw {
		return 0, false
	}
	return sid, true
}

func instanceSID(md map[string]string) (int64, bool) {
	raw, ok := md[sidKey]
	if !ok {
		return defaultSIDVal, true
	}
	return parseCanonicalSID(raw)
}

func resolveObserverSID() (int64, bool) {
	raw, ok := os.LookupEnv(sidEnv)
	if !ok {
		return defaultSIDVal, true
	}
	return parseCanonicalSID(raw)
}

// Start uses the deployment's stable NODE identity. Processes without NODE on
// the same host share a single vote, including during rolling restarts.
func Start(c *clientv3.Client, d registry.Discovery, g *admission.Gate) func() {
	ownSID, sidOK := resolveObserverSID()
	o := observer{client: c, discovery: d, env: profile.Profile(), color: profile.Color(), source: profile.NodeName(), sid: ownSID}
	if o.source == "" {
		o.source, _ = os.Hostname()
	}
	if !sidOK || profile.ServiceName() != gate || !segment(o.env) || !segment(o.color) || !segment(o.source) {
		slog.Warn("gateway probes disabled: missing observer identity or scope")
		return func() {}
	}
	ctx, cancel := context.WithCancel(c.Ctx())
	var wg sync.WaitGroup
	for service, check := range map[string]admission.Check{player: admission.Player, room: admission.Room} {
		wg.Go(func() {
			key := scopeKey{g, service}
			defer key.publish(check, nil)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					boots, ownBoots := o.sweepScoped(ctx, service)
					key.publishScoped(check, boots, ownBoots)
				}
			}
		})
	}
	return func() { cancel(); wg.Wait() }
}

func segment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\x00")
}

type peerEntry struct {
	addr string
	sid  int64
}

func peers(list []*registry.ServiceInstance, env, color, service string) map[string]string {
	entries := peersWithSID(list, env, color, service)
	out := make(map[string]string, len(entries))
	for boot, entry := range entries {
		out[boot] = entry.addr
	}
	return out
}

func peersWithSID(list []*registry.ServiceInstance, env, color, service string) map[string]peerEntry {
	byBoot := make(map[string]peerEntry)
	byAddr := make(map[string]string)
	for _, in := range list {
		if in == nil || in.Name != service || in.Metadata[profile.ProfileKey] != env {
			continue
		}
		sid, sidOK := instanceSID(in.Metadata)
		if !sidOK {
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
			byBoot[other] = peerEntry{}
		}
		if shared || duplicate || in.Metadata[profile.ColorKey] != color {
			addr = ""
		}
		byBoot[boot] = peerEntry{addr: addr, sid: sid}
	}
	for id, entry := range byBoot {
		if entry.addr == "" {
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
	sid               int64
	result            outcome
	until             time.Time
}

func (o observer) sweepScoped(parent context.Context, service string) (map[string]time.Time, map[string]bool) {
	ctx, cancel := context.WithTimeout(parent, time.Second)
	defer cancel()
	list, err := o.discovery.GetService(ctx, service)
	if err != nil {
		return nil, nil
	}
	nodes := peersWithSID(list, o.env, o.color, service)
	if len(nodes) == 0 {
		return nil, nil
	}
	scope := o.env + "/" + service + "/" + o.color + "/"
	prefix := "/pantheon/challenges/" + scope
	challenges, err := o.client.Get(ctx, prefix, clientv3.WithPrefix())
	if err != nil {
		return nil, nil
	}
	batch := make([]target, 0, len(nodes))
	ownBoots := make(map[string]bool, len(nodes))
	for _, row := range challenges.Kvs {
		id := strings.TrimPrefix(string(row.Key), prefix)
		if entry, ok := nodes[id]; ok && entry.addr != "" && row.Lease != 0 && segment(string(row.Value)) {
			batch = append(batch, target{boot: id, addr: entry.addr, nonce: string(row.Value), sid: entry.sid})
			if o.sid <= 0 || entry.sid == o.sid {
				ownBoots[id] = true
			}
		}
	}
	if len(batch) == 0 || ctx.Err() != nil {
		return nil, nil
	}
	lease, err := o.client.Grant(ctx, 5)
	if err != nil || lease.ID == 0 || lease.ClusterId != challenges.Header.ClusterId {
		return nil, nil
	}
	// Keep the observer identity separately authorizable in etcd. The lease
	// is shared by its votes in this sweep and never renewed.
	identity := scope + o.source + "/" + strconv.FormatInt(int64(lease.ID), 10)
	if _, err := o.client.Put(ctx, "/pantheon/observers/"+identity, gate, clientv3.WithLease(lease.ID)); err != nil {
		return nil, nil
	}
	challenge(ctx, batch, service, o.color, identity)
	boots := reportBatch(ctx, batch, func(t target, evidence string) bool {
		return o.report(ctx, scope, t, evidence, lease.ID)
	})
	return boots, ownBoots
}

// A closed boot is still a healthy witness within its own SID. Commit the
// challenge vote independently of the business admission decision.
func reportBatch(ctx context.Context, batch []target, report func(target, string) bool) map[string]time.Time {
	refs := witnessesBySID(batch)
	if len(refs) == 0 {
		return nil
	}
	boots := make(map[string]time.Time)
	for _, t := range batch {
		if ctx.Err() != nil {
			return nil
		}
		ref := refs[t.sid]
		if ref == "" {
			continue
		}
		evidence := t.evidence(ref)
		if evidence == "" || !report(t, evidence) {
			continue
		}
		if t.result == healthy && time.Now().Before(t.until) {
			boots[t.boot] = t.until
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return boots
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
				batch[j].result, batch[j].until = check(ctx, service, batch[j], options)
			}
		})
	}
	wg.Wait()
}

func check(parent context.Context, service string, t target, options []grpc.DialOption) (outcome, time.Time) {
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	cc, err := grpc.NewClient("passthrough:///"+t.addr, append(opts, options...)...)
	if err != nil {
		return unknown, time.Time{}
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
	var trailer metadata.MD
	until := time.Now().Add(admission.Freshness)
	switch service {
	case player:
		var reply *playerpb.TunnelResponse
		reply, trailer, err = exchange(ctx, playerpb.NewTunnelServiceClient(cc).Tunnel, &playerpb.TunnelRequest{Data: data})
		valid = proto.Equal(reply, &playerpb.TunnelResponse{Data: want})
	case room:
		var reply *roompb.TunnelResponse
		reply, trailer, err = exchange(ctx, roompb.NewTunnelServiceClient(cc).Tunnel, &roompb.TunnelRequest{Data: data})
		valid = proto.Equal(reply, &roompb.TunnelResponse{Data: want})
	}
	if parent.Err() != nil {
		return unknown, time.Time{}
	}
	if err == nil && valid {
		if values := trailer.Get("pantheon-admission"); len(values) == 1 && values[0] != "closed" && values[0] == t.boot {
			return healthy, until
		}
		return healthy, time.Time{}
	}
	// An expired nonce or inconclusive registry check is not a tunnel outage.
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Unimplemented, codes.PermissionDenied, codes.ResourceExhausted, codes.Internal:
		return failed, time.Time{}
	default:
		return unknown, time.Time{}
	}
}

// Require one response and a clean final status. gRPC can report a rejected
// stream on Recv even when the initial Send has already returned EOF.
func exchange[Req, Resp any](ctx context.Context, open func(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[Req, Resp], error), req *Req) (*Resp, metadata.MD, error) {
	stream, err := open(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err = stream.Send(req); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	if err = stream.CloseSend(); err != nil {
		return nil, nil, err
	}
	out, err := stream.Recv()
	if err != nil {
		return nil, nil, err
	}
	if _, err = stream.Recv(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, nil, status.Error(codes.Internal, "multiple probe replies")
		}
		return nil, nil, err
	}
	return out, stream.Trailer(), nil
}

func witnessesBySID(batch []target) map[int64]string {
	refs := make(map[int64]string)
	for _, t := range batch {
		if t.result == healthy && t.boot != "" && t.sid >= 0 {
			if _, ok := refs[t.sid]; !ok {
				refs[t.sid] = t.boot
			}
		}
	}
	return refs
}

func (t target) evidence(ref string) string {
	if t.result == healthy {
		return t.boot
	}
	if t.result == failed && ref != "" && ref != t.boot {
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
		clientv3.Compare(clientv3.Value(observerKey), "=", gate),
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
