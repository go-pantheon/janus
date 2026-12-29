package main

import (
	"context"
	"sync/atomic"

	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
)

type observedRoom struct {
	roomv1.TunnelServiceClient
	commands atomic.Int64
}

func (r *observedRoom) Tunnel(ctx context.Context, opts ...grpc.CallOption) (roomv1.TunnelService_TunnelClient, error) {
	stream, err := r.TunnelServiceClient.Tunnel(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &observedStream{stream, &r.commands}, nil
}

type observedStream struct {
	roomv1.TunnelService_TunnelClient
	commands *atomic.Int64
}

// Count attempted command writes at the downstream boundary, excluding bind frames.
func (s *observedStream) SendMsg(body any) error {
	if req, ok := body.(*roomv1.TunnelRequest); ok && req.GetEnvelope().GetCommandId() != "" {
		s.commands.Add(1)
	}
	return s.TunnelService_TunnelClient.SendMsg(body)
}
