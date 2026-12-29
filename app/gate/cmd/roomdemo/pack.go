package main

import (
	"context"
	"fmt"
	"math"
	"strconv"

	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/encoding/protowire"
)

// Allow interleaved inventory updates, shard debits and hero unlocks per request.
const maxPlayerPushes = 8

// Protobuf map decoding discards unknown entry fields. A mislabeled hero
// would otherwise look like an inventory update. The local Go sender emits
// both the key and the value, including a zero balance.
func validEntry(data []byte) bool {
	var seen uint8
	for len(data) > 0 {
		field, kind, n := protowire.ConsumeTag(data)
		if n < 0 || kind != protowire.VarintType || (field != 1 && field != 2) || seen&(1<<field) != 0 {
			return false
		}
		seen |= 1 << field
		_, m := protowire.ConsumeVarint(data[n:])
		if m < 0 {
			return false
		}
		data = data[n+m:]
	}
	return seen == (1<<1 | 1<<2)
}

func validInventoryPush(data []byte, update *msg.SCPushItemUpdated) bool {
	remaining := len(update.Items) + len(update.Packs)
	if remaining == 0 || !validBalanceIDs(update.Items, 5) || !validBalanceIDs(update.Packs, 1) {
		return false
	}
	for len(data) > 0 {
		field, kind, n := protowire.ConsumeTag(data)
		if n < 0 || kind != protowire.BytesType || (field != 1 && field != 2) {
			return false
		}
		entry, m := protowire.ConsumeBytes(data[n:])
		if m < 0 || !validEntry(entry) {
			return false
		}
		remaining--
		data = data[n+m:]
	}
	return remaining == 0
}

func validBalanceIDs(balances map[int64]uint64, maxID int64) bool {
	for id := range balances {
		if id <= 0 || id > maxID {
			return false
		}
	}
	return true
}

func checkPlayerPush(p *pkt.Packet, uid int64) error {
	if err := matchReply(&pkt.Packet{Mod: p.Mod, Seq: p.Seq}, p, uid); err != nil {
		return err
	}
	switch {
	case p.Mod == int32(mod.ModuleID_Storage) && p.Seq == int32(seq.StorageSeq_PushItemUpdated):
		var update msg.SCPushItemUpdated
		if err := decodeBody(p, &update); err != nil {
			return err
		}
		if validInventoryPush(p.Data, &update) {
			return nil
		}
	case p.Mod == int32(mod.ModuleID_Hero) && p.Seq == int32(seq.HeroSeq_PushHeroUnlock):
		var unlock msg.SCPushHeroUnlock
		if err := decodeBody(p, &unlock); err != nil {
			return err
		}
		// Hero 1 exists at login. Only hero 2 can be unlocked in this journey.
		if len(unlock.Heroes) == 1 && unlock.Heroes[0].GetId() == 2 && unlock.Heroes[0].GetLevel() > 0 {
			return nil
		}
	}
	return fmt.Errorf("玩家 %d 推送无效 mod=%d seq=%d", uid, p.Mod, p.Seq)
}

type packBalances map[int64]uint64

func (c *roomClient) storageDev(ctx context.Context, cmd, id string, amount uint64) error {
	_, err := c.dev(ctx, "Storage", cmd, map[string]string{"ItemID": id, "Amount": strconv.FormatUint(amount, 10)})
	return err
}

func (c *roomClient) usePack(ctx context.Context, want msg.SCUsePack_Code) (map[int64]int64, error) {
	var reply msg.SCUsePack
	if err := c.playerCall(ctx, mod.ModuleID_Storage, int32(seq.StorageSeq_UsePack), &msg.CSUsePack{Id: 1}, &reply); err != nil {
		return nil, err
	}
	if reply.Id != 1 || reply.Code != want || (want == msg.SCUsePack_ErrPackLimit && len(reply.Prizes) != 0) {
		return nil, fmt.Errorf("礼包 1 预期 %s，实际 id=%d code=%s 奖品=%v", want, reply.Id, reply.Code, reply.Prizes)
	}
	return reply.Prizes, nil
}

func (want packBalances) openPack(ctx context.Context, c *roomClient, user *msg.UserProto) error {
	items := user.GetStorage().GetItems()
	if user.GetStorage().GetPacks()[1] != 0 || items[1] >= math.MaxInt64 || items[5] != 0 || user.GetHeroList().GetHeroes()[2] != nil {
		return fmt.Errorf("开包前礼包、道具或英雄初始状态异常")
	}
	if err := c.storageDev(ctx, "Add Pack", "1", 1); err != nil {
		return err
	}
	if err := c.storageDev(ctx, "Add Item", "1", math.MaxInt64-items[1]); err != nil {
		return err
	}
	if err := c.storageDev(ctx, "Add Item", "5", 5); err != nil {
		return err
	}
	if _, err := c.usePack(ctx, msg.SCUsePack_ErrPackLimit); err != nil {
		return err
	}
	if _, err := fmt.Println("礼包 1 容量不足，未发奖。腾出空间后使用原礼包。"); err != nil {
		return err
	}
	if err := c.storageDev(ctx, "Sub Item", "1", math.MaxInt64); err != nil {
		return err
	}
	prizes, err := c.usePack(ctx, msg.SCUsePack_Succeeded)
	if err != nil {
		return err
	}
	if err := want.record(items, prizes); err != nil {
		return err
	}
	_, err = fmt.Printf("礼包 1 开包成功，奖励为道具 1 × %d、2 × %d、4 × %d、5 × %d\n", prizes[1], prizes[2], prizes[4], prizes[5])
	return err
}

func (want packBalances) record(items map[int64]uint64, prizes map[int64]int64) error {
	if prizes[1] < 100 || prizes[2] < 100 || prizes[5] < 1 {
		return fmt.Errorf("礼包 1 缺少必得奖品 %v", prizes)
	}
	// Item 1 was cleared. Five shards were added before the six-shard unlock.
	want[1], want[2], want[4], want[5] = 0, items[2], items[4], 5
	for id, n := range prizes {
		if base, ok := want[id]; !ok || n <= 0 || base > math.MaxInt64-uint64(n) {
			return fmt.Errorf("礼包 1 奖品异常 %d=%d", id, n)
		}
		want[id] += uint64(n)
	}
	want[5] -= 6
	return nil
}

func (want packBalances) checkReload(user *msg.UserProto) error {
	if n := user.GetStorage().GetPacks()[1]; n != 0 {
		return fmt.Errorf("礼包 1 重载后仍有 %d 个", n)
	}
	for id, n := range want {
		if got := user.GetStorage().GetItems()[id]; got != n {
			return fmt.Errorf("重载道具 %d 预期 %d，实际 %d", id, n, got)
		}
	}
	if user.GetHeroList().GetHeroes()[2].GetId() != 2 {
		return fmt.Errorf("重载缺少英雄 2")
	}
	_, err := fmt.Printf("英雄 2 已解锁，扣除 6 份碎片。重载后礼包 1 余额 0，道具 5 余额 %d，开包重载一致。\n", user.GetStorage().GetItems()[5])
	return err
}
