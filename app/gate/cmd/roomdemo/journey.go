package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

const (
	journeyName                  = "Nova17"
	guildDisabledIsolationMarker = "GUILD_DISABLED_ISOLATION_OK"
)

func playJourney(ctx context.Context, addr string, creds *credentials, roomID int64) error {
	want := make(packBalances)
	var (
		owner      *roomClient
		closeOwner func()
		err        error
	)
	if roomID != 0 {
		owner, closeOwner, err = dialRoomClientWithSID(ctx, addr, 17, 1, roomID, creds.tickets[0], creds.clientKey, creds.serverKey)
	} else {
		owner, closeOwner, err = dialRoomClient(ctx, addr, 17, roomID, creds.tickets[0], creds.clientKey, creds.serverKey)
	}
	if err != nil {
		return fmt.Errorf("玩家 17 连接或握手失败：%w", err)
	}
	defer closeOwner()
	if err := want.firstVisit(ctx, owner); err != nil {
		return err
	}
	var guest *roomClient
	if roomID != 0 {
		var closeGuest func()
		guest, closeGuest, err = dialRoomClient(ctx, addr, 82, roomID, creds.tickets[1], creds.clientKey, creds.serverKey)
		if err != nil {
			return fmt.Errorf("访客 82 连接或握手失败：%w", err)
		}
		defer closeGuest()
		if err := requestMembership(ctx, owner, guest); err != nil {
			return err
		}
		if err := owner.approve(ctx, guest.uid, msg.SCApproveRequestToJoinRoom_Succeeded); err != nil {
			return err
		}
		if err := journeyViews(ctx, "审批后", owner, guest); err != nil {
			return err
		}
		if err := verifyGuildDisabledIsolation(ctx, owner, []int64{owner.uid, guest.uid}, os.Stdout); err != nil {
			return err
		}
	}
	closeOwner()
	reloaded, closeReloaded, err := dialRoomClient(ctx, addr, owner.uid, roomID, creds.tickets[0], creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("玩家 17 重连或握手失败：%w", err)
	}
	defer closeReloaded()
	if err := want.reloadVisit(ctx, reloaded); err != nil {
		return err
	}
	if guest != nil {
		return journeyViews(ctx, "重连后", reloaded, guest)
	}
	return ctx.Err()
}

func journeyViews(ctx context.Context, step string, owner, guest *roomClient) error {
	if err := readMemberViews(ctx, step, owner, guest); err != nil {
		return err
	}
	_, err := fmt.Printf("%s本人 %d，成员 %d\n", step, owner.uid, guest.uid)
	return err
}

func checkInitialHero(user *msg.UserProto) error {
	if user.GetHeroList().GetHeroes()[1].GetId() != 1 {
		return fmt.Errorf("登录存档缺少英雄 1")
	}
	return nil
}

func (want packBalances) firstVisit(ctx context.Context, c *roomClient) error {
	user, err := c.login(ctx, false)
	if err != nil {
		return err
	}
	amount := user.GetStorage().GetItems()[3]
	if amount != 10 {
		return fmt.Errorf("道具 3 初始余额应为 10，实际为 %d", amount)
	}
	if _, err := fmt.Printf("初建英雄 1，初始道具 3 余额 %d\n", amount); err != nil {
		return err
	}
	if err := c.changeTime(ctx, "30"); err != nil {
		return err
	}
	if err := c.checkAdjustedTime(ctx, "调时 +30 分钟，业务时间校验通过"); err != nil {
		return err
	}
	if err := c.heartbeat(ctx, 120, msg.SCHeartbeat_ErrTime); err != nil {
		return err
	}
	if err := c.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return err
	}
	if _, err := fmt.Println("超差拒绝后正常心跳成功（超差 120 秒）"); err != nil {
		return err
	}
	var reply msg.SCUpdateName
	if err := c.playerCall(ctx, mod.ModuleID_User, int32(seq.UserSeq_UpdateName), &msg.CSUpdateName{Name: journeyName}, &reply); err != nil {
		return err
	}
	if reply.Code != msg.SCUpdateName_Succeeded || reply.IsIllegal {
		return fmt.Errorf("玩家 UpdateName 失败，返回 %s，非法昵称 %t", reply.Code, reply.IsIllegal)
	}
	return want.openPack(ctx, c, user)
}

func (want packBalances) reloadVisit(ctx context.Context, c *roomClient) error {
	user, err := c.login(ctx, true)
	if err != nil {
		return err
	}
	if err := want.checkReload(user); err != nil {
		return err
	}
	name := user.GetBasic().GetName()
	if name != journeyName {
		return fmt.Errorf("重载昵称应为 %s，实际为 %q", journeyName, name)
	}
	if _, err := fmt.Printf("重载英雄 1，重载昵称 %s\n", name); err != nil {
		return err
	}
	if err := c.checkAdjustedTime(ctx, "重载后核对偏移 +30 分钟"); err != nil {
		return err
	}
	if err := c.changeTime(ctx, "0"); err != nil {
		return err
	}
	if err := c.checkOffset(ctx, 0); err != nil {
		return err
	}
	if err := c.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return err
	}
	_, err = fmt.Println("调时归零，业务时间与系统时间一致，心跳成功")
	return err
}

func (c *roomClient) playerCall(ctx context.Context, module mod.ModuleID, op int32, in, out proto.Message) error {
	q := &pkt.Packet{Mod: int32(module), Seq: op, Index: c.index}
	if err := c.exchangeWithPush(ctx, q, c.uid, in, out, maxPlayerPushes); err != nil {
		return fmt.Errorf("玩家 %d %s/%d 序号 %d 未确认，停止且不重试：%w", c.uid, module, op, q.Index, err)
	}
	c.index++
	return nil
}

func (c *roomClient) login(ctx context.Context, reconnect bool) (*msg.UserProto, error) {
	var reply msg.SCLogin
	before := time.Now().Unix()
	if err := c.playerCall(ctx, mod.ModuleID_User, int32(seq.UserSeq_Login), &msg.CSLogin{Reconnect: reconnect}, &reply); err != nil {
		return nil, err
	}
	if reply.Code != msg.SCLogin_Succeeded {
		return nil, fmt.Errorf("玩家 Login 失败，返回 %s", reply.Code)
	}
	if err := checkSeconds("Login", reply.ServerTime, before, time.Now().Unix()); err != nil {
		return nil, err
	}
	expected, err := xid.EncodeID(c.uid)
	if err != nil {
		return nil, err
	}
	if reply.User.GetBasic().GetId() != expected {
		return nil, fmt.Errorf("玩家 %d Login 身份不符", c.uid)
	}
	if err := checkInitialHero(reply.User); err != nil {
		return nil, err
	}
	c.playerPushLimit = maxPlayerPushes
	return reply.User, nil
}

func (c *roomClient) checkAdjustedTime(ctx context.Context, step string) error {
	if err := c.checkOffset(ctx, 30*time.Minute); err != nil {
		return err
	}
	if _, err := fmt.Println(step); err != nil {
		return err
	}
	for range 2 {
		if err := c.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
			return err
		}
	}
	_, err := fmt.Println("连续心跳成功（2 次），回包时间与系统时间一致")
	return err
}

func (c *roomClient) heartbeat(ctx context.Context, skew int64, want msg.SCHeartbeat_Code) error {
	var reply msg.SCHeartbeat
	before := time.Now().Unix()
	if err := c.playerCall(ctx, mod.ModuleID_System, int32(seq.SystemSeq_Heartbeat), &msg.CSHeartbeat{ClientTime: before + skew}, &reply); err != nil {
		return err
	}
	if reply.Code != want {
		return fmt.Errorf("玩家 Heartbeat 偏差 %d 秒，预期 %s，实际 %s", skew, want, reply.Code)
	}
	return checkSeconds("Heartbeat", reply.ServerTime, before, time.Now().Unix())
}

func (c *roomClient) dev(ctx context.Context, module, cmd string, args map[string]string) (string, error) {
	var reply msg.SCDevExecute
	in := &msg.CSDevExecute{Mod: module, Cmd: cmd, Args: args}
	if err := c.playerCall(ctx, mod.ModuleID_Dev, int32(seq.DevSeq_DevExecute), in, &reply); err != nil {
		return "", err
	}
	if reply.Code != msg.SCDevExecute_Succeeded {
		return "", fmt.Errorf("%s 失败，返回 %s", cmd, reply.Code)
	}
	return reply.Message, nil
}

func (c *roomClient) changeTime(ctx context.Context, minutes string) error {
	_, err := c.dev(ctx, "System", "Change time", map[string]string{"Minutes": minutes})
	return err
}

func (c *roomClient) checkOffset(ctx context.Context, offset time.Duration) error {
	const cmd = "Show current time"
	before := time.Now().Add(offset).Unix()
	shown, err := c.dev(ctx, "System", cmd, nil)
	if err != nil {
		return err
	}
	after := time.Now().Add(offset).Unix()
	stamp, err := time.Parse(time.DateTime+" -0700", shown)
	if err != nil {
		return fmt.Errorf("%s 无效：%w", cmd, err)
	}
	return checkSeconds(cmd, stamp.Unix(), before, after)
}

func checkSeconds(op string, got, before, after int64) error {
	if got < before || got > after {
		return fmt.Errorf("%s 时间 %d 不在预期区间 [%d, %d]", op, got, before, after)
	}
	return nil
}

func verifyGuildDisabledIsolation(ctx context.Context, owner *roomClient, members []int64, out io.Writer) error {
	reply, err := owner.callGuild(ctx, owner.roomID, base.GuildSeqDetail, 0)
	if err != nil {
		return fmt.Errorf("公会禁用隔离校验失败：%w", err)
	}
	if reply.Code != base.GuildCodeUnavailable {
		return fmt.Errorf("公会禁用时预期 code=%d，实际 code=%d", base.GuildCodeUnavailable, reply.Code)
	}
	var roomDetail msg.SCRoomDetail
	if err := owner.call(ctx, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{}, &roomDetail); err != nil {
		return fmt.Errorf("公会 code=5 后同连接查房失败：%w", err)
	}
	if roomDetail.Code != msg.SCRoomDetail_Succeeded {
		return fmt.Errorf("公会 code=5 后同连接查房返回 %s", roomDetail.Code)
	}
	if err := checkView(roomDetail.Room, owner.roomID, members, nil); err != nil {
		return fmt.Errorf("公会 code=5 后同连接房间视图不符：%w", err)
	}
	if err := owner.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("公会 code=5 后同连接玩家心跳失败：%w", err)
	}
	_, err = fmt.Fprintln(out, guildDisabledIsolationMarker)
	return err
}

func (c *roomClient) callGuild(ctx context.Context, guildID int64, op int32, targetUID int64) (base.GuildReply, error) {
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
	remaining := c.playerPushLimit
	for {
		if err := ctx.Err(); err != nil {
			return base.GuildReply{}, err
		}
		var reply pkt.Packet
		if err := c.readPacket(&reply); err != nil {
			return base.GuildReply{}, fmt.Errorf("玩家 %d 公会 %d seq=%d 序号 %d 读取回包失败，停止且不重试：%w", c.uid, guildID, op, q.Index, err)
		}
		if remaining > 0 && reply.Index == 0 {
			if err := checkPlayerPush(&reply, c.uid); err != nil {
				return base.GuildReply{}, err
			}
			remaining--
			continue
		}
		if reply.Compress {
			return base.GuildReply{}, fmt.Errorf("玩家 %d 公会 %d seq=%d 收到禁止的压缩回包", c.uid, guildID, op)
		}
		if reply.DataVersion != 0 {
			return base.GuildReply{}, fmt.Errorf("玩家 %d 公会 %d seq=%d 回包 data_version=%d 非零", c.uid, guildID, op, reply.DataVersion)
		}
		if err := matchReply(q, &reply, guildID); err != nil {
			return base.GuildReply{}, fmt.Errorf("玩家 %d 公会 %d seq=%d %w", c.uid, guildID, op, err)
		}
		c.index++
		decoded, err := base.DecodeGuildReply(reply.Data)
		if err != nil {
			return base.GuildReply{}, fmt.Errorf("玩家 %d 公会 %d seq=%d 解码失败：%w", c.uid, guildID, op, err)
		}
		return decoded, nil
	}
}
