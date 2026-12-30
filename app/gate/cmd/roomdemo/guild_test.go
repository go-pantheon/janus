package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type memRoomGuildServer struct {
	roomv1.UnimplementedTunnelServiceServer
	mu              sync.Mutex
	boot            string
	color           string
	roomCreated     bool
	guild           *memGuild
	guildActive     int
	guildEpoch      int64
	guildAct        string
	idleHistory     []int64
	actSeq          int
	guildDegraded   atomic.Bool
	guildBindCounts map[int64]int
	guildActorSIDs  map[int64]int64
}

type memGuild struct {
	version    int64
	members    []base.GuildActor
	applicants []base.GuildActor
}

func (s *memRoomGuildServer) Tunnel(stream roomv1.TunnelService_TunnelServer) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	if vals := md.Get(xcontext.CtxColor); len(vals) != 1 || vals[0] != s.color {
		return status.Error(codes.PermissionDenied, "invalid color")
	}
	uid, err := parseMDInt64(md, xcontext.CtxUID)
	if err != nil || uid <= 0 {
		return status.Error(codes.InvalidArgument, "invalid uid")
	}
	oid, err := parseMDInt64(md, xcontext.CtxOID)
	if err != nil || oid <= 0 {
		return status.Error(codes.InvalidArgument, "invalid oid")
	}
	sid, _ := parseMDInt64(md, xcontext.CtxSID)

	hello, err := stream.Recv()
	if err != nil {
		return err
	}
	e := hello.GetEnvelope()
	if e == nil || !e.Bind || e.Uid != uid || hello.Obj != oid {
		return status.Error(codes.InvalidArgument, "invalid hello")
	}
	if hello.Mod == base.GuildMod {
		return s.serveGuild(stream, hello, uid, sid, oid)
	}
	if hello.Mod == int32(mod.ModuleID_Room) {
		return s.serveRoom(stream, hello, uid, oid)
	}
	return status.Error(codes.InvalidArgument, "unsupported mod")
}

func (s *memRoomGuildServer) serveRoom(stream roomv1.TunnelService_TunnelServer, hello *roomv1.TunnelRequest, uid, oid int64) error {
	s.mu.Lock()
	s.actSeq++
	act := "room-" + strconv.Itoa(s.actSeq)
	s.mu.Unlock()
	ack := &roomv1.TunnelResponse{
		Mod: hello.Mod, Seq: hello.Seq, Obj: oid,
		Envelope: &bindingv1.Envelope{Bind: true, Uid: uid, Session: hello.Envelope.Session, Epoch: 1, BootId: s.boot, ActivationId: act},
	}
	if err := stream.Send(ack); err != nil {
		return err
	}
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var out proto.Message
		s.mu.Lock()
		switch seq.RoomSeq(req.Seq) {
		case seq.RoomSeq_CreateRoom:
			s.roomCreated = true
			out = &msg.SCCreateRoom{Code: msg.SCCreateRoom_Succeeded, Room: s.roomProto(oid)}
		case seq.RoomSeq_RoomDetail:
			if !s.roomCreated {
				out = &msg.SCRoomDetail{Code: msg.SCRoomDetail_ErrRoomNotFound}
			} else {
				out = &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: s.roomProto(oid)}
			}
		default:
			s.mu.Unlock()
			return status.Error(codes.InvalidArgument, "unsupported room seq")
		}
		s.mu.Unlock()
		data, err := proto.Marshal(out)
		if err != nil {
			return err
		}
		resp := &roomv1.TunnelResponse{
			Mod: req.Mod, Seq: req.Seq, Obj: oid, Index: req.Index, ConnId: req.ConnId, Data: data,
			Envelope: &bindingv1.Envelope{
				Uid: uid, Session: req.Envelope.Session, Epoch: 1, BootId: s.boot, ActivationId: act,
				CommandId: req.Envelope.CommandId,
			},
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}

func (s *memRoomGuildServer) roomProto(oid int64) *msg.RoomProto {
	u := &msg.UserBasicProto{Id: strconv.FormatInt(guildLeaderUID, 10)}
	return &msg.RoomProto{
		Basic:   &msg.RoomBasicProto{Id: oid, RoomType: demoRoomType, Creator: u},
		Members: map[int64]*msg.RoomMemberProto{guildLeaderUID: {User: u}},
	}
}

func (s *memRoomGuildServer) serveGuild(stream roomv1.TunnelService_TunnelServer, hello *roomv1.TunnelRequest, uid, sid, oid int64) error {
	if sid <= 0 || oid <= 0 || !base.ValidGuildSeq(hello.Seq) {
		return status.Error(codes.InvalidArgument, "invalid guild bind")
	}
	s.mu.Lock()
	if s.guildBindCounts == nil {
		s.guildBindCounts = make(map[int64]int)
	}
	if s.guildActorSIDs == nil {
		s.guildActorSIDs = make(map[int64]int64)
	}
	s.guildBindCounts[oid]++
	s.guildActorSIDs[uid] = sid
	if s.guildDegraded.Load() {
		s.mu.Unlock()
		return status.Error(codes.FailedPrecondition, base.GuildBindUnavailableMessage)
	}
	if oid != demoGuildID {
		s.mu.Unlock()
		return status.Error(codes.InvalidArgument, "unexpected guild oid")
	}
	if hello.Seq != base.GuildSeqCreate && (s.guild == nil || s.guild.version == 0) {
		s.mu.Unlock()
		return status.Error(codes.NotFound, "guild missing")
	}
	if s.guildActive == 0 {
		s.guildEpoch++
		s.actSeq++
		s.guildAct = "guild-" + strconv.Itoa(s.actSeq)
	}
	s.guildActive++
	epoch := s.guildEpoch
	act := s.guildAct
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.guildActive--
		if s.guildActive == 0 {
			s.guildAct = ""
			if s.guild != nil && s.guild.version > 0 {
				s.idleHistory = append(s.idleHistory, s.guild.version)
			}
		}
		s.mu.Unlock()
	}()

	ack := &roomv1.TunnelResponse{
		Mod: hello.Mod, Seq: hello.Seq, Obj: oid,
		Envelope: &bindingv1.Envelope{Bind: true, Uid: uid, Session: hello.Envelope.Session, Epoch: epoch, BootId: s.boot, ActivationId: act},
	}
	if err := stream.Send(ack); err != nil {
		return err
	}
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		replyData := s.execGuild(uid, sid, req.Seq, req.Data)
		resp := &roomv1.TunnelResponse{
			Mod: req.Mod, Seq: req.Seq, Obj: oid, Index: req.Index, ConnId: req.ConnId, Data: replyData,
			Envelope: &bindingv1.Envelope{
				Uid: uid, Session: req.Envelope.Session, Epoch: epoch, BootId: s.boot, ActivationId: act,
				CommandId: req.Envelope.CommandId,
			},
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}

func (s *memRoomGuildServer) execGuild(uid, sid int64, op int32, data []byte) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guildDegraded.Load() {
		return base.EncodeGuildErrorReply(base.GuildCodeUnavailable)
	}
	if err := base.ValidateGuildRequestData(op, data); err != nil {
		return base.EncodeGuildErrorReply(base.GuildCodeInvalid)
	}
	switch op {
	case base.GuildSeqCreate:
		if s.guild == nil {
			s.guild = &memGuild{version: 1, members: []base.GuildActor{{UID: uid, SID: sid}}}
			return s.encodeGuildView(uid)
		}
		if s.guild.members[0].UID == uid {
			return s.encodeGuildView(uid)
		}
		return base.EncodeGuildErrorReply(base.GuildCodeConflict)
	case base.GuildSeqApply:
		if s.guild == nil {
			return base.EncodeGuildErrorReply(base.GuildCodeNotFound)
		}
		if hasActor(s.guild.members, uid) || hasActor(s.guild.applicants, uid) {
			return s.encodeGuildView(uid)
		}
		if len(s.guild.members) >= base.GuildMaxMembers || len(s.guild.applicants) >= base.GuildMaxApplicants {
			return base.EncodeGuildErrorReply(base.GuildCodeFull)
		}
		s.guild.applicants = append(s.guild.applicants, base.GuildActor{UID: uid, SID: sid})
		s.guild.version++
		return s.encodeGuildView(uid)
	case base.GuildSeqApprove:
		if s.guild == nil {
			return base.EncodeGuildErrorReply(base.GuildCodeNotFound)
		}
		if s.guild.members[0].UID != uid {
			return base.EncodeGuildErrorReply(base.GuildCodeForbidden)
		}
		target := int64(binary.BigEndian.Uint64(data[1:9]))
		if hasActor(s.guild.members, target) {
			return s.encodeGuildView(uid)
		}
		idx := slices.IndexFunc(s.guild.applicants, func(a base.GuildActor) bool { return a.UID == target })
		if idx < 0 {
			return base.EncodeGuildErrorReply(base.GuildCodeNotFound)
		}
		if len(s.guild.members) >= base.GuildMaxMembers {
			return base.EncodeGuildErrorReply(base.GuildCodeFull)
		}
		chosen := s.guild.applicants[idx]
		s.guild.applicants = append(s.guild.applicants[:idx], s.guild.applicants[idx+1:]...)
		s.guild.members = append(s.guild.members, chosen)
		s.guild.version++
		return s.encodeGuildView(uid)
	case base.GuildSeqDetail:
		if s.guild == nil {
			return base.EncodeGuildErrorReply(base.GuildCodeNotFound)
		}
		return s.encodeGuildView(uid)
	default:
		return base.EncodeGuildErrorReply(base.GuildCodeInvalid)
	}
}

func (s *memRoomGuildServer) encodeGuildView(uid int64) []byte {
	role := base.GuildRoleGuest
	var members, applicants []base.GuildActor
	switch {
	case s.guild.members[0].UID == uid:
		role = base.GuildRoleLeader
		members = s.guild.members
		applicants = s.guild.applicants
	case hasActor(s.guild.members, uid):
		role = base.GuildRoleMember
		members = s.guild.members
	case hasActor(s.guild.applicants, uid):
		role = base.GuildRoleApplicant
	}
	buf := make([]byte, 0, 13+len(members)*16+len(applicants)*16)
	buf = append(buf, base.GuildWireVersion, base.GuildCodeOK)
	buf = binary.BigEndian.AppendUint64(buf, uint64(s.guild.version))
	buf = append(buf, role, byte(len(members)))
	for _, m := range members {
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.UID))
		buf = binary.BigEndian.AppendUint64(buf, uint64(m.SID))
	}
	buf = append(buf, byte(len(applicants)))
	for _, a := range applicants {
		buf = binary.BigEndian.AppendUint64(buf, uint64(a.UID))
		buf = binary.BigEndian.AppendUint64(buf, uint64(a.SID))
	}
	return buf
}

func hasActor(actors []base.GuildActor, uid int64) bool {
	return slices.ContainsFunc(actors, func(a base.GuildActor) bool { return a.UID == uid })
}

func parseMDInt64(md metadata.MD, key string) (int64, error) {
	vals := md.Get(key)
	if len(vals) != 1 {
		return 0, errors.New("missing metadata")
	}
	return strconv.ParseInt(vals[0], 10, 64)
}

//nolint:paralleltest // runGuildScenario initializes process-wide profile and security state
func TestGuildEndToEndSetupApproveRestore(t *testing.T) {
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })

	srvImpl := &memRoomGuildServer{boot: "room-boot-1", color: demoColor}
	gs := grpc.NewServer()
	roomv1.RegisterTunnelServiceServer(gs, srvImpl)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	creds, err := testCredentials()
	require.NoError(t, err)

	d := staticService{name: roomService, addr: lis.Addr().String(), boot: "room-boot-1"}
	for _, phase := range []string{guildPhaseSetup, guildPhaseApprove, guildPhaseRestore} {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		err := runGuildScenarioWith(ctx, phase, d, creds)
		cancel()
		require.NoError(t, err, "phase=%s", phase)
		// Wait briefly for gRPC stream teardown to record idle boundary.
		require.Eventually(t, func() bool {
			srvImpl.mu.Lock()
			defer srvImpl.mu.Unlock()
			return srvImpl.guildActive == 0
		}, 2*time.Second, 10*time.Millisecond)
	}

	srvImpl.mu.Lock()
	gotIdle := slices.Clone(srvImpl.idleHistory)
	gotActorSIDs := make(map[int64]int64, len(srvImpl.guildActorSIDs))
	for k, v := range srvImpl.guildActorSIDs {
		gotActorSIDs[k] = v
	}
	srvImpl.mu.Unlock()
	require.Equal(t, []int64{3, 4, 4}, gotIdle)
	require.Equal(t, map[int64]int64{
		guildLeaderUID: guildLeaderSID,
		guildApp1UID:   guildApp1SID,
		guildApp2UID:   guildApp2SID,
		guildGuestUID:  guildGuestSID,
	}, gotActorSIDs)

	// Cross-color isolation: a "green" SID=5 client connecting through its own authorized
	// ("green", 5) gateway with a real positive ticket must still be refused by the "blue"
	// Room server without opening a guild binding or changing version 4.
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	g, withdraw := probe.NewLoopbackGate("", d.boot, time.Now().Add(10*time.Second))
	defer withdraw()
	conn, err := routing.Dial(d, d.name, 1, g, grpc.WithNoProxy())
	require.NoError(t, err)
	cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
	require.True(t, ok)
	defer func() { _ = cc.Close() }()
	require.NoError(t, waitService(ctx, cc))
	srv, tcpAddr, err := startGuildGatewayForDomain(ctx, roomv1.NewTunnelServiceClient(cc), new(offlineDirectory), g, gatewayDomain{sid: 5, color: "green", zone: demoZone})
	require.NoError(t, err)
	defer func() { _ = stopGateway(srv) }()

	green, closeGreen, err := dialGuildClient(ctx, tcpAddr, 21, 5, "green", creds)
	require.NoError(t, err)
	defer closeGreen()
	_, err = green.guildCall(ctx, base.GuildSeqDetail, 0)
	require.Error(t, err, "cross-color client must be refused")

	srvImpl.mu.Lock()
	require.Equal(t, int64(4), srvImpl.guild.version)
	require.Equal(t, []int64{3, 4, 4}, srvImpl.idleHistory)
	_, greenRecorded := srvImpl.guildActorSIDs[21]
	require.False(t, greenRecorded, "cross-color actor must not reach guild bind")
	srvImpl.mu.Unlock()
}

func TestGuildPhaseSIDsAndNegativeInputs(t *testing.T) {
	t.Parallel()

	sids, err := guildPhaseSIDs(guildPhaseSetup)
	require.NoError(t, err)
	require.Equal(t, []int64{guildLeaderSID, guildApp1SID, guildApp2SID}, sids)

	sids, err = guildPhaseSIDs(guildPhaseApprove)
	require.NoError(t, err)
	require.Equal(t, []int64{guildLeaderSID}, sids)

	sids, err = guildPhaseSIDs(guildPhaseRestore)
	require.NoError(t, err)
	require.Equal(t, []int64{guildLeaderSID, guildApp1SID, guildApp2SID, guildGuestSID}, sids)

	_, err = guildPhaseSIDs("")
	require.Error(t, err)
	_, err = guildPhaseSIDs("unknown")
	require.Error(t, err)

	_, err = guildAddrFor(map[int64]string{1: "127.0.0.1:9001"}, 2)
	require.Error(t, err)
	_, err = guildAddrFor(map[int64]string{1: ""}, 1)
	require.Error(t, err)

	creds, err := testCredentials()
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		uid   int64
		sid   int64
		color string
		creds *credentials
	}{
		{name: "nil_creds", uid: 17, sid: 1, color: demoColor, creds: nil},
		{name: "zero_sid", uid: 17, sid: 0, color: demoColor, creds: creds},
		{name: "negative_sid", uid: 17, sid: -2, color: demoColor, creds: creds},
		{name: "zero_uid", uid: 0, sid: 1, color: demoColor, creds: creds},
		{name: "invalid_color", uid: 17, sid: 1, color: "BLUE", creds: creds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, dialErr := dialGuildClient(t.Context(), "127.0.0.1:1", tc.uid, tc.sid, tc.color, tc.creds)
			require.Error(t, dialErr)
		})
	}

	d := staticService{name: roomService, addr: "127.0.0.1:1", boot: "boot"}
	noop := func(map[int64]string) error { return nil }
	require.Error(t, withGuildGateways(t.Context(), d, nil, noop))
	require.Error(t, withGuildGateways(t.Context(), d, []int64{0}, noop))
	require.Error(t, withGuildGateways(t.Context(), d, []int64{1, 1}, noop))
}

//nolint:paralleltest // runGuildHealthScenarioWith initializes process-wide profile and security state
func TestGuildHealthEndToEndDegradeAndRecover(t *testing.T) {
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })

	srvImpl := &memRoomGuildServer{boot: "room-boot-health", color: demoColor}
	gs := grpc.NewServer()
	roomv1.RegisterTunnelServiceServer(gs, srvImpl)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	creds, err := testCredentials()
	require.NoError(t, err)
	d := staticService{name: roomService, addr: lis.Addr().String(), boot: "room-boot-health"}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	orchErr := make(chan error, 1)
	go func() {
		defer func() { _ = inW.Close() }()
		scanner := bufio.NewScanner(outR)
		if !scanner.Scan() || scanner.Text() != guildHealthSignalProbeDown {
			orchErr <- errors.New("expected PROBE_DOWN")
			return
		}
		srvImpl.guildDegraded.Store(true)
		if _, err := io.WriteString(inW, guildHealthSignalDegraded+"\n"); err != nil {
			orchErr <- err
			return
		}
		if !scanner.Scan() || scanner.Text() != guildHealthSignalProbeUp {
			orchErr <- errors.New("expected PROBE_UP")
			return
		}
		srvImpl.guildDegraded.Store(false)
		if _, err := io.WriteString(inW, guildHealthSignalRecovered+"\n"); err != nil {
			orchErr <- err
			return
		}
		orchErr <- scanner.Err()
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	err = runGuildHealthScenarioWith(ctx, d, creds, inR, outW)
	_ = outW.Close()
	require.NoError(t, err)
	require.NoError(t, <-orchErr)

	srvImpl.mu.Lock()
	require.Equal(t, 1, srvImpl.guildBindCounts[demoGuildID], "existing guild 72 binding must stay open across degrade and recover")
	require.Equal(t, 1, srvImpl.guildBindCounts[demoAltGuildID], "degraded new guild 73 bind must not retry")
	require.NotNil(t, srvImpl.guild)
	require.Equal(t, int64(1), srvImpl.guild.version)
	require.True(t, srvImpl.roomCreated)
	srvImpl.mu.Unlock()

	// Unexpected stdin signal and premature EOF must fail cleanly.
	for _, input := range []string{"UNEXPECTED\n", ""} {
		srvImpl2 := &memRoomGuildServer{boot: "room-boot-health", color: demoColor}
		lis2, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		gs2 := grpc.NewServer()
		roomv1.RegisterTunnelServiceServer(gs2, srvImpl2)
		go func() { _ = gs2.Serve(lis2) }()

		ctx2, cancel2 := context.WithTimeout(t.Context(), 8*time.Second)
		d2 := staticService{name: roomService, addr: lis2.Addr().String(), boot: "room-boot-health"}
		var outBuf strings.Builder
		err = runGuildHealthScenarioWith(ctx2, d2, creds, strings.NewReader(input), &outBuf)
		cancel2()
		gs2.Stop()
		_ = lis2.Close()
		require.Error(t, err, "input=%q must fail", input)
		require.Equal(t, guildHealthSignalProbeDown+"\n", outBuf.String())
	}
}
