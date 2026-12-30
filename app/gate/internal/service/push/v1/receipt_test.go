package v1

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	pushv1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type stubBroadcaster struct {
	fn func(ctx context.Context, color string, sid int64, pack xnet.Pack) (int, int, error)
}

func (b stubBroadcaster) BroadcastPublicNotice(ctx context.Context, color string, sid int64, pack xnet.Pack) (int, int, error) {
	return b.fn(ctx, color, sid, pack)
}

func TestPushServiceResultTrailers(t *testing.T) {
	t.Parallel()

	g := admission.New()
	until := time.Now().Add(10 * time.Second)
	for _, check := range []admission.Check{
		admission.Registration, admission.Player, admission.Room, admission.Publication,
	} {
		g.ReportUntil(check, until, nil)
	}

	var (
		qOut         int
		fOut         int
		errOut       error
		invalidCalls atomic.Int32
	)
	ps, err := newPushServiceWithBroadcaster(
		slog.New(slog.DiscardHandler),
		stubBroadcaster{fn: func(_ context.Context, color string, sid int64, pack xnet.Pack) (int, int, error) {
			if color != "blue" || sid != 1 || len(pack) == 0 {
				invalidCalls.Add(1)
			}
			return qOut, fOut, errOut
		}},
		g,
		[]netip.Addr{netip.MustParseAddr("127.0.0.1")},
	)
	require.NoError(t, err)

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	pushv1.RegisterPushServiceServer(srv, ps)
	go func() {
		if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve grpc: %v", err)
		}
	}()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(
		"passthrough:///"+lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithNoProxy(),
		grpc.WithDisableRetry(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	client := pushv1.NewPushServiceClient(conn)
	ctx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs(
		MetadataColor, "blue",
		MetadataSID, "1",
	))
	req := &pushv1.PushRequest{
		Body: &pushv1.PushBody{
			Mod:         service.PublicNoticeMod,
			Seq:         service.PublicNoticeSeq,
			Obj:         0,
			DataVersion: 0,
			Data:        []byte("公告一"),
		},
	}

	for _, tc := range []struct {
		name       string
		q, f       int
		wantPushed bool
		wantQ      string
		wantF      string
	}{
		{name: "queued", q: 2, f: 0, wantPushed: true, wantQ: "2", wantF: "0"},
		{name: "empty", q: 0, f: 0, wantPushed: false, wantQ: "0", wantF: "0"},
		{name: "partial", q: 1, f: 1, wantPushed: false, wantQ: "1", wantF: "1"},
		{name: "failed", q: 0, f: 2, wantPushed: false, wantQ: "0", wantF: "2"},
	} {
		qOut, fOut, errOut = tc.q, tc.f, nil
		var tr metadata.MD
		resp, callErr := client.Push(ctx, req, grpc.Trailer(&tr))
		require.NoError(t, callErr, tc.name)
		require.NotNil(t, resp, tc.name)
		require.Equal(t, tc.wantPushed, resp.Pushed, tc.name)
		require.Equal(t, []string{tc.wantQ}, tr.Get(TrailerQueued), tc.name)
		require.Equal(t, []string{tc.wantF}, tr.Get(TrailerFailed), tc.name)
		require.Empty(t, tr.Get(TrailerRejected), tc.name)
	}

	// Drain error before enqueue returns Unavailable with no trailers.
	qOut, fOut, errOut = 0, 0, admission.ErrClosed
	var tr metadata.MD
	resp, err := client.Push(ctx, req, grpc.Trailer(&tr))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, resp)
	require.Empty(t, tr.Get(TrailerRejected))
	require.Empty(t, tr.Get(TrailerQueued))
	require.Empty(t, tr.Get(TrailerFailed))

	// Batch concurrency limit returns Unavailable with no trailers.
	qOut, fOut, errOut = 0, 0, service.ErrBroadcastBusy
	tr = nil
	resp, err = client.Push(ctx, req, grpc.Trailer(&tr))
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, resp)
	require.Empty(t, tr.Get(TrailerRejected))
	require.Empty(t, tr.Get(TrailerQueued))
	require.Empty(t, tr.Get(TrailerFailed))

	// Real deadline/cancel returns DeadlineExceeded/Canceled (unknown, no trailers).
	for _, tc := range []struct {
		name     string
		err      error
		wantCode codes.Code
	}{
		{name: "deadline", err: context.DeadlineExceeded, wantCode: codes.DeadlineExceeded},
		{name: "canceled", err: context.Canceled, wantCode: codes.Canceled},
	} {
		qOut, fOut, errOut = 0, 0, tc.err
		tr = nil
		resp, callErr := client.Push(ctx, req, grpc.Trailer(&tr))
		require.Equal(t, tc.wantCode, status.Code(callErr), tc.name)
		require.Nil(t, resp, tc.name)
		require.Empty(t, tr.Get(TrailerRejected), tc.name)
		require.Empty(t, tr.Get(TrailerQueued), tc.name)
		require.Empty(t, tr.Get(TrailerFailed), tc.name)
	}
	require.Zero(t, invalidCalls.Load())
}
