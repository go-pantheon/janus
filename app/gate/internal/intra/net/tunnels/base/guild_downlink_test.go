package base

import (
	"testing"

	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
)

func TestGuildV2DownlinkPushFence(t *testing.T) {
	t.Parallel()

	link := &Link{
		BaseTunnel: &BaseTunnel{tunnelType: tunnels.GuildTunnelType},
		current: &binding{
			envelope: &bindingv1.Envelope{
				Uid:          101,
				Session:      "sess-1",
				Epoch:        2,
				BootId:       "boot-a",
				ActivationId: "act-1",
			},
			ctx: t.Context(),
		},
	}

	validPush := &intra.TunnelResponse{
		Index:       1,
		Obj:         950,
		Mod:         GuildMod,
		Seq:         GuildV2SeqPostMessage,
		DataVersion: 0,
		Data:        []byte{0x08, 0x00},
		Envelope: &bindingv1.Envelope{
			Uid:          101,
			Session:      "sess-1",
			Epoch:        2,
			BootId:       "boot-a",
			ActivationId: "act-1",
		},
	}
	require.True(t, isPush(validPush, tunnels.GuildTunnelType))
	require.True(t, link.current.matches(validPush))
	require.True(t, link.accept(validPush))
	require.Equal(t, int32(1), link.pushIndex)

	// Replayed/non-monotonic index is rejected.
	require.False(t, link.accept(validPush))

	// Fragmented push is rejected.
	fragPush := &intra.TunnelResponse{
		Index:       2,
		Obj:         950,
		Mod:         GuildMod,
		Seq:         GuildV2SeqPostMessage,
		DataVersion: 0,
		FragId:      1,
		Data:        []byte{0x08, 0x00},
		Envelope:    validPush.Envelope,
	}
	require.False(t, link.accept(fragPush))

	// Stale Epoch or wrong BootID fails binding.matches fence.
	staleEpoch := &intra.TunnelResponse{
		Index: 2, Obj: 950, Mod: GuildMod, Seq: GuildV2SeqPostMessage, Data: []byte{0x08, 0x00},
		Envelope: &bindingv1.Envelope{Uid: 101, Session: "sess-1", Epoch: 1, BootId: "boot-a", ActivationId: "act-1"},
	}
	require.False(t, link.current.matches(staleEpoch))

	wrongBoot := &intra.TunnelResponse{
		Index: 2, Obj: 950, Mod: GuildMod, Seq: GuildV2SeqPostMessage, Data: []byte{0x08, 0x00},
		Envelope: &bindingv1.Envelope{Uid: 101, Session: "sess-1", Epoch: 2, BootId: "boot-b", ActivationId: "act-1"},
	}
	require.False(t, link.current.matches(wrongBoot))

	// Next monotonic valid push succeeds cleanly.
	nextPush := &intra.TunnelResponse{
		Index: 2, Obj: 950, Mod: GuildMod, Seq: GuildV2SeqPostMessage, Data: []byte{0x08, 0x00},
		Envelope: validPush.Envelope,
	}
	require.True(t, link.accept(nextPush))
	require.Equal(t, int32(2), link.pushIndex)

	// Disallowed seq is rejected by isPush.
	badSeq := &intra.TunnelResponse{
		Index: 3, Obj: 950, Mod: GuildMod, Seq: GuildV2SeqCreate, Data: []byte{0x08, 0x00},
		Envelope: validPush.Envelope,
	}
	require.False(t, isPush(badSeq, tunnels.GuildTunnelType))
}
