package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type routeFault struct {
	routetable.RouteTable
	err            error
	sets, renewals int
	during         func()
}

func (r *routeFault) TTL() time.Duration { return time.Minute }
func (r *routeFault) Set(ctx context.Context, _ string, _ int64, _ string) error {
	r.sets++
	return r.result(ctx)
}
func (r *routeFault) RenewSelf(ctx context.Context, _ string, _ int64, _ string) error {
	r.renewals++
	return r.result(ctx)
}
func (r *routeFault) result(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("unbounded route write")
	}
	if r.during != nil {
		r.during()
	}
	return r.err
}
func (r *routeFault) service() *Service {
	return NewTCPService(slog.Default(), &conf.Label{}, &router.RouteTable{RouteTable: r}, nil, nil)
}
func TestPublicationRenewal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		keep bool
	}{
		{nil, true}, {syscall.ECONNRESET, true}, {io.EOF, true}, {context.DeadlineExceeded, true},
		{xerrors.ErrRouteTableNotFound, true}, {xerrors.ErrRouteTableValueNotSame, false},
		{errors.New("configuration"), false}, {redis.Nil, false}, {context.Canceled, false},
	} {
		r := &routeFault{err: tc.err}
		s := r.service()
		ss := connectedRoute(t, s, 42)
		ss.UpdateNextRenewTime(time.Now().Add(-time.Second))
		err := s.Tick(t.Context(), ss)
		if tc.keep {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, tc.err)
		}
		require.Equal(t, 1, r.renewals)
		require.Zero(t, r.sets)
	}
}

func TestPublicationRegistration(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &routeFault{err: io.EOF}
	s := r.service()
	first := connectedRoute(t, s, 7)
	require.NoError(t, s.RegisterPublication(ctx, first))
	require.Equal(t, 1, r.sets)
	next := connectedRoute(t, s, 7)
	require.Error(t, s.RegisterPublication(ctx, first))
	require.Equal(t, 1, r.sets)
	r.err = xerrors.ErrRouteTableNotFound
	require.ErrorIs(t, s.RegisterPublication(ctx, next), r.err)
	r.err = syscall.ECONNRESET
	r.during = func() { connectedRoute(t, s, 7) }
	require.Error(t, s.RegisterPublication(ctx, next))
	last := connectedRoute(t, s, 7)
	r.during = cancel
	require.ErrorIs(t, s.RegisterPublication(ctx, last), context.Canceled)
}

type sharedRouteStore struct {
	mu      sync.Mutex
	entries map[string]string
	renews  map[string]int
}

func newSharedRouteStore() *sharedRouteStore {
	return &sharedRouteStore{
		entries: make(map[string]string),
		renews:  make(map[string]int),
	}
}

var _ routetable.Data = (*sharedRouteStore)(nil)

func (s *sharedRouteStore) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.entries[key]
	if !ok {
		return "", xerrors.ErrRouteTableNotFound
	}
	return v, nil
}

func (s *sharedRouteStore) GetEx(ctx context.Context, key string, _ time.Duration) (string, error) {
	return s.Get(ctx, key)
}

func (s *sharedRouteStore) BatchGet(_ context.Context, keys []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = s.entries[k]
	}
	return out, nil
}

func (s *sharedRouteStore) Set(_ context.Context, key, addr string, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = addr
	return nil
}

func (s *sharedRouteStore) SetNxOrGet(_ context.Context, key, addr string, _ time.Duration) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.entries[key]; ok {
		return false, v, nil
	}
	s.entries[key] = addr
	return true, addr, nil
}

func (s *sharedRouteStore) GetSet(_ context.Context, key, addr string, _ time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.entries[key]
	s.entries[key] = addr
	return old, nil
}

func (s *sharedRouteStore) Expire(_ context.Context, key string, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[key]; !ok {
		return xerrors.ErrRouteTableNotFound
	}
	return nil
}

func (s *sharedRouteStore) ExpireIfSame(_ context.Context, key, value string, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.entries[key]
	if !ok {
		return xerrors.ErrRouteTableNotFound
	}
	if cur != value {
		return xerrors.ErrRouteTableValueNotSame
	}
	s.renews[key]++
	return nil
}

func (s *sharedRouteStore) Del(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
	return nil
}

func (s *sharedRouteStore) DelIfSame(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[key] == value {
		delete(s.entries, key)
	}
	return nil
}

func TestScopedMultiSIDDualOnlinePublicationAndRenewal(t *testing.T) {
	t.Parallel()

	store := newSharedRouteStore()
	rt1, err := router.NewScopedRouteTable(store, "janus.gate.interface", true, 1, 2*time.Second)
	require.NoError(t, err)
	rt1.PublicationEndpoint = "127.0.0.1:19101"

	rt7, err := router.NewScopedRouteTable(store, "janus.gate.interface", true, 7, 2*time.Second)
	require.NoError(t, err)
	rt7.PublicationEndpoint = "127.0.0.1:19107"

	svc1, err := NewGatewayServiceForDomain(slog.New(slog.DiscardHandler), &conf.Label{Color: "blue", Zone: 1}, rt1, nil, nil, nil, 1, "blue", 1)
	require.NoError(t, err)
	svc7, err := NewGatewayServiceForDomain(slog.New(slog.DiscardHandler), &conf.Label{Color: "blue", Zone: 1}, rt7, nil, nil, nil, 7, "blue", 1)
	require.NoError(t, err)

	ss1 := connectedRoute(t, svc1, 42)
	ss7 := connectedRoute(t, svc7, 42)

	require.NoError(t, svc1.RegisterPublication(t.Context(), ss1))
	require.NoError(t, svc7.RegisterPublication(t.Context(), ss7))

	// Force renewal on both services sharing the same store and (color, uid).
	ss1.UpdateNextRenewTime(time.Now().Add(-time.Second))
	ss7.UpdateNextRenewTime(time.Now().Add(-time.Second))
	require.NoError(t, svc1.Tick(t.Context(), ss1))
	require.NoError(t, svc7.Tick(t.Context(), ss7))

	ep1, err := rt1.Get(t.Context(), "blue", 42)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:19101", ep1)

	ep7, err := rt7.Get(t.Context(), "blue", 42)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:19107", ep7)

	require.Equal(t, 1, store.renews["r_janus.gate.interface.sid.1_{blue}_{42}"])
	require.Equal(t, 1, store.renews["r_janus.gate.interface.sid.7_{blue}_{42}"])

	// Hijacking SID 1's key rejects SID 1 renewal without affecting SID 7.
	require.NoError(t, store.Set(t.Context(), "r_janus.gate.interface.sid.1_{blue}_{42}", "127.0.0.1:19999", time.Minute))
	ss1.UpdateNextRenewTime(time.Now().Add(-time.Second))
	require.ErrorIs(t, svc1.Tick(t.Context(), ss1), xerrors.ErrRouteTableValueNotSame)

	ss7.UpdateNextRenewTime(time.Now().Add(-time.Second))
	require.NoError(t, svc7.Tick(t.Context(), ss7))
	require.Equal(t, 2, store.renews["r_janus.gate.interface.sid.7_{blue}_{42}"])

	// Counterexample: nil RouteTable fails closed on both registration and Tick.
	nilRTSvc, err := NewGatewayServiceForDomain(slog.New(slog.DiscardHandler), &conf.Label{Color: "blue", Zone: 1}, nil, nil, nil, nil, 1, "blue", 1)
	require.NoError(t, err)
	ssNil := connectedRoute(t, nilRTSvc, 99)
	require.Error(t, nilRTSvc.RegisterPublication(t.Context(), ssNil))
	require.Error(t, nilRTSvc.Tick(t.Context(), ssNil))
}

//nolint:paralleltest // mutates global profile gRPC endpoint
func TestPublicationDynamicProfileEndpointFallback(t *testing.T) {
	prevEP := profile.GRPCEndpoint()
	t.Cleanup(func() {
		if prevEP == "" {
			profile.SetGRPCEndpoint(&url.URL{})
		} else {
			profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: prevEP})
		}
	})

	store := newSharedRouteStore()
	rt, err := router.NewScopedRouteTable(store, "janus.gate.interface", false, 7, 2*time.Second)
	require.NoError(t, err)
	svc, err := NewGatewayServiceForDomain(slog.New(slog.DiscardHandler), &conf.Label{Color: "blue", Zone: 1}, rt, nil, nil, nil, 7, "blue", 1)
	require.NoError(t, err)

	// Set profile endpoint AFTER constructing RouteTable and Service (matches production newApp ordering).
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:9107"})

	ss := connectedRoute(t, svc, 55)
	require.NoError(t, svc.RegisterPublication(t.Context(), ss))
	ss.UpdateNextRenewTime(time.Now().Add(-time.Second))
	require.NoError(t, svc.Tick(t.Context(), ss))

	// Single-server mode with SID 7 keeps legacy key and uses dynamic profile endpoint.
	got, err := rt.Get(t.Context(), "blue", 55)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:9107", got)
	require.Equal(t, 1, store.renews["r_janus.gate.interface_{blue}_{55}"])
}
