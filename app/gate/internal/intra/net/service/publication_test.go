package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"syscall"
	"testing"
	"time"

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
	return NewTCPService(slog.Default(), &conf.Label{}, &router.RouteTable{RouteTable: r}, nil, nil, nil)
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
