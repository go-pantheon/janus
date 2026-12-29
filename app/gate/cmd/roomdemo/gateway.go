package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	netconf "github.com/go-pantheon/fabrica-net/conf"
	"github.com/go-pantheon/fabrica-net/server"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/protobuf/proto"
)

type roomOnly struct{ *service.Service }

// Service.Handle internally calls its own TunnelType, so check the module before dispatch.
func (s roomOnly) Handle(ctx context.Context, ss xnet.Session, tm xnet.TunnelManager, in xnet.Pack) error {
	var p pkt.Packet
	if err := proto.Unmarshal(in, &p); err != nil {
		return err
	}
	if p.Mod != int32(mod.ModuleID_Room) {
		return fmt.Errorf("仅支持 Room 模块，收到 %d", p.Mod)
	}
	return s.Service.Handle(ctx, ss, tm, in)
}

// Only the public routing directory is unavailable. The gateway runs the
// same registration, renewal and session checks as a deployed listener.
type offlineDirectory struct {
	routetable.RouteTable
	attempts atomic.Int32
}

func (d *offlineDirectory) Set(context.Context, string, int64, string) error {
	d.attempts.Add(1)
	return syscall.ECONNREFUSED
}
func (*offlineDirectory) TTL() time.Duration { return time.Minute }
func (*offlineDirectory) RenewSelf(context.Context, string, int64, string) error {
	return xerrors.ErrRouteTableNotFound
}

func startGateway(ctx context.Context, client roomv1.TunnelServiceClient, directory *offlineDirectory) (*tcp.Server, string, error) {
	// Endpoint reports the configured literal :0. Let the OS choose a port,
	// then require Fabrica to bind that exact address before sharing it.
	probe, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		return nil, "", err
	}
	logger := slog.Default()
	svc := service.NewTCPService(logger, &conf.Label{Encrypted: true}, &router.RouteTable{RouteTable: directory}, nil, nil, client)
	cfg := netconf.Default()
	cfg.Worker.WorkerSize = 1
	srv, err := tcp.NewServer(addr, roomOnly{svc}, server.WithConf(cfg), server.WithLogger(logger),
		server.WithAfterConnect(func(_ server.InspectorFunc) server.InspectorFunc {
			return func(ctx context.Context, w xnet.Worker) error { return svc.RegisterPublication(ctx, w.Session()) }
		}))
	if err != nil {
		return nil, "", err
	}
	if err := srv.Start(ctx); err != nil {
		return nil, "", errors.Join(err, stopGateway(srv))
	}
	return srv, addr, nil
}

func stopGateway(srv *tcp.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.RequestStop(); err != nil {
		return err
	}
	return srv.WaitCleanup(ctx)
}
