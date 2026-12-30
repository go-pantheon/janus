//go:build janus_redis

package router

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRenewRouteRedis(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("/tmp", "janus-route-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "redis.sock")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, "redis-server", "--port", "0", "--unixsocket", "redis.sock", "--save", "", "--appendonly", "no")
	server.Dir = dir
	require.NoError(t, server.Start())
	defer func() { cancel(); _ = server.Wait() }()
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, MaxRetries: -1, ContextTimeoutEnabled: true})
	defer func() { require.NoError(t, client.Close()) }()
	require.Eventually(t, func() bool { return client.Ping(ctx).Err() == nil }, 3*time.Second, 20*time.Millisecond)

	ttl := 15500 * time.Millisecond
	rt, err := NewRouteTableFromEnv(&data.Data{Rdb: client, GatewayRouteTableAliveDuration: ttl}, "janus.gate.interface")
	require.NoError(t, err)
	key := rt.BuildKey("blue", 17)
	renew := func() error { return rt.RenewSelf(ctx, "blue", 17, "gate-a") }
	require.ErrorIs(t, renew(), xerrors.ErrRouteTableNotFound)
	require.Equal(t, int64(0), client.Exists(ctx, key).Val())
	require.NoError(t, rt.Set(ctx, "blue", 17, "gate-a"))
	require.NoError(t, client.Persist(ctx, key).Err())
	require.NoError(t, renew())
	left, err := client.PTTL(ctx, key).Result()
	require.NoError(t, err)
	require.Positive(t, left)
	require.LessOrEqual(t, left, ttl)
	require.NoError(t, client.Set(ctx, key, "gate-b", time.Minute).Err())
	require.ErrorIs(t, renew(), xerrors.ErrRouteTableValueNotSame)
	require.Equal(t, "gate-b", client.Get(ctx, key).Val())
	require.Greater(t, client.PTTL(ctx, key).Val(), ttl)
	stats, err := client.Info(ctx, "commandstats").Result()
	require.NoError(t, err)
	require.Contains(t, stats, "cmdstat_eval:calls=3,")
	require.Contains(t, stats, "cmdstat_pexpire:calls=1,")
}
