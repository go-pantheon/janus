//go:build janus_loopback

package server

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/stretchr/testify/require"
)

func TestOccupiedListenerNeverRegisters(t *testing.T) {
	t.Parallel()
	reserved, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reserved.Close()) })
	srv, err := tcp.NewServer(reserved.Addr().String(), new(service.Service))
	require.NoError(t, err)
	g := admission.New()
	rr := &registrations{called: make(chan *registry.ServiceInstance, 1)}
	r := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool { return true })
	app := kratos.New(kratos.ID(g.ID()), kratos.Server(r.Listener(srv), r))
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("listener conflict did not stop application")
	}
	require.Empty(t, rr.called)
	require.Equal(t, "failed", g.Status().State)
}

func TestPreDrainTimeout(t *testing.T) {
	t.Parallel()
	checkPreDrainFailure(t, "timeout")
}
