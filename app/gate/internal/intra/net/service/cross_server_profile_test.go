package service

import (
	"context"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	climsg "github.com/go-pantheon/janus/gen/api/client/message"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gatev1 "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

type fakeCrossProfileClient struct {
	calls   atomic.Int32
	fn      func(ctx context.Context, in *playerv1.ReadCrossServerSelfProfileRequest) (*playerv1.ReadCrossServerSelfProfileResponse, error)
	lastMD  grpcmd.MD
	lastReq *playerv1.ReadCrossServerSelfProfileRequest
	lastCtx context.Context
}

func (f *fakeCrossProfileClient) ReadCrossServerSelfProfile(ctx context.Context, in *playerv1.ReadCrossServerSelfProfileRequest, _ ...grpc.CallOption) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
	f.calls.Add(1)
	md, _ := grpcmd.FromOutgoingContext(ctx)
	f.lastMD = md.Copy()
	f.lastReq = proto.CloneOf(in)
	f.lastCtx = ctx
	if f.fn != nil {
		return f.fn(ctx, in)
	}
	return &playerv1.ReadCrossServerSelfProfileResponse{Sid: in.GetTargetSid(), Name: "Alice7"}, nil
}

type crossProfileWorker struct {
	routeWorker
	svc         *Service
	ss          xnet.Session
	out         []xnet.Pack
	guards      []xnet.WriteGuard
	tunnelCalls atomic.Int32
	pushErr     error
	autoWrite   bool
}

func (w *crossProfileWorker) Tunnel(ctx context.Context, mod int32, oid int64) (xnet.Tunnel, error) {
	w.tunnelCalls.Add(1)
	tp, _, err := w.svc.TunnelType(mod)
	if err != nil {
		return nil, err
	}
	app, err := w.svc.CreateAppTunnel(ctx, w.ss, tp, oid, w)
	if err != nil {
		return nil, err
	}
	return &cachedRoom{AppTunnel: app}, nil
}

func (w *crossProfileWorker) PushGuarded(_ context.Context, data xnet.Pack, guard xnet.WriteGuard) error {
	if w.pushErr != nil {
		return w.pushErr
	}
	w.out = append(w.out, data)
	w.guards = append(w.guards, guard)
	if w.autoWrite && guard.AfterWrite != nil {
		guard.AfterWrite(nil)
	}
	return nil
}

func decodeCrossProfileReply(t *testing.T, raw xnet.Pack) (*clipkt.Packet, *climsg.SCCrossServerProfile) {
	t.Helper()
	var pkt clipkt.Packet
	require.NoError(t, proto.Unmarshal(raw, &pkt))
	var sc climsg.SCCrossServerProfile
	require.NoError(t, proto.Unmarshal(pkt.Data, &sc))
	return &pkt, &sc
}

func TestMultiSIDAndProfileTargetsEnvValidation(t *testing.T) {
	t.Setenv(MultiSIDEnv, "1")
	require.NoError(t, os.Unsetenv(MultiSIDEnv))
	t.Setenv(ProfileTargetsEnv, "7")
	require.NoError(t, os.Unsetenv(ProfileTargetsEnv))

	enabled, err := MultiSIDEnabled()
	require.NoError(t, err)
	require.False(t, enabled)

	targets, err := ResolveProfileTargetsFromEnv(1, false)
	require.NoError(t, err)
	require.Empty(t, targets)

	const rawSentinel = "SECRET_MULTI_SID_VAL"
	for _, bad := range []string{"", "0", " ", " 1", "1 ", "01", "true", "false", "2", rawSentinel} {
		t.Setenv(MultiSIDEnv, bad)
		_, err := MultiSIDEnabled()
		require.Error(t, err, "bad=%q", bad)
		require.NotContains(t, err.Error(), rawSentinel)
	}

	t.Setenv(MultiSIDEnv, "1")
	enabled, err = MultiSIDEnabled()
	require.NoError(t, err)
	require.True(t, enabled)

	// Single-server mode forbids PANTHEON_PROFILE_TARGETS even if value looks valid.
	t.Setenv(ProfileTargetsEnv, "7")
	_, err = ResolveProfileTargetsFromEnv(1, false)
	require.Error(t, err)

	// Multi-SID mode accepts canonical unique positive non-self targets sorted ascending.
	t.Setenv(ProfileTargetsEnv, "9,7,2")
	targets, err = ResolveProfileTargetsFromEnv(1, true)
	require.NoError(t, err)
	require.Equal(t, []int64{2, 7, 9}, targets)

	// Rejects empty, whitespace, non-canonical, zero/negative, duplicate, and self SID without leaking raw value.
	const targetSentinel = "SECRET_TARGET_999"
	for _, bad := range []string{
		"", " ", " 7", "7 ", "7, 8", "7,", ",7", "7,,8",
		"0", "-7", "+7", "07", "9223372036854775808",
		"1", "7,1", "7,7", "7,8,7", targetSentinel,
	} {
		t.Setenv(ProfileTargetsEnv, bad)
		_, err := ResolveProfileTargetsFromEnv(1, true)
		require.Error(t, err, "bad=%q", bad)
		require.NotContains(t, err.Error(), targetSentinel)
	}
}

func TestNewGatewayServiceForDomainWithCrossProfileValidation(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	label := &conf.Label{Color: "blue", Zone: 1}

	svc, err := NewGatewayServiceForDomainWithCrossProfile(logger, label, nil, nil, nil, nil, 1, "blue", 1, CrossServerProfileConfig{
		MultiSID: true,
		Targets:  []int64{9, 7},
		Client:   &fakeCrossProfileClient{},
	})
	require.NoError(t, err)
	require.True(t, svc.MultiSID())
	require.Equal(t, []int64{7, 9}, svc.ProfileTargets())

	// Single-server mode forbids targets.
	_, err = NewGatewayServiceForDomainWithCrossProfile(logger, label, nil, nil, nil, nil, 1, "blue", 1, CrossServerProfileConfig{
		MultiSID: false,
		Targets:  []int64{7},
	})
	require.Error(t, err)

	// Reject self, duplicate, zero, and negative targets.
	for _, badTargets := range [][]int64{{1}, {7, 1}, {7, 7}, {0}, {-7}} {
		_, err = NewGatewayServiceForDomainWithCrossProfile(logger, label, nil, nil, nil, nil, 1, "blue", 1, CrossServerProfileConfig{
			MultiSID: true,
			Targets:  badTargets,
		})
		require.Error(t, err, "badTargets=%v", badTargets)
	}
}

func TestCrossServerProfileSuccessMetadataAndReplyIsolation(t *testing.T) {
	t.Parallel()

	client := &fakeCrossProfileClient{
		fn: func(_ context.Context, in *playerv1.ReadCrossServerSelfProfileRequest) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
			return &playerv1.ReadCrossServerSelfProfileResponse{Sid: in.TargetSid, Name: "NovaS7"}, nil
		},
	}
	svc, err := NewGatewayServiceForDomainWithCrossProfile(
		slog.New(slog.DiscardHandler),
		&conf.Label{Color: "blue", Zone: 1},
		nil,
		&playerBindClient{stream: new(playerBindStream)},
		nil,
		nil,
		1, "blue", 1,
		CrossServerProfileConfig{MultiSID: true, Targets: []int64{7}, Client: client},
	)
	require.NoError(t, err)
	svc.grpcEndpoint = func() string { return "127.0.0.1:9100" }
	require.Equal(t, CrossServerProfileTimeout, svc.crossProfileTimeoutDuration())

	rawSS := xnet.NewSession(
		1114368, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE),
		xnet.WithSID(1),
	)
	rawSS.SetClientIP("192.0.2.10")
	ss := svc.routes.Authenticated(t.Context(), rawSS)
	require.NoError(t, svc.OnConnected(t.Context(), ss))
	w := &crossProfileWorker{svc: svc, ss: ss}

	// Pass dirty incoming metadata on parent ctx to prove gateway constructs clean single-value metadata.
	dirtyCtx := grpcmd.AppendToOutgoingContext(t.Context(),
		xcontext.CtxUID, "999", xcontext.CtxSID, "7", xcontext.CtxStatus, "3", xcontext.CtxColor, "red",
	)
	reqPkt := &clipkt.Packet{
		Mod:     int32(climod.ModuleID_User),
		Seq:     int32(cliseq.UserSeq_CrossServerProfile),
		Obj:     999999, // ignored; normalized to session UID
		RouteId: 0,
		Index:   42,
		ConnId:  7,
		Data:    encode(t, &climsg.CSCrossServerProfile{TargetSid: 7}),
	}
	require.NoError(t, svc.Handle(dirtyCtx, ss, w, encode(t, reqPkt)))

	require.Equal(t, int32(1), client.calls.Load())
	require.Zero(t, w.tunnelCalls.Load(), "cross-server profile must never open or touch Player tunnel")
	require.Equal(t, int64(7), client.lastReq.GetTargetSid())
	require.Equal(t, []string{"1"}, client.lastMD.Get(xcontext.CtxStatus))
	require.Equal(t, []string{"1114368"}, client.lastMD.Get(xcontext.CtxUID))
	require.Equal(t, []string{"1114368"}, client.lastMD.Get(xcontext.CtxOID))
	require.Equal(t, []string{"1"}, client.lastMD.Get(xcontext.CtxSID))
	require.Equal(t, []string{"blue"}, client.lastMD.Get(xcontext.CtxColor))
	require.Equal(t, []string{"192.0.2.10"}, client.lastMD.Get(xcontext.CtxClientIP))
	require.Equal(t, []string{"127.0.0.1:9100#5"}, client.lastMD.Get(xcontext.CtxReferer))
	require.Equal(t, []string{"127.0.0.1:9100#5"}, client.lastMD.Get(xcontext.CtxGateReferer))

	_, hasDeadline := client.lastCtx.Deadline()
	require.True(t, hasDeadline)

	require.Len(t, w.out, 1)
	pkt, sc := decodeCrossProfileReply(t, w.out[0])
	require.False(t, pkt.Compress)
	require.Equal(t, int32(climod.ModuleID_User), pkt.Mod)
	require.Equal(t, int32(cliseq.UserSeq_CrossServerProfile), pkt.Seq)
	require.Equal(t, int64(1114368), pkt.Obj)
	require.Zero(t, pkt.RouteId)
	require.Equal(t, int32(42), pkt.Index)
	require.Equal(t, int32(7), pkt.ConnId)
	require.Equal(t, climsg.SCCrossServerProfile_Succeeded, sc.Code)
	require.Equal(t, int64(7), sc.TargetSid)
	require.Equal(t, "NovaS7", sc.Name)
	require.True(t, w.guards[0].BeforeWrite())
}

func TestCrossServerProfileForgedAndMalformedPacketsRejected(t *testing.T) {
	t.Parallel()

	client := &fakeCrossProfileClient{}
	svc, err := NewGatewayServiceForDomainWithCrossProfile(
		slog.New(slog.DiscardHandler),
		&conf.Label{Color: "blue", Zone: 1},
		nil, nil, nil, nil,
		1, "blue", 1,
		CrossServerProfileConfig{MultiSID: true, Targets: []int64{7}, Client: client},
	)
	require.NoError(t, err)
	ss := svc.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), xnet.WithSID(1)))
	require.NoError(t, svc.OnConnected(t.Context(), ss))

	// Build forged payloads: unknown field 2 (e.g. uid=999), duplicate field 1, wrong wire type, oversized.
	var forgedField2 []byte
	forgedField2 = protowire.AppendTag(forgedField2, 1, protowire.VarintType)
	forgedField2 = protowire.AppendVarint(forgedField2, 7)
	forgedField2 = protowire.AppendTag(forgedField2, 2, protowire.VarintType)
	forgedField2 = protowire.AppendVarint(forgedField2, 999)

	var dupField1 []byte
	dupField1 = protowire.AppendTag(dupField1, 1, protowire.VarintType)
	dupField1 = protowire.AppendVarint(dupField1, 7)
	dupField1 = protowire.AppendTag(dupField1, 1, protowire.VarintType)
	dupField1 = protowire.AppendVarint(dupField1, 7)

	var wrongWireType []byte
	wrongWireType = protowire.AppendTag(wrongWireType, 1, protowire.BytesType)
	wrongWireType = protowire.AppendString(wrongWireType, "7")

	badPackets := []*clipkt.Packet{
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), FragId: 1, FragCount: 2, Compress: true, Data: []byte{0xff, 0xfe}},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), FragIndex: 1, Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), RouteId: 7, Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), RouteId: -1, Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), DataVersion: 1, Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Data: forgedField2},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Data: dupField1},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Data: wrongWireType},
		{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Data: make([]byte, maxCrossServerProfileRequestBytes+1)},
	}
	for _, p := range badPackets {
		w := &crossProfileWorker{svc: svc, ss: ss}
		require.Error(t, svc.Handle(t.Context(), ss, w, encode(t, p)), "pkt=%+v", p)
		require.Empty(t, w.out)
		require.Zero(t, w.tunnelCalls.Load())
	}
	require.Zero(t, client.calls.Load())

	// Non-gate status (Admin / SVC / Unspecified) is rejected.
	for _, st := range []gatev1.OnlineStatus{
		gatev1.OnlineStatus_ONLINE_STATUS_UNSPECIFIED,
		gatev1.OnlineStatus_ONLINE_STATUS_ADMIN,
		gatev1.OnlineStatus_ONLINE_STATUS_SVC,
	} {
		badSS := svc.routes.Authenticated(t.Context(), xnet.NewSession(18, "blue", int64(st), xnet.WithSID(1)))
		require.NoError(t, svc.OnConnected(t.Context(), badSS))
		w := &crossProfileWorker{svc: svc, ss: badSS}
		p := &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})}
		require.Error(t, svc.Handle(t.Context(), badSS, w, encode(t, p)))
		require.Empty(t, w.out)
	}
	require.Zero(t, client.calls.Load())
}

func TestCrossServerProfileRejectionsErrorsAndTimeoutPreserveConnection(t *testing.T) {
	t.Parallel()

	client := &fakeCrossProfileClient{}
	svc, err := NewGatewayServiceForDomainWithCrossProfile(
		slog.New(slog.DiscardHandler),
		&conf.Label{Color: "blue", Zone: 1},
		nil, nil, nil, nil,
		1, "blue", 1,
		CrossServerProfileConfig{MultiSID: true, Targets: []int64{7}, Client: client},
	)
	require.NoError(t, err)
	svc.crossProfileTimeout = 40 * time.Millisecond

	ss := svc.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), xnet.WithSID(1)))
	require.NoError(t, svc.OnConnected(t.Context(), ss))
	w := &crossProfileWorker{svc: svc, ss: ss}

	send := func(targetSID int64) *climsg.SCCrossServerProfile {
		t.Helper()
		w.out = nil
		p := &clipkt.Packet{
			Mod:   int32(climod.ModuleID_User),
			Seq:   int32(cliseq.UserSeq_CrossServerProfile),
			Index: 10,
			Data:  encode(t, &climsg.CSCrossServerProfile{TargetSid: targetSID}),
		}
		require.NoError(t, svc.Handle(t.Context(), ss, w, encode(t, p)))
		require.Len(t, w.out, 1)
		pkt, sc := decodeCrossProfileReply(t, w.out[0])
		require.Zero(t, pkt.RouteId)
		return sc
	}

	// Local rejections: invalid targets (0, -1, self=1) and unallowed target (9) never dial remote.
	for _, target := range []int64{0, -1, 1} {
		sc := send(target)
		require.Equal(t, climsg.SCCrossServerProfile_ErrInvalidTarget, sc.Code)
		require.Equal(t, target, sc.TargetSid)
		require.Empty(t, sc.Name)
	}
	scForbidden := send(9)
	require.Equal(t, climsg.SCCrossServerProfile_ErrForbidden, scForbidden.Code)
	require.Equal(t, int64(9), scForbidden.TargetSid)
	require.Empty(t, scForbidden.Name)
	require.Zero(t, client.calls.Load())

	// Remote gRPC errors map cleanly and keep connection alive.
	for _, tc := range []struct {
		rpcErr error
		want   climsg.SCCrossServerProfile_Code
	}{
		{status.Error(codes.InvalidArgument, "bad target"), climsg.SCCrossServerProfile_ErrInvalidTarget},
		{status.Error(codes.PermissionDenied, "edge denied"), climsg.SCCrossServerProfile_ErrForbidden},
		{status.Error(codes.NotFound, "no profile"), climsg.SCCrossServerProfile_ErrNotFound},
		{status.Error(codes.Unavailable, "down"), climsg.SCCrossServerProfile_ErrUnavailable},
		{status.Error(codes.DeadlineExceeded, "slow"), climsg.SCCrossServerProfile_ErrUnavailable},
		{status.Error(codes.Internal, "boom"), climsg.SCCrossServerProfile_ErrUnavailable},
	} {
		client.fn = func(context.Context, *playerv1.ReadCrossServerSelfProfileRequest) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
			return nil, tc.rpcErr
		}
		sc := send(7)
		require.Equal(t, tc.want, sc.Code, "rpcErr=%v", tc.rpcErr)
		require.Equal(t, int64(7), sc.TargetSid)
		require.Empty(t, sc.Name)
	}

	// Mismatched response SID is treated as ErrUnavailable without leaking name.
	client.fn = func(context.Context, *playerv1.ReadCrossServerSelfProfileRequest) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
		return &playerv1.ReadCrossServerSelfProfileResponse{Sid: 8, Name: "WrongServer"}, nil
	}
	scMismatch := send(7)
	require.Equal(t, climsg.SCCrossServerProfile_ErrUnavailable, scMismatch.Code)
	require.Empty(t, scMismatch.Name)

	// Timeout returns ErrUnavailable with single attempt (no retry/fallback) and preserves connection.
	beforeCalls := client.calls.Load()
	client.fn = func(ctx context.Context, _ *playerv1.ReadCrossServerSelfProfileRequest) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	scTimeout := send(7)
	require.Equal(t, climsg.SCCrossServerProfile_ErrUnavailable, scTimeout.Code)
	require.Equal(t, beforeCalls+1, client.calls.Load(), "timeout must not retry or fall back")
	require.NoError(t, svc.checkSession(ss))

	// Reverse direction gateway (SID 7, multiSID=true, no targets) replies ErrForbidden and keeps connection alive.
	svc7, err := NewGatewayServiceForDomainWithCrossProfile(
		slog.New(slog.DiscardHandler),
		&conf.Label{Color: "blue", Zone: 1},
		nil, nil, nil, nil,
		7, "blue", 1,
		CrossServerProfileConfig{MultiSID: true, Targets: nil, Client: client},
	)
	require.NoError(t, err)
	ss7 := svc7.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), xnet.WithSID(7)))
	require.NoError(t, svc7.OnConnected(t.Context(), ss7))
	w7 := &crossProfileWorker{svc: svc7, ss: ss7}
	revPkt := &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 1})}
	require.NoError(t, svc7.Handle(t.Context(), ss7, w7, encode(t, revPkt)))
	_, scRev := decodeCrossProfileReply(t, w7.out[0])
	require.Equal(t, climsg.SCCrossServerProfile_ErrForbidden, scRev.Code)
	require.Equal(t, int64(1), scRev.TargetSid)
	require.NoError(t, svc7.checkSession(ss7))
}

func TestCrossServerProfileGenerationCutoverAndAdmissionDrain(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	canceled := make(chan error, 1)
	client := &fakeCrossProfileClient{
		fn: func(ctx context.Context, in *playerv1.ReadCrossServerSelfProfileRequest) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
			close(started)
			select {
			case <-ctx.Done():
				canceled <- ctx.Err()
				return nil, ctx.Err()
			case <-release:
				return &playerv1.ReadCrossServerSelfProfileResponse{Sid: in.TargetSid, Name: "Late"}, nil
			}
		},
	}

	g := admission.New()
	g.Report(admission.Registration, true)
	g.Report(admission.Publication, true)
	g.Report(admission.Player, true)
	g.Report(admission.Room, true)

	svc, err := NewGatewayServiceForDomainWithCrossProfile(
		slog.New(slog.DiscardHandler),
		&conf.Label{Color: "blue", Zone: 1},
		nil, nil, nil, g,
		1, "blue", 1,
		CrossServerProfileConfig{MultiSID: true, Targets: []int64{7}, Client: client},
	)
	require.NoError(t, err)

	// 1. Generation cutover cancels in-flight RPC immediately, enqueues nothing, and settles admission count.
	oldSS := svc.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), xnet.WithSID(1)))
	require.NoError(t, svc.OnConnected(t.Context(), oldSS))
	wOld := &crossProfileWorker{svc: svc, ss: oldSS}

	done := make(chan error, 1)
	go func() {
		p := &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})}
		done <- svc.Handle(t.Context(), oldSS, wOld, encode(t, p))
	}()
	<-started
	require.Equal(t, 1, g.Status().Inflight)

	newSS := svc.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), xnet.WithSID(1)))
	require.NoError(t, svc.OnConnected(t.Context(), newSS))

	require.ErrorIs(t, <-canceled, context.Canceled)
	require.Error(t, <-done)
	require.Empty(t, wOld.out, "retired connection must never enqueue late cross-server profile reply")
	require.Zero(t, g.Status().Inflight)

	// 2. Drain waits for in-flight cross-server profile reply WriteGuard settlement and rejects new requests.
	client.fn = func(_ context.Context, in *playerv1.ReadCrossServerSelfProfileRequest) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
		return &playerv1.ReadCrossServerSelfProfileResponse{Sid: in.TargetSid, Name: "InFlight"}, nil
	}
	wNew := &crossProfileWorker{svc: svc, ss: newSS}
	p := &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Index: 2, Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})}
	require.NoError(t, svc.Handle(t.Context(), newSS, wNew, encode(t, p)))
	require.Len(t, wNew.guards, 1)
	require.Equal(t, 1, g.Status().Inflight)

	st, err := g.Drain(g.ID())
	require.NoError(t, err)
	require.Equal(t, "draining", st.State)
	require.Equal(t, 1, st.Inflight)

	// New request during drain returns local SCServerUnexpectedErr without calling remote.
	beforeCalls := client.calls.Load()
	wNew.out = nil
	p2 := &clipkt.Packet{Mod: int32(climod.ModuleID_User), Seq: int32(cliseq.UserSeq_CrossServerProfile), Index: 3, Data: encode(t, &climsg.CSCrossServerProfile{TargetSid: 7})}
	require.NoError(t, svc.Handle(t.Context(), newSS, wNew, encode(t, p2)))
	require.Equal(t, beforeCalls, client.calls.Load())
	require.Len(t, wNew.out, 1)
	var unavailPkt clipkt.Packet
	require.NoError(t, proto.Unmarshal(wNew.out[0], &unavailPkt))
	require.Equal(t, int32(climod.ModuleID_System), unavailPkt.Mod)
	require.Equal(t, int32(cliseq.SystemSeq_ServerUnexpectedErr), unavailPkt.Seq)

	// Completing the queued write settles the in-flight slot and transitions drain to drained.
	wNew.guards[0].AfterWrite(nil)
	require.Equal(t, "drained", g.Status().State)
	require.Zero(t, g.Status().Inflight)

	// 3. Queued reply WriteGuard retires immediately upon generation cutover before write.
	svc2, err := NewGatewayServiceForDomainWithCrossProfile(
		slog.New(slog.DiscardHandler),
		&conf.Label{Color: "blue", Zone: 1},
		nil, nil, nil, nil,
		1, "blue", 1,
		CrossServerProfileConfig{MultiSID: true, Targets: []int64{7}, Client: client},
	)
	require.NoError(t, err)
	gen1 := svc2.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), xnet.WithSID(1)))
	require.NoError(t, svc2.OnConnected(t.Context(), gen1))
	wGen1 := &crossProfileWorker{svc: svc2, ss: gen1}
	require.NoError(t, svc2.Handle(t.Context(), gen1, wGen1, encode(t, p)))
	require.Len(t, wGen1.guards, 1)
	require.True(t, wGen1.guards[0].BeforeWrite())

	gen2 := svc2.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), xnet.WithSID(1)))
	require.NoError(t, svc2.OnConnected(t.Context(), gen2))
	require.False(t, wGen1.guards[0].BeforeWrite(), "queued reply guard must block write after generation cutover")
	select {
	case <-wGen1.guards[0].Retired:
	case <-time.After(time.Second):
		t.Fatal("queued reply guard Retired channel must close on generation cutover")
	}
	_ = routing.SIDMetadataKey
}
