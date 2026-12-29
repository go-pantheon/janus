package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	binding "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	player "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type bound struct {
	session string
	alive   context.Context
	stream  player.TunnelService_TunnelClient
}

func waitReady(ctx context.Context, cc *grpc.ClientConn) error {
	for {
		state := cc.GetState()
		switch state {
		case connectivity.Ready:
			return ctx.Err()
		case connectivity.Idle:
			cc.Connect()
		case connectivity.Shutdown:
			return errors.New("玩家服务连接已关闭")
		}
		if !cc.WaitForStateChange(ctx, state) {
			return ctx.Err()
		}
	}
}

func (p target) bind(ctx context.Context, cc *grpc.ClientConn, client player.TunnelServiceClient) (*bound, error) {
	if err := waitReady(ctx, cc); err != nil {
		return nil, err
	}
	var a routing.Attempt
	stream, err := client.Tunnel(a.Context(ctx))
	if err != nil {
		return nil, err
	}
	if a.Selected != p.boot || a.Alive == nil || a.Alive.Err() != nil {
		return nil, errors.New("未选中预期的存活节点")
	}
	session := rand.Text()
	hello := &binding.Envelope{Bind: true, Uid: 17, Session: session}
	if err := stream.Send(&player.TunnelRequest{Obj: 17, Envelope: hello}); err != nil {
		return nil, err
	}
	ack, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	want := &binding.Envelope{Bind: true, Uid: 17, Session: session, Epoch: 1, BootId: p.boot, ActivationId: p.activation}
	if !proto.Equal(ack, &player.TunnelResponse{Obj: 17, Envelope: want}) || a.Alive.Err() != nil {
		return nil, errors.New("绑定回执与预期不符或节点已失效")
	}
	return &bound{session: session, alive: a.Alive, stream: stream}, nil
}

func (b *bound) checkRemoval(ctx context.Context, client player.TunnelServiceClient) error {
	select {
	case <-b.alive.Done():
	case <-ctx.Done():
		return ctx.Err()
	}
	_, err := b.stream.Recv()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return errors.New("节点移出后旧隧道仍收到消息")
	}
	if status.Code(err) != codes.Canceled {
		return fmt.Errorf("旧隧道未随节点移出而取消：%w", err)
	}
	var a routing.Attempt
	stream, err := client.Tunnel(a.Context(ctx))
	if err == nil || stream != nil || a.Selected != "" || a.Alive != nil {
		return errors.New("移出后仍能选中节点或建立隧道")
	}
	if s := status.Convert(err); s.Code() != codes.Unavailable || s.Message() != "no eligible boot" {
		return fmt.Errorf("移出后未明确拒绝选路：%w", err)
	}
	return ctx.Err()
}
