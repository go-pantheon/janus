package router

import (
	"context"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type routeRecorder struct {
	redis.UniversalClient
	calls int
	reply int64
	err   error
}

func (r *routeRecorder) Process(_ context.Context, cmd redis.Cmder) error {
	r.calls++
	if r.err != nil {
		return r.err
	}
	cmd.(data.RouteWrite).Cmder.(*redis.IntCmd).SetVal(r.reply)
	return nil
}

func TestRouteRenewalOutcomes(t *testing.T) {
	t.Parallel()
	client := new(routeRecorder)
	rt, err := NewRouteTableFromEnv(&data.Data{Rdb: client, GatewayRouteTableAliveDuration: time.Millisecond}, "janus.gate.interface")
	require.NoError(t, err)
	renew := func() error { return rt.RenewSelf(t.Context(), "blue", 17, "gate-a") }
	client.reply = 1
	require.NoError(t, renew())
	client.reply = 0
	require.ErrorIs(t, renew(), xerrors.ErrRouteTableNotFound)
	client.reply = -1
	require.ErrorIs(t, renew(), xerrors.ErrRouteTableValueNotSame)
	client.reply = 2
	err = renew()
	require.Error(t, err)
	require.NotErrorIs(t, err, xerrors.ErrRouteTableNotFound)
	client.err = context.Canceled
	require.ErrorIs(t, renew(), context.Canceled)
	require.Equal(t, 5, client.calls)
}

func TestRouteRejectsZeroMillisecondExpiry(t *testing.T) {
	t.Parallel()
	client := new(routeRecorder)
	rt, err := NewRouteTableFromEnv(&data.Data{Rdb: client, GatewayRouteTableAliveDuration: time.Microsecond}, "janus.gate.interface")
	require.NoError(t, err)
	require.ErrorIs(t, rt.Set(t.Context(), "blue", 17, "gate-a"), errRouteTTL)
	require.ErrorIs(t, rt.RenewSelf(t.Context(), "blue", 17, "gate-a"), errRouteTTL)
	require.Zero(t, client.calls)
}
