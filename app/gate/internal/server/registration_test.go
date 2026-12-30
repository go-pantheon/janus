package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
)

func gateInstance(id, node string) *registry.ServiceInstance {
	return &registry.ServiceInstance{
		ID: id, Name: "janus.gate.interface", Version: "v0.0.1",
		Metadata: map[string]string{
			"svc": "janus.gate.interface", "profile": "DEV", "ver": "v0.0.1",
			"color": "local", "node": node, "pantheon.boot": id,
		},
		Endpoints: []string{
			"http://192.0.2.8:8000", "tcp://192.0.2.8:7001", "ws://192.0.2.8:7002/ws",
			"kcp://192.0.2.8:7003", "http://192.0.2.8:8100", "grpc://192.0.2.8:9100",
		},
	}
}

func TestGateRegistrationContract(t *testing.T) {
	t.Parallel()
	g := admission.New()
	id := g.ID()
	client, store := registryClient(t)
	r := &gateRegistrar{client: client, gate: g}
	require.Regexp(t, "^[A-Z2-7]{26}$", id)
	require.Error(t, r.Register(t.Context(), gateInstance(admission.New().ID(), "gate-a")))
	for _, slot := range []string{"gate-a", "gate-b", "gate-c", "gate-d"} {
		require.True(t, validGateInstance(gateInstance(id, slot)))
	}
	for _, bad := range []string{id[:25], id + "A", "0" + id[1:], "a" + id[1:], strings.Repeat("8", 26)} {
		require.False(t, validGateInstance(gateInstance(bad, "gate-a")))
	}
	for _, bad := range []string{"", "gate", "gate-e", "room-a", "gate-a/other", "gate-a\x00"} {
		require.False(t, validGateInstance(gateInstance(id, bad)))
	}
	for _, mutate := range []func(*registry.ServiceInstance){
		func(si *registry.ServiceInstance) { si.Name = "roma.room.service" },
		func(si *registry.ServiceInstance) { si.Version = "v1" },
		func(si *registry.ServiceInstance) { si.Metadata["pantheon.boot"] = admission.New().ID() },
		func(si *registry.ServiceInstance) { si.Metadata["svc"] = "janus" },
		func(si *registry.ServiceInstance) { si.Metadata["profile"] = "dev" },
		func(si *registry.ServiceInstance) { si.Metadata["color"] = "other" },
		func(si *registry.ServiceInstance) { si.Metadata["ver"] = "v1" },
		func(si *registry.ServiceInstance) { si.Metadata["lease"] = "7" },
		func(si *registry.ServiceInstance) { delete(si.Metadata, "node") },
		func(si *registry.ServiceInstance) { si.Endpoints = si.Endpoints[1:] },
		func(si *registry.ServiceInstance) { si.Endpoints = append(si.Endpoints, si.Endpoints[1]) },
		func(si *registry.ServiceInstance) { si.Endpoints[4] = si.Endpoints[0] },
		func(si *registry.ServiceInstance) { si.Endpoints[5] += "?isSecure=false" },
		func(si *registry.ServiceInstance) { si.Endpoints[3] = "kcp://192.0.2.9:7003" },
		func(si *registry.ServiceInstance) { si.Endpoints[2] = "ws://192.0.2.8:7002" },
		func(si *registry.ServiceInstance) { si.Endpoints[1] = "tcp://192.0.2.8:7101" },
	} {
		si := gateInstance(id, "gate-a")
		mutate(si)
		require.Error(t, r.Register(t.Context(), si))
	}
	require.Zero(t, store.next)
	require.Empty(t, store.rows)
}

const (
	instancePrefix = "/microservices/janus.gate.interface/"
	slotKey        = "/pantheon-local/slots/gate-a"
	pendingKey     = "/pantheon-local/pending/gate-a"
)

func TestRegisteredRequiresOwnEndpointsAndLiveLease(t *testing.T) {
	t.Parallel()
	client, store := registryClient(t)
	g := admission.New()
	si := gateInstance(g.ID(), "gate-a")
	r := &gateRegistrar{client: client, gate: g}
	ctx := t.Context()
	require.False(t, r.valid(ctx, si))
	require.NoError(t, r.Register(ctx, si))
	require.True(t, r.valid(ctx, si))
	require.Equal(t, int64(1), store.renewals)
	store.readError = true
	require.False(t, r.valid(ctx, si))
	store.readError = false
	for _, ttl := range []int64{1, 3} {
		store.leases[int64(r.lease)] = ttl
		require.False(t, r.valid(ctx, si))
	}
	store.leases[int64(r.lease)] = 10
	require.True(t, r.valid(ctx, si))
	require.NoError(t, g.Err())
	si.Endpoints[5] = "grpc://192.0.2.8:9101"
	require.False(t, r.valid(ctx, si))
	require.ErrorIs(t, g.Err(), errRegistrationLost)
	si.Endpoints[5] = "grpc://192.0.2.8:9100"
	require.ErrorIs(t, r.Deregister(ctx, si), errRegistrationLost)
	require.Zero(t, store.revokes)
	require.Error(t, r.Register(ctx, si))
}

func TestRegistrationLeaseExpiryCannotReopen(t *testing.T) {
	t.Parallel()
	for _, ttl := range []int64{0, -1} {
		client, store := registryClient(t)
		g := active()
		si := gateInstance(g.ID(), "gate-a")
		r := &gateRegistrar{client: client, gate: g}
		require.NoError(t, r.Register(t.Context(), si))
		store.leases[int64(r.lease)] = ttl
		require.False(t, r.valid(t.Context(), si))
		require.ErrorIs(t, g.Err(), errRegistrationLost)
		store.leases[int64(r.lease)] = 15
		require.False(t, r.valid(t.Context(), si))
		g.Report(admission.Registration, true)
		require.False(t, g.Ready())
	}
}

func TestRegistrationRejectsChangedProof(t *testing.T) {
	t.Parallel()
	for _, key := range []string{instancePrefix, slotKey, pendingKey} {
		for _, change := range []string{"missing", "key", "value", "lease", "create", "mod", "version", "recreated"} {
			t.Run(key+"/"+change, func(t *testing.T) {
				t.Parallel()
				client, store := registryClient(t)
				g := active()
				si := gateInstance(g.ID(), "gate-a")
				r := &gateRegistrar{client: client, gate: g}
				require.NoError(t, r.Register(t.Context(), si))
				path := key
				if key == instancePrefix {
					path += si.ID
				}
				row := store.rows[path]
				require.NotNil(t, row)
				switch change {
				case "missing":
					delete(store.rows, path)
				case "key":
					row.Key = []byte(path + "/other")
				case "value":
					row.Value = []byte(admission.New().ID())
					if key == instancePrefix {
						other := gateInstance(si.ID, "gate-a")
						other.Endpoints[5] = "grpc://192.0.2.9:9100"
						data, err := json.Marshal(other)
						require.NoError(t, err)
						row.Value = data
					}
				case "lease":
					if key == instancePrefix {
						row.Lease = 0
					} else {
						row.Lease++
					}
				case "create":
					row.CreateRevision++
				case "mod":
					row.ModRevision++
				case "version":
					row.Version++
				case "recreated":
					store.revision++
					row.CreateRevision, row.ModRevision = store.revision, store.revision
				}
				require.False(t, r.valid(t.Context(), si))
				require.ErrorIs(t, g.Err(), errRegistrationLost)
				g.Report(admission.Registration, true)
				require.False(t, g.Enter())
				if key == slotKey && change == "lease" {
					require.ErrorIs(t, r.Deregister(t.Context(), si), errRegistrationLost)
					require.Zero(t, store.revokes)
					require.Same(t, row, store.rows[slotKey])
				}
			})
		}
	}
}

func TestRegistrationConcurrentSlotClaim(t *testing.T) {
	t.Parallel()
	client, store := registryClient(t)
	ctx := t.Context()
	var claimants [2]*gateRegistrar
	var instances [2]*registry.ServiceInstance
	var errs [2]error
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range claimants {
		g := admission.New()
		claimants[i] = &gateRegistrar{client: client, gate: g}
		instances[i] = gateInstance(g.ID(), "gate-a")
		wg.Go(func() {
			<-start
			errs[i] = claimants[i].Register(ctx, instances[i])
		})
	}
	close(start)
	wg.Wait()
	winner, loser := 0, 1
	if errs[0] != nil {
		winner, loser = 1, 0
	}
	require.NoError(t, errs[winner])
	require.ErrorContains(t, errs[loser], "occupied")
	require.NoError(t, claimants[loser].Deregister(ctx, instances[loser]))
	r, si := claimants[winner], instances[winner]
	require.Error(t, r.Deregister(ctx, instances[loser]))
	require.True(t, r.valid(ctx, si))
	require.Len(t, store.leases, 1)
	require.Len(t, store.rows, 3)
	require.Equal(t, int64(1), store.revision)
	expected, err := json.Marshal(si)
	require.NoError(t, err)
	instance := store.rows[instancePrefix+si.ID]
	require.Equal(t, expected, instance.Value)
	require.Positive(t, instance.Lease)
	require.Equal(t, instance.Lease, store.rows[slotKey].Lease)
	require.Zero(t, store.rows[pendingKey].Lease)
	for _, key := range []string{slotKey, pendingKey} {
		require.Equal(t, si.ID, string(store.rows[key].Value))
		require.Equal(t, instance.CreateRevision, store.rows[key].CreateRevision)
	}
	require.NoError(t, r.gate.BeforeStop(ctx))
	require.NoError(t, r.Deregister(ctx, si))
	require.Empty(t, store.leases)
	require.Len(t, store.rows, 1)
	require.Equal(t, si.ID, string(store.rows[pendingKey].Value))
	next := &gateRegistrar{client: client, gate: admission.New()}
	replacement := gateInstance(next.gate.ID(), "gate-a")
	require.ErrorContains(t, next.Register(ctx, replacement), "occupied")
	require.NoError(t, next.Deregister(ctx, replacement))
	require.Len(t, store.rows, 1)
	require.Equal(t, si.ID, string(store.rows[pendingKey].Value))
}

func TestRegistrationRejectsEachExistingKey(t *testing.T) {
	t.Parallel()
	for _, key := range []string{instancePrefix, slotKey, pendingKey} {
		client, store := registryClient(t)
		g := admission.New()
		si := gateInstance(g.ID(), "gate-a")
		if key == instancePrefix {
			key += si.ID
		}
		original := &mvccpb.KeyValue{Key: []byte(key), Value: []byte("occupied"), CreateRevision: 1}
		store.rows[key] = original
		r := &gateRegistrar{client: client, gate: g}
		require.ErrorContains(t, r.Register(t.Context(), si), "occupied")
		require.NoError(t, r.Deregister(t.Context(), si))
		require.Len(t, store.rows, 1)
		require.Same(t, original, store.rows[key])
		require.Empty(t, store.leases)
	}
}

func registrationApp(t *testing.T, g *admission.Gate, rr *gateRegistrar, ping func(context.Context) bool) *kratos.App {
	t.Helper()
	si := gateInstance(g.ID(), "gate-a")
	endpoints := make([]*url.URL, len(si.Endpoints))
	for i, raw := range si.Endpoints {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		endpoints[i] = u
	}
	r := newRegistration(g, rr, ping, rr.valid)
	return kratos.New(kratos.Name(si.Name), kratos.ID(si.ID), kratos.Version(si.Version),
		kratos.Metadata(si.Metadata), kratos.Endpoint(endpoints...), kratos.Server(r),
		kratos.BeforeStop(g.BeforeStop), kratos.AfterStop(g.AfterStop))
}

func TestLostRegistrationReplyLeavesOnlyPending(t *testing.T) {
	t.Parallel()
	client, store := registryClient(t)
	store.loseReply = true
	g := admission.New()
	app := registrationApp(t, g, &gateRegistrar{client: client, gate: g}, func(context.Context) bool { return true })
	require.ErrorContains(t, app.Run(), "commit response lost")
	require.False(t, g.Ready())
	require.Zero(t, store.renewals)
	require.Equal(t, int64(1), store.revision)
	require.Zero(t, store.deletes)
	require.Zero(t, store.revokes)
	require.Len(t, store.rows, 3)
	store.expire(store.next)
	require.Empty(t, store.leases)
	require.Len(t, store.rows, 1)
	require.Equal(t, g.ID(), string(store.rows[pendingKey].Value))
}

func TestRegistrationMonitor(t *testing.T) {
	t.Parallel()
	client, store := registryClient(t)
	g := admission.New()
	g.Report(admission.Player, true)
	g.Report(admission.Room, true)
	var redisDown atomic.Bool
	app := registrationApp(t, g, &gateRegistrar{client: client, gate: g}, func(context.Context) bool { return !redisDown.Load() })
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	t.Cleanup(func() {
		if g.Err() == nil {
			require.NoError(t, app.Stop())
		}
	})
	require.Eventually(t, g.Ready, 2*time.Second, time.Millisecond)
	store.mu.Lock()
	record := string(store.rows[instancePrefix+g.ID()].Value)
	store.mu.Unlock()
	require.JSONEq(t, strings.ReplaceAll(`{
		"id":"BOOT","name":"janus.gate.interface","version":"v0.0.1",
		"metadata":{"svc":"janus.gate.interface","profile":"DEV","ver":"v0.0.1","color":"local","node":"gate-a","pantheon.boot":"BOOT"},
		"endpoints":["http://192.0.2.8:8000","tcp://192.0.2.8:7001","ws://192.0.2.8:7002/ws",
			"kcp://192.0.2.8:7003","http://192.0.2.8:8100","grpc://192.0.2.8:9100"]
	}`, "BOOT", g.ID()), record)
	redisDown.Store(true)
	require.Eventually(t, func() bool { return !g.Ready() }, 2*time.Second, time.Millisecond)
	require.True(t, g.Serving())
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.renewals >= 2
	}, 2*time.Second, time.Millisecond)
	require.NoError(t, g.Err())
	g.Report(admission.Player, true)
	g.Report(admission.Room, true)
	redisDown.Store(false)
	require.Eventually(t, g.Ready, 2*time.Second, time.Millisecond)
	store.mu.Lock()
	store.revision++
	store.rows[pendingKey].ModRevision = store.revision
	store.mu.Unlock()
	select {
	case err := <-done:
		require.ErrorIs(t, err, errRegistrationLost)
	case <-time.After(3 * time.Second):
		t.Fatal("lost pending ownership did not stop the boot")
	}
	require.ErrorIs(t, g.Err(), errRegistrationLost)
	require.False(t, g.Ready())
	require.Zero(t, store.deletes)
	require.Zero(t, store.revokes)
	require.Len(t, store.rows, 3)
	store.expire(store.next)
	require.Empty(t, store.leases)
	require.Len(t, store.rows, 1)
	require.Equal(t, g.ID(), string(store.rows[pendingKey].Value))
}

func TestHealthIndependentOfReadiness(t *testing.T) {
	t.Parallel()
	g := admission.New()
	h := health.NewServer("127.0.0.1:0")
	h.HandleFunc("/readyz", g.Readyz)
	check := func(ready int) {
		t.Helper()
		for path, code := range map[string]int{"/health": 200, "/readyz": ready} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			require.Equal(t, code, w.Code)
		}
	}
	check(503)
	for _, k := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.Report(k, true)
	}
	check(200)
	g.Report(admission.Registration, false)
	check(503)
	g.Report(admission.Registration, true)
	check(200)
	_, err := g.Drain(g.ID())
	require.NoError(t, err)
	check(503)
}

func TestRegistrationRejectsUnusableAddresses(t *testing.T) {
	t.Parallel()
	for _, ep := range []string{"", "ws://:7002/ws", "tcp://0.0.0.0:7001", "kcp://[::]:7003", "tcp://127.0.0.1:0", "grpc://127.0.0.1:65536"} {
		require.False(t, validEndpoints([]string{"http://127.0.0.1:9001", ep}))
	}
	require.True(t, validEndpoints([]string{"tcp://127.0.0.1:7001", "ws://127.0.0.1:7002/ws", "kcp://127.0.0.1:7003", "grpc://127.0.0.1:9002?isSecure=false"}))
}

type failedRegistration struct {
	registrations
	startErr, stopErr error
}

func (r *failedRegistration) Register(context.Context, *registry.ServiceInstance) error {
	return r.startErr
}
func (r *failedRegistration) Deregister(context.Context, *registry.ServiceInstance) error {
	r.deleted.Add(1)
	return r.stopErr
}

func TestUnknownRegistrationIsWithdrawnAndBothErrorsSurvive(t *testing.T) {
	t.Parallel()
	g := admission.New()
	rr := &failedRegistration{startErr: errors.New("register unknown"), stopErr: errors.New("deregister failed")}
	r := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool {
		t.Error("validated unknown registration")
		return true
	})
	endpoint, err := url.Parse("tcp://127.0.0.1:7001")
	require.NoError(t, err)
	app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(r))
	err = app.Run()
	require.ErrorIs(t, err, rr.startErr)
	require.ErrorIs(t, err, rr.stopErr)
	require.Equal(t, int32(1), rr.deleted.Load())
	require.False(t, g.Ready())
	require.ErrorIs(t, g.Err(), rr.startErr)
}

func TestRegistrationStartupRequiresRedis(t *testing.T) {
	t.Parallel()
	client, store := registryClient(t)
	g := admission.New()
	app := registrationApp(t, g, &gateRegistrar{client: client, gate: g}, func(context.Context) bool { return false })
	require.ErrorContains(t, app.Run(), "gateway redis check failed")
	require.Zero(t, store.claims)
	require.False(t, g.Ready())
	require.False(t, g.Serving())
}

func TestRegistrationPublicationMonitor(t *testing.T) {
	t.Parallel()
	client, store := registryClient(t)
	g := admission.New()
	keepFresh := time.Now().Add(20 * time.Second)
	g.ReportUntil(admission.Player, keepFresh, nil)
	g.ReportUntil(admission.Room, keepFresh, nil)

	const (
		pingOK int32 = iota
		pingFail
		pingBlockTimeout
		pingBlockCancel
	)
	var mode atomic.Int32
	var activePings, maxActivePings atomic.Int32
	blocked := make(chan struct{})
	timedOut := make(chan struct{})
	releaseBlock := make(chan struct{})
	cancelBlocked := make(chan struct{})
	cancelObserved := make(chan struct{})
	var blockOnce, timeoutOnce, cancelBlockOnce, cancelObservedOnce sync.Once

	ping := func(ctx context.Context) bool {
		cur := activePings.Add(1)
		for {
			prev := maxActivePings.Load()
			if cur <= prev || maxActivePings.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer activePings.Add(-1)

		switch mode.Load() {
		case pingFail:
			return false
		case pingBlockTimeout:
			blockOnce.Do(func() { close(blocked) })
			<-ctx.Done()
			timeoutOnce.Do(func() { close(timedOut) })
			<-releaseBlock
			// Returning true after timeout must still be treated as failure.
			return true
		case pingBlockCancel:
			cancelBlockOnce.Do(func() { close(cancelBlocked) })
			<-ctx.Done()
			cancelObservedOnce.Do(func() { close(cancelObserved) })
			return false
		default:
			return true
		}
	}

	app := registrationApp(t, g, &gateRegistrar{client: client, gate: g}, ping)
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	t.Cleanup(func() {
		select {
		case <-releaseBlock:
		default:
			close(releaseBlock)
		}
		if g.Err() == nil {
			require.NoError(t, app.Stop())
		}
	})

	require.Eventually(t, g.Ready, 2*time.Second, time.Millisecond)
	require.True(t, g.Serving())

	// Actual ping failure pauses Ready but keeps Serving and lease renewals alive.
	mode.Store(pingFail)
	require.Eventually(t, func() bool { return !g.Ready() }, 2*time.Second, time.Millisecond)
	require.True(t, g.Serving())
	require.NoError(t, g.Err())

	// Recovery reopens Ready.
	mode.Store(pingOK)
	require.Eventually(t, g.Ready, 2*time.Second, time.Millisecond)

	// Blocking ping does not starve lease renewal; timeout returning true fails Publication.
	mode.Store(pingBlockTimeout)
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("publication ping did not enter blocked state")
	}
	store.mu.Lock()
	renewalsBefore := store.renewals
	store.mu.Unlock()
	select {
	case <-timedOut:
	case <-time.After(2 * time.Second):
		t.Fatal("publication ping probe did not time out within bound")
	}
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.renewals >= renewalsBefore+2
	}, 3*time.Second, time.Millisecond)
	require.True(t, g.Serving())
	close(releaseBlock)
	require.Eventually(t, func() bool { return !g.Ready() }, 2*time.Second, time.Millisecond)
	require.True(t, g.Serving())
	require.NoError(t, g.Err())

	// Recovery after timed-out ping reopens Ready.
	mode.Store(pingOK)
	require.Eventually(t, g.Ready, 2*time.Second, time.Millisecond)

	// Ownership loss cancels the blocked ping monitor, waits for reclaim, and stops the boot.
	mode.Store(pingBlockCancel)
	select {
	case <-cancelBlocked:
	case <-time.After(2 * time.Second):
		t.Fatal("publication ping did not block before ownership loss")
	}
	store.mu.Lock()
	delete(store.rows, slotKey)
	store.mu.Unlock()
	select {
	case err := <-done:
		require.ErrorIs(t, err, errRegistrationLost)
	case <-time.After(3 * time.Second):
		t.Fatal("ownership loss did not stop registration")
	}
	select {
	case <-cancelObserved:
	default:
		t.Fatal("publication monitor was not canceled and reclaimed before exit")
	}
	require.Equal(t, int32(1), maxActivePings.Load())
	require.Zero(t, activePings.Load())
	require.False(t, g.Ready())
	require.False(t, g.Serving())
}

func TestRegistrationPublicationExitPreventsLateRenewal(t *testing.T) {
	t.Parallel()
	g := admission.New()
	keepFresh := time.Now().Add(15 * time.Second)
	g.ReportUntil(admission.Player, keepFresh, nil)
	g.ReportUntil(admission.Room, keepFresh, nil)

	var block atomic.Bool
	entered := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, cancelOnce sync.Once
	ping := func(ctx context.Context) bool {
		if !block.Load() {
			return true
		}
		enterOnce.Do(func() { close(entered) })
		<-ctx.Done()
		cancelOnce.Do(func() { close(canceled) })
		<-release
		return true
	}

	rr := &registrations{called: make(chan *registry.ServiceInstance, 1)}
	reg := newRegistration(g, rr, ping, func(context.Context, *registry.ServiceInstance) bool { return true })
	endpoint, err := url.Parse("tcp://127.0.0.1:7001")
	require.NoError(t, err)
	app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg))
	done := make(chan error, 1)
	go func() { done <- app.Run() }()

	require.Eventually(t, g.Ready, 2*time.Second, time.Millisecond)
	block.Store(true)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("publication ping did not enter blocked state")
	}

	stopped := make(chan error, 1)
	go func() { stopped <- app.Stop() }()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("exit did not cancel publication ping")
	}
	// Registration must be revoked before Start waits for publication reclaim.
	require.Eventually(t, func() bool { return !g.Ready() && !g.Serving() }, time.Second, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Start exited before publication ping stopped: %v", err)
	default:
	}
	require.Zero(t, rr.deleted.Load())

	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not exit after publication ping returned")
	}
	require.NoError(t, <-stopped)
	require.Equal(t, int32(1), rr.deleted.Load())

	// Even if Registration were re-reported, Publication must not hold a late renewal.
	g.Report(admission.Registration, true)
	require.True(t, g.Serving())
	require.False(t, g.Ready())
}

func TestRegistrationPublicationDeadlineFromProbeStart(t *testing.T) {
	t.Parallel()
	g := admission.New()
	keepFresh := time.Now().Add(15 * time.Second)
	g.ReportUntil(admission.Player, keepFresh, nil)
	g.ReportUntil(admission.Room, keepFresh, nil)

	var calls atomic.Int32
	startedCh := make(chan time.Time, 1)
	release := make(chan struct{})
	ping := func(context.Context) bool {
		switch calls.Add(1) {
		case 1:
			return true
		case 2:
			startedCh <- time.Now()
			time.Sleep(700 * time.Millisecond)
			return true
		default:
			<-release
			return false
		}
	}

	rr := &registrations{called: make(chan *registry.ServiceInstance, 1)}
	reg := newRegistration(g, rr, ping, func(context.Context, *registry.ServiceInstance) bool { return true })
	endpoint, err := url.Parse("tcp://127.0.0.1:7001")
	require.NoError(t, err)
	app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg))
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	var probeStart time.Time
	select {
	case probeStart = <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("first publication probe did not start")
	}
	require.Eventually(t, g.Ready, 2*time.Second, time.Millisecond)
	time.Sleep(time.Until(probeStart.Add(2500 * time.Millisecond)))
	require.True(t, g.Ready())
	// Freshness is 3s from probeStart (not from probeStart+700ms completion).
	time.Sleep(time.Until(probeStart.Add(3150 * time.Millisecond)))
	require.False(t, g.Ready())
	require.True(t, g.Serving())

	close(release)
	require.NoError(t, app.Stop())
	require.NoError(t, <-done)
}

type hookRegistrar struct {
	register   func(context.Context, *registry.ServiceInstance) error
	deregister atomic.Int32
}

func (r *hookRegistrar) Register(ctx context.Context, si *registry.ServiceInstance) error {
	return r.register(ctx, si)
}

func (r *hookRegistrar) Deregister(context.Context, *registry.ServiceInstance) error {
	r.deregister.Add(1)
	return nil
}

func TestRegistrationOnRegisteredGateRaces(t *testing.T) {
	t.Parallel()
	endpoint, err := url.Parse("tcp://127.0.0.1:7001")
	require.NoError(t, err)

	// 1. Register failure must never open the hook.
	{
		g := admission.New()
		var opened atomic.Int32
		rr := &hookRegistrar{register: func(context.Context, *registry.ServiceInstance) error { return errors.New("etcd down") }}
		reg := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		reg.OnRegistered(func() error { opened.Add(1); return nil })
		app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg))
		require.Error(t, app.Run())
		require.Zero(t, opened.Load())
	}

	// 2. Redis readiness failure must never open the hook.
	{
		g := admission.New()
		var opened atomic.Int32
		rr := &hookRegistrar{register: func(context.Context, *registry.ServiceInstance) error { return nil }}
		reg := newRegistration(g, rr, func(context.Context) bool { return false }, func(context.Context, *registry.ServiceInstance) bool { return true })
		reg.OnRegistered(func() error { opened.Add(1); return nil })
		app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg))
		require.Error(t, app.Run())
		require.Zero(t, opened.Load())
	}

	// 3. Cancel/Stop race right as Register returns nil must not open the hook and must deregister.
	{
		g := admission.New()
		var opened atomic.Int32
		var reg *Registration
		rr := &hookRegistrar{register: func(context.Context, *registry.ServiceInstance) error {
			_ = reg.Stop(context.Background())
			return nil
		}}
		reg = newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		reg.OnRegistered(func() error { opened.Add(1); return nil })
		app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg), kratos.AfterStop(g.AfterStop))
		require.ErrorIs(t, app.Run(), context.Canceled)
		require.Zero(t, opened.Load())
		require.Equal(t, int32(1), rr.deregister.Load())
	}

	// 4. Drain/retirement race right as Register returns nil must not open the hook and must deregister.
	{
		g := admission.New()
		var opened atomic.Int32
		rr := &hookRegistrar{register: func(context.Context, *registry.ServiceInstance) error {
			_, drainErr := g.Drain(g.ID())
			require.NoError(t, drainErr)
			return nil
		}}
		reg := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		reg.OnRegistered(func() error { opened.Add(1); return nil })
		app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg), kratos.AfterStop(g.AfterStop))
		require.ErrorIs(t, app.Run(), context.Canceled)
		require.Zero(t, opened.Load())
		require.Equal(t, int32(1), rr.deregister.Load())
	}

	// 5. Admission fatal error race during Register must not open the hook.
	{
		g := admission.New()
		var opened atomic.Int32
		probeErr := errors.New("probe retired")
		rr := &hookRegistrar{register: func(context.Context, *registry.ServiceInstance) error {
			g.Fail(probeErr)
			return nil
		}}
		reg := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		reg.OnRegistered(func() error { opened.Add(1); return nil })
		app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg), kratos.AfterStop(g.AfterStop))
		err := app.Run()
		require.ErrorIs(t, err, probeErr)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, opened.Load())
		require.Equal(t, int32(1), rr.deregister.Load())
	}

	// 6. Callback failure follows Start's original exit path and deregisters cleanly.
	{
		g := admission.New()
		cbErr := errors.New("log gate open failed")
		rr := &hookRegistrar{register: func(context.Context, *registry.ServiceInstance) error { return nil }}
		reg := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		reg.OnRegistered(func() error { return cbErr })
		app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg))
		require.ErrorIs(t, app.Run(), cbErr)
		require.Equal(t, int32(1), rr.deregister.Load())
	}

	// 7. Success opens the hook strictly after Register and before startup context cancellation.
	{
		g := admission.New()
		var regCtx atomic.Pointer[context.Context]
		opened := make(chan struct{})
		rr := &hookRegistrar{register: func(ctx context.Context, _ *registry.ServiceInstance) error {
			regCtx.Store(&ctx)
			return nil
		}}
		reg := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		var startupLive atomic.Bool
		reg.OnRegistered(func() error {
			p := regCtx.Load()
			startupLive.Store(p != nil && (*p).Err() == nil)
			close(opened)
			return nil
		})
		app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(reg))
		done := make(chan error, 1)
		go func() { done <- app.Run() }()
		select {
		case <-opened:
		case <-time.After(2 * time.Second):
			t.Fatal("OnRegistered was not called")
		}
		require.True(t, startupLive.Load(), "hook must run before startup context is canceled")
		require.NoError(t, app.Stop())
		require.NoError(t, <-done)
		require.Equal(t, int32(1), rr.deregister.Load())
	}
}
