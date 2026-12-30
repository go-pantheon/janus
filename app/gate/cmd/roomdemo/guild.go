package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/tcp/frame"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	roomv1 "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

const (
	demoGuildID    int64 = 72
	demoAltGuildID int64 = 73

	guildPhaseSetup   = "setup"
	guildPhaseApprove = "approve"
	guildPhaseRestore = "restore"

	guildHealthSignalProbeDown = "PROBE_DOWN"
	guildHealthSignalDegraded  = "DEGRADED"
	guildHealthSignalProbeUp   = "PROBE_UP"
	guildHealthSignalRecovered = "RECOVERED"

	guildLeaderUID    int64 = 17
	guildLeaderSID    int64 = 1
	guildApp1UID      int64 = 18
	guildApp1SID      int64 = 2
	guildApp2UID      int64 = 19
	guildApp2SID      int64 = 3
	guildGuestUID     int64 = 20
	guildGuestSID     int64 = 4
	guildClientBadObj int64 = 999999
)

func validGuildPhase(phase string) bool {
	switch phase {
	case guildPhaseSetup, guildPhaseApprove, guildPhaseRestore:
		return true
	default:
		return false
	}
}

func guildPhaseSIDs(phase string) ([]int64, error) {
	switch phase {
	case guildPhaseSetup:
		return []int64{guildLeaderSID, guildApp1SID, guildApp2SID}, nil
	case guildPhaseApprove:
		return []int64{guildLeaderSID}, nil
	case guildPhaseRestore:
		return []int64{guildLeaderSID, guildApp1SID, guildApp2SID, guildGuestSID}, nil
	default:
		return nil, fmt.Errorf("未知公会演示阶段 %q", phase)
	}
}

func guildAddrFor(addrs map[int64]string, sid int64) (string, error) {
	addr, ok := addrs[sid]
	if !ok || addr == "" {
		return "", fmt.Errorf("缺少 SID=%d 对应授权网关地址", sid)
	}
	return addr, nil
}

func runGuildScenario(ctx context.Context, phase string, d staticService) error {
	creds, err := issueCredentials()
	if err != nil {
		return err
	}
	return runGuildScenarioWith(ctx, phase, d, creds)
}

func runGuildScenarioWith(ctx context.Context, phase string, d staticService, creds *credentials) error {
	sids, err := guildPhaseSIDs(phase)
	if err != nil {
		return err
	}
	return withGuildGateways(ctx, d, sids, func(addrs map[int64]string) error {
		return playGuild(ctx, addrs, phase, creds)
	})
}

func runGuildHealthScenario(ctx context.Context, d staticService, in io.Reader, out io.Writer) error {
	creds, err := issueCredentials()
	if err != nil {
		return err
	}
	return runGuildHealthScenarioWith(ctx, d, creds, in, out)
}

func runGuildHealthScenarioWith(ctx context.Context, d staticService, creds *credentials, in io.Reader, out io.Writer) error {
	return withGuildGateways(ctx, d, []int64{guildLeaderSID}, func(addrs map[int64]string) error {
		addr, err := guildAddrFor(addrs, guildLeaderSID)
		if err != nil {
			return err
		}
		return playGuildHealth(ctx, addr, creds, in, out)
	})
}

func withGuildGateways(ctx context.Context, d staticService, sids []int64, fn func(addrs map[int64]string) error) (err error) {
	if len(sids) == 0 {
		return errors.New("公会演示至少需要一个授权 SID")
	}
	seen := make(map[int64]struct{}, len(sids))
	for _, sid := range sids {
		if sid <= 0 {
			return fmt.Errorf("公会演示 SID 必须为正整数: %d", sid)
		}
		if _, dup := seen[sid]; dup {
			return fmt.Errorf("公会演示存在重复 SID: %d", sid)
		}
		seen[sid] = struct{}{}
	}

	profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
	profile.SetGRPCEndpoint(&url.URL{Scheme: "grpc", Host: "127.0.0.1:0"})

	until, ok := ctx.Deadline()
	if !ok {
		return errors.New("公会演示需要运行期限")
	}
	if maxUntil := time.Now().Add(19 * time.Second); until.After(maxUntil) {
		until = maxUntil
	}
	g, withdraw := probe.NewLoopbackGate("", d.boot, until)
	defer withdraw()

	conn, err := routing.Dial(d, d.name, 1, g, grpc.WithNoProxy())
	if err != nil {
		return err
	}
	cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
	if !ok {
		return errors.New("无法管理下游 Room gRPC 连接")
	}
	defer func() { err = errors.Join(err, cc.Close()) }()

	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitService(ready, cc); err != nil {
		return fmt.Errorf("房间服务 Room: %w", err)
	}

	rooms := roomv1.NewTunnelServiceClient(cc)
	servers := make([]*tcp.Server, 0, len(sids))
	addrs := make(map[int64]string, len(sids))
	defer func() {
		for i := len(servers) - 1; i >= 0; i-- {
			err = errors.Join(err, stopGateway(servers[i]))
		}
	}()

	for _, sid := range sids {
		domain := gatewayDomain{sid: sid, color: demoColor, zone: demoZone}
		srv, addr, startErr := startGuildGatewayForDomain(ctx, rooms, new(offlineDirectory), g, domain)
		if startErr != nil {
			return fmt.Errorf("启动公会网关 SID=%d 失败: %w", sid, startErr)
		}
		servers = append(servers, srv)
		addrs[sid] = addr
	}

	return fn(addrs)
}

type guildClient struct {
	*roomClient
	sid int64
}

func dialGuildClient(
	ctx context.Context,
	addr string,
	uid, sid int64,
	color string,
	creds *credentials,
) (*guildClient, func(), error) {
	return dialGuildClientWithCSSID(ctx, addr, uid, sid, 0, color, creds)
}

func dialGuildClientWithCSSID(
	ctx context.Context,
	addr string,
	uid, ticketSID, csSID int64,
	color string,
	creds *credentials,
) (*guildClient, func(), error) {
	if creds == nil {
		return nil, nil, errors.New("公会演示凭据不能为空")
	}
	ticket, err := creds.issuePositiveTicket(uid, ticketSID, color)
	if err != nil {
		return nil, nil, err
	}
	return dialGuildClientWithTicket(ctx, addr, uid, ticketSID, csSID, demoGuildID, ticket, creds.clientKey, creds.serverKey)
}

func dialGuildClientWithTicket(
	ctx context.Context,
	addr string,
	uid, sessionSID, csSID, guildID int64,
	ticket string,
	clientKey ed25519.PrivateKey,
	serverKey ed25519.PublicKey,
) (*guildClient, func(), error) {
	endpoint, err := netip.ParseAddrPort(addr)
	if err != nil || endpoint.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || endpoint.Port() == 0 {
		return nil, nil, errors.New("网关必须使用 127.0.0.1 回环地址和非零端口")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, nil, err
	}
	closeConn := func() { _ = conn.Close() }
	stop := context.AfterFunc(ctx, closeConn)
	cleanup := func() {
		if stop() {
			closeConn()
		}
	}
	rc := &roomClient{uid: uid, roomID: guildID, codec: frame.New(conn), cipher: xnet.NewUnCryptor()}
	if err := handshakeWithSID(ctx, rc, csSID, ticket, clientKey, serverKey); err != nil {
		cleanup()
		return nil, nil, err
	}
	return &guildClient{roomClient: rc, sid: sessionSID}, cleanup, nil
}

func (c *guildClient) guildCall(ctx context.Context, op int32, targetUID int64) (base.GuildReply, error) {
	return c.guildCallID(ctx, c.roomID, op, targetUID)
}

func (c *guildClient) guildCallID(ctx context.Context, guildID int64, op int32, targetUID int64) (base.GuildReply, error) {
	reqData, err := base.EncodeGuildRequest(op, targetUID)
	if err != nil {
		return base.GuildReply{}, err
	}
	q := &pkt.Packet{
		Mod:     base.GuildMod,
		Seq:     op,
		Index:   c.index,
		Obj:     guildClientBadObj,
		RouteId: guildID,
		Data:    reqData,
	}
	raw, err := proto.Marshal(q)
	if err != nil {
		return base.GuildReply{}, err
	}
	wire, err := c.cipher.Encrypt(raw)
	if err != nil {
		return base.GuildReply{}, err
	}
	if err := ctx.Err(); err != nil {
		return base.GuildReply{}, err
	}
	if err := c.codec.Encode(wire); err != nil {
		return base.GuildReply{}, err
	}
	var reply pkt.Packet
	if err := c.readPacket(&reply); err != nil {
		return base.GuildReply{}, fmt.Errorf("uid=%d guild=%d seq=%d 读取回包失败: %w", c.uid, guildID, op, err)
	}
	if reply.Compress {
		return base.GuildReply{}, fmt.Errorf("uid=%d guild=%d seq=%d 收到禁止的压缩回包", c.uid, guildID, op)
	}
	if reply.DataVersion != 0 {
		return base.GuildReply{}, fmt.Errorf("uid=%d guild=%d seq=%d 回包 data_version=%d 非零", c.uid, guildID, op, reply.DataVersion)
	}
	if err := matchReply(q, &reply, guildID); err != nil {
		return base.GuildReply{}, fmt.Errorf("uid=%d guild=%d seq=%d %w", c.uid, guildID, op, err)
	}
	c.index++
	decoded, err := base.DecodeGuildReply(reply.Data)
	if err != nil {
		return base.GuildReply{}, fmt.Errorf("uid=%d guild=%d seq=%d 解码失败: %w", c.uid, guildID, op, err)
	}
	return decoded, nil
}

func checkGuildOK(got base.GuildReply, version int64, role byte, members, applicants []base.GuildActor) error {
	if got.Code != base.GuildCodeOK {
		return fmt.Errorf("预期成功 code=0，实际 code=%d", got.Code)
	}
	if got.Version != version || got.Role != role || !slices.Equal(got.Members, members) || !slices.Equal(got.Applicants, applicants) {
		return fmt.Errorf("快照不符: got(ver=%d role=%d members=%v apps=%v) want(ver=%d role=%d members=%v apps=%v)",
			got.Version, got.Role, got.Members, got.Applicants, version, role, members, applicants)
	}
	return nil
}

func checkGuildCode(got base.GuildReply, want byte) error {
	if got.Code != want {
		return fmt.Errorf("预期错误码 %d，实际 %d", want, got.Code)
	}
	return nil
}

func playGuild(ctx context.Context, addrs map[int64]string, phase string, creds *credentials) error {
	switch phase {
	case guildPhaseSetup:
		return playGuildSetup(ctx, addrs, creds)
	case guildPhaseApprove:
		return playGuildApprove(ctx, addrs, creds)
	case guildPhaseRestore:
		return playGuildRestore(ctx, addrs, creds)
	default:
		return fmt.Errorf("未知公会演示阶段 %q", phase)
	}
}

func playGuildSetup(ctx context.Context, addrs map[int64]string, creds *credentials) error {
	leaderActor := base.GuildActor{UID: guildLeaderUID, SID: guildLeaderSID}
	app1Actor := base.GuildActor{UID: guildApp1UID, SID: guildApp1SID}
	app2Actor := base.GuildActor{UID: guildApp2UID, SID: guildApp2SID}

	leaderAddr, err := guildAddrFor(addrs, guildLeaderSID)
	if err != nil {
		return err
	}
	app1Addr, err := guildAddrFor(addrs, guildApp1SID)
	if err != nil {
		return err
	}
	app2Addr, err := guildAddrFor(addrs, guildApp2SID)
	if err != nil {
		return err
	}

	// Cover both CSHandshake.ServerId=0 (authoritative ticket supplies SID) and matching CSHandshake.ServerId.
	leader, closeLeader, err := dialGuildClientWithCSSID(ctx, leaderAddr, guildLeaderUID, guildLeaderSID, 0, demoColor, creds)
	if err != nil {
		return fmt.Errorf("会长连接失败: %w", err)
	}
	defer closeLeader()

	if err := setupRoomAndMissingGuild(ctx, leader); err != nil {
		return err
	}

	app1, closeApp1, err := dialGuildClientWithCSSID(ctx, app1Addr, guildApp1UID, guildApp1SID, 0, demoColor, creds)
	if err != nil {
		return fmt.Errorf("申请人 18 连接失败: %w", err)
	}
	defer closeApp1()

	app2, closeApp2, err := dialGuildClientWithCSSID(ctx, app2Addr, guildApp2UID, guildApp2SID, guildApp2SID, demoColor, creds)
	if err != nil {
		return fmt.Errorf("申请人 19 连接失败: %w", err)
	}
	defer closeApp2()

	if err := setupCreateAndApplications(ctx, leader, app1, app2, leaderActor); err != nil {
		return err
	}

	// Disconnect applicants before leader so leader holds the active binding through end of phase.
	closeApp1()
	closeApp2()

	r, err := leader.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 3, base.GuildRoleLeader, []base.GuildActor{leaderActor}, []base.GuildActor{app1Actor, app2Actor}); err != nil {
		return fmt.Errorf("会长最终核对 setup 列表失败: %w", err)
	}
	return checkSameIDRoomIntact(ctx, leader)
}

func setupRoomAndMissingGuild(ctx context.Context, leader *guildClient) error {
	var createdRoom msg.SCCreateRoom
	if err := leader.call(ctx, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: demoRoomType}, &createdRoom); err != nil {
		return fmt.Errorf("创建同 ID 房间失败: %w", err)
	}
	if createdRoom.Code != msg.SCCreateRoom_Succeeded {
		return fmt.Errorf("创建同 ID 房间返回 %s", createdRoom.Code)
	}
	if err := checkView(createdRoom.Room, demoGuildID, []int64{guildLeaderUID}, nil); err != nil {
		return fmt.Errorf("同 ID 房间初始视图异常: %w", err)
	}
	missingDetail, err := leader.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildCode(missingDetail, base.GuildCodeNotFound); err != nil {
		return fmt.Errorf("未建会详情应返回不存在: %w", err)
	}
	return nil
}

func setupCreateAndApplications(ctx context.Context, leader, app1, app2 *guildClient, leaderActor base.GuildActor) error {
	missingApply, err := app1.guildCall(ctx, base.GuildSeqApply, 0)
	if err != nil {
		return err
	}
	if err := checkGuildCode(missingApply, base.GuildCodeNotFound); err != nil {
		return fmt.Errorf("未建会申请应返回不存在: %w", err)
	}

	// Write 1 (v1): leader creates guild 72; repeat create and member apply stay idempotent.
	for _, op := range []int32{base.GuildSeqCreate, base.GuildSeqCreate, base.GuildSeqApply} {
		r, err := leader.guildCall(ctx, op, 0)
		if err != nil {
			return err
		}
		if err := checkGuildOK(r, 1, base.GuildRoleLeader, []base.GuildActor{leaderActor}, nil); err != nil {
			return fmt.Errorf("会长操作 seq=%d 核对失败: %w", op, err)
		}
	}

	// Non-leader create conflicts; guest detail is empty; guest approve is forbidden.
	if r, err := app1.guildCall(ctx, base.GuildSeqCreate, 0); err != nil {
		return err
	} else if err := checkGuildCode(r, base.GuildCodeConflict); err != nil {
		return fmt.Errorf("他人重复建会应冲突: %w", err)
	}
	if r, err := app1.guildCall(ctx, base.GuildSeqDetail, 0); err != nil {
		return err
	} else if err := checkGuildOK(r, 1, base.GuildRoleGuest, nil, nil); err != nil {
		return fmt.Errorf("访客详情核对失败: %w", err)
	}
	if r, err := app1.guildCall(ctx, base.GuildSeqApprove, guildApp1UID); err != nil {
		return err
	} else if err := checkGuildCode(r, base.GuildCodeForbidden); err != nil {
		return fmt.Errorf("访客越权审批应拒绝: %w", err)
	}

	// Write 2 (v2) & Write 3 (v3): cross-server applicants 18 (SID 2) and 19 (SID 3) apply + idempotent repeats.
	if err := applyTwiceAndCheck(ctx, app1, 2); err != nil {
		return err
	}
	if r, err := app1.guildCall(ctx, base.GuildSeqApprove, guildApp1UID); err != nil {
		return err
	} else if err := checkGuildCode(r, base.GuildCodeForbidden); err != nil {
		return fmt.Errorf("申请人越权审批应拒绝: %w", err)
	}
	return applyTwiceAndCheck(ctx, app2, 3)
}

func applyTwiceAndCheck(ctx context.Context, client *guildClient, wantVersion int64) error {
	for range 2 {
		r, err := client.guildCall(ctx, base.GuildSeqApply, 0)
		if err != nil {
			return err
		}
		if err := checkGuildOK(r, wantVersion, base.GuildRoleApplicant, nil, nil); err != nil {
			return fmt.Errorf("申请人 %d 申请核对失败: %w", client.uid, err)
		}
	}
	return nil
}

func checkSameIDRoomIntact(ctx context.Context, leader *guildClient) error {
	var roomDetail msg.SCRoomDetail
	if err := leader.call(ctx, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{}, &roomDetail); err != nil {
		return fmt.Errorf("核对同 ID 房间隔离失败: %w", err)
	}
	if roomDetail.Code != msg.SCRoomDetail_Succeeded {
		return fmt.Errorf("同 ID 房间查询返回 %s", roomDetail.Code)
	}
	if err := checkView(roomDetail.Room, demoGuildID, []int64{guildLeaderUID}, nil); err != nil {
		return fmt.Errorf("同 ID 房间被公会污染: %w", err)
	}
	return nil
}

func playGuildApprove(ctx context.Context, addrs map[int64]string, creds *credentials) error {
	leaderActor := base.GuildActor{UID: guildLeaderUID, SID: guildLeaderSID}
	app1Actor := base.GuildActor{UID: guildApp1UID, SID: guildApp1SID}
	app2Actor := base.GuildActor{UID: guildApp2UID, SID: guildApp2SID}
	members := []base.GuildActor{leaderActor, app1Actor}
	pending := []base.GuildActor{app2Actor}

	leaderAddr, err := guildAddrFor(addrs, guildLeaderSID)
	if err != nil {
		return err
	}
	leader, closeLeader, err := dialGuildClientWithCSSID(ctx, leaderAddr, guildLeaderUID, guildLeaderSID, guildLeaderSID, demoColor, creds)
	if err != nil {
		return fmt.Errorf("审批阶段会长连接失败: %w", err)
	}
	defer closeLeader()

	// Write 4 (v4): approve offline applicant 18 to take the final member slot.
	r, err := leader.guildCall(ctx, base.GuildSeqApprove, guildApp1UID)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleLeader, members, pending); err != nil {
		return fmt.Errorf("离线批准 18 核对失败: %w", err)
	}

	// Approving applicant 19 after full must return Full (code=3) without changing version.
	r, err = leader.guildCall(ctx, base.GuildSeqApprove, guildApp2UID)
	if err != nil {
		return err
	}
	if err := checkGuildCode(r, base.GuildCodeFull); err != nil {
		return fmt.Errorf("满员审批 19 应返回已满: %w", err)
	}

	// Re-approving already-joined member 18 must return idempotent OK at version 4.
	r, err = leader.guildCall(ctx, base.GuildSeqApprove, guildApp1UID)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleLeader, members, pending); err != nil {
		return fmt.Errorf("重批已入会成员 18 未幂等: %w", err)
	}

	r, err = leader.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleLeader, members, pending); err != nil {
		return fmt.Errorf("审批后会长详情核对失败: %w", err)
	}
	return nil
}

func playGuildRestore(ctx context.Context, addrs map[int64]string, creds *credentials) error {
	leaderActor := base.GuildActor{UID: guildLeaderUID, SID: guildLeaderSID}
	app1Actor := base.GuildActor{UID: guildApp1UID, SID: guildApp1SID}
	app2Actor := base.GuildActor{UID: guildApp2UID, SID: guildApp2SID}
	members := []base.GuildActor{leaderActor, app1Actor}
	pending := []base.GuildActor{app2Actor}

	leaderAddr, err := guildAddrFor(addrs, guildLeaderSID)
	if err != nil {
		return err
	}
	app1Addr, err := guildAddrFor(addrs, guildApp1SID)
	if err != nil {
		return err
	}
	app2Addr, err := guildAddrFor(addrs, guildApp2SID)
	if err != nil {
		return err
	}
	guestAddr, err := guildAddrFor(addrs, guildGuestSID)
	if err != nil {
		return err
	}

	leader, closeLeader, err := dialGuildClientWithCSSID(ctx, leaderAddr, guildLeaderUID, guildLeaderSID, 0, demoColor, creds)
	if err != nil {
		return fmt.Errorf("冷恢复会长连接失败: %w", err)
	}
	defer closeLeader()

	// Bind leader first and keep it connected until the end of restore.
	r, err := leader.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleLeader, members, pending); err != nil {
		return fmt.Errorf("冷恢复会长详情核对失败: %w", err)
	}

	member, closeMember, err := dialGuildClientWithCSSID(ctx, app1Addr, guildApp1UID, guildApp1SID, guildApp1SID, demoColor, creds)
	if err != nil {
		return fmt.Errorf("冷恢复成员 18 连接失败: %w", err)
	}
	defer closeMember()

	applicant, closeApplicant, err := dialGuildClientWithCSSID(ctx, app2Addr, guildApp2UID, guildApp2SID, 0, demoColor, creds)
	if err != nil {
		return fmt.Errorf("冷恢复待审 19 连接失败: %w", err)
	}
	defer closeApplicant()

	guest, closeGuest, err := dialGuildClientWithCSSID(ctx, guestAddr, guildGuestUID, guildGuestSID, guildGuestSID, demoColor, creds)
	if err != nil {
		return fmt.Errorf("冷恢复访客 20 连接失败: %w", err)
	}
	defer closeGuest()

	// Member sees members only (no applicants), repeat apply is idempotent, approve is forbidden.
	r, err = member.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleMember, members, nil); err != nil {
		return fmt.Errorf("冷恢复成员视图核对失败: %w", err)
	}
	r, err = member.guildCall(ctx, base.GuildSeqApply, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleMember, members, nil); err != nil {
		return fmt.Errorf("在册成员重复申请未幂等: %w", err)
	}
	r, err = member.guildCall(ctx, base.GuildSeqApprove, guildApp2UID)
	if err != nil {
		return err
	}
	if err := checkGuildCode(r, base.GuildCodeForbidden); err != nil {
		return fmt.Errorf("普通成员越权审批应拒绝: %w", err)
	}

	// Retained pending applicant sees empty lists and repeat apply stays idempotent OK.
	r, err = applicant.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleApplicant, nil, nil); err != nil {
		return fmt.Errorf("冷恢复待审者视图核对失败: %w", err)
	}
	r, err = applicant.guildCall(ctx, base.GuildSeqApply, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleApplicant, nil, nil); err != nil {
		return fmt.Errorf("满员后原待审者重复申请未幂等: %w", err)
	}

	// Guest sees empty lists and new apply on full guild returns Full (code=3).
	r, err = guest.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleGuest, nil, nil); err != nil {
		return fmt.Errorf("冷恢复访客视图核对失败: %w", err)
	}
	r, err = guest.guildCall(ctx, base.GuildSeqApply, 0)
	if err != nil {
		return err
	}
	if err := checkGuildCode(r, base.GuildCodeFull); err != nil {
		return fmt.Errorf("满员后新访客申请应返回已满: %w", err)
	}

	closeMember()
	closeApplicant()
	closeGuest()

	// Final leader check confirms version stayed 4 (zero writes during restore).
	r, err = leader.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return err
	}
	if err := checkGuildOK(r, 4, base.GuildRoleLeader, members, pending); err != nil {
		return fmt.Errorf("冷恢复终核版本变更: %w", err)
	}
	return nil
}

type lineResult struct {
	line string
	err  error
}

type signalReader struct {
	ch   chan lineResult
	done chan struct{}
}

func startSignalReader(in io.Reader) (*signalReader, func()) {
	r := &signalReader{
		ch:   make(chan lineResult, 2),
		done: make(chan struct{}),
	}
	go func() {
		defer close(r.ch)
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 0, 256), 1024)
		for scanner.Scan() {
			select {
			case r.ch <- lineResult{line: scanner.Text()}:
			case <-r.done:
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case r.ch <- lineResult{err: err}:
			case <-r.done:
			}
		}
	}()
	return r, func() { close(r.done) }
}

func (r *signalReader) expect(ctx context.Context, want string) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("等待 %s 超时或取消: %w", want, ctx.Err())
	case res, ok := <-r.ch:
		if !ok {
			return fmt.Errorf("等待 %s 时收到输入结束", want)
		}
		if res.err != nil {
			return fmt.Errorf("等待 %s 时读取失败: %w", want, res.err)
		}
		if res.line != want {
			return fmt.Errorf("预期信号 %q，实际收到 %q", want, res.line)
		}
		return nil
	}
}

func emitSignal(out io.Writer, token string) error {
	if _, err := fmt.Fprintln(out, token); err != nil {
		return fmt.Errorf("输出信号 %s 失败: %w", token, err)
	}
	return nil
}

func playGuildHealth(ctx context.Context, addr string, creds *credentials, in io.Reader, out io.Writer) error {
	leaderActor := base.GuildActor{UID: guildLeaderUID, SID: guildLeaderSID}
	leader, closeLeader, err := dialGuildClient(ctx, addr, guildLeaderUID, guildLeaderSID, demoColor, creds)
	if err != nil {
		return fmt.Errorf("公会健康演示连接失败: %w", err)
	}
	defer closeLeader()

	signals, stopSignals := startSignalReader(in)
	defer stopSignals()

	// Create Room 72 and Guild 72 on the same TCP connection and keep both bindings open.
	var createdRoom msg.SCCreateRoom
	if err := leader.call(ctx, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: demoRoomType}, &createdRoom); err != nil {
		return fmt.Errorf("创建房间 72 失败: %w", err)
	}
	if createdRoom.Code != msg.SCCreateRoom_Succeeded {
		return fmt.Errorf("创建房间 72 返回 %s", createdRoom.Code)
	}
	if err := checkView(createdRoom.Room, demoGuildID, []int64{guildLeaderUID}, nil); err != nil {
		return fmt.Errorf("房间 72 初始视图异常: %w", err)
	}
	createdGuild, err := leader.guildCall(ctx, base.GuildSeqCreate, 0)
	if err != nil {
		return fmt.Errorf("创建公会 72 失败: %w", err)
	}
	if err := checkGuildOK(createdGuild, 1, base.GuildRoleLeader, []base.GuildActor{leaderActor}, nil); err != nil {
		return fmt.Errorf("公会 72 初始快照异常: %w", err)
	}

	if err := emitSignal(out, guildHealthSignalProbeDown); err != nil {
		return err
	}
	if err := signals.expect(ctx, guildHealthSignalDegraded); err != nil {
		return err
	}

	// Degraded: existing Guild 72 detail -> code=5, new Guild 73 create -> code=5, Room 72 detail -> OK.
	degradedDetail, err := leader.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return fmt.Errorf("降级期间查询既有公会 72 失败: %w", err)
	}
	if err := checkGuildCode(degradedDetail, base.GuildCodeUnavailable); err != nil {
		return fmt.Errorf("降级期间既有公会 72 详情应返回不可用(5): %w", err)
	}

	degradedNew, err := leader.guildCallID(ctx, demoAltGuildID, base.GuildSeqCreate, 0)
	if err != nil {
		return fmt.Errorf("降级期间新绑创建公会 73 失败: %w", err)
	}
	if err := checkGuildCode(degradedNew, base.GuildCodeUnavailable); err != nil {
		return fmt.Errorf("降级期间新绑创建公会 73 应返回不可用(5): %w", err)
	}

	if err := checkSameIDRoomIntact(ctx, leader); err != nil {
		return fmt.Errorf("降级期间同连接普通房间 72 详情失败: %w", err)
	}

	if err := emitSignal(out, guildHealthSignalProbeUp); err != nil {
		return err
	}
	if err := signals.expect(ctx, guildHealthSignalRecovered); err != nil {
		return err
	}

	// Recovered: existing Guild 72 detail succeeds with original v1 snapshot.
	recoveredDetail, err := leader.guildCall(ctx, base.GuildSeqDetail, 0)
	if err != nil {
		return fmt.Errorf("恢复后查询既有公会 72 失败: %w", err)
	}
	if err := checkGuildOK(recoveredDetail, 1, base.GuildRoleLeader, []base.GuildActor{leaderActor}, nil); err != nil {
		return fmt.Errorf("恢复后公会 72 快照异常: %w", err)
	}
	return nil
}
