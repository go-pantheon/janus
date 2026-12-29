package main

import (
	"io"
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type packCodec struct {
	sent    []*pkt.Packet
	replies []*pkt.Packet
}

func (p *packCodec) Encode(data xnet.Pack) error {
	q := new(pkt.Packet)
	if err := proto.Unmarshal(data, q); err != nil {
		return err
	}
	p.sent = append(p.sent, q)
	return nil
}

func (p *packCodec) Decode() (xnet.Pack, func(), error) {
	if len(p.replies) == 0 {
		return nil, nil, io.EOF
	}
	data, err := proto.Marshal(p.replies[0])
	p.replies = p.replies[1:]
	return data, func() {}, err
}

func packFrame(t *testing.T, module mod.ModuleID, op, index int32, body proto.Message) *pkt.Packet {
	t.Helper()
	data, err := proto.Marshal(body)
	require.NoError(t, err)
	return &pkt.Packet{Mod: int32(module), Seq: op, Index: index, Obj: 17, RouteId: 17, Data: data}
}

func TestPackJourney(t *testing.T) {
	t.Parallel()
	dev := func(i int32) *pkt.Packet {
		return packFrame(t, mod.ModuleID_Dev, int32(seq.DevSeq_DevExecute), i, &msg.SCDevExecute{Code: msg.SCDevExecute_Succeeded})
	}
	codec := &packCodec{replies: []*pkt.Packet{
		dev(1), dev(2), dev(3),
		packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_UsePack), 4, &msg.SCUsePack{Id: 1, Code: msg.SCUsePack_ErrPackLimit}),
		dev(5),
		packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_PushItemUpdated), 0, &msg.SCPushItemUpdated{Packs: map[int64]uint64{1: 0}}),
		packFrame(t, mod.ModuleID_Hero, int32(seq.HeroSeq_PushHeroUnlock), 0, &msg.SCPushHeroUnlock{Heroes: []*msg.HeroProto{{Id: 2, Level: 1}}}),
		packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_UsePack), 6, &msg.SCUsePack{Id: 1, Code: msg.SCUsePack_Succeeded, Prizes: map[int64]int64{1: 100, 2: 300, 4: 10, 5: 2}}),
	}}
	c := &roomClient{uid: 17, index: 1, codec: codec, cipher: xnet.NewUnCryptor()}
	want := make(packBalances)
	u := &msg.UserProto{Storage: &msg.UserStorageProto{Items: map[int64]uint64{1: 7, 2: 9, 4: 3}}}
	require.NoError(t, want.openPack(t.Context(), c, u))
	require.Len(t, codec.sent, 6)
	for i, q := range codec.sent {
		require.Equal(t, int32(i+1), q.Index)
	}
	for i, args := range map[int][]string{0: {"Add Pack", "1", "1"}, 1: {"Add Item", "1", "9223372036854775800"}, 2: {"Add Item", "5", "5"}, 4: {"Sub Item", "1", "9223372036854775807"}} {
		var in msg.CSDevExecute
		require.NoError(t, proto.Unmarshal(codec.sent[i].Data, &in))
		require.Equal(t, "Storage", in.Mod)
		require.Equal(t, args[0], in.Cmd)
		require.Equal(t, map[string]string{"ItemID": args[1], "Amount": args[2]}, in.Args)
	}
	for _, i := range []int{3, 5} {
		var in msg.CSUsePack
		require.NoError(t, proto.Unmarshal(codec.sent[i].Data, &in))
		require.Equal(t, int64(1), in.Id)
	}
	u.Storage.Items = map[int64]uint64{1: 100, 2: 309, 4: 13, 5: 1}
	require.ErrorContains(t, want.checkReload(u), "英雄 2")
	u.HeroList = &msg.UserHeroListProto{Heroes: map[int64]*msg.HeroProto{2: {Id: 2}}}
	require.NoError(t, want.checkReload(u))
	for id := range u.Storage.Items {
		u.Storage.Items[id]++
		require.Error(t, want.checkReload(u))
		u.Storage.Items[id]--
	}
	u.Storage.Packs = map[int64]uint64{1: 1}
	require.Error(t, want.checkReload(u))
}

func TestPackRejectsUnexpectedFrames(t *testing.T) {
	t.Parallel()
	push := packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_PushItemUpdated), 0, &msg.SCPushItemUpdated{Items: map[int64]uint64{1: 1}})
	for _, change := range []func(*pkt.Packet){
		func(p *pkt.Packet) { p.Obj++ }, func(p *pkt.Packet) { p.RouteId++ }, func(p *pkt.Packet) { p.ConnId++ }, func(p *pkt.Packet) { p.FragCount++ }, func(p *pkt.Packet) { p.Index++ }, func(p *pkt.Packet) { p.Seq++ }, func(p *pkt.Packet) { p.Data = nil },
	} {
		bad := proto.CloneOf(push)
		change(bad)
		require.Error(t, checkPlayerPush(bad, 17))
	}
	codec := new(packCodec)
	for range maxPlayerPushes + 2 {
		codec.replies = append(codec.replies, push)
	}
	c := &roomClient{uid: 17, index: 1, codec: codec, cipher: xnet.NewUnCryptor()}
	_, err := c.usePack(t.Context(), msg.SCUsePack_ErrPackLimit)
	require.ErrorContains(t, err, "未确认")
	require.Len(t, codec.sent, 1)
	require.Len(t, codec.replies, 1)
	for _, reply := range []*msg.SCUsePack{{Id: 2, Code: msg.SCUsePack_ErrPackLimit}, {Id: 1, Code: msg.SCUsePack_ErrPackNotExist}, {Id: 1, Code: msg.SCUsePack_ErrPackLimit, Prizes: map[int64]int64{5: 1}}} {
		codec.replies = []*pkt.Packet{packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_UsePack), c.index, reply)}
		_, err = c.usePack(t.Context(), msg.SCUsePack_ErrPackLimit)
		require.ErrorContains(t, err, "礼包 1 预期")
	}
	require.Error(t, make(packBalances).record(nil, map[int64]int64{1: 100, 2: 100}))
}

func TestPackStopsAtInvalidPush(t *testing.T) {
	t.Parallel()
	for _, body := range []proto.Message{
		&msg.SCPushItemUpdated{Items: map[int64]uint64{1: 0, 0: 1}},
		&msg.SCPushItemUpdated{Items: map[int64]uint64{-1: 1}},
		&msg.SCPushItemUpdated{Packs: map[int64]uint64{0: 1}},
		&msg.SCPushItemUpdated{Packs: map[int64]uint64{-1: 1}},
		&msg.SCPushHeroUnlock{Heroes: []*msg.HeroProto{{Id: 2, Level: 1}, {Id: 0}}},
		&msg.SCPushHeroUnlock{Heroes: []*msg.HeroProto{{Id: 2}}},
	} {
		module, op := mod.ModuleID_Storage, int32(seq.StorageSeq_PushItemUpdated)
		if _, ok := body.(*msg.SCPushHeroUnlock); ok {
			module, op = mod.ModuleID_Hero, int32(seq.HeroSeq_PushHeroUnlock)
		}
		codec := &packCodec{replies: []*pkt.Packet{
			packFrame(t, module, op, 0, body),
			packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_UsePack), 7, &msg.SCUsePack{Id: 1, Code: msg.SCUsePack_ErrPackLimit}),
		}}
		c := &roomClient{uid: 17, index: 7, codec: codec, cipher: xnet.NewUnCryptor()}
		_, err := c.usePack(t.Context(), msg.SCUsePack_ErrPackLimit)
		require.ErrorContains(t, err, "推送无效")
		require.Len(t, codec.sent, 1)
		require.Len(t, codec.replies, 1)
		require.EqualValues(t, 7, c.index)
	}
}

func TestInventoryPushShape(t *testing.T) {
	t.Parallel()
	frame := func(body proto.Message) *pkt.Packet {
		return packFrame(t, mod.ModuleID_Storage, int32(seq.StorageSeq_PushItemUpdated), 0, body)
	}
	update := frame(&msg.SCPushItemUpdated{Items: map[int64]uint64{1: 0, 5: 1}, Packs: map[int64]uint64{1: 0}})
	require.NoError(t, checkPlayerPush(update, 17))
	update.Data = append(update.Data, update.Data...)
	require.Error(t, checkPlayerPush(update, 17))
	unlock := &msg.SCPushHeroUnlock{Heroes: []*msg.HeroProto{{Id: 2, Level: 1, Skills: map[int64]int64{201: 1}}}}
	require.Error(t, checkPlayerPush(frame(unlock), 17))
	swapped := packFrame(t, mod.ModuleID_Hero, int32(seq.HeroSeq_PushHeroUnlock), 0, &msg.SCPushItemUpdated{Items: map[int64]uint64{2: 1}})
	require.Error(t, checkPlayerPush(swapped, 17))
}
