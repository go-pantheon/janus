package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/janus/app/gate/internal/client/room"
	"google.golang.org/grpc"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "janus-room:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("janus-room", flag.ContinueOnError)
	raw := flags.String("room", "72", "正整数房间 ID")
	var d staticRoom
	flags.StringVar(&d.addr, "addr", "", "Room 回环地址")
	flags.StringVar(&d.boot, "boot", "", "Room boot ID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	id, err := strconv.ParseInt(*raw, 10, 64)
	if err != nil || id <= 0 || flags.NArg() != 0 {
		return errors.New("用法: janus-room --room 正整数 --addr 127.0.0.1:端口 --boot ID")
	}
	if err := d.validate(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := runScenario(ctx, id, d); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Println("DONE", id)
	return err
}

func runScenario(ctx context.Context, id int64, d staticRoom) (err error) {
	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	if err := os.Setenv("PANTHEON_SHARDS", "1"); err != nil {
		return err
	}
	conn, err := room.Dial(d, nil, grpc.WithNoProxy())
	if err != nil {
		return err
	}
	cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
	if !ok {
		return errors.New("无法管理 Room gRPC 连接")
	}
	defer func() { err = errors.Join(err, cc.Close()) }()
	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitRoom(ready, cc); err != nil {
		return err
	}
	c, err := issueCredentials()
	if err != nil {
		return err
	}
	srv, addr, err := startGateway(ctx, room.NewClient(conn))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stopGateway(srv)) }()
	return play(ctx, addr, id, c.tickets, c.clientKey, c.serverKey)
}
