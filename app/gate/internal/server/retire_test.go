package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/stretchr/testify/require"
)

func registeredGate(t *testing.T) (*gateRegistrar, *registry.ServiceInstance, *testRegistry) {
	t.Helper()
	c, store := registryClient(t)
	g := active()
	r := &gateRegistrar{client: c, gate: g}
	si := gateInstance(g.ID(), "gate-a")
	require.NoError(t, r.Register(t.Context(), si))
	require.True(t, r.valid(t.Context(), si))
	require.NoError(t, g.BeforeStop(t.Context()))
	return r, si, store
}

func TestFinalRegistrationProof(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"ok", "rewrite", "missing", "wrong boot", "version", "creation", "lease", "pending lease"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			r, si, s := registeredGate(t)
			row := s.rows[instancePrefix+si.ID]
			switch fault {
			case "rewrite":
				s.revision++
				s.rows[pendingKey].ModRevision = s.revision
			case "missing":
				delete(s.rows, slotKey)
			case "wrong boot":
				s.rows[slotKey].Value = []byte(admission.New().ID())
			case "version":
				row.Version++
			case "creation":
				row.CreateRevision++
			case "lease":
				row.Lease++
			case "pending lease":
				s.rows[pendingKey].Lease = int64(r.lease)
			}
			pending := s.rows[pendingKey]
			before := len(s.rows)
			var results [8]error
			var wg sync.WaitGroup
			for i := range results {
				wg.Go(func() { results[i] = r.Deregister(t.Context(), si) })
			}
			wg.Wait()
			require.Equal(t, 1, s.deletes)
			require.Same(t, pending, s.rows[pendingKey])
			for _, err := range results {
				if fault == "ok" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, errRegistrationLost)
				}
			}
			if fault == "ok" {
				require.Equal(t, 1, s.revokes)
				require.Empty(t, s.leases)
				require.Len(t, s.rows, 1)
			} else {
				require.Zero(t, s.revokes)
				require.Len(t, s.leases, 1)
				require.Len(t, s.rows, before)
			}
		})
	}
}

func TestRetireRPCs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fault            string
		deletes, revokes int
	}{
		{"ttl cluster", 0, 0}, {"ttl id", 0, 0}, {"expired", 0, 0},
		{"delete transient", 1, 0}, {"delete deadline", 1, 0}, {"delete timeout", 1, 0},
		{"delete lost", 1, 0}, {"delete cluster", 1, 0}, {"delete zero", 1, 0},
		{"delete stale", 1, 0}, {"delete short", 1, 0}, {"delete count", 1, 0},
		{"delete nested", 1, 0}, {"lease reused", 1, 0},
		{"recheck cluster", 1, 0}, {"revoke cluster", 1, 1}, {"revoke zero", 1, 1},
		{"revoke transient", 1, 1}, {"revoke deadline", 1, 1}, {"revoke timeout", 1, 1},
		{"revoke lost", 1, 1},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			t.Parallel()
			r, si, s := registeredGate(t)
			s.fault = tc.fault
			if tc.fault == "expired" {
				delete(s.leases, int64(r.lease))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			err := r.Deregister(ctx, si)
			require.Error(t, err)
			require.ErrorIs(t, r.Deregister(t.Context(), si), err)
			s.mu.Lock()
			defer s.mu.Unlock()
			require.Equal(t, tc.deletes, s.deletes)
			require.Equal(t, tc.revokes, s.revokes)
			require.Equal(t, si.ID, string(s.rows[pendingKey].Value))
		})
	}
}

func concurrentExit(t *testing.T, app *kratos.App, done <-chan error) error {
	t.Helper()
	stops := make(chan error, 5)
	for range cap(stops) {
		go func() { stops <- app.Stop() }()
	}
	deadline := time.After(7 * time.Second)
	var result error
	select {
	case result = <-done:
	case <-deadline:
		t.Fatal("Kratos did not finish registration cleanup")
	}
	for range cap(stops) {
		select {
		case err := <-stops:
			if err != nil {
				require.ErrorIs(t, result, err)
			}
		case <-deadline:
			t.Fatal("Kratos Stop blocked")
		}
	}
	return result
}

func TestKratosFinalRegistration(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"ok", "missing", "delete lost", "delete timeout", "revoke lost", "drain failure"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			c, s := registryClient(t)
			g := admission.New()
			g.Report(admission.Player, true)
			g.Report(admission.Room, true)
			app := registrationApp(t, g, &gateRegistrar{client: c, gate: g}, func(context.Context) bool { return true })
			done := make(chan error, 1)
			go func() { done <- app.Run() }()
			require.Eventually(t, g.Ready, time.Second, time.Millisecond)
			s.mu.Lock()
			s.fault = fault
			if fault == "missing" {
				delete(s.rows, slotKey)
			}
			s.mu.Unlock()
			first := errors.New("drain failed")
			if fault == "drain failure" {
				g.Fail(errors.Join(context.Canceled, first))
			}
			err := concurrentExit(t, app, done)
			s.mu.Lock()
			defer s.mu.Unlock()
			switch fault {
			case "ok":
				require.NoError(t, err)
				require.NoError(t, g.Err())
				require.Equal(t, "drained", g.Status().State)
				require.Equal(t, 1, s.deletes)
				require.Equal(t, 1, s.revokes)
				require.Empty(t, s.leases)
				require.Len(t, s.rows, 1)
			case "drain failure":
				require.ErrorIs(t, err, first)
				require.ErrorIs(t, g.Err(), first)
				require.Zero(t, s.deletes)
				require.Zero(t, s.revokes)
			default:
				require.Error(t, err)
				require.Error(t, g.Err())
				require.Equal(t, "failed", g.Status().State)
				require.Equal(t, 1, s.deletes)
				if fault == "revoke lost" {
					require.Equal(t, 1, s.revokes)
				} else {
					require.Zero(t, s.revokes)
				}
			}
			require.Equal(t, g.ID(), string(s.rows[pendingKey].Value))
		})
	}
}

func TestRegistrationCluster(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"grant zero", "claim cluster", "claim lost", "renew cluster", "renew id", "read cluster", "read zero"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			c, s := registryClient(t)
			g := admission.New()
			r := &gateRegistrar{client: c, gate: g}
			s.fault, s.wrongID = fault, fault == "renew id"
			app := registrationApp(t, g, r, func(context.Context) bool { return true })
			done := make(chan error, 1)
			go func() { done <- app.Run() }()
			select {
			case err := <-done:
				require.Error(t, err)
				require.Error(t, g.Err())
			case <-time.After(2 * time.Second):
				t.Fatal("invalid registration did not stop Kratos")
			}
			if fault == "grant zero" {
				require.Zero(t, s.claims)
			} else {
				require.Equal(t, 1, s.claims)
				require.Len(t, s.rows, 3)
			}
			if s.renewals > 0 {
				require.ErrorIs(t, g.Err(), errRegistrationLost)
				require.False(t, r.valid(t.Context(), gateInstance(g.ID(), "gate-a")))
			}
			require.Zero(t, s.deletes)
			require.Zero(t, s.revokes)
		})
	}
}

func TestDeregisterRequiresOriginalTarget(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"client", "endpoint", "instance"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			r, si, original := registeredGate(t)
			other, _, second := registeredGate(t)
			require.Equal(t, r.lease, other.lease)
			switch change {
			case "client":
				r.client = other.client
			case "endpoint":
				r.client.SetEndpoints("127.0.0.2:0")
			case "instance":
				si.Metadata["node"] = "gate-b"
			}
			require.ErrorIs(t, r.Deregister(t.Context(), si), errRegistrationLost)
			for _, s := range []*testRegistry{original, second} {
				require.Zero(t, s.checks)
				require.Zero(t, s.deletes)
				require.Zero(t, s.revokes)
				require.Len(t, s.rows, 3)
				require.Len(t, s.leases, 1)
			}
		})
	}
}

func TestFailedClaimRetiresOnlyUnusedLease(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"ok", "revoke lost", "ttl cluster"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			owner, _, s := registeredGate(t)
			s.fault = failure
			g := admission.New()
			r := &gateRegistrar{client: owner.client, gate: g}
			app := registrationApp(t, g, r, func(context.Context) bool { return true })
			err := app.Run()
			require.ErrorContains(t, err, "occupied")
			require.ErrorContains(t, g.Err(), "occupied")
			si := gateInstance(g.ID(), "gate-a")
			if failure == "ok" {
				require.NoError(t, r.Deregister(t.Context(), si))
			} else {
				cleanupErr := r.Deregister(t.Context(), si)
				require.Error(t, cleanupErr)
				require.ErrorIs(t, err, cleanupErr)
			}
			require.Equal(t, 1, s.checks)
			require.Zero(t, s.deletes)
			if failure == "ttl cluster" {
				require.Zero(t, s.revokes)
			} else {
				require.Equal(t, 1, s.revokes)
			}
			require.Len(t, s.rows, 3)
			require.Contains(t, s.leases, int64(owner.lease))
		})
	}
}

func TestRegistrationRenewsUntilDrained(t *testing.T) {
	t.Parallel()
	c, s := registryClient(t)
	g := admission.New()
	g.Report(admission.Player, true)
	g.Report(admission.Room, true)
	app := registrationApp(t, g, &gateRegistrar{client: c, gate: g}, func(context.Context) bool { return true })
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	require.Eventually(t, g.Enter, 2*time.Second, time.Millisecond)
	stopped := make(chan error, 1)
	go func() { stopped <- app.Stop() }()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return g.Status().State == "draining" && s.renewals >= 2 && s.deletes == 0 && s.revokes == 0
	}, 3*time.Second, time.Millisecond)
	g.Leave()
	select {
	case err := <-done:
		require.NoError(t, err)
		require.NoError(t, <-stopped)
	case <-time.After(2 * time.Second):
		t.Fatal("drained gateway did not exit")
	}
	require.Equal(t, 1, s.deletes)
	require.Equal(t, 1, s.revokes)
	require.Equal(t, 2, s.checks)
}

type stoppingListener struct {
	transportStub
	failure error
}

func (s stoppingListener) Stop(ctx context.Context) error {
	return errors.Join(s.transportStub.Stop(ctx), s.failure)
}

func TestKratosPeerCancellation(t *testing.T) {
	t.Parallel()
	failure := errors.New("listener close failed")
	for _, cause := range []error{nil, failure} {
		g := admission.New()
		rr := &registrations{called: make(chan *registry.ServiceInstance, 1)}
		reg := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		stub := transportStub{started: make(chan struct{}), proceed: make(chan struct{}), stopped: make(chan struct{})}
		close(stub.proceed)
		peer := stoppingListener{stub, fmt.Errorf("transport stop: %w", errors.Join(context.Canceled, cause))}
		app := kratos.New(kratos.ID(g.ID()), kratos.Server(reg.Listener(peer), reg),
			kratos.BeforeStop(g.BeforeStop), kratos.AfterStop(g.AfterStop))
		done := make(chan error, 1)
		go func() { done <- app.Run() }()
		select {
		case <-rr.called:
			require.NoError(t, app.Stop())
		case <-time.After(2 * time.Second):
			t.Fatal("registration did not start")
		}
		select {
		case err := <-done:
			require.ErrorIs(t, err, cause)
			require.ErrorIs(t, g.Err(), cause)
			require.Equal(t, int32(1), rr.deleted.Load())
		case <-time.After(2 * time.Second):
			t.Fatal("cancellation blocked Kratos")
		}
	}
}

func TestPreDrainFailure(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"stop", "ownership loss"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			checkPreDrainFailure(t, action)
		})
	}
}

func checkPreDrainFailure(t *testing.T, action string) {
	t.Helper()
	c, s := registryClient(t)
	g := admission.New()
	g.Report(admission.Player, true)
	g.Report(admission.Room, true)
	app := registrationApp(t, g, &gateRegistrar{client: c, gate: g}, func(context.Context) bool { return true })
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	require.Eventually(t, g.Enter, 2*time.Second, time.Millisecond)
	_, err := g.Drain(g.ID())
	require.NoError(t, err)
	if action == "timeout" {
		require.Eventually(t, func() bool { return errors.Is(g.Err(), context.DeadlineExceeded) }, 33*time.Second, 50*time.Millisecond)
		g.Leave()
	} else {
		g.Abandon(1)
		require.ErrorContains(t, g.Err(), "lost pending replies")
	}
	first := g.Err()
	s.mu.Lock()
	start := s.renewals
	s.mu.Unlock()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.renewals > start
	}, 2*time.Second, time.Millisecond)
	require.Empty(t, done)
	require.Equal(t, "failed", g.Status().State)
	require.False(t, g.Enter())
	if action != "ownership loss" {
		require.ErrorIs(t, app.Stop(), first)
	} else {
		s.mu.Lock()
		delete(s.rows, slotKey)
		s.mu.Unlock()
	}
	select {
	case err := <-done:
		require.ErrorIs(t, err, first)
		if action == "ownership loss" {
			require.ErrorIs(t, err, errRegistrationLost)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("registration did not exit")
	}
	require.Zero(t, s.deletes)
	require.Zero(t, s.revokes)
	require.Equal(t, g.ID(), string(s.rows[pendingKey].Value))
}
