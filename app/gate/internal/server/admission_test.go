package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	push "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func active() *admission.Gate {
	g := admission.New()
	for _, k := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.Report(k, true)
	}
	return g
}

func TestBusinessFilters(t *testing.T) {
	t.Parallel()
	g := active()
	var calls atomic.Int32
	enter := make(chan struct{})
	release := make(chan struct{})
	h := httpFilter(g)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
		close(enter)
		<-release
	}))
	call := func() int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", nil))
		return w.Code
	}
	rpc := func() error {
		_, err := unary(g)(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: push.PushService_Push_FullMethodName}, func(context.Context, any) (any, error) { calls.Add(1); return nil, nil })
		return err
	}
	require.NoError(t, rpc())
	done := make(chan int, 1)
	go func() { done <- call() }()
	<-enter
	st, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, 1, st.Inflight)
	require.Equal(t, http.StatusServiceUnavailable, call())
	require.Equal(t, codes.Unavailable, status.Code(rpc()))
	close(release)
	require.Equal(t, http.StatusOK, <-done)
	require.Equal(t, int32(2), calls.Load())
	require.Equal(t, "drained", g.Status().State)
}

type transportStub struct {
	started chan struct{}
	proceed chan struct{}
	stopped chan struct{}
	err     error
}

func (s transportStub) Start(context.Context) error    { close(s.started); <-s.proceed; return s.err }
func (s transportStub) Stop(context.Context) error     { close(s.stopped); return nil }
func (s transportStub) StopTriggered() <-chan struct{} { return s.stopped }
func (s transportStub) Endpoint() (*url.URL, error)    { return url.Parse("tcp://127.0.0.1:7001") }

type registrations struct {
	called  chan *registry.ServiceInstance
	deleted atomic.Int32
}

func (r *registrations) Register(_ context.Context, si *registry.ServiceInstance) error {
	r.called <- si
	return nil
}
func (r *registrations) Deregister(context.Context, *registry.ServiceInstance) error {
	r.deleted.Add(1)
	return nil
}

func TestRegistrationWaitsForRealStart(t *testing.T) {
	t.Parallel()
	for _, failure := range []bool{true, false} {
		g := admission.New()
		g.Report(admission.Player, true)
		g.Report(admission.Room, true)
		stub := transportStub{started: make(chan struct{}), proceed: make(chan struct{}), stopped: make(chan struct{})}
		if failure {
			stub.err = errors.New("bind failure")
		}
		r := &registrations{called: make(chan *registry.ServiceInstance, 1)}
		reg := newRegistration(g, r, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
		server := reg.Listener(stub)
		app := kratos.New(kratos.Name("janus.gate.interface"), kratos.ID(g.ID()), kratos.Server(server, reg), kratos.BeforeStop(g.BeforeStop))
		done := make(chan error, 1)
		go func() { done <- app.Run() }()
		<-stub.started
		require.Empty(t, r.called)
		require.False(t, g.Ready())
		close(stub.proceed)
		if failure {
			select {
			case err := <-done:
				require.Error(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("startup not canceled")
			}
			require.Empty(t, r.called)
			continue
		}
		select {
		case si := <-r.called:
			require.Equal(t, g.ID(), si.ID)
			require.Equal(t, []string{"tcp://127.0.0.1:7001"}, si.Endpoints)
		case <-time.After(2 * time.Second):
			t.Fatal("registration not reached")
		}
		require.Eventually(t, g.Ready, time.Second, time.Millisecond)
		require.NoError(t, app.Stop())
		require.NoError(t, <-done)
		require.Equal(t, int32(1), r.deleted.Load())
		require.Equal(t, "drained", g.Status().State)
	}
}
