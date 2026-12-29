package main

import (
	"context"
	"errors"

	"github.com/go-kratos/kratos/v3/registry"
)

const playerService = "roma.player.service"

type snapshot struct {
	nodes   []*registry.ServiceInstance
	applied chan struct{}
}

type discovery chan snapshot

func (d discovery) publish(ctx context.Context, nodes ...*registry.ServiceInstance) error {
	s := snapshot{nodes: nodes, applied: make(chan struct{})}
	select {
	case d <- s:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-s.applied:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d discovery) GetService(context.Context, string) ([]*registry.ServiceInstance, error) {
	return nil, errors.New("玩家演示仅支持通过 Watch 发现服务")
}

func (d discovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	if name != playerService {
		return nil, errors.New("只能发现玩家服务")
	}
	ctx, cancel := context.WithCancel(ctx)
	return &watcher{ctx: ctx, cancel: cancel, updates: d}, nil
}

type watcher struct {
	ctx      context.Context
	cancel   context.CancelFunc
	updates  <-chan snapshot
	previous chan struct{}
}

func (w *watcher) Next() ([]*registry.ServiceInstance, error) {
	// 解析器串行调用 Next。再次进入时，路由和解析器才都处理完上一份快照。
	if w.previous != nil {
		close(w.previous)
		w.previous = nil
	}
	select {
	case s := <-w.updates:
		w.previous = s.applied
		return s.nodes, nil
	case <-w.ctx.Done():
		return nil, w.ctx.Err()
	}
}

func (w *watcher) Stop() error {
	w.cancel()
	return nil
}
