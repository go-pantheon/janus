package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"github.com/stretchr/testify/require"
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

type chanNoticeClient struct {
	client   *downlinkClient
	packets  chan xnet.Pack
	mu       sync.Mutex
	wake     chan struct{}
	deadline time.Time
}

func newChanNoticeClient(uid int64) *chanNoticeClient {
	c := &chanNoticeClient{
		packets: make(chan xnet.Pack, 16),
		wake:    make(chan struct{}),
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
	for {
		c.mu.Lock()
		dl := c.deadline
		wake := c.wake
		c.mu.Unlock()

		var timer *time.Timer
		var timerCh <-chan time.Time
		if !dl.IsZero() {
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
		}

		topo, _, _, _, _ := newMockTopo()
		wantErr := errors.New("sibling failed")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := runDiscoveryInvokeAndReaders(ctx, topo, func(context.Context, ...string) (string, error) {
			return "", wantErr
		}, "127.0.0.1:41001", "127.0.0.1:41002", "127.0.0.1:41003", 200*time.Millisecond)
		require.ErrorIs(t, err, wantErr)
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
