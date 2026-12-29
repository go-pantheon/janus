package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

const (
	roomService   = "roma.room.service"
	playerService = "roma.player.service"
)

type staticService struct{ name, addr, boot string }

func (d staticService) validate() error {
	ap, err := netip.ParseAddrPort(d.addr)
	if err != nil || ap.Addr().String() != "127.0.0.1" || ap.Port() == 0 || ap.String() != d.addr {
		return errors.New("服务地址必须为 127.0.0.1:有效端口")
	}
	if len(strings.Fields(d.boot)) != 1 || strings.TrimSpace(d.boot) != d.boot {
		return errors.New("无效的 boot ID")
	}
	return nil
}

func (d staticService) GetService(ctx context.Context, name string) ([]*registry.ServiceInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name != d.name {
		return nil, fmt.Errorf("未知服务 %q", name)
	}
	if err := d.validate(); err != nil {
		return nil, err
	}
	return []*registry.ServiceInstance{{ID: d.boot, Name: name, Endpoints: []string{"grpc://" + d.addr},
		Metadata: map[string]string{profile.ProfileKey: profile.ProfileDev, profile.ColorKey: demoColor, "pantheon.boot": d.boot, "pantheon.shard": "0", "pantheon.shards": "1"}}}, nil
}

func (d staticService) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	instances, err := d.GetService(ctx, name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &roomWatch{ctx: ctx, cancel: cancel, initial: instances}, nil
}

type roomWatch struct {
	ctx     context.Context
	cancel  context.CancelFunc
	initial []*registry.ServiceInstance
}

func (w *roomWatch) Next() ([]*registry.ServiceInstance, error) {
	if w.initial == nil {
		<-w.ctx.Done()
	}
	if err := w.ctx.Err(); err != nil {
		return nil, err
	}
	first := w.initial
	w.initial = nil
	return first, nil
}

func (w *roomWatch) Stop() error { w.cancel(); return nil }

func waitService(ctx context.Context, cc *grpc.ClientConn) error {
	cc.Connect()
	for {
		state := cc.GetState()
		switch state {
		case connectivity.Ready:
			return ctx.Err()
		case connectivity.TransientFailure, connectivity.Shutdown:
			return fmt.Errorf("下游服务不可用 (%s)", state)
		}
		if !cc.WaitForStateChange(ctx, state) {
			return fmt.Errorf("等待下游服务就绪失败: %w", ctx.Err())
		}
	}
}
