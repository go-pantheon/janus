package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "janus-room:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	return runWithOutput(args, os.Stdout)
}

func runWithOutput(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("janus-room", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}
	raw := flags.String("room", "72", "正整数房间 ID")
	resume := flags.Bool("resume", false, "回收后仅重读两名成员的房间详情")
	journey := flags.Bool("player-journey", false, "通过 TCP 验证玩家存档与业务时间")
	flags.Bool("downlink", false, "通过双网关验证 TCP/WS/KCP 公开公告直推下行")
	flags.Bool("downlink-discovery", false, "通过双网关与动态发现验证 TCP/WS/KCP 公开公告直推下行")
	guildPhase := flags.String("guild", "", "公会演示阶段：setup|approve|restore")
	guildHealth := flags.Bool("guild-health", false, "验证公会独立健康探针降级与恢复")
	clientFrames := flags.Bool("client-frames", false, "对照权威样例校验公告与公会客户端帧")
	sidMode := flags.Bool("sid", false, "通过真实加密 TCP 验证 PANTHEON_SID 域隔离与重取票重连")
	multiSID := flags.Bool("multi-sid", false, "通过真实加密 TCP 验证多服独立双在线与有向跨服只读本人昵称")
	d := staticService{name: roomService}
	flags.StringVar(&d.addr, "addr", "", "下游服务回环地址")
	flags.StringVar(&d.boot, "boot", "", "下游服务 boot ID")
	room := staticService{name: roomService}
	flags.StringVar(&room.addr, "room-addr", "", "玩家旅程追加的 Room 回环地址（固定房间 72）")
	flags.StringVar(&room.boot, "room-boot", "", "玩家旅程追加的 Room boot ID")
	wrong := staticService{name: playerService}
	flags.StringVar(&wrong.addr, "wrong-addr", "", "错服 Player 回环地址")
	flags.StringVar(&wrong.boot, "wrong-boot", "", "错服 Player boot ID")
	peer := staticService{name: playerService}
	flags.StringVar(&peer.addr, "peer-addr", "", "对端 7 服 Player 回环地址")
	flags.StringVar(&peer.boot, "peer-boot", "", "对端 7 服 Player boot ID")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if flagName, ok := findDownlinkFlag(args); ok {
				return fmt.Errorf("用法: janus-room --%s", flagName)
			}
			return writeUsage(out, flags)
		}
		return err
	}
	if *clientFrames {
		return runClientFramesCommand(flags, os.Stdin, out)
	}
	if hasFlag(flags, "downlink-discovery") {
		return runDownlinkDiscoveryCommand(args, flags)
	}
	if hasFlag(flags, "downlink") {
		return runDownlinkCommand(args, flags)
	}
	if *guildHealth {
		return runGuildHealthCommand(flags, d)
	}
	if hasFlag(flags, "guild") {
		return runGuildCommand(flags, *guildPhase, d)
	}
	if *sidMode {
		d.name = playerService
		return sidRunCommand(flags, d, wrong, os.Stdin, out)
	}
	if *multiSID {
		d.name = playerService
		return multiSIDRunCommand(flags, d, peer, os.Stdin, out)
	}
	return runLegacyCommand(flags, *raw, *resume, *journey, d, room)
}

func matchDownlinkFlag(arg string) (string, bool) {
	for _, name := range []string{"downlink-discovery", "downlink"} {
		if arg == "--"+name || arg == "-"+name ||
			strings.HasPrefix(arg, "--"+name+"=") || strings.HasPrefix(arg, "-"+name+"=") {
			return name, true
		}
	}
	return "", false
}

func findDownlinkFlag(args []string) (string, bool) {
	for _, arg := range args {
		if name, ok := matchDownlinkFlag(arg); ok {
			return name, true
		}
	}
	return "", false
}

func writeUsage(out io.Writer, flags *flag.FlagSet) error {
	var writeErr error
	writef := func(format string, args ...any) {
		if writeErr != nil {
			return
		}
		_, writeErr = fmt.Fprintf(out, format, args...)
	}
	writef("Usage of janus-room:\n")
	writef("  janus-room --downlink\n")
	writef("    \t通过双网关验证 TCP/WS/KCP 公开公告直推下行（仅接受该单一参数）\n")
	writef("  janus-room --downlink-discovery\n")
	writef("    \t通过双网关与动态发现验证 TCP/WS/KCP 公开公告直推下行（仅接受该单一参数）\n")
	flags.VisitAll(func(f *flag.Flag) {
		if f.Name == "downlink" || f.Name == "downlink-discovery" {
			return
		}
		name, usage := flag.UnquoteUsage(f)
		if name != "" {
			writef("  --%s %s\n", f.Name, name)
		} else {
			writef("  --%s\n", f.Name)
		}
		if f.DefValue != "" && f.DefValue != "false" {
			writef("    \t%s (default %q)\n", usage, f.DefValue)
		} else {
			writef("    \t%s\n", usage)
		}
	})
	return writeErr
}

func hasFlag(flags *flag.FlagSet, name string) bool {
	found := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func runLegacyCommand(flags *flag.FlagSet, raw string, resume, journey bool, d, room staticService) error {
	if hasFlag(flags, "sid") {
		return errors.New("--sid 不能与普通模式同用")
	}
	if hasFlag(flags, "wrong-addr") || hasFlag(flags, "wrong-boot") {
		return errors.New("--wrong-addr 和 --wrong-boot 仅用于 --sid")
	}
	if hasFlag(flags, "multi-sid") {
		return errors.New("--multi-sid 不能与普通模式同用")
	}
	if hasFlag(flags, "peer-addr") || hasFlag(flags, "peer-boot") {
		return errors.New("--peer-addr 和 --peer-boot 仅用于 --multi-sid")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || flags.NArg() != 0 {
		return errors.New("用法: janus-room --room 正整数 --addr 127.0.0.1:端口 --boot ID [--resume]")
	}
	timeout := 20 * time.Second
	if journey {
		if hasFlag(flags, "room") || hasFlag(flags, "resume") {
			return errors.New("--player-journey 不能与 --room 或 --resume 同用")
		}
		d.name = playerService
		timeout = 15 * time.Second
	}
	combined := hasFlag(flags, "room-addr") || hasFlag(flags, "room-boot")
	services := []staticService{d}
	if combined {
		if !journey {
			return errors.New("--room-addr 和 --room-boot 仅用于 --player-journey")
		}
		if room.addr == "" || room.boot == "" {
			return errors.New("--room-addr 和 --room-boot 必须同时指定且非空")
		}
		services = append(services, room)
	}
	for _, svc := range services {
		if err := svc.validate(); err != nil {
			return fmt.Errorf("%s: %w", svc.name, err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := runScenario(ctx, id, services, resume); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if journey {
		_, err = fmt.Println("PLAYER OK")
		return err
	}
	result := "DONE"
	if resume {
		result = "RESUMED"
	}
	_, err = fmt.Println(result, id)
	return err
}

func validateCanonicalSingleFlag(args []string, flags *flag.FlagSet, flagName string) error {
	var mixErr error
	flags.Visit(func(f *flag.Flag) {
		if f.Name != flagName {
			mixErr = fmt.Errorf("--%s 不能与 --%s 同用", flagName, f.Name)
		}
	})
	if mixErr != nil {
		return mixErr
	}
	canonical := "--" + flagName
	if flags.NArg() != 0 || len(args) != 1 || args[0] != canonical {
		return fmt.Errorf("用法: janus-room %s", canonical)
	}
	return nil
}

func runDownlinkCommand(args []string, flags *flag.FlagSet) error {
	if err := validateCanonicalSingleFlag(args, flags, "downlink"); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	return runDownlink(ctx)
}

func runDownlinkDiscoveryCommand(args []string, flags *flag.FlagSet) error {
	if err := validateCanonicalSingleFlag(args, flags, "downlink-discovery"); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	return runDownlinkDiscovery(ctx)
}

func runGuildCommand(flags *flag.FlagSet, phase string, d staticService) error {
	var mixErr error
	flags.Visit(func(f *flag.Flag) {
		if f.Name != "guild" && f.Name != "addr" && f.Name != "boot" {
			mixErr = fmt.Errorf("--guild 不能与 --%s 同用", f.Name)
		}
	})
	if mixErr != nil {
		return mixErr
	}
	if flags.NArg() != 0 {
		return errors.New("用法: janus-room --guild setup|approve|restore --addr 127.0.0.1:端口 --boot ID")
	}
	if !validGuildPhase(phase) {
		return fmt.Errorf("--guild 仅支持 setup|approve|restore，收到 %q", phase)
	}
	if err := d.validate(); err != nil {
		return fmt.Errorf("%s: %w", d.name, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := runGuildScenario(ctx, phase, d); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := fmt.Println("GUILD_OK")
	return err
}

func runGuildHealthCommand(flags *flag.FlagSet, d staticService) error {
	var mixErr error
	flags.Visit(func(f *flag.Flag) {
		if f.Name != "guild-health" && f.Name != "addr" && f.Name != "boot" {
			mixErr = fmt.Errorf("--guild-health 不能与 --%s 同用", f.Name)
		}
	})
	if mixErr != nil {
		return mixErr
	}
	if flags.NArg() != 0 {
		return errors.New("用法: janus-room --guild-health --addr 127.0.0.1:端口 --boot ID")
	}
	if err := d.validate(); err != nil {
		return fmt.Errorf("%s: %w", d.name, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	if err := runGuildHealthScenario(ctx, d, os.Stdin, os.Stdout); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := fmt.Println("GUILD_GATE_OK")
	return err
}

func localGate(services []staticService, until time.Time) (*admission.Gate, func()) {
	var playerBoot, roomBoot string
	for _, d := range services {
		if d.name == playerService {
			playerBoot = d.boot
		} else {
			roomBoot = d.boot
		}
	}
	return probe.NewLoopbackGate(playerBoot, roomBoot, until)
}

func runScenario(ctx context.Context, id int64, services []staticService, resume bool) (err error) {
	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})
	until, ok := ctx.Deadline()
	if !ok {
		return errors.New("本地演示需要运行期限")
	}
	g, withdraw := localGate(services, until)
	defer withdraw()
	var rooms roomv1.TunnelServiceClient
	var downstream observedRoom
	var players playerv1.TunnelServiceClient
	for _, d := range services {
		shards := uint64(1)
		if d.name == playerService {
			shards = 0
		}
		conn, dialErr := routing.Dial(d, d.name, shards, g, grpc.WithNoProxy())
		if dialErr != nil {
			return dialErr
		}
		cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
		if !ok {
			return errors.New("无法管理下游 gRPC 连接")
		}
		defer func() { err = errors.Join(err, cc.Close()) }()
		ready, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := waitService(ready, cc); err != nil {
			if d.name == playerService {
				return fmt.Errorf("玩家服务 Player: %w", err)
			}
			return fmt.Errorf("房间服务 Room: %w", err)
		}
		if d.name == playerService {
			players = playerv1.NewTunnelServiceClient(cc)
		} else {
			downstream.TunnelServiceClient = roomv1.NewTunnelServiceClient(cc)
			rooms = &downstream
		}
	}
	c, err := issueCredentials()
	if err != nil {
		return err
	}
	directory := new(offlineDirectory)
	srv, addr, err := startGateway(ctx, rooms, players, directory, g)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stopGateway(srv)) }()
	if players != nil {
		if rooms == nil {
			id = 0
		}
		return playJourney(ctx, addr, c, id)
	}
	outage := func(ctx context.Context, owner *roomClient) error {
		if err := checkPublication(ctx, owner, g, until, downstream.commands.Load); err != nil {
			return err
		}
		registration := func(healthy bool) {
			if healthy {
				g.ReportUntil(admission.Registration, until, nil)
			} else {
				g.Report(admission.Registration, false)
			}
		}
		return checkOutage(ctx, owner, registration, downstream.commands.Load)
	}
	if err := playWithOutage(ctx, addr, id, c, resume, outage); err != nil {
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
