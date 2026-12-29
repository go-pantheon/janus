package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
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
	resume := flags.Bool("resume", false, "回收后仅重读两名成员的房间详情")
	var d staticRoom
	flags.StringVar(&d.addr, "addr", "", "Room 回环地址")
	flags.StringVar(&d.boot, "boot", "", "Room boot ID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	id, err := strconv.ParseInt(*raw, 10, 64)
	if err != nil || id <= 0 || flags.NArg() != 0 {
		return errors.New("用法: janus-room --room 正整数 --addr 127.0.0.1:端口 --boot ID [--resume]")
	}
	if err := d.validate(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := runScenario(ctx, id, d, *resume); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	result := "DONE"
	if *resume {
		result = "RESUMED"
	}
	_, err = fmt.Println(result, id)
	return err
}

func runScenario(ctx context.Context, id int64, d staticRoom, resume bool) (err error) {
	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})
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
	directory := new(offlineDirectory)
	srv, addr, err := startGateway(ctx, room.NewClient(conn), directory)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stopGateway(srv)) }()
	if err := play(ctx, addr, id, c, resume); err != nil {
		return err
	}
	want := int32(3)
	if resume {
		want = 2
	}
	attempts := directory.attempts.Load()
	if attempts != want {
		return fmt.Errorf("网关登记次数异常，得到 %d，预期 %d", attempts, want)
	}
	_, err = fmt.Printf("公开发布受限 · 本地模拟目录暂断 · 登记失败 %d 次 · 房间操作和重读成功\n", attempts)
	return err
}
