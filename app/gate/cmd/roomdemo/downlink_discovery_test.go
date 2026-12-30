package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	gateserver "github.com/go-pantheon/janus/app/gate/internal/server"
	pushv1 "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	pushv1pb "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestValidateDiscoveryGateAddrs(t *testing.T) {
	t.Parallel()

	require.NoError(t, validateDiscoveryGateAddrs("127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003"))

	for _, tc := range []struct {
		name    string
		a, b, d string
	}{
		{name: "duplicate_a_b", a: "127.0.0.1:41001", b: "127.0.0.1:41001", d: "127.0.0.1:41003"},
		{name: "duplicate_a_d", a: "127.0.0.1:41001", b: "127.0.0.1:41002", d: "127.0.0.1:41001"},
		{name: "duplicate_b_d", a: "127.0.0.1:41001", b: "127.0.0.1:41002", d: "127.0.0.1:41002"},
		{name: "non_loopback_a", a: "192.0.2.1:41001", b: "127.0.0.1:41002", d: "127.0.0.1:41003"},
		{name: "zero_port_b", a: "127.0.0.1:41001", b: "127.0.0.1:0", d: "127.0.0.1:41003"},
		{name: "ipv6_loopback_d", a: "127.0.0.1:41001", b: "127.0.0.1:41002", d: "[::1]:41003"},
		{name: "non_canonical_port", a: "127.0.0.1:041001", b: "127.0.0.1:41002", d: "127.0.0.1:41003"},
		{name: "empty_addr", a: "", b: "127.0.0.1:41002", d: "127.0.0.1:41003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Error(t, validateDiscoveryGateAddrs(tc.a, tc.b, tc.d))
		})
	}
}

func TestDownlinkDiscoveryInputAndMarkerValidation(t *testing.T) {
	t.Parallel()

	creds, err := testCredentials()
	require.NoError(t, err)
	nopInvoker := func(context.Context, ...string) (string, error) { return downlinkDiscoverySentLine + "\n", nil }

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	require.ErrorContains(t, runDownlinkDiscoveryTo(ctx, nil, nopInvoker, &out), "凭据")
	require.ErrorContains(t, runDownlinkDiscoveryTo(ctx, creds, nil, &out), "调用器")
	require.ErrorContains(t, runDownlinkDiscoveryTo(ctx, creds, nopInvoker, nil), "输出目标")
	require.ErrorContains(t, runDownlinkDiscoveryTo(t.Context(), creds, nopInvoker, &out), "运行期限")
	require.Empty(t, out.String())

	canceled, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	require.ErrorIs(t, writeDownlinkDiscoverySuccessMarker(canceled, &out), context.Canceled)
	require.Empty(t, out.String())

	require.ErrorContains(t, writeDownlinkDiscoverySuccessMarker(t.Context(), nil), "输出目标")

	var nilClient *downlinkClient
	require.ErrorContains(t, nilClient.readNoticeUntilCtx(t.Context(), "发现1"), "未初始化")

	goodPkt := &pkt.Packet{
		Mod:  service.PublicNoticeMod,
		Seq:  service.PublicNoticeSeq,
		Data: []byte("发现1"),
	}
	require.NoError(t, validateDiscoveryPublicNoticePacket(17, goodPkt, "发现1"))
	require.ErrorContains(t, validateDiscoveryPublicNoticePacket(17, goodPkt, "发现2"), "公告正文不符")
	for _, badPkt := range []*pkt.Packet{
		{Mod: service.PublicNoticeMod + 1, Seq: service.PublicNoticeSeq, Data: []byte("发现1")},
		{Mod: service.PublicNoticeMod, Seq: service.PublicNoticeSeq + 1, Data: []byte("发现1")},
		{Mod: service.PublicNoticeMod, Seq: service.PublicNoticeSeq, Obj: 1, Data: []byte("发现1")},
		{Mod: service.PublicNoticeMod, Seq: service.PublicNoticeSeq, DataVersion: 1, Data: []byte("发现1")},
		{Mod: service.PublicNoticeMod, Seq: service.PublicNoticeSeq, Compress: true, Data: []byte("发现1")},
	} {
		require.ErrorContains(t, validateDiscoveryPublicNoticePacket(17, badPkt, "发现1"), "公告包头不符")
	}
	require.ErrorContains(t, validateDiscoveryPublicNoticePacket(17, nil, "发现1"), "为空")
}

func TestValidateEmptyPushReceiptVsWrongScope(t *testing.T) {
	t.Parallel()

	const addr = "127.0.0.1:41009"
	emptyMD := metadata.Pairs(pushv1.TrailerQueued, "0", pushv1.TrailerFailed, "0")
	emptyResp := &pushv1pb.PushResponse{Pushed: false}

	// Valid empty receipt passes both empty-strict and static wrong-scope validators.
	require.NoError(t, validateEmptyPushReceipt(addr, emptyResp, emptyMD, nil))
	require.NoError(t, validateWrongScopePushReceipt(addr, emptyResp, emptyMD, nil))

	// Explicit PermissionDenied / InvalidArgument with x-pantheon-rejected=1:
	// static wrong-scope validator accepts it, but discovery same-color wrong-SID
	// empty validator MUST reject it.
	rejectedMD := metadata.Pairs(pushv1.TrailerRejected, "1")
	for _, code := range []codes.Code{codes.PermissionDenied, codes.InvalidArgument} {
		callErr := status.Error(code, "rejected")
		require.NoError(t, validateWrongScopePushReceipt(addr, nil, rejectedMD, callErr))

		err := validateEmptyPushReceipt(addr, nil, rejectedMD, callErr)
		require.ErrorContains(t, err, "empty")
		var grpcErr interface{ GRPCStatus() *status.Status }
		require.ErrorAs(t, err, &grpcErr)
		require.Equal(t, code, grpcErr.GRPCStatus().Code())
	}

	// Unrejected gRPC errors fail both validators.
	for _, tc := range []struct {
		name string
		tr   metadata.MD
		err  error
	}{
		{name: "permission_denied_without_rejected_trailer", tr: nil, err: status.Error(codes.PermissionDenied, "denied")},
		{name: "unavailable", tr: rejectedMD, err: status.Error(codes.Unavailable, "down")},
	} {
		require.Error(t, validateEmptyPushReceipt(addr, nil, tc.tr, tc.err), tc.name)
		require.Error(t, validateWrongScopePushReceipt(addr, nil, tc.tr, tc.err), tc.name)
	}

	// Non-empty or malformed OK receipts fail both validators.
	for _, tc := range []struct {
		name string
		resp *pushv1pb.PushResponse
		tr   metadata.MD
	}{
		{name: "nil_resp", resp: nil, tr: emptyMD},
		{name: "pushed_true", resp: &pushv1pb.PushResponse{Pushed: true}, tr: emptyMD},
		{name: "queued_nonzero", resp: emptyResp, tr: metadata.Pairs(pushv1.TrailerQueued, "1", pushv1.TrailerFailed, "0")},
		{name: "failed_nonzero", resp: emptyResp, tr: metadata.Pairs(pushv1.TrailerQueued, "0", pushv1.TrailerFailed, "1")},
		{name: "missing_failed", resp: emptyResp, tr: metadata.Pairs(pushv1.TrailerQueued, "0")},
		{name: "duplicate_queued", resp: emptyResp, tr: metadata.Pairs(pushv1.TrailerQueued, "0", pushv1.TrailerQueued, "0", pushv1.TrailerFailed, "0")},
		{name: "ok_with_rejected_trailer", resp: emptyResp, tr: metadata.Pairs(pushv1.TrailerQueued, "0", pushv1.TrailerFailed, "0", pushv1.TrailerRejected, "1")},
	} {
		require.ErrorContains(t, validateEmptyPushReceipt(addr, tc.resp, tc.tr, nil), "非预期投递", tc.name)
		require.ErrorContains(t, validateWrongScopePushReceipt(addr, tc.resp, tc.tr, nil), "非预期投递", tc.name)
	}
}

type chanNoticeClient struct {
	client    *downlinkClient
	packets   chan xnet.Pack
	mu        sync.Mutex
	wake      chan struct{}
	deadline  time.Time
	failErr   error
	entered   chan struct{}
	enterOnce sync.Once
	readDone  chan struct{}
	unblock   <-chan struct{}
}

func newChanNoticeClient(uid int64) *chanNoticeClient {
	c := &chanNoticeClient{
		packets:  make(chan xnet.Pack, 16),
		wake:     make(chan struct{}),
		entered:  make(chan struct{}),
		readDone: make(chan struct{}),
	}
	c.client = &downlinkClient{
		roomClient: &roomClient{
			uid:    uid,
			codec:  &fakeCodec{decode: c.decode},
			cipher: xnet.NewUnCryptor(),
		},
		conn: c,
	}
	return c
}

func (c *chanNoticeClient) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	close(c.wake)
	c.wake = make(chan struct{})
	c.mu.Unlock()
	return nil
}

func (c *chanNoticeClient) fail(err error) {
	c.mu.Lock()
	c.failErr = err
	close(c.wake)
	c.wake = make(chan struct{})
	c.mu.Unlock()
}

func (c *chanNoticeClient) pushNotice(t *testing.T, text string) {
	t.Helper()
	raw, err := proto.Marshal(&pkt.Packet{
		Mod:  service.PublicNoticeMod,
		Seq:  service.PublicNoticeSeq,
		Data: []byte(text),
	})
	require.NoError(t, err)
	c.packets <- raw
}

func (c *chanNoticeClient) decode() (xnet.Pack, func(), error) {
	c.enterOnce.Do(func() {
		close(c.entered)
	})
	for {
		c.mu.Lock()
		dl := c.deadline
		wake := c.wake
		fErr := c.failErr
		unblock := c.unblock
		c.mu.Unlock()
		if fErr != nil {
			select {
			case <-c.readDone:
			default:
				close(c.readDone)
			}
			return nil, nil, fErr
		}

		var timer *time.Timer
		var timerCh <-chan time.Time
		if unblock == nil && !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return nil, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(wait)
			timerCh = timer.C
		}
		select {
		case raw := <-c.packets:
			if timer != nil {
				timer.Stop()
			}
			return raw, func() {}, nil
		case <-unblock:
			if timer != nil {
				timer.Stop()
			}
			select {
			case <-c.readDone:
			default:
				close(c.readDone)
			}
			return nil, nil, os.ErrDeadlineExceeded
		case <-timerCh:
			return nil, nil, os.ErrDeadlineExceeded
		case <-wake:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func TestDownlinkDiscoveryOrchestrationInMemory(t *testing.T) {
	t.Parallel()

	newMockTopo := func() (*downlinkTopology, *chanNoticeClient, *chanNoticeClient, *chanNoticeClient, *chanNoticeClient) {
		c1 := newChanNoticeClient(17)
		cWS := newChanNoticeClient(downlinkWSUID)
		cKCP := newChanNoticeClient(downlinkKCPUID)
		c2 := newChanNoticeClient(82)
		topo := &downlinkTopology{
			c1:   c1.client,
			cWS:  cWS.client,
			cKCP: cKCP.client,
			c2:   c2.client,
		}
		return topo, c1, cWS, cKCP, c2
	}

	t.Run("happy_seven_batches_exact_sequences_and_single_call", func(t *testing.T) {
		t.Parallel()
		topo, c1, cWS, cKCP, c2 := newMockTopo()

		var calls [][]string
		invoke := func(_ context.Context, args ...string) (string, error) {
			calls = append(calls, append([]string(nil), args...))
			for _, text := range downlinkDiscoveryExpectedA() {
				c1.pushNotice(t, text)
				cWS.pushNotice(t, text)
				cKCP.pushNotice(t, text)
			}
			for _, text := range downlinkDiscoveryExpectedB() {
				c2.pushNotice(t, text)
			}
			return downlinkDiscoverySentLine + "\n", nil
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.NoError(t, err)
		require.Len(t, calls, 1)
		require.Equal(t, []string{downlinkDiscoveryFlag, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003"}, calls[0])

		var out bytes.Buffer
		require.NoError(t, finishDownlinkDiscovery(ctx, topo, &out, nil))
		require.Equal(t, downlinkDiscoveryOKLine+"\n", out.String())
	})

	t.Run("missing_notice_fails_via_drain_timer", func(t *testing.T) {
		t.Parallel()
		topo, c1, cWS, cKCP, c2 := newMockTopo()

		invoke := func(_ context.Context, _ ...string) (string, error) {
			for _, text := range []string{"发现1", "发现2", "发现5"} {
				c1.pushNotice(t, text)
				cWS.pushNotice(t, text)
				cKCP.pushNotice(t, text)
			}
			for _, text := range downlinkDiscoveryExpectedB() {
				c2.pushNotice(t, text)
			}
			return downlinkDiscoverySentLine + "\n", nil
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 80*time.Millisecond)
		require.ErrorContains(t, err, "发现7")
		require.ErrorIs(t, err, errDiscoveryDrainTimeout)
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("wrong_order_cancels_invoke_and_fails", func(t *testing.T) {
		t.Parallel()
		topo, c1, _, _, _ := newMockTopo()

		invoke := func(callCtx context.Context, _ ...string) (string, error) {
			c1.pushNotice(t, "发现1")
			c1.pushNotice(t, "发现5")
			<-callCtx.Done()
			return "", callCtx.Err()
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.ErrorContains(t, err, "公告正文不符")
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("bad_stdout_and_invoker_error_wake_readers", func(t *testing.T) {
		t.Parallel()
		for _, badOut := range []string{"", downlinkDiscoverySentLine, downlinkDiscoverySentLine + "\r\n", "extra\n" + downlinkDiscoverySentLine + "\n"} {
			topo, _, _, _, _ := newMockTopo()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			err := runDiscoveryInvokeAndReaders(ctx, topo, func(context.Context, ...string) (string, error) {
				return badOut, nil
			}, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
			cancel()
			require.ErrorContains(t, err, downlinkDiscoverySentLine)
			require.NotErrorIs(t, err, context.Canceled)
		}

		topo, _, _, _, _ := newMockTopo()
		wantErr := errors.New("sibling failed")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := runDiscoveryInvokeAndReaders(ctx, topo, func(context.Context, ...string) (string, error) {
			return "", wantErr
		}, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.ErrorIs(t, err, wantErr)
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("parent_cancel_after_reader_eof_preserves_both_errors", func(t *testing.T) {
		t.Parallel()
		topo, c1, _, _, _ := newMockTopo()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		invoke := func(callCtx context.Context, _ ...string) (string, error) {
			// Force TCP reader to return EOF first before parent ctx cancels,
			// deterministically reproducing errgroup first-error masking.
			c1.fail(io.EOF)
			<-c1.readDone
			<-callCtx.Done()
			cancel()
			return "", callCtx.Err()
		}

		err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.ErrorIs(t, err, io.EOF)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("parent_deadline_after_reader_eof_preserves_both_errors", func(t *testing.T) {
		t.Parallel()
		topo, c1, _, _, _ := newMockTopo()
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()

		invoke := func(callCtx context.Context, _ ...string) (string, error) {
			c1.fail(io.EOF)
			<-c1.readDone
			<-ctx.Done()
			return "", callCtx.Err()
		}

		err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.ErrorIs(t, err, io.EOF)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("invoker_real_error_racing_reader_eof_preserves_both_without_child_cancel", func(t *testing.T) {
		t.Parallel()
		topo, c1, _, _, _ := newMockTopo()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		wantErr := errors.New("roma-broadcast exited 1")
		invoke := func(callCtx context.Context, _ ...string) (string, error) {
			c1.fail(io.EOF)
			<-c1.readDone
			<-callCtx.Done()
			return "", wantErr
		}

		err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.ErrorIs(t, err, io.EOF)
		require.ErrorIs(t, err, wantErr)
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("invoker_bad_stdout_racing_reader_eof_preserves_both_without_child_cancel", func(t *testing.T) {
		t.Parallel()
		topo, c1, _, _, _ := newMockTopo()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		invoke := func(callCtx context.Context, _ ...string) (string, error) {
			c1.fail(io.EOF)
			<-c1.readDone
			<-callCtx.Done()
			return "WRONG\n", nil
		}

		err := runDiscoveryInvokeAndReaders(ctx, topo, invoke, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.ErrorIs(t, err, io.EOF)
		require.ErrorContains(t, err, downlinkDiscoverySentLine)
		require.NotErrorIs(t, err, context.Canceled)
	})

	t.Run("terminal_quiet_parent_cancel_after_eof_preserves_both_errors", func(t *testing.T) {
		t.Parallel()
		c1 := newChanNoticeClient(17)
		cWS := newChanNoticeClient(downlinkWSUID)
		cKCP := newChanNoticeClient(downlinkKCPUID)
		c2 := newChanNoticeClient(82)
		cWC := newChanNoticeClient(101)
		cWSID := newChanNoticeClient(102)
		cancelDone := make(chan struct{})
		for _, peer := range []*chanNoticeClient{cWS, cKCP, c2, cWC, cWSID} {
			peer.unblock = cancelDone
		}
		topo := &downlinkTopology{
			c1:          c1.client,
			cWS:         cWS.client,
			cKCP:        cKCP.client,
			c2:          c2.client,
			cWrongColor: cWC.client,
			cWrongSID:   cWSID.client,
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		go func() {
			defer close(cancelDone)
			// Wait until both c1 and peer c2 are parked inside decode() past ctx.Err(),
			// so verifyDiscoveryTerminalQuiet cannot finish before parent cancel completes.
			<-c1.entered
			<-c2.entered
			c1.fail(io.EOF)
			<-c1.readDone
			cancel()
		}()

		err := verifyDiscoveryTerminalQuiet(ctx, topo, 5*time.Second)
		<-cancelDone
		require.ErrorIs(t, err, io.EOF)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("terminal_quiet_peer_cancel_first_still_preserves_reader_eof", func(t *testing.T) {
		t.Parallel()
		c1 := newChanNoticeClient(17)
		cWS := newChanNoticeClient(downlinkWSUID)
		cKCP := newChanNoticeClient(downlinkKCPUID)
		c2 := newChanNoticeClient(82)
		cWC := newChanNoticeClient(101)
		cWSID := newChanNoticeClient(102)
		peerCancelUnblock := make(chan struct{})
		for _, peer := range []*chanNoticeClient{cWS, cKCP, c2, cWC, cWSID} {
			peer.unblock = peerCancelUnblock
		}
		topo := &downlinkTopology{
			c1:          c1.client,
			cWS:         cWS.client,
			cKCP:        cKCP.client,
			c2:          c2.client,
			cWrongColor: cWC.client,
			cWrongSID:   cWSID.client,
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		driverDone := make(chan struct{})
		go func() {
			defer close(driverDone)
			<-c1.entered
			<-c2.entered
			// Cancel parent ctx and unblock c2 first so c2 reports context.Canceled
			// before c1 returns io.EOF; both errors must remain in the chain.
			cancel()
			close(peerCancelUnblock)
			<-c2.readDone
			c1.fail(io.EOF)
		}()

		err := verifyDiscoveryTerminalQuiet(ctx, topo, 5*time.Second)
		<-driverDone
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, io.EOF)
	})

	t.Run("finish_emits_no_marker_on_close_error_or_cancel", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("close failed")
		var out bytes.Buffer
		err := finishDownlinkDiscovery(t.Context(), &downlinkTopology{}, &out, func() error { return wantErr })
		require.ErrorIs(t, err, wantErr)
		require.Empty(t, out.String())

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		err = finishDownlinkDiscovery(canceled, &downlinkTopology{}, &out, nil)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, out.String())
	})
}

func fakeDiscoverySevenBatchesInvoker(t *testing.T) downlinkInvoker {
	t.Helper()
	return func(callCtx context.Context, args ...string) (string, error) {
		require.Len(t, args, 4)
		require.Equal(t, downlinkDiscoveryFlag, args[0])
		aAddr, bAddr, dAddr := args[1], args[2], args[3]
		require.NoError(t, validateDiscoveryGateAddrs(aAddr, bAddr, dAddr))

		// Batch 1: only A -> queued (3 sessions: TCP + WS + KCP)
		st, q, f, err := pushOneDownlink(callCtx, aAddr, "发现1")
		require.NoError(t, err)
		require.Equal(t, "queued", st)
		require.Equal(t, 3, q)
		require.Zero(t, f)

		// Batch 2: A + B -> queued, queued
		st, q, f, err = pushOneDownlink(callCtx, aAddr, "发现2")
		require.NoError(t, err)
		require.Equal(t, "queued", st)
		require.Equal(t, 3, q)
		require.Zero(t, f)
		st, q, f, err = pushOneDownlink(callCtx, bAddr, "发现2")
		require.NoError(t, err)
		require.Equal(t, "queued", st)
		require.Equal(t, 1, q)
		require.Zero(t, f)

		// Batch 3: only B -> queued
		st, q, f, err = pushOneDownlink(callCtx, bAddr, "发现3")
		require.NoError(t, err)
		require.Equal(t, "queued", st)
		require.Equal(t, 1, q)
		require.Zero(t, f)

		// Batch 4 ("发现4"): empty snapshot -> no RPC sent

		// Batch 5: A' (same addr A, new boot) + D (stale/unlistened) -> queued, unknown
		st, q, f, err = pushOneDownlink(callCtx, aAddr, "发现5")
		require.NoError(t, err)
		require.Equal(t, "queued", st)
		require.Equal(t, 3, q)
		require.Zero(t, f)
		st, _, _, err = pushOneDownlink(callCtx, dAddr, "发现5")
		require.Error(t, err)
		require.Equal(t, "unknown", st)

		// Batch 6 ("发现6"): discovery error -> no RPC sent

		// Batch 7: only A' -> queued
		st, q, f, err = pushOneDownlink(callCtx, aAddr, "发现7")
		require.NoError(t, err)
		require.Equal(t, "queued", st)
		require.Equal(t, 3, q)
		require.Zero(t, f)

		return downlinkDiscoverySentLine + "\n", nil
	}
}

//nolint:paralleltest // runDownlinkDiscoveryTo mutates process-wide profile endpoint
func TestDownlinkDiscoveryEndToEnd(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var calls [][]string
	base := fakeDiscoverySevenBatchesInvoker(t)
	invoker := func(callCtx context.Context, args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		return base(callCtx, args...)
	}

	var out bytes.Buffer
	require.NoError(t, runDownlinkDiscoveryToWithOptions(ctx, creds, invoker, &out, downlinkDiscoveryOptions{
		quietWindow: 120 * time.Millisecond,
	}))
	require.Len(t, calls, 1)
	require.Len(t, calls[0], 4)
	require.Equal(t, downlinkDiscoveryFlag, calls[0][0])
	require.NoError(t, validateDiscoveryGateAddrs(calls[0][1], calls[0][2], calls[0][3]))
	require.Equal(t, downlinkDiscoveryOKLine+"\n", out.String())
}

//nolint:paralleltest // runDownlinkDiscoveryToWithOptions mutates process-wide profile endpoint
func TestDownlinkDiscoveryRejectsBadSiblingStdout(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		badOut string
	}{
		{name: "empty", badOut: ""},
		{name: "missing_lf", badOut: downlinkDiscoverySentLine},
		{name: "crlf", badOut: downlinkDiscoverySentLine + "\r\n"},
		{name: "extra_prefix", badOut: "noise\n" + downlinkDiscoverySentLine + "\n"},
		{name: "wrong_marker", badOut: "WRONG\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			base := fakeDiscoverySevenBatchesInvoker(t)
			invoker := func(callCtx context.Context, args ...string) (string, error) {
				_, callErr := base(callCtx, args...)
				require.NoError(t, callErr)
				return tc.badOut, nil
			}

			var out bytes.Buffer
			err := runDownlinkDiscoveryToWithOptions(ctx, creds, invoker, &out, downlinkDiscoveryOptions{
				quietWindow: 80 * time.Millisecond,
				drainWait:   200 * time.Millisecond,
			})
			require.ErrorContains(t, err, downlinkDiscoverySentLine)
			require.Empty(t, out.String())
		})
	}
}

//nolint:paralleltest // runDownlinkDiscoveryToWithOptions mutates process-wide profile endpoint
func TestDownlinkDiscoveryRejectsInvokerErrorAndCancel(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	t.Run("invoker_error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		wantErr := errors.New("roma-broadcast failed")
		var out bytes.Buffer
		err := runDownlinkDiscoveryToWithOptions(ctx, creds, func(context.Context, ...string) (string, error) {
			return "", wantErr
		}, &out, downlinkDiscoveryOptions{
			quietWindow: 80 * time.Millisecond,
			drainWait:   200 * time.Millisecond,
		})
		require.ErrorIs(t, err, wantErr)
		require.NotErrorIs(t, err, context.Canceled)
		require.Empty(t, out.String())
	})

	t.Run("context_canceled_during_invoke", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		var out bytes.Buffer
		err := runDownlinkDiscoveryToWithOptions(ctx, creds, func(callCtx context.Context, _ ...string) (string, error) {
			cancel()
			<-callCtx.Done()
			return "", callCtx.Err()
		}, &out, downlinkDiscoveryOptions{
			quietWindow: 80 * time.Millisecond,
			drainWait:   200 * time.Millisecond,
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, out.String())
	})
}

//nolint:paralleltest // runDownlinkDiscoveryToWithOptions mutates process-wide profile endpoint
func TestDownlinkDiscoveryDetectsSequenceAndExtraViolations(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	t.Run("missing_notice_on_A_fails_fast_after_invoke", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		invoker := func(callCtx context.Context, args ...string) (string, error) {
			aAddr, bAddr := args[1], args[2]
			for _, text := range []string{"发现1", "发现2", "发现5"} {
				_, _, _, pushErr := pushOneDownlink(callCtx, aAddr, text)
				require.NoError(t, pushErr)
			}
			for _, text := range []string{"发现2", "发现3"} {
				_, _, _, pushErr := pushOneDownlink(callCtx, bAddr, text)
				require.NoError(t, pushErr)
			}
			return downlinkDiscoverySentLine + "\n", nil
		}

		var out bytes.Buffer
		err := runDownlinkDiscoveryToWithOptions(ctx, creds, invoker, &out, downlinkDiscoveryOptions{
			quietWindow: 80 * time.Millisecond,
			drainWait:   150 * time.Millisecond,
		})
		require.ErrorContains(t, err, "发现7")
		require.Empty(t, out.String())
	})

	t.Run("wrong_order_on_A_rejected", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		invoker := func(callCtx context.Context, args ...string) (string, error) {
			aAddr := args[1]
			_, _, _, _ = pushOneDownlink(callCtx, aAddr, "发现1")
			_, _, _, _ = pushOneDownlink(callCtx, aAddr, "发现5")
			return downlinkDiscoverySentLine + "\n", nil
		}

		var out bytes.Buffer
		err := runDownlinkDiscoveryToWithOptions(ctx, creds, invoker, &out, downlinkDiscoveryOptions{
			quietWindow: 80 * time.Millisecond,
			drainWait:   500 * time.Millisecond,
		})
		require.ErrorContains(t, err, "公告正文不符")
		require.Empty(t, out.String())
	})

	t.Run("unregistered_B_extra_delivery_rejected_by_quiet_window", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		base := fakeDiscoverySevenBatchesInvoker(t)
		invoker := func(callCtx context.Context, args ...string) (string, error) {
			outStr, callErr := base(callCtx, args...)
			require.NoError(t, callErr)
			// Simulate stale B erroneously receiving batch 7.
			_, _, _, pushErr := pushOneDownlink(callCtx, args[2], "发现7")
			require.NoError(t, pushErr)
			return outStr, nil
		}

		var out bytes.Buffer
		err := runDownlinkDiscoveryToWithOptions(ctx, creds, invoker, &out, downlinkDiscoveryOptions{
			quietWindow: 120 * time.Millisecond,
			drainWait:   200 * time.Millisecond,
		})
		require.ErrorContains(t, err, "非预期下行包")
		require.Empty(t, out.String())
	})
}

//nolint:paralleltest // runDownlinkDiscoveryToWithOptions mutates process-wide profile endpoint
func TestDownlinkDiscoveryCloseErrorEmitsNoSuccessMarker(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	wantCloseErr := errors.New("injected discovery close error")
	var out bytes.Buffer
	err = runDownlinkDiscoveryToWithOptions(ctx, creds, fakeDiscoverySevenBatchesInvoker(t), &out, downlinkDiscoveryOptions{
		quietWindow: 100 * time.Millisecond,
		afterClose:  func() error { return wantCloseErr },
	})
	require.ErrorIs(t, err, wantCloseErr)
	require.Empty(t, out.String())
}

//nolint:paralleltest // startDownlinkGatewayForDomain uses process-wide security credentials
func TestDownlinkDiscoveryWrongSIDRequiresEmptyReceipt(t *testing.T) {
	creds, err := testCredentials()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	until := time.Now().Add(10 * time.Second)

	wrongSIDDomain := gatewayDomain{sid: downlinkWrongSID, color: downlinkTargetColor, zone: demoZone}
	gwWrongSID, err := startDownlinkGatewayForDomain(ctx, until, wrongSIDDomain)
	require.NoError(t, err)
	defer func() { require.NoError(t, gwWrongSID.stop()) }()

	ticket, err := creds.issuePositiveTicket(102, wrongSIDDomain.sid, wrongSIDDomain.color)
	require.NoError(t, err)
	cWrongSID, closeWrongSID, err := dialDownlinkClient(ctx, gwWrongSID.tcpAddr, 102, wrongSIDDomain.sid, ticket, creds.clientKey, creds.serverKey)
	require.NoError(t, err)
	defer closeWrongSID()
	require.NoError(t, waitBroadcastSession(ctx, gwWrongSID.svc, wrongSIDDomain.color, wrongSIDDomain.sid))

	// Legitimate same-color wrong-SID call MUST succeed with empty (0 queued, 0 failed, pushed=false)
	// and never deliver any packet to cWrongSID.
	require.NoError(t, verifyEmptyScopePush(ctx, gwWrongSID.grpcAddr, downlinkTargetColor, downlinkTargetSID, "发现1"))
	require.NoError(t, cWrongSID.expectNoPacket(ctx, 100*time.Millisecond))

	// Counterexample 1: InvalidArgument + x-pantheon-rejected=1 is accepted by static verifyWrongScopePush
	// but MUST be rejected by verifyEmptyScopePush.
	require.NoError(t, verifyWrongScopePush(ctx, gwWrongSID.grpcAddr, "BAD_COLOR", downlinkTargetSID, "发现1"))
	invalidErr := verifyEmptyScopePush(ctx, gwWrongSID.grpcAddr, "BAD_COLOR", downlinkTargetSID, "发现1")
	require.ErrorContains(t, invalidErr, "empty")
	var invalidGRPC interface{ GRPCStatus() *status.Status }
	require.ErrorAs(t, invalidErr, &invalidGRPC)
	require.Equal(t, codes.InvalidArgument, invalidGRPC.GRPCStatus().Code())

	// Counterexample 2: PermissionDenied + x-pantheon-rejected=1 (non-allowlisted caller)
	// is accepted by static verifyWrongScopePush but MUST be rejected by verifyEmptyScopePush.
	deniedGate, deniedWithdraw := probe.NewLoopbackGate("", "downlink", until)
	defer deniedWithdraw()
	deniedLis, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	deniedAddr := deniedLis.Addr().String()
	deniedPS, err := pushv1.NewPushServiceWithCallers(
		slog.New(slog.DiscardHandler),
		gwWrongSID.svc,
		deniedGate,
		[]netip.Addr{netip.AddrFrom4([4]byte{192, 0, 2, 1})},
	)
	require.NoError(t, err)
	deniedSrv := gateserver.NewGRPCServer(
		&conf.Server{Grpc: &conf.Server_GRPC{Network: "tcp4", Addr: deniedAddr}},
		slog.New(slog.DiscardHandler),
		deniedPS,
		deniedGate,
	)
	serveErr := make(chan error, 1)
	go func() {
		sErr := deniedSrv.Serve(deniedLis)
		if sErr != nil && !errors.Is(sErr, grpcgo.ErrServerStopped) && !errors.Is(sErr, net.ErrClosed) {
			serveErr <- sErr
			return
		}
		serveErr <- nil
	}()
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer stopCancel()
		require.NoError(t, deniedSrv.Stop(stopCtx))
		require.NoError(t, <-serveErr)
	}()

	require.NoError(t, verifyWrongScopePush(ctx, deniedAddr, downlinkTargetColor, downlinkTargetSID, "发现1"))
	deniedErr := verifyEmptyScopePush(ctx, deniedAddr, downlinkTargetColor, downlinkTargetSID, "发现1")
	require.ErrorContains(t, deniedErr, "empty")
	var deniedGRPC interface{ GRPCStatus() *status.Status }
	require.ErrorAs(t, deniedErr, &deniedGRPC)
	require.Equal(t, codes.PermissionDenied, deniedGRPC.GRPCStatus().Code())
	require.NoError(t, cWrongSID.expectNoPacket(ctx, 100*time.Millisecond))

	// Counterexample 3: matching delivery (queued=1) MUST be rejected by verifyEmptyScopePush.
	require.ErrorContains(t, verifyEmptyScopePush(ctx, gwWrongSID.grpcAddr, wrongSIDDomain.color, wrongSIDDomain.sid, "二服公告"), "非预期投递")
	require.NoError(t, cWrongSID.readNotice(ctx, "二服公告"))
}
