// Package admission owns one gateway generation's readiness and drain boundary.
package admission

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"time"
)

type Check int

const (
	Registration Check = iota
	Player
	Room
	Publication
	checks
	// Sweeps start once a second and each has a one-second deadline.
	Freshness  = 3 * time.Second
	drainLimit = 30 * time.Second
)

var ErrClosed = errors.New("gateway not accepting")

type Status struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Inflight    int    `json:"inflight"`
	Connections int    `json:"connections"`
}

type Gate struct {
	mu        sync.Mutex
	status    Status
	until     [checks]time.Time
	deadline  time.Time
	done      chan struct{}
	timer     *time.Timer
	err       error
	holdDrain bool
	stop      sync.Once
}

func New() *Gate {
	return &Gate{status: Status{ID: rand.Text(), State: "starting"}, done: make(chan struct{})}
}

func (g *Gate) ID() string { return g.status.ID }

func (g *Gate) Report(check Check, ok bool) {
	var until time.Time
	if ok {
		until = time.Now().Add(Freshness)
	}
	g.ReportUntil(check, until, nil)
}

// Publish the immutable boot snapshot and its deadline under the same
// lock as handshake and binding commits. The callback must not reenter Gate.
func (g *Gate) ReportUntil(check Check, until time.Time, publish func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if publish != nil {
		publish()
	}
	if !g.deadline.IsZero() || g.err != nil {
		return
	}
	g.until[check] = until
	if until.IsZero() || check == Registration {
		g.status.State = "unavailable"
	}
	g.refresh()
}

// Under mu. No refresh can reopen a draining or failed generation.
func (g *Gate) refresh() {
	if g.err != nil || g.status.State == "drained" {
		return
	}
	now := time.Now()
	if !g.deadline.IsZero() {
		if !now.Before(g.deadline) {
			g.failDrain(context.DeadlineExceeded)
		} else if g.status.Inflight == 0 && g.status.Connections == 0 {
			g.status.State = "drained"
			g.timer.Stop()
			close(g.done)
		}
		return
	}
	if !g.fresh(now, false) {
		if g.status.State == "ready" {
			g.status.State = "unavailable"
		}
		return
	}
	g.status.State = "ready"
}

func (g *Gate) Status() Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refresh()
	return g.status
}

func (g *Gate) Ready() bool { return g.Status().State == "ready" }

// Serving permits dispatch on an existing binding. Handshakes, new bindings
// and operator calls still need Ready, including publication health.
func (g *Gate) Serving() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.serving()
}

func (g *Gate) serving() bool {
	g.refresh()
	if !g.deadline.IsZero() || g.err != nil {
		return false
	}
	return g.fresh(time.Now(), true)
}

func (g *Gate) fresh(now time.Time, bound bool) bool {
	for k, until := range g.until {
		if bound && Check(k) == Publication {
			continue
		}
		if !now.Before(until) {
			return false
		}
	}
	return true
}

func (g *Gate) EnterBound() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.serving() {
		return false
	}
	g.status.Inflight++
	return true
}

func (g *Gate) Readyz(w http.ResponseWriter, _ *http.Request) {
	if !g.Ready() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Commit serializes local session/binding publication with Drain. Never do I/O here.
func (g *Gate) Commit(publish func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refresh()
	if g.status.State != "ready" {
		return ErrClosed
	}
	return publish()
}

// The worker context spans the handshake write and final tunnel shutdown.
// Failed handshakes skip OnDisconnect but still cancel this context.
func (g *Gate) Connection(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	return g.Commit(func() error {
		g.status.Connections++
		context.AfterFunc(ctx, func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.status.Connections--
			g.refresh()
		})
		return nil
	}) == nil
}

func (g *Gate) Enter() bool {
	return g.Commit(func() error { g.status.Inflight++; return nil }) == nil
}

func (g *Gate) Leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status.Inflight--
	g.refresh()
}

func (g *Gate) Drain(id string) (Status, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if id != g.ID() {
		return Status{}, errors.New("gateway generation mismatch")
	}
	if g.deadline.IsZero() && g.err == nil {
		g.deadline = time.Now().Add(drainLimit)
		g.status.State = "draining"
		g.timer = time.AfterFunc(drainLimit, func() { g.Status() })
	}
	g.refresh()
	return g.status, nil
}

func (g *Gate) BeforeStop(ctx context.Context) error {
	// A second Kratos Stop receives the already canceled app context.
	g.stop.Do(func() {
		if _, err := g.Drain(g.ID()); err != nil {
			g.Fail(err)
			return
		}
		select {
		case <-g.done:
		case <-ctx.Done():
			g.Fail(ctx.Err())
		}
	})
	return g.Err()
}

// Kratos drops a server error if any of its causes is context.Canceled.
func (g *Gate) AfterStop(context.Context) error { return g.Err() }

// A failed pre-drain keeps the control socket and registration monitor
// alive. A subsequent fatal error must still terminate this generation.
func (g *Gate) failDrain(err error) {
	if g.err == nil {
		g.fail(err)
		g.holdDrain = true
	}
}

func (g *Gate) MonitorError() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.holdDrain {
		return nil
	}
	return g.err
}

func (g *Gate) fail(err error) {
	if g.err != nil || err == nil {
		return
	}
	g.err = err
	if g.timer != nil {
		g.timer.Stop()
	}
	if g.status.State != "drained" {
		close(g.done)
	}
	g.status.State = "failed"
}

func (g *Gate) Fail(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil && g.holdDrain {
		g.holdDrain = false
		g.err = errors.Join(g.err, err)
		return
	}
	g.fail(err)
}

// RecordExit preserves the first failure and independent cleanup failures.
func (g *Gate) RecordExit(err error) {
	if err == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.holdDrain = false
	if g.err == nil {
		g.fail(err)
	} else if !errors.Is(g.err, err) {
		g.err = errors.Join(g.err, err)
	}
}

func (g *Gate) Err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// Abandon distinguishes a disconnected client from a completed response.
func (g *Gate) Abandon(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status.Inflight -= n
	if !g.deadline.IsZero() {
		g.failDrain(errors.New("gateway lost pending replies during drain"))
	}
}
