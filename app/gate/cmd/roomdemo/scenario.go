package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	msg "github.com/go-pantheon/janus/gen/api/client/message"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
)

const demoRoomType = 4

func play(ctx context.Context, addr string, roomID int64, c *credentials, resume bool) error {
	return playWithOutage(ctx, addr, roomID, c, resume, nil)
}

func playWithOutage(ctx context.Context, addr string, roomID int64, c *credentials, resume bool, outage func(context.Context, *roomClient) error) error {
	if roomID <= 0 {
		return errors.New("房间号必须为正整数")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	owner, closeOwner, err := dialRoomClient(ctx, addr, 17, roomID, c.tickets[0], c.clientKey, c.serverKey)
	if err != nil {
		return fmt.Errorf("用户 17 连接或握手失败：%w", err)
	}
	defer closeOwner()
	guest, closeGuest, err := dialRoomClient(ctx, addr, 82, roomID, c.tickets[1], c.clientKey, c.serverKey)
	if err != nil {
		return fmt.Errorf("用户 82 连接或握手失败：%w", err)
	}
	defer closeGuest()

	if resume {
		return readMemberViews(ctx, "回收后重读", owner, guest)
	}
	if err := requestMembership(ctx, owner, guest); err != nil {
		return err
	}

	// Keep the original connection open until the new session has read the same application.
	replacement, closeReplacement, err := dialRoomClient(ctx, addr, owner.uid, roomID, c.tickets[0], c.clientKey, c.serverKey)
	if err != nil {
		return fmt.Errorf("房主重新连接或握手失败：%w", err)
	}
	defer closeReplacement()
	if err := replacement.detail(ctx, "换连后核对申请", []int64{owner.uid}, []int64{guest.uid}); err != nil {
		return err
	}
	closeOwner()
	if err := replacement.approve(ctx, guest.uid, msg.SCApproveRequestToJoinRoom_Succeeded); err != nil {
		return err
	}
	if err := readMemberViews(ctx, "批准后查看", replacement, guest); err != nil {
		return err
	}
	if outage != nil {
		return outage(ctx, replacement)
	}
	return nil
}

func readMemberViews(ctx context.Context, step string, owner, guest *roomClient) error {
	for _, client := range []*roomClient{owner, guest} {
		if err := client.detail(ctx, step, []int64{owner.uid, guest.uid}, nil); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func requestMembership(ctx context.Context, owner, guest *roomClient) error {
	roomID := owner.roomID
	var created msg.SCCreateRoom
	if err := owner.call(ctx, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: demoRoomType}, &created); err != nil {
		return err
	}
	if created.Code != msg.SCCreateRoom_Succeeded {
		return fmt.Errorf("创建房间 %d 失败，返回 %s", roomID, created.Code)
	}
	if err := owner.show("创建房间", created.Room, []int64{owner.uid}, nil); err != nil {
		return err
	}

	var applied msg.SCRequestToJoinRoom
	if err := guest.call(ctx, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{}, &applied); err != nil {
		return err
	}
	if applied.Code != msg.SCRequestToJoinRoom_Succeeded {
		return fmt.Errorf("申请加入房间 %d 失败，返回 %s", roomID, applied.Code)
	}
	if _, err := fmt.Printf("用户 %d 已申请加入房间 %d（%s）\n", guest.uid, roomID, applied.Code); err != nil {
		return err
	}
	if err := guest.detail(ctx, "访客视图", nil, nil); err != nil {
		return err
	}
	if err := guest.approve(ctx, guest.uid, msg.SCApproveRequestToJoinRoom_ErrUnauthorized); err != nil {
		return err
	}
	return owner.detail(ctx, "房主查看申请", []int64{owner.uid}, []int64{guest.uid})
}

func (c *roomClient) approve(ctx context.Context, target int64, want msg.SCApproveRequestToJoinRoom_Code) error {
	var result msg.SCApproveRequestToJoinRoom
	if err := c.call(ctx, seq.RoomSeq_ApproveRequestToJoinRoom, &msg.CSApproveRequestToJoinRoom{UserId: target}, &result); err != nil {
		return err
	}
	if result.Code != want {
		return fmt.Errorf("用户 %d 审批 %d 的申请，预期 %s，实际 %s", c.uid, target, want, result.Code)
	}
	if result.Code == msg.SCApproveRequestToJoinRoom_ErrUnauthorized {
		_, err := fmt.Printf("用户 %d 尝试审批自己的申请，被拒绝（%s）\n", c.uid, result.Code)
		return err
	}
	_, err := fmt.Printf("房主 %d 批准用户 %d 加入（%s）\n", c.uid, target, result.Code)
	return err
}

func (c *roomClient) detail(ctx context.Context, step string, members, requests []int64) error {
	var result msg.SCRoomDetail
	if err := c.call(ctx, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{}, &result); err != nil {
		return err
	}
	if result.Code != msg.SCRoomDetail_Succeeded {
		return fmt.Errorf("用户 %d 查询房间 %d 失败，返回 %s", c.uid, c.roomID, result.Code)
	}
	return c.show(step, result.Room, members, requests)
}

func (c *roomClient) show(step string, room *msg.RoomProto, members, requests []int64) error {
	if err := checkView(room, c.roomID, members, requests); err != nil {
		return fmt.Errorf("用户 %d %s：%w", c.uid, step, err)
	}
	_, err := fmt.Printf("用户 %d（%s）房间 %d，房主 %s，可见成员 %v，可见待审 %v\n",
		c.uid, step, room.Basic.Id, room.Basic.Creator.Id, slices.Sorted(maps.Keys(room.Members)), room.Requests)
	return err
}

func checkView(room *msg.RoomProto, id int64, members, requests []int64) error {
	basic := room.GetBasic()
	if basic.GetId() != id || basic.GetRoomType() != demoRoomType || basic.GetCreator().GetId() != "17" {
		return fmt.Errorf("房间信息不符，房间 %d，类型 %d，房主 %q", basic.GetId(), basic.GetRoomType(), basic.GetCreator().GetId())
	}
	if len(room.Members) != len(members) || !slices.Equal(room.Requests, requests) || len(room.Invitees) != 0 {
		return fmt.Errorf("房间 %d 视图不符，成员 %v，待审 %v，邀请 %v", id, slices.Sorted(maps.Keys(room.Members)), room.Requests, room.Invitees)
	}
	for _, uid := range members {
		if room.Members[uid].GetUser().GetId() != strconv.FormatInt(uid, 10) {
			return fmt.Errorf("房间 %d 的成员 %d 缺失或身份不符", id, uid)
		}
	}
	return nil
}
