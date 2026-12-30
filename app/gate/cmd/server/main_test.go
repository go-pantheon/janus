package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/stretchr/testify/require"
)

type exitingServer struct {
	g           *admission.Gate
	start, stop error
}

func (s exitingServer) Start(context.Context) error { return s.start }
func (s exitingServer) Stop(context.Context) error {
	s.g.RecordExit(s.stop)
	return s.stop
}

func TestRunAppPreservesExitErrors(t *testing.T) {
	t.Parallel()
	framework := errors.New("peer failed")
	retire := errors.New("withdrawal unknown")
	closeErr := errors.New("close failed")
	for _, start := range []error{framework, context.Canceled} {
		g := admission.New()
		s := exitingServer{g: g, start: start, stop: errors.Join(context.Canceled, retire)}
		app := kratos.New(kratos.Server(s), kratos.BeforeStop(g.BeforeStop), kratos.AfterStop(g.AfterStop))
		done := make(chan error, 1)
		go func() { done <- runApp(app, g, func() { g.RecordExit(closeErr) }) }()
		select {
		case err := <-done:
			require.ErrorIs(t, err, retire)
			require.ErrorIs(t, err, closeErr)
			require.ErrorIs(t, err, start)
			require.Equal(t, g.Err(), err)
		case <-time.After(2 * time.Second):
			t.Fatal("gateway did not exit")
		}
	}
}

func TestHealthIdentity(t *testing.T) {
	t.Parallel()
	const pod = "192.0.2.10"
	const business = pod + ":8100"
	const wildcard = "0.0.0.0:8000"
	for _, tc := range []struct{ bind, http, ip string }{
		{wildcard, business, ""}, {wildcard, business, "not-an-ip"}, {wildcard, business, "0.0.0.0"},
		{wildcard, "127.0.0.1:8100", "127.0.0.1"}, {wildcard, "192.0.2.11:8100", pod},
		{wildcard, "0.0.0.0:8100", pod}, {wildcard, pod + ":8101", pod}, {"0.0.0.0:8001", business, pod},
		{"192.0.2.11:8000", business, pod}, {"127.0.0.1:8000", business, pod},
		{wildcard, "[::ffff:192.0.2.10]:8100", "::ffff:192.0.2.10"},
	} {
		_, err := gatewayHealth(tc.bind, tc.http, tc.ip, true)
		require.Error(t, err)
	}
	_, err := gatewayHealth(pod+":8000", business, pod, true)
	require.NoError(t, err)
	_, err = gatewayHealth("127.0.0.1:0", "", "", false)
	require.NoError(t, err)
}

func TestGuildStartupFlag(t *testing.T) {
	t.Setenv(service.GuildEnabledEnv, "invalid")
	_, err := service.GuildEnabled()
	require.Error(t, err)
}

func TestServerIDStartupFlag(t *testing.T) {
	t.Setenv(service.ServerIDEnv, "01")
	_, err := service.ResolveServerIDFromEnv()
	require.Error(t, err)

	t.Setenv(service.ServerIDEnv, "7")
	cfg, err := service.ResolveServerIDFromEnv()
	require.NoError(t, err)
	require.Equal(t, service.ServerIDConfig{ID: 7, Explicit: true}, cfg)
}
