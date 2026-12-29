package router

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	"github.com/redis/go-redis/v9"
)

type routeStore struct {
	routetable.Data
	client redis.UniversalClient
}

var errRouteTTL = errors.New("route TTL must be at least one millisecond")

func (s *routeStore) Set(ctx context.Context, key, addr string, ttl time.Duration) error {
	if ttl.Milliseconds() <= 0 {
		return errRouteTTL
	}
	cmd := redis.NewStatusCmd(ctx, "set", key, addr, "px", ttl.Milliseconds())
	if err := s.client.Process(ctx, data.RouteWrite{Cmder: cmd}); err != nil {
		return err
	}
	if cmd.Val() != "OK" {
		return errors.New("invalid redis route registration reply")
	}
	return nil
}

const renewRoute = `
local current = redis.call("GET", KEYS[1])
if not current then return 0 end
if current ~= ARGV[1] then return -1 end
return redis.call("PEXPIRE", KEYS[1], ARGV[2])
`

func (s *routeStore) ExpireIfSame(ctx context.Context, key, expect string, ttl time.Duration) error {
	if ttl.Milliseconds() <= 0 {
		return errRouteTTL
	}
	cmd := redis.NewIntCmd(ctx, "eval", renewRoute, 1, key, expect, ttl.Milliseconds())
	cmd.SetFirstKeyPos(3)
	if err := s.client.Process(ctx, data.RouteWrite{Cmder: cmd}); err != nil {
		return err
	}
	switch cmd.Val() {
	case 1:
		return nil
	case 0:
		return xerrors.ErrRouteTableNotFound
	case -1:
		return xerrors.ErrRouteTableValueNotSame
	default:
		return fmt.Errorf("unexpected redis route renewal result %d", cmd.Val())
	}
}
