package service

import (
	"context"
	"log/slog"
	"strconv"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestGuildEnabledEnv(t *testing.T) {
	t.Setenv(GuildEnabledEnv, "")
	_, err := GuildEnabled()
	require.Error(t, err)

	for _, bad := range []string{" ", "true", "false", " 1", "1 ", "01", "2", "-1"} {
		t.Setenv(GuildEnabledEnv, bad)
		_, err := GuildEnabled()
		require.Error(t, err, "bad=%q", bad)
	}

	t.Setenv(GuildEnabledEnv, "0")
	enabled, err := GuildEnabled()
	require.NoError(t, err)
	require.False(t, enabled)

	t.Setenv(GuildEnabledEnv, "1")
	enabled, err = GuildEnabled()
	require.NoError(t, err)
	require.True(t, enabled)
}

func TestGuildPreDecompressDisabledAndValidation(t *testing.T) {
	t.Parallel()

	// Disabled service rejects mod=8 before decompression and never routes to Player.
	s := new(Service)
	ss := s.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1, xnet.WithSID(1)))
	require.NoError(t, s.routes.Connect(ss))

	_, _, err := s.TunnelType(base.GuildMod)
	require.Error(t, err)

	c := &captureTunnel{}
	disabledPkt := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 72, Data: []byte{1}}
	require.Error(t, s.Handle(t.Context(), ss, captureManager{c: c}, encode(t, disabledPkt)))
	require.Zero(t, c.oid)

	// Enable guild; compressed or fragmented mod=8 must be rejected BEFORE decompression.
	s.SetGuildEnabled(true)
	tp, capHint, err := s.TunnelType(base.GuildMod)
	require.NoError(t, err)
	require.Equal(t, int32(tunnels.GuildTunnelType), tp)
	require.Equal(t, guildTunnelCapacity, capHint)

	badPackets := []*pkt.Packet{
		// Corrupt compressed payload: must fail pre-decompress with guild error, never reach decompress.
		{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 72, Compress: true, Data: []byte{0xff, 0xfe, 0xfd}},
		{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 72, FragId: 1, FragCount: 2, Data: []byte{1}},
		{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 72, FragIndex: 1, Data: []byte{1}},
		{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 72, DataVersion: 1, Data: []byte{1}},
		{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 0, Data: []byte{1}},
		{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: -5, Data: []byte{1}},
		{Mod: base.GuildMod, Seq: 100, RouteId: 72, Data: []byte{1}},
		{Mod: base.GuildMod, Seq: 105, RouteId: 72, Data: []byte{1}},
		{Mod: base.GuildMod, Seq: base.GuildSeqCreate, RouteId: 72, Data: []byte{1, 2}},
		{Mod: base.GuildMod, Seq: base.GuildSeqApprove, RouteId: 72, Data: []byte{1}},
	}
	for _, p := range badPackets {
		c := &captureTunnel{}
		err := s.Handle(t.Context(), ss, captureManager{c: c}, encode(t, p))
		require.Error(t, err, "packet=%+v", p)
		require.Zero(t, c.oid)
	}

	// Non-positive SID must be rejected.
	zeroSID := s.routes.Authenticated(t.Context(), xnet.NewSession(18, "blue", 1, xnet.WithSID(0)))
	require.NoError(t, s.routes.Connect(zeroSID))
	c = &captureTunnel{}
	require.Error(t, s.Handle(t.Context(), zeroSID, captureManager{c: c}, encode(t, disabledPkt)))
	require.Zero(t, c.oid)

	// Valid guild packet normalizes Obj to RouteId.
	c = &captureTunnel{}
	valid := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqDetail, Obj: 999, RouteId: 72, Data: []byte{1}}
	require.NoError(t, s.Handle(t.Context(), ss, captureManager{c: c}, encode(t, valid)))
	require.Equal(t, int64(72), c.oid)
	require.Equal(t, int64(72), c.obj)
}

type guildBindStream struct {
	roomv1.TunnelService_TunnelClient
	hello            *roomv1.TunnelRequest
	sendErr, recvErr error
}

func (s *guildBindStream) SendMsg(in any) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.hello = in.(*roomv1.TunnelRequest)
	return nil
}

func (s *guildBindStream) RecvMsg(out any) error {
	if s.recvErr != nil {
		return s.recvErr
	}
	in := s.hello
	reply := out.(*roomv1.TunnelResponse)
	reply.Mod = in.Mod
	reply.Seq = in.Seq
	reply.Obj = in.Obj
	reply.Envelope = &bindingv1.Envelope{
		Bind: true, Uid: in.Envelope.Uid, Session: in.Envelope.Session,
		Epoch: 1, BootId: "A", ActivationId: "a",
	}
	return nil
}

type guildBindClient struct {
	stream *guildBindStream
	opens  int
	mds    []metadata.MD
}

func (c *guildBindClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (roomv1.TunnelService_TunnelClient, error) {
	c.opens++
	md, _ := metadata.FromOutgoingContext(ctx)
	c.mds = append(c.mds, md.Copy())
	return c.stream, nil
}

type guildWorker struct {
	routeWorker
	svc     *Service
	ss      xnet.Session
	tunnels map[[2]int64]*cachedRoom
	out     []xnet.Pack
	guard   xnet.WriteGuard
}

func (w *guildWorker) Tunnel(ctx context.Context, module int32, oid int64) (xnet.Tunnel, error) {
	tp, _, err := w.svc.TunnelType(module)
	if err != nil {
		return nil, err
	}
	key := [2]int64{int64(tp), oid}
	if w.tunnels == nil {
		w.tunnels = make(map[[2]int64]*cachedRoom)
	}
	if cached, ok := w.tunnels[key]; ok {
		return cached, nil
	}
	app, err := w.svc.CreateAppTunnel(ctx, w.ss, tp, oid, w)
	if err != nil {
		return nil, err
	}
	cached := &cachedRoom{AppTunnel: app}
	w.tunnels[key] = cached
	return cached, nil
}

func (w *guildWorker) ForgetTunnel(t xnet.Tunnel) {
	for k, v := range w.tunnels {
		if v == t {
			_ = v.OnStop(context.Background(), nil)
			delete(w.tunnels, k)
		}
	}
}

func (w *guildWorker) PushGuarded(_ context.Context, data xnet.Pack, guard xnet.WriteGuard) error {
	w.guard = guard
	w.out = append(w.out, data)
	return nil
}

func guildHarness(t *testing.T, sid int64) (*guildWorker, *guildBindClient) {
	t.Helper()
	client := &guildBindClient{stream: new(guildBindStream)}
	s := &Service{roomClient: client, logger: slog.New(slog.DiscardHandler), guildEnabled: true}
	ss := s.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1, xnet.WithSID(sid)))
	require.NoError(t, s.OnConnected(t.Context(), ss))
	return &guildWorker{svc: s, ss: ss}, client
}

func TestGuildMissingRefusalRetryAndReconnectGuard(t *testing.T) {
	t.Parallel()

	for _, op := range []int32{base.GuildSeqApply, base.GuildSeqApprove, base.GuildSeqDetail} {
		w, client := guildHarness(t, 1)
		client.stream = &guildBindStream{recvErr: status.Error(codes.NotFound, "guild missing")}
		target := int64(0)
		if op == base.GuildSeqApprove {
			target = 18
		}
		data, err := base.EncodeGuildRequest(op, target)
		require.NoError(t, err)
		p := &pkt.Packet{Mod: base.GuildMod, Seq: op, Obj: 999, RouteId: 72, Index: 11, ConnId: 5, Data: data}
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
		require.Empty(t, w.tunnels, "failed missing-guild tunnel must be evicted")
		require.Len(t, w.out, 1)
		require.True(t, w.guard.BeforeWrite())

		var got pkt.Packet
		require.NoError(t, proto.Unmarshal(w.out[0], &got))
		require.False(t, got.Compress)
		require.Equal(t, base.GuildMod, got.Mod)
		require.Equal(t, op, got.Seq)
		require.Equal(t, int64(72), got.Obj)
		require.Equal(t, int64(72), got.RouteId)
		require.Equal(t, int32(11), got.Index)
		require.Equal(t, int32(5), got.ConnId)
		require.Equal(t, []byte{base.GuildWireVersion, base.GuildCodeNotFound}, got.Data)

		// Immediate retry after guild exists succeeds with fresh bind.
		w.out = nil
		p.Index++
		client.stream = new(guildBindStream)
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
		require.Equal(t, 2, client.opens)
		require.Empty(t, w.out)

		// Reconnecting retires queued refusal guard.
		w2, client2 := guildHarness(t, 1)
		client2.stream = &guildBindStream{recvErr: status.Error(codes.NotFound, "guild missing")}
		require.NoError(t, w2.svc.Handle(t.Context(), w2.ss, w2, encode(t, p)))
		fresh := w2.svc.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1, xnet.WithSID(1)))
		require.NoError(t, w2.svc.OnConnected(t.Context(), fresh))
		require.False(t, w2.guard.BeforeWrite())
	}

	// Create (101) and non-matching errors MUST NOT be turned into local code 4.
	w, client := guildHarness(t, 1)
	client.stream = &guildBindStream{recvErr: status.Error(codes.NotFound, "guild missing")}
	createPkt := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqCreate, RouteId: 72, Index: 1, Data: []byte{1}}
	require.Error(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, createPkt)))
	require.Empty(t, w.out)

	for _, err := range []error{
		status.Error(codes.NotFound, "room not found"),
		status.Error(codes.Unavailable, "store timeout"),
		status.Error(codes.FailedPrecondition, "room closed"),
	} {
		w2, client2 := guildHarness(t, 1)
		client2.stream = &guildBindStream{recvErr: err}
		detailPkt := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 72, Index: 1, Data: []byte{1}}
		require.Error(t, w2.svc.Handle(t.Context(), w2.ss, w2, encode(t, detailPkt)))
		require.Empty(t, w2.out)
	}
}

func TestGuildAndRoomSameIDIsolation(t *testing.T) {
	t.Parallel()

	w, client := guildHarness(t, 2)
	roomPkt := &pkt.Packet{
		Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail),
		Obj: 555, RouteId: 72, Index: 1, Data: encode(t, &msg.CSRoomDetail{RoomId: 72}),
	}
	guildPkt := &pkt.Packet{
		Mod: base.GuildMod, Seq: base.GuildSeqCreate,
		Obj: 999, RouteId: 72, Index: 2, Data: []byte{1},
	}

	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPkt)))
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, guildPkt)))

	require.Len(t, w.tunnels, 2)
	require.Contains(t, w.tunnels, [2]int64{int64(tunnels.RoomTunnelType), 72})
	require.Contains(t, w.tunnels, [2]int64{int64(tunnels.GuildTunnelType), 72})
	require.Equal(t, 2, client.opens)

	// Verify outgoing gRPC metadata carries session UID/SID/Color and normalized OID=72.
	md := client.mds[1]
	require.Equal(t, []string{"72"}, md.Get(xcontext.CtxOID))
	require.Equal(t, []string{strconv.Itoa(17)}, md.Get(xcontext.CtxUID))
	require.Equal(t, []string{"2"}, md.Get(xcontext.CtxSID))
	require.Equal(t, []string{"blue"}, md.Get(xcontext.CtxColor))
}

func TestGuildDependencyUnavailableLocalCode5AndIsolation(t *testing.T) {
	t.Parallel()

	// Exact FailedPrecondition "guild dependency unavailable" maps to local code=5
	// for all four guild ops (including Create 101), with zero retries and tunnel eviction.
	for _, op := range []int32{base.GuildSeqCreate, base.GuildSeqApply, base.GuildSeqApprove, base.GuildSeqDetail} {
		w, client := guildHarness(t, 1)
		client.stream = &guildBindStream{recvErr: status.Error(codes.FailedPrecondition, base.GuildBindUnavailableMessage)}
		target := int64(0)
		if op == base.GuildSeqApprove {
			target = 18
		}
		data, err := base.EncodeGuildRequest(op, target)
		require.NoError(t, err)
		p := &pkt.Packet{Mod: base.GuildMod, Seq: op, Obj: 999, RouteId: 73, Index: 11, ConnId: 5, Data: data}
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)), "op=%d", op)
		require.Equal(t, 1, client.opens, "op=%d must not retry", op)
		require.Empty(t, w.tunnels, "op=%d failed unavailable tunnel must be evicted", op)
		require.Len(t, w.out, 1)
		require.True(t, w.guard.BeforeWrite())

		var got pkt.Packet
		require.NoError(t, proto.Unmarshal(w.out[0], &got))
		require.False(t, got.Compress)
		require.Equal(t, base.GuildMod, got.Mod)
		require.Equal(t, op, got.Seq)
		require.Equal(t, int64(73), got.Obj)
		require.Equal(t, int64(73), got.RouteId)
		require.Equal(t, int32(11), got.Index)
		require.Equal(t, int32(5), got.ConnId)
		require.Equal(t, []byte{base.GuildWireVersion, base.GuildCodeUnavailable}, got.Data)

		// Recovery retry opens a fresh stream and succeeds.
		w.out = nil
		p.Index++
		client.stream = new(guildBindStream)
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)))
		require.Equal(t, 2, client.opens)
		require.Empty(t, w.out)

		// Reconnecting retires queued code=5 refusal guard.
		w2, client2 := guildHarness(t, 1)
		client2.stream = &guildBindStream{recvErr: status.Error(codes.FailedPrecondition, base.GuildBindUnavailableMessage)}
		require.NoError(t, w2.svc.Handle(t.Context(), w2.ss, w2, encode(t, p)))
		fresh := w2.svc.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1, xnet.WithSID(1)))
		require.NoError(t, w2.svc.OnConnected(t.Context(), fresh))
		require.False(t, w2.guard.BeforeWrite())
	}

	// Same worker with active Room 72 + Guild 72 keeps both tunnels alive when new Guild 73 bind is rejected.
	w, client := guildHarness(t, 1)
	roomPkt := &pkt.Packet{
		Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail),
		Obj: 555, RouteId: 72, Index: 1, Data: encode(t, &msg.CSRoomDetail{RoomId: 72}),
	}
	guild72Pkt := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqCreate, RouteId: 72, Index: 2, Data: []byte{1}}
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPkt)))
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, guild72Pkt)))
	require.Len(t, w.tunnels, 2)

	client.stream = &guildBindStream{recvErr: status.Error(codes.FailedPrecondition, base.GuildBindUnavailableMessage)}
	guild73Pkt := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqCreate, RouteId: 73, Index: 3, Data: []byte{1}}
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, guild73Pkt)))
	require.Equal(t, 3, client.opens)
	require.Len(t, w.out, 1)
	require.Len(t, w.tunnels, 2)
	require.Contains(t, w.tunnels, [2]int64{int64(tunnels.RoomTunnelType), 72})
	require.Contains(t, w.tunnels, [2]int64{int64(tunnels.GuildTunnelType), 72})
	require.NotContains(t, w.tunnels, [2]int64{int64(tunnels.GuildTunnelType), 73})

	// Existing Room 72 request continues without reopening a stream.
	roomPkt.Index = 4
	require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, roomPkt)))
	require.Equal(t, 3, client.opens)

	// Non-exact errors MUST NOT be widened to local code=5.
	for _, err := range []error{
		status.Error(codes.FailedPrecondition, base.GuildBindUnavailableMessage+" "),
		status.Error(codes.FailedPrecondition, "room closed"),
		status.Error(codes.FailedPrecondition, "invalid bind reply"),
		status.Error(codes.Unavailable, base.GuildBindUnavailableMessage),
		status.Error(codes.Internal, base.GuildBindUnavailableMessage),
		status.Error(codes.DeadlineExceeded, base.GuildBindUnavailableMessage),
		status.Error(codes.NotFound, base.GuildBindUnavailableMessage),
	} {
		w2, client2 := guildHarness(t, 1)
		client2.stream = &guildBindStream{recvErr: err}
		p := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqCreate, RouteId: 73, Index: 1, Data: []byte{1}}
		require.Error(t, w2.svc.Handle(t.Context(), w2.ss, w2, encode(t, p)), "err=%v", err)
		require.Empty(t, w2.out, "err=%v must not produce local code=5", err)
	}
}

type playerBindStream struct {
	playerv1.TunnelService_TunnelClient
	hello *playerv1.TunnelRequest
	sent  []*playerv1.TunnelRequest
}

func (s *playerBindStream) SendMsg(in any) error {
	req := in.(*playerv1.TunnelRequest)
	s.sent = append(s.sent, req)
	if req.GetEnvelope().GetBind() {
		s.hello = req
	}
	return nil
}

func (s *playerBindStream) RecvMsg(out any) error {
	in := s.hello
	reply := out.(*playerv1.TunnelResponse)
	reply.Mod = in.Mod
	reply.Seq = in.Seq
	reply.Obj = in.Obj
	reply.Envelope = &bindingv1.Envelope{
		Bind: true, Uid: in.Envelope.Uid, Session: in.Envelope.Session,
		Epoch: 1, BootId: "P", ActivationId: "p",
	}
	return nil
}

type playerBindClient struct {
	stream *playerBindStream
	opens  int
}

func (c *playerBindClient) Tunnel(context.Context, ...grpc.CallOption) (playerv1.TunnelService_TunnelClient, error) {
	c.opens++
	return c.stream, nil
}

func TestGuildDisabledLocalCode5EvictionAndSameConnectionSurvival(t *testing.T) {
	t.Parallel()

	// Exact FailedPrecondition "guild disabled" maps to local code=5
	// for all four guild ops (101..104) with zero retries and tunnel eviction.
	for _, op := range []int32{base.GuildSeqCreate, base.GuildSeqApply, base.GuildSeqApprove, base.GuildSeqDetail} {
		w, client := guildHarness(t, 1)
		client.stream = &guildBindStream{recvErr: status.Error(codes.FailedPrecondition, base.GuildBindDisabledMessage)}
		target := int64(0)
		if op == base.GuildSeqApprove {
			target = 18
		}
		data, err := base.EncodeGuildRequest(op, target)
		require.NoError(t, err)
		p := &pkt.Packet{Mod: base.GuildMod, Seq: op, Obj: 999, RouteId: 73, Index: 11, ConnId: 5, Data: data}
		require.NoError(t, w.svc.Handle(t.Context(), w.ss, w, encode(t, p)), "op=%d", op)
		require.Equal(t, 1, client.opens, "op=%d must not retry", op)
		require.Empty(t, w.tunnels, "op=%d failed disabled tunnel must be evicted", op)
		require.Len(t, w.out, 1)
		require.True(t, w.guard.BeforeWrite())

		var got pkt.Packet
		require.NoError(t, proto.Unmarshal(w.out[0], &got))
		require.False(t, got.Compress)
		require.Equal(t, base.GuildMod, got.Mod)
		require.Equal(t, op, got.Seq)
		require.Equal(t, int64(73), got.Obj)
		require.Equal(t, int64(73), got.RouteId)
		require.Equal(t, int32(11), got.Index)
		require.Equal(t, int32(5), got.ConnId)
		require.Equal(t, []byte{base.GuildWireVersion, base.GuildCodeUnavailable}, got.Data)

		// Reconnecting retires queued code=5 refusal guard.
		fresh := w.svc.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1, xnet.WithSID(1)))
		require.NoError(t, w.svc.OnConnected(t.Context(), fresh))
		require.False(t, w.guard.BeforeWrite())
	}

	// Single code=5 on a live connection evicts only the disabled guild tunnel;
	// Room operations and Player heartbeats continue working on the same connection.
	playerCli := &playerBindClient{stream: new(playerBindStream)}
	roomCli := &guildBindClient{stream: new(guildBindStream)}
	s := &Service{
		playerClient: playerCli,
		roomClient:   roomCli,
		logger:       slog.New(slog.DiscardHandler),
		guildEnabled: true,
	}
	ss := s.routes.Authenticated(t.Context(), xnet.NewSession(17, "blue", 1, xnet.WithSID(1)))
	require.NoError(t, s.OnConnected(t.Context(), ss))
	w := &guildWorker{svc: s, ss: ss}

	hbPkt := &pkt.Packet{
		Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Heartbeat),
		Obj: 17, Index: 1, Data: encode(t, &msg.CSHeartbeat{ClientTime: 100}),
	}
	roomPkt := &pkt.Packet{
		Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail),
		Obj: 555, RouteId: 72, Index: 2, Data: encode(t, &msg.CSRoomDetail{RoomId: 72}),
	}
	require.NoError(t, s.Handle(t.Context(), ss, w, encode(t, hbPkt)))
	require.NoError(t, s.Handle(t.Context(), ss, w, encode(t, roomPkt)))
	require.Len(t, w.tunnels, 2)
	require.Equal(t, 1, playerCli.opens)
	require.Equal(t, 1, roomCli.opens)

	roomCli.stream = &guildBindStream{recvErr: status.Error(codes.FailedPrecondition, base.GuildBindDisabledMessage)}
	guildPkt := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 73, Index: 3, Data: []byte{1}}
	require.NoError(t, s.Handle(t.Context(), ss, w, encode(t, guildPkt)))
	require.Equal(t, 2, roomCli.opens, "disabled guild bind must not retry")
	require.Len(t, w.out, 1)
	require.Len(t, w.tunnels, 2)
	require.Contains(t, w.tunnels, [2]int64{int64(tunnels.PlayerTunnelType), 17})
	require.Contains(t, w.tunnels, [2]int64{int64(tunnels.RoomTunnelType), 72})
	require.NotContains(t, w.tunnels, [2]int64{int64(tunnels.GuildTunnelType), 73})

	// Same connection Room request and Player heartbeat both succeed without reopening tunnels.
	roomPkt.Index = 4
	hbPkt.Index = 5
	require.NoError(t, s.Handle(t.Context(), ss, w, encode(t, roomPkt)))
	require.NoError(t, s.Handle(t.Context(), ss, w, encode(t, hbPkt)))
	require.Equal(t, 2, roomCli.opens)
	require.Equal(t, 1, playerCli.opens)

	// Negative cases: near-match messages, wrong gRPC codes, and send-phase errors MUST NOT produce code=5.
	for _, err := range []error{
		status.Error(codes.FailedPrecondition, base.GuildBindDisabledMessage+" "),
		status.Error(codes.FailedPrecondition, " "+base.GuildBindDisabledMessage),
		status.Error(codes.FailedPrecondition, "Guild disabled"),
		status.Error(codes.FailedPrecondition, "guild disable"),
		status.Error(codes.FailedPrecondition, "guild disabled: off"),
		status.Error(codes.Unavailable, base.GuildBindDisabledMessage),
		status.Error(codes.Internal, base.GuildBindDisabledMessage),
		status.Error(codes.DeadlineExceeded, base.GuildBindDisabledMessage),
		status.Error(codes.NotFound, base.GuildBindDisabledMessage),
		status.Error(codes.PermissionDenied, base.GuildBindDisabledMessage),
		status.Error(codes.Unimplemented, base.GuildBindDisabledMessage),
	} {
		w2, client2 := guildHarness(t, 1)
		client2.stream = &guildBindStream{recvErr: err}
		p := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqCreate, RouteId: 73, Index: 1, Data: []byte{1}}
		require.Error(t, w2.svc.Handle(t.Context(), w2.ss, w2, encode(t, p)), "err=%v", err)
		require.Empty(t, w2.out, "err=%v must not produce local code=5", err)
	}

	wSend, clientSend := guildHarness(t, 1)
	clientSend.stream = &guildBindStream{sendErr: status.Error(codes.FailedPrecondition, base.GuildBindDisabledMessage)}
	p := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqCreate, RouteId: 73, Index: 1, Data: []byte{1}}
	require.Error(t, wSend.svc.Handle(t.Context(), wSend.ss, wSend, encode(t, p)))
	require.Empty(t, wSend.out, "send-phase error must not produce local code=5")
}
