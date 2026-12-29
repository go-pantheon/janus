package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
)

func checkPublication(ctx context.Context, owner *roomClient, g *admission.Gate, until time.Time, sends func() int64) error {
	g.Report(admission.Publication, false)
	defer g.ReportUntil(admission.Publication, until, nil)
	w := httptest.NewRecorder()
	g.Readyz(w, nil)
	if w.Code != http.StatusServiceUnavailable {
		return fmt.Errorf("发布异常时就绪检查返回 %d", w.Code)
	}
	return readBound(ctx, owner, sends, "发布探测失败 · 就绪 503 · 原绑定重读成功，转发 1 次")
}

func checkOutage(ctx context.Context, owner *roomClient, registration func(bool), sends func() int64) error {
	registration(false)
	before := sends()
	if err := owner.expectUnavailable(ctx); err != nil {
		return fmt.Errorf("房间详情未收到预期的网关拒绝：%w", err)
	}
	if delta := sends() - before; delta != 0 {
		return fmt.Errorf("网关不可用时 Room 发送增量应为 0，实际为 %d", delta)
	}
	if _, err := fmt.Println("网关整体不可用 · 详情未转发（gateway unavailable，转发 0 次）"); err != nil {
		return err
	}

	registration(true)
	return readBound(ctx, owner, sends, "准入恢复 · 同一连接重读成功，转发 1 次")
}

func readBound(ctx context.Context, owner *roomClient, sends func() int64, label string) error {
	before := sends()
	var result msg.SCRoomDetail
	if err := owner.call(ctx, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{}, &result); err != nil {
		return err
	}
	if result.Code != msg.SCRoomDetail_Succeeded {
		return fmt.Errorf("查询房间 %d 失败，返回 %s", owner.roomID, result.Code)
	}
	if delta := sends() - before; delta != 1 {
		return fmt.Errorf("重读 Room 发送增量应为 1，实际为 %d", delta)
	}
	return owner.show(label, result.Room, []int64{17, 82}, nil)
}

func (c *roomClient) expectUnavailable(ctx context.Context) error {
	q := &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(seq.RoomSeq_RoomDetail), Index: c.index, RouteId: c.roomID}
	if err := c.sendPacket(ctx, q, &msg.CSRoomDetail{}); err != nil {
		return err
	}
	var reply pkt.Packet
	if err := c.readPacket(&reply); err != nil {
		return err
	}
	want := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_ServerUnexpectedErr), Index: q.Index, ConnId: q.ConnId}
	if err := matchReply(want, &reply, c.roomID); err != nil {
		return err
	}
	var body msg.SCServerUnexpectedErr
	if err := decodeBody(&reply, &body); err != nil {
		return err
	}
	if body.Mod != q.Mod || body.Seq != q.Seq || body.Msg != "gateway unavailable" {
		return fmt.Errorf("系统错误不匹配，mod=%d seq=%d msg=%q", body.Mod, body.Seq, body.Msg)
	}
	c.index++
	return nil
}
