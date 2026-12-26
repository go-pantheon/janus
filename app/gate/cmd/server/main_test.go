package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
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
