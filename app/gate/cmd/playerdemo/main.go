package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	player "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const color = "blue"

func main() {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	profile.Init("janus.gate.service", profile.ProfileDev, color, 1, "demo", "janus-player")
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "玩家重入验证失败：", err)
		os.Exit(1)
	}
}

type target struct{ addr, boot, activation string }

func run(ctx context.Context, args []string, out io.Writer, opts ...grpc.DialOption) error {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	var p target
	flags := flag.NewFlagSet("janus-player", flag.ContinueOnError)
	flags.StringVar(&p.addr, "addr", "", "玩家服务回环地址")
	flags.StringVar(&p.boot, "boot", "", "玩家服务启动标识")
	flags.StringVar(&p.activation, "activation", "", "玩家激活标识")
	if err := flags.Parse(args); err != nil {
		return err
	}
	ap, err := netip.ParseAddrPort(p.addr)
	if err != nil || ap.Addr().String() != "127.0.0.1" || ap.Port() == 0 || ap.String() != p.addr {
		return errors.New("地址必须为 127.0.0.1:有效端口")
	}
	if flags.NArg() != 0 || p.boot == "" || p.activation == "" || strings.IndexFunc(p.boot+p.activation, unicode.IsSpace) >= 0 {
		return errors.New("请提供 --addr、--boot 和 --activation，标识不能为空或包含空白")
	}
	if err := p.verify(ctx, out, opts...); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "REJOINED 17 1")
	return err
}

func (p target) verify(ctx context.Context, out io.Writer, opts ...grpc.DialOption) (err error) {
	d := make(discovery)
	opts = append(opts, grpc.WithNoProxy(), grpc.WithDisableRetry(), grpc.WithDisableHealthCheck())
	conn, err := routing.Dial(d, playerService, 0, nil, opts...)
	if err != nil {
		return err
	}
	cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
	if !ok {
		return errors.New("无法管理玩家服务的 gRPC 连接")
	}
	defer func() { err = errors.Join(err, cc.Close()) }()
	node := &registry.ServiceInstance{
		Name: playerService, ID: p.boot, Endpoints: []string{"grpc://" + p.addr},
		Metadata: map[string]string{profile.ProfileKey: profile.ProfileDev, profile.ColorKey: color, "pantheon.boot": p.boot},
	}
	ctx = metadata.AppendToOutgoingContext(ctx, xcontext.CtxOID, "17", xcontext.CtxUID, "17",
		xcontext.CtxColor, color, xcontext.CtxStatus, "1", xcontext.CtxSID, "1")
	client := player.NewTunnelServiceClient(cc)
	if err := d.publish(ctx, node); err != nil {
		return err
	}
	old, err := p.bind(ctx, cc, client)
	if err != nil {
		return fmt.Errorf("首次绑定失败：%w", err)
	}
	if _, err := fmt.Fprintln(out, "玩家 17 首次绑定成功，已核对会话和写权。"); err != nil {
		return err
	}

	if err := d.publish(ctx); err != nil {
		return err
	}
	if err := old.checkRemoval(ctx, client); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "已移出节点，旧隧道已终止，新请求无可用节点。"); err != nil {
		return err
	}

	if err := d.publish(ctx, node); err != nil {
		return err
	}
	current, err := p.bind(ctx, cc, client)
	if err != nil {
		return fmt.Errorf("重新绑定失败：%w", err)
	}
	if old.session == current.session || old.alive == current.alive || old.alive.Err() == nil || current.alive.Err() != nil {
		return errors.New("重新绑定后新旧会话或节点生命周期不符合预期")
	}
	_, err = fmt.Fprintln(out, "同一节点重新加入，玩家 17 已更换会话，原激活仍有效。")
	return err
}
