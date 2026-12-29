package data

import (
	"context"
	"errors"
	"fmt"

	"github.com/redis/go-redis/v9"
)

// RouteWrite keeps go-redis's reply decoder but forbids replay after a lost reply.
type RouteWrite struct{ redis.Cmder }

func (RouteWrite) NoRetry() bool { return true }

func newClusterNode(opt *redis.Options) *redis.Client {
	node := redis.NewClient(opt)
	node.AddHook(routeNodeHook{})
	return node
}

// In v9.24.1 the cluster loop retries READONLY and a closed pool even
// for NoRetry commands. Keep MOVED/ASK and unrelated commands unchanged.
type routeNodeHook struct{}

func (routeNodeHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (routeNodeHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		return routeNodeError(cmd, next(ctx, cmd))
	}
}

func (routeNodeHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		// ASK sends ASKING and the original command in a single pipeline.
		if len(cmds) == 2 && cmds[0].Name() == "asking" {
			return routeNodeError(cmds[1], err)
		}
		return err
	}
}

func routeNodeError(cmd redis.Cmder, err error) error {
	if _, ok := cmd.(RouteWrite); !ok || err == nil {
		return err
	}
	if redis.IsReadOnlyError(err) {
		return errors.New("redis route write rejected by read-only node")
	}
	if errors.Is(err, redis.ErrClosed) {
		return fmt.Errorf("redis route client closed: %w", err)
	}
	return err
}
