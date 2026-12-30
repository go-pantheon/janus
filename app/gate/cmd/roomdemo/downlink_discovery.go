package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"golang.org/x/sync/errgroup"
)

const (
	downlinkDiscoveryFlag          = "--downlink-discovery"
	downlinkDiscoverySentLine      = "DISCOVERY_SENT"
	downlinkDiscoveryOKLine        = "DOWNLINK_DISCOVERY_OK"
	downlinkDiscoveryInvokeTimeout = 14 * time.Second
	downlinkDiscoveryDrainWait     = 3 * time.Second
)

var errDiscoveryDrainTimeout = errors.New("等待公开公告排空超时")

func downlinkDiscoveryExpectedA() []string {
	return []string{"发现1", "发现2", "发现5", "发现7"}
}

func downlinkDiscoveryExpectedB() []string {
	return []string{"发现2", "发现3"}
}

type downlinkDiscoveryOptions struct {
	quietWindow time.Duration
	drainWait   time.Duration
	afterClose  func() error
}

func (o downlinkDiscoveryOptions) effectiveQuietWindow() time.Duration {
	if o.quietWindow > 0 {
		return o.quietWindow
	}
	return downlinkQuietWindow
}

func (o downlinkDiscoveryOptions) effectiveDrainWait() time.Duration {
	if o.drainWait > 0 {
		return o.drainWait
	}
	return downlinkDiscoveryDrainWait
}

func siblingBroadcastDiscoveryInvoker() (downlinkInvoker, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("解析当前程序路径失败: %w", err)
	}
	sibling := filepath.Join(filepath.Dir(exe), downlinkSiblingName)
	info, err := os.Stat(sibling)
	if err != nil {
		return nil, fmt.Errorf("找不到同目录兄弟程序 %s: %w", downlinkSiblingName, err)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("兄弟程序 %s 不可执行", downlinkSiblingName)
	}
	return func(ctx context.Context, args ...string) (string, error) {
		cmdCtx, cancel := context.WithTimeout(ctx, downlinkDiscoveryInvokeTimeout)
		defer cancel()
		//nolint:gosec // sibling binary path is fixed to same directory + constant basename
		cmd := exec.CommandContext(cmdCtx, sibling, args...)
		cmd.WaitDelay = time.Second
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if ctxErr := cmdCtx.Err(); ctxErr != nil {
				err = errors.Join(err, ctxErr)
			}
			return "", fmt.Errorf("%s %s 失败: %w (stderr=%s)", downlinkSiblingName, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), nil
	}, nil
}

func validateDiscoveryGateAddrs(aAddr, bAddr, dAddr string) error {
	for _, item := range []struct {
		label string
		addr  string
	}{
		{label: "网关 A", addr: aAddr},
		{label: "网关 B", addr: bAddr},
		{label: "失联网关 D", addr: dAddr},
	} {
		if err := validateLoopbackAddr(item.addr); err != nil {
			return fmt.Errorf("%s地址无效(%q): %w", item.label, item.addr, err)
		}
	}
	if aAddr == bAddr || aAddr == dAddr || bAddr == dAddr {
		return fmt.Errorf("动态发现网关地址必须互不相同: A=%q B=%q D=%q", aAddr, bAddr, dAddr)
	}
	return nil
}

func reserveDistinctLoopbackAddr(ctx context.Context, exclude ...string) (string, error) {
	for range maxGatewayBindAttempts {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		addr, err := reserveLoopbackAddr(ctx)
		if err != nil {
			return "", err
		}
		if err := validateLoopbackAddr(addr); err != nil {
			return "", err
		}
		if !slices.Contains(exclude, addr) {
			return addr, nil
		}
	}
	return "", fmt.Errorf("预留与既有网关互异的回环地址失败: exclude=%v", exclude)
}

func validateDiscoveryPublicNoticePacket(uid int64, p *pkt.Packet, want string) error {
	if p == nil {
		return fmt.Errorf("uid=%d 公告包为空", uid)
	}
	if p.Mod != service.PublicNoticeMod || p.Seq != service.PublicNoticeSeq ||
		p.Obj != 0 || p.DataVersion != 0 || p.Index != 0 || p.ConnId != 0 ||
		p.RouteId != 0 || p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 || p.Compress {
		return fmt.Errorf("uid=%d 公告包头不符: mod=%d seq=%d obj=%d ver=%d index=%d",
			uid, p.Mod, p.Seq, p.Obj, p.DataVersion, p.Index)
	}
	if string(p.Data) != want {
		return fmt.Errorf("uid=%d 公告正文不符: 得到 %q，预期 %q", uid, string(p.Data), want)
	}
	return nil
}

func (c *downlinkClient) readNoticeUntilCtx(ctx context.Context, want string) error {
	if c == nil || c.roomClient == nil || c.conn == nil {
		return errors.New("下行客户端未初始化")
	}
	if cause := context.Cause(ctx); cause != nil {
		return fmt.Errorf("uid=%d 读取公开公告 %q 前上下文已结束: %w", c.uid, want, cause)
	}
	deadline := time.Now().Add(18 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return fmt.Errorf("uid=%d 设置公告读截止失败: %w", c.uid, err)
	}
	wakeDone := make(chan struct{})
	stopWake := context.AfterFunc(ctx, func() {
		defer close(wakeDone)
		_ = c.conn.SetReadDeadline(time.Now())
	})
	defer func() {
		if !stopWake() {
			<-wakeDone
		}
	}()

	var p pkt.Packet
	if err := c.readPacket(&p); err != nil {
		var netErr net.Error
		isTimeout := (errors.As(err, &netErr) && netErr.Timeout()) || errors.Is(err, os.ErrDeadlineExceeded)
		if cause := context.Cause(ctx); cause != nil && isTimeout {
			return fmt.Errorf("uid=%d 等待公开公告 %q 未达或已取消: %w", c.uid, want, cause)
		}
		return fmt.Errorf("uid=%d 读取公开公告 %q 失败: %w", c.uid, want, err)
	}
	return validateDiscoveryPublicNoticePacket(c.uid, &p, want)
}

func (c *downlinkClient) readNoticeSequence(ctx context.Context, wants []string) error {
	for _, want := range wants {
		if err := c.readNoticeUntilCtx(ctx, want); err != nil {
			return err
		}
	}
	return nil
}

func runDownlinkDiscovery(ctx context.Context) error {
	invoker, err := siblingBroadcastDiscoveryInvoker()
	if err != nil {
		return err
	}
	creds, err := issueCredentials()
	if err != nil {
		return err
	}
	return runDownlinkDiscoveryTo(ctx, creds, invoker, os.Stdout)
}

func runDownlinkDiscoveryTo(ctx context.Context, creds *credentials, invoke downlinkInvoker, out io.Writer) error {
	return runDownlinkDiscoveryToWithOptions(ctx, creds, invoke, out, downlinkDiscoveryOptions{})
}

func runDownlinkDiscoveryToWithOptions(
	ctx context.Context,
	creds *credentials,
	invoke downlinkInvoker,
	out io.Writer,
	opts downlinkDiscoveryOptions,
) (err error) {
	if creds == nil {
		return errors.New("动态发现下行演示凭据不能为空")
	}
	if invoke == nil {
		return errors.New("动态发现下行演示广播调用器不能为空")
	}
	if out == nil {
		return errors.New("动态发现下行演示输出目标为空")
	}
	until, ok := ctx.Deadline()
	if !ok {
		return errors.New("动态发现下行演示需要运行期限")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("动态发现下行演示启动前上下文已结束: %w", err)
	}
	// NewLoopbackGate requires until within 20s of now.
	if maxUntil := time.Now().Add(19 * time.Second); until.After(maxUntil) {
		until = maxUntil
	}

	profile.Init("janus.gate.service", profile.ProfileDev, downlinkTargetColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	topo, err := startDownlinkTopology(ctx, until, creds)
	if err != nil {
		return preserveParentCtxErr(ctx, err)
	}
	defer func() { err = errors.Join(err, topo.close()) }()

	if err := executeDownlinkDiscoverySteps(ctx, topo, invoke, opts); err != nil {
		return preserveParentCtxErr(ctx, err)
	}
	return finishDownlinkDiscovery(ctx, topo, out, opts.afterClose)
}

func preserveParentCtxErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if parentErr := ctx.Err(); parentErr != nil && !errors.Is(err, parentErr) {
		return errors.Join(err, parentErr)
	}
	return err
}

func checkDiscoveryTopologySessions(topo *downlinkTopology, phase string) error {
	checks := []struct {
		label string
		gw    *downlinkGateway
		want  int
	}{
		{label: "网关 A", gw: topo.gw1, want: 3},
		{label: "网关 B", gw: topo.gw2, want: 1},
		{label: "错色网关", gw: topo.gwWrongColor, want: 1},
		{label: "错服网关", gw: topo.gwWrongSID, want: 1},
	}
	for _, item := range checks {
		if got := item.gw.svc.ActiveBroadcastSessions(item.gw.domain.color, item.gw.domain.sid); got != item.want {
			return fmt.Errorf("%s%s活跃广播会话数不符: 得到 %d，预期 %d", phase, item.label, got, item.want)
		}
	}
	return nil
}

func executeDownlinkDiscoverySteps(
	ctx context.Context,
	topo *downlinkTopology,
	invoke downlinkInvoker,
	opts downlinkDiscoveryOptions,
) error {
	if err := checkDiscoveryTopologySessions(topo, "广播前"); err != nil {
		return err
	}

	aAddr := topo.gw1.grpcAddr
	bAddr := topo.gw2.grpcAddr
	dAddr, err := reserveDistinctLoopbackAddr(ctx, aAddr, bAddr)
	if err != nil {
		return fmt.Errorf("预留失联网关 D 地址失败: %w", err)
	}
	if err := validateDiscoveryGateAddrs(aAddr, bAddr, dAddr); err != nil {
		return err
	}

	if err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, aAddr, bAddr, dAddr, opts.effectiveDrainWait()); err != nil {
		return err
	}

	noticeProbe := downlinkDiscoveryExpectedA()[0]
	if err := verifyWrongScopePush(ctx, topo.gwWrongColor.grpcAddr, downlinkTargetColor, downlinkTargetSID, noticeProbe); err != nil {
		return fmt.Errorf("动态发现错色隔离校验失败: %w", err)
	}
	if err := verifyEmptyScopePush(ctx, topo.gwWrongSID.grpcAddr, downlinkTargetColor, downlinkTargetSID, noticeProbe); err != nil {
		return fmt.Errorf("动态发现同色异服 empty 回执校验失败: %w", err)
	}

	if err := verifyDiscoveryTerminalQuiet(ctx, topo, opts.effectiveQuietWindow()); err != nil {
		return err
	}
	return checkDiscoveryTopologySessions(topo, "广播后")
}

func combineDiscoveryStepErrors(parentErr, egErr, invokeErr error, readerErrs []error) error {
	if egErr == nil {
		return parentErr
	}
	errs := []error{egErr}
	appendReal := func(candidate error) {
		if candidate == nil || errors.Is(candidate, egErr) || errors.Is(candidate, context.Canceled) || errors.Is(candidate, errDiscoveryDrainTimeout) {
			return
		}
		errs = append(errs, candidate)
	}
	appendReal(invokeErr)
	for _, rErr := range readerErrs {
		appendReal(rErr)
	}
	if parentErr != nil {
		hasParent := false
		for _, item := range errs {
			if errors.Is(item, parentErr) {
				hasParent = true
				break
			}
		}
		if !hasParent {
			errs = append(errs, parentErr)
		}
	}
	return errors.Join(errs...)
}

func runDiscoveryInvokeAndReaders(
	ctx context.Context,
	topo *downlinkTopology,
	invoke downlinkInvoker,
	aAddr, bAddr, dAddr string,
	drainWait time.Duration,
) error {
	eg, stepCtx := errgroup.WithContext(ctx)
	readCtx, cancelRead := context.WithCancelCause(stepCtx)
	defer cancelRead(nil)

	var (
		drainTimerMu sync.Mutex
		drainTimer   *time.Timer
		drainDone    chan struct{}
		drainStopped bool
	)
	stopDrainTimer := func() {
		drainTimerMu.Lock()
		drainStopped = true
		timer := drainTimer
		done := drainDone
		drainTimer = nil
		drainDone = nil
		drainTimerMu.Unlock()
		if timer != nil && !timer.Stop() && done != nil {
			<-done
		}
	}
	defer stopDrainTimer()

	var invokeErr error
	eg.Go(func() error {
		out, callErr := invoke(stepCtx, downlinkDiscoveryFlag, aAddr, bAddr, dAddr)
		if callErr != nil {
			invokeErr = fmt.Errorf("动态发现广播调用失败: %w", callErr)
			return invokeErr
		}
		wantOut := downlinkDiscoverySentLine + "\n"
		if out != wantOut {
			invokeErr = fmt.Errorf("兄弟程序未按契约输出 %q: 得到 %q", wantOut, out)
			return invokeErr
		}
		drainTimerMu.Lock()
		if !drainStopped {
			done := make(chan struct{})
			drainDone = done
			drainTimer = time.AfterFunc(drainWait, func() {
				defer close(done)
				cancelRead(errDiscoveryDrainTimeout)
			})
		}
		drainTimerMu.Unlock()
		return nil
	})

	readerTargets := []struct {
		label  string
		client *downlinkClient
		wants  []string
	}{
		{label: "网关 A TCP", client: topo.c1, wants: downlinkDiscoveryExpectedA()},
		{label: "网关 A WS", client: topo.cWS, wants: downlinkDiscoveryExpectedA()},
		{label: "网关 A KCP", client: topo.cKCP, wants: downlinkDiscoveryExpectedA()},
		{label: "网关 B TCP", client: topo.c2, wants: downlinkDiscoveryExpectedB()},
	}
	readerErrs := make([]error, len(readerTargets))
	for i, target := range readerTargets {
		eg.Go(func() error {
			if err := target.client.readNoticeSequence(readCtx, target.wants); err != nil {
				readerErrs[i] = fmt.Errorf("%s公告序列校验失败: %w", target.label, err)
				return readerErrs[i]
			}
			return nil
		})
	}

	egErr := eg.Wait()
	stopDrainTimer()
	cancelRead(nil)
	return combineDiscoveryStepErrors(ctx.Err(), egErr, invokeErr, readerErrs)
}

func verifyDiscoveryTerminalQuiet(ctx context.Context, topo *downlinkTopology, quietWindow time.Duration) error {
	eg, quietCtx := errgroup.WithContext(ctx)
	targets := []struct {
		label  string
		client *downlinkClient
	}{
		{label: "gwA-TCP", client: topo.c1},
		{label: "gwA-WS", client: topo.cWS},
		{label: "gwA-KCP", client: topo.cKCP},
		{label: "gwB-TCP", client: topo.c2},
		{label: "错色-TCP", client: topo.cWrongColor},
		{label: "错服-TCP", client: topo.cWrongSID},
	}
	readerErrs := make([]error, len(targets))
	for i, target := range targets {
		eg.Go(func() error {
			if qErr := target.client.expectNoPacket(quietCtx, quietWindow); qErr != nil {
				readerErrs[i] = fmt.Errorf("动态发现终态静默校验(%s)失败: %w", target.label, qErr)
				return readerErrs[i]
			}
			return nil
		})
	}
	egErr := eg.Wait()
	return combineDiscoveryStepErrors(ctx.Err(), egErr, nil, readerErrs)
}

func finishDownlinkDiscovery(ctx context.Context, topo *downlinkTopology, out io.Writer, afterClose func() error) error {
	closeErr := topo.close()
	if afterClose != nil {
		closeErr = errors.Join(closeErr, afterClose())
	}
	if closeErr != nil {
		return fmt.Errorf("动态发现下行演示收尾清理失败: %w", closeErr)
	}
	return writeDownlinkDiscoverySuccessMarker(ctx, out)
}

func writeDownlinkDiscoverySuccessMarker(ctx context.Context, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("动态发现下行演示输出成功标记前上下文已结束: %w", err)
	}
	if out == nil {
		return errors.New("动态发现下行演示输出目标为空")
	}
	payload := downlinkDiscoveryOKLine + "\n"
	n, err := io.WriteString(out, payload)
	if err != nil {
		return fmt.Errorf("输出动态发现下行成功标记失败: %w", err)
	}
	if n != len(payload) {
		return fmt.Errorf("输出动态发现下行成功标记短写: %w (%d/%d)", io.ErrShortWrite, n, len(payload))
	}
	return nil
}
