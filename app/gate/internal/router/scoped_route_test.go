package router

import (
	"context"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	"github.com/stretchr/testify/require"
)

type memRouteEntry struct {
	addr     string
	ttl      time.Duration
	renewals int
}

type memRouteStore struct {
	mu      sync.Mutex
	entries map[string]*memRouteEntry
}

func newMemRouteStore() *memRouteStore {
	return &memRouteStore{entries: make(map[string]*memRouteEntry)}
}

var _ routetable.Data = (*memRouteStore)(nil)

func (s *memRouteStore) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return "", xerrors.ErrRouteTableNotFound
	}
	return e.addr, nil
}

func (s *memRouteStore) GetEx(_ context.Context, key string, ttl time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return "", xerrors.ErrRouteTableNotFound
	}
	e.ttl = ttl
	return e.addr, nil
}

func (s *memRouteStore) BatchGet(_ context.Context, keys []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(keys))
	for i, k := range keys {
		if e, ok := s.entries[k]; ok {
			out[i] = e.addr
		}
	}
	return out, nil
}

func (s *memRouteStore) Set(_ context.Context, key, addr string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = &memRouteEntry{addr: addr, ttl: ttl}
	return nil
}

func (s *memRouteStore) SetNxOrGet(_ context.Context, key, addr string, ttl time.Duration) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok {
		return false, e.addr, nil
	}
	s.entries[key] = &memRouteEntry{addr: addr, ttl: ttl}
	return true, addr, nil
}

func (s *memRouteStore) GetSet(_ context.Context, key, addr string, ttl time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var old string
	if e, ok := s.entries[key]; ok {
		old = e.addr
	}
	s.entries[key] = &memRouteEntry{addr: addr, ttl: ttl}
	return old, nil
}

func (s *memRouteStore) Expire(_ context.Context, key string, expiration time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return xerrors.ErrRouteTableNotFound
	}
	e.ttl = expiration
	return nil
}

func (s *memRouteStore) ExpireIfSame(_ context.Context, key, value string, expiration time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return xerrors.ErrRouteTableNotFound
	}
	if e.addr != value {
		return xerrors.ErrRouteTableValueNotSame
	}
	e.ttl = expiration
	e.renewals++
	return nil
}

func (s *memRouteStore) Del(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
	return nil
}

func (s *memRouteStore) DelIfSame(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.entries[key]; ok && e.addr == value {
		delete(s.entries, key)
	}
	return nil
}

func TestScopedNamespaceAndNewScopedRouteTable(t *testing.T) {
	t.Parallel()

	store := newMemRouteStore()
	ctx := t.Context()

	// Single-server mode preserves legacy key even when SID is 7.
	single1, err := NewScopedRouteTable(store, "janus.gate.interface", false, 1, 2*time.Second)
	require.NoError(t, err)
	single7, err := NewScopedRouteTable(store, "janus.gate.interface", false, 7, 2*time.Second)
	require.NoError(t, err)
	singleZero, err := NewScopedRouteTable(store, "janus.gate.interface", false, 0, 2*time.Second)
	require.NoError(t, err)

	require.Equal(t, "r_janus.gate.interface_{blue}_{42}", single1.BuildKey("blue", 42))
	require.Equal(t, "r_janus.gate.interface_{blue}_{42}", single7.BuildKey("blue", 42))
	require.Equal(t, "r_janus.gate.interface_{blue}_{42}", singleZero.BuildKey("blue", 42))

	// Explicit multi-SID mode isolates SID 1 and SID 7 on the same shared store.
	multi1, err := NewScopedRouteTable(store, "janus.gate.interface", true, 1, 2*time.Second)
	require.NoError(t, err)
	multi1.PublicationEndpoint = "127.0.0.1:19101"

	multi7, err := NewScopedRouteTable(store, "janus.gate.interface", true, 7, 2*time.Second)
	require.NoError(t, err)
	multi7.PublicationEndpoint = "127.0.0.1:19107"

	require.Equal(t, "r_janus.gate.interface.sid.1_{blue}_{42}", multi1.BuildKey("blue", 42))
	require.Equal(t, "r_janus.gate.interface.sid.7_{blue}_{42}", multi7.BuildKey("blue", 42))

	require.NoError(t, AddRouteTable(ctx, multi1, "blue", 42))
	require.NoError(t, AddRouteTable(ctx, multi7, "blue", 42))
	require.NoError(t, RenewRouteTable(ctx, multi1, "blue", 42))
	require.NoError(t, RenewRouteTable(ctx, multi7, "blue", 42))

	ep1, err := multi1.Get(ctx, "blue", 42)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:19101", ep1)

	ep7, err := multi7.Get(ctx, "blue", 42)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:19107", ep7)

	batch1, err := multi1.BatchGet(ctx, "blue", []int64{42, 99})
	require.NoError(t, err)
	require.Equal(t, []string{"127.0.0.1:19101", ""}, batch1)

	batch7, err := multi7.BatchGet(ctx, "blue", []int64{42, 99})
	require.NoError(t, err)
	require.Equal(t, []string{"127.0.0.1:19107", ""}, batch7)

	// Single-server key was never written by multi-SID publication.
	_, err = single1.Get(ctx, "blue", 42)
	require.ErrorIs(t, err, xerrors.ErrRouteTableNotFound)

	// Renewals happened independently on each scoped key.
	require.Equal(t, 1, store.entries[multi1.BuildKey("blue", 42)].renewals)
	require.Equal(t, 1, store.entries[multi7.BuildKey("blue", 42)].renewals)
}

func TestNewScopedRouteTableRejectsInvalidInputs(t *testing.T) {
	t.Parallel()

	store := newMemRouteStore()

	_, err := NewScopedRouteTable(nil, "janus.gate.interface", false, 1, time.Second)
	require.Error(t, err)

	for _, badSvc := range []string{
		"", " ", " janus.gate.interface", "janus.gate.interface ",
		"janus_gate", "janus.gate.{a}", ".janus", "janus.", "janus..gate",
		"janus.gate.interface.sid.1", "janus.gate.interface.sid",
	} {
		_, err := NewScopedRouteTable(store, badSvc, false, 1, time.Second)
		require.Error(t, err, "service=%q", badSvc)
		_, err = NewScopedRouteTable(store, badSvc, true, 1, time.Second)
		require.Error(t, err, "multi service=%q", badSvc)
	}

	_, err = NewScopedRouteTable(store, "janus.gate.interface", true, 0, time.Second)
	require.Error(t, err)
	_, err = NewScopedRouteTable(store, "janus.gate.interface", true, -1, time.Second)
	require.Error(t, err)
	_, err = NewScopedRouteTable(store, "janus.gate.interface", false, -1, time.Second)
	require.Error(t, err)
	_, err = NewScopedRouteTable(store, "janus.gate.interface", false, 1, -time.Millisecond)
	require.ErrorIs(t, err, errRouteTTL)

	require.Error(t, AddRouteTable(t.Context(), nil, "blue", 1))
	require.Error(t, AddRouteTable(t.Context(), &RouteTable{}, "blue", 1))
	require.Error(t, RenewRouteTable(t.Context(), nil, "blue", 1))
	require.Error(t, RenewRouteTable(t.Context(), &RouteTable{}, "blue", 1))
}

//nolint:paralleltest // mutates global profile endpoint and process env
func TestPublicationEndpointFallbackAndEnvConstruction(t *testing.T) {
	prevSvc := profile.ServiceName()
	prevProf := profile.Profile()
	prevColor := profile.Color()
	prevZone := profile.Zone()
	prevVer := profile.Version()
	prevNode := profile.NodeName()
	prevEP := profile.GRPCEndpoint()
	t.Cleanup(func() {
		profile.Init(prevSvc, prevProf, prevColor, prevZone, prevVer, prevNode)
		if prevEP == "" {
			profile.SetGRPCEndpoint(&url.URL{})
		} else {
			profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: prevEP})
		}
	})

	store := newMemRouteStore()
	rt, err := NewScopedRouteTable(store, "janus.gate.interface", true, 7, 2*time.Second)
	require.NoError(t, err)

	// Empty PublicationEndpoint dynamically resolves profile.GRPCEndpoint() set after construction.
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:9107"})
	require.NoError(t, AddRouteTable(t.Context(), rt, "blue", 77))
	got, err := rt.Get(t.Context(), "blue", 77)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:9107", got)
	require.NoError(t, RenewRouteTable(t.Context(), rt, "blue", 77))

	// Explicit PublicationEndpoint overrides global profile.GRPCEndpoint() without mutating it.
	rt.PublicationEndpoint = "127.0.0.1:19107"
	require.NoError(t, AddRouteTable(t.Context(), rt, "blue", 78))
	got, err = rt.Get(t.Context(), "blue", 78)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:19107", got)
	require.NoError(t, RenewRouteTable(t.Context(), rt, "blue", 78))
	require.Equal(t, "127.0.0.1:9107", profile.GRPCEndpoint())

	// Formal env-driven construction.
	profile.Init("janus.gate.interface", "DEV", "blue", 1, "v0.0.1", "gate-a")
	client := new(routeRecorder)
	d := &data.Data{Rdb: client, GatewayRouteTableAliveDuration: 2 * time.Second}

	t.Setenv(multiSIDEnv, "1")
	require.NoError(t, os.Unsetenv(multiSIDEnv))
	t.Setenv(serverIDEnv, "7")

	// Single-server mode with SID=7 preserves legacy key.
	singleFromEnv, err := NewRouteTableFromEnv(d, "janus.gate.interface")
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface_{blue}_{42}", singleFromEnv.BuildKey("blue", 42))
	singleWired, err := NewRouteTable(d)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface_{blue}_{42}", singleWired.BuildKey("blue", 42))

	// Explicit multi-SID mode with SID=7 scopes key to .sid.7.
	t.Setenv(multiSIDEnv, "1")
	multiFromEnv, err := NewRouteTableFromEnv(d, "janus.gate.interface")
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface.sid.7_{blue}_{42}", multiFromEnv.BuildKey("blue", 42))
	multiWired, err := NewRouteTable(d)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface.sid.7_{blue}_{42}", multiWired.BuildKey("blue", 42))

	// Explicit multi-SID mode with unset PANTHEON_SID defaults to SID 1.
	require.NoError(t, os.Unsetenv(serverIDEnv))
	multiDefault1, err := NewRouteTable(d)
	require.NoError(t, err)
	require.Equal(t, "r_janus.gate.interface.sid.1_{blue}_{42}", multiDefault1.BuildKey("blue", 42))

	// Counterexamples: nil data/client and invalid env return errors directly (no fallback).
	_, err = NewRouteTable(nil)
	require.Error(t, err)
	_, err = NewRouteTable(&data.Data{})
	require.Error(t, err)

	const badSentinel = "SECRET_ENV_VALUE_74"
	t.Setenv(multiSIDEnv, badSentinel)
	_, err = NewRouteTableFromEnv(d, "janus.gate.interface")
	require.Error(t, err)
	require.NotContains(t, err.Error(), badSentinel)
	_, err = NewRouteTable(d)
	require.Error(t, err)
	require.NotContains(t, err.Error(), badSentinel)
	require.Zero(t, client.calls)

	t.Setenv(multiSIDEnv, "1")
	t.Setenv(serverIDEnv, "07")
	_, err = NewRouteTableFromEnv(d, "janus.gate.interface")
	require.Error(t, err)
	_, err = NewRouteTable(d)
	require.Error(t, err)

	// Empty profile service name is rejected in both multi-SID and single-server modes.
	t.Setenv(serverIDEnv, "7")
	profile.Init("", "DEV", "blue", 1, "v0.0.1", "gate-a")
	_, err = NewRouteTable(d)
	require.Error(t, err)

	require.NoError(t, os.Unsetenv(multiSIDEnv))
	_, err = NewRouteTable(d)
	require.Error(t, err)
}
