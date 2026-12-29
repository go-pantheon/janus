package admission

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func healthy(g *Gate) {
	for _, kind := range []Check{Registration, Player, Room, Publication} {
		g.Report(kind, true)
	}
}

func TestReadinessRequiresFreshEvidence(t *testing.T) {
	t.Parallel()
	g := New()
	require.NotEqual(t, New().ID(), g.ID())
	probe := func(state string, code int) {
		t.Helper()
		require.Equal(t, state, g.Status().State)
		w := httptest.NewRecorder()
		g.Readyz(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
		require.Equal(t, code, w.Code)
		require.Empty(t, w.Body.String())
	}
	probe("starting", 503)
	g.Report(Registration, true)
	g.Report(Player, true)
	require.False(t, g.Enter())
	g.Report(Room, true)
	probe("unavailable", 503)
	g.Report(Publication, true)
	probe("ready", 200)
	for _, k := range []Check{Registration, Player, Room, Publication} {
		g.Report(k, false)
		probe("unavailable", 503)
		healthy(g)
		probe("ready", 200)
		g.until[k] = time.Now().Add(-time.Second)
		probe("unavailable", 503)
		healthy(g)
	}
}

func TestDrainIsMonotonicAndBounded(t *testing.T) {
	t.Parallel()
	g := New()
	healthy(g)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.True(t, g.Connection(ctx))
	require.True(t, g.Enter())
	_, err := g.Drain("wrong")
	require.Error(t, err)
	require.True(t, g.Ready())
	s, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, Status{ID: g.ID(), State: "draining", Connections: 1, Inflight: 1}, s)
	healthy(g)
	require.False(t, g.Enter())
	require.False(t, g.Connection(ctx))
	require.ErrorIs(t, g.Commit(func() error { t.Error("late publish"); return nil }), ErrClosed)
	g.Leave()
	require.Equal(t, "draining", g.Status().State)
	cancel()
	require.NoError(t, g.BeforeStop(t.Context()))
	s, err = g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, Status{ID: g.ID(), State: "drained"}, s)
}

func TestTimeoutKeepsFirstError(t *testing.T) {
	t.Parallel()
	g := New()
	healthy(g)
	require.True(t, g.Enter())
	_, err := g.Drain(g.ID())
	require.NoError(t, err)
	g.deadline = time.Now().Add(-time.Second)
	g.Leave()
	healthy(g)
	g.Fail(errors.New("second"))
	require.Equal(t, "failed", g.Status().State)
	require.ErrorIs(t, g.Err(), context.DeadlineExceeded)
	require.ErrorIs(t, g.BeforeStop(t.Context()), context.DeadlineExceeded)
}

func TestConcurrentAdmissionAndDrain(t *testing.T) {
	t.Parallel()
	g := New()
	healthy(g)
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if g.Enter() {
				g.Leave()
			}
			healthy(g)
			if _, err := g.Drain(g.ID()); err != nil {
				t.Error(err)
			}
			if g.Ready() {
				t.Error("drain reopened")
			}
		})
	}
	wg.Wait()
	require.Equal(t, Status{ID: g.ID(), State: "drained"}, g.Status())
}

func TestPublicationOutageOnlyAllowsBoundTraffic(t *testing.T) {
	t.Parallel()
	g := New()
	healthy(g)
	g.ReportUntil(Publication, time.Now().Add(-time.Second), nil)
	require.False(t, g.Ready())
	require.False(t, g.Connection(t.Context()))
	require.False(t, g.Enter())
	require.True(t, g.Serving())
	require.True(t, g.EnterBound())
	require.Equal(t, 1, g.Status().Inflight)
	for _, k := range []Check{Registration, Player, Room} {
		g.Report(k, false)
		require.False(t, g.Serving())
		require.False(t, g.EnterBound())
		g.Report(k, true)
	}
	s, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, "draining", s.State)
	healthy(g)
	require.False(t, g.Serving())
	require.False(t, g.EnterBound())
	g.Leave()
	require.Equal(t, "drained", g.Status().State)
}
