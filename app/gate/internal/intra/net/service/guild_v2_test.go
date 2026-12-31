package service

import (
	"bytes"
	"testing"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	climsg "github.com/go-pantheon/janus/gen/api/client/message"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestGuildV2EnabledEnv(t *testing.T) {
	t.Setenv(GuildV2EnabledEnv, "")
	_, err := GuildV2Enabled()
	require.Error(t, err)

	for _, bad := range []string{"true", "false", "2", " 1"} {
		t.Setenv(GuildV2EnabledEnv, bad)
		_, err := GuildV2Enabled()
		require.Error(t, err)
	}

	t.Setenv(GuildV2EnabledEnv, "0")
	enabled, err := GuildV2Enabled()
	require.NoError(t, err)
	require.False(t, enabled)

	t.Setenv(GuildV2EnabledEnv, "1")
	enabled, err = GuildV2Enabled()
	require.NoError(t, err)
	require.True(t, enabled)
}

func TestGuildV2HeaderOnlyPassthroughAndToggle(t *testing.T) {
	t.Parallel()

	s := &Service{guildEnabled: true}
	ss := xnet.NewSession(17, "blue", 1, xnet.WithSID(1))

	// 5 KB+ opaque Protobuf payload passes through without payload decoding.
	bigPayload := bytes.Repeat([]byte{0x42}, 5500)
	v2Detail := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildV2SeqDetail, RouteId: 72, Data: bigPayload}
	require.NoError(t, s.validateGuildPacket(ss, v2Detail))

	// data_version != 0 MUST stay rejected.
	badVer := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildV2SeqDetail, RouteId: 72, DataVersion: 2, Data: []byte{0x01}}
	require.Error(t, s.validateGuildPacket(ss, badVer))

	// Search requires route_id=0 and normalizes obj=1.
	search := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildV2SeqSearch, RouteId: 0, Data: []byte{0x0a, 0x01, 'a'}}
	require.NoError(t, s.validateGuildPacket(ss, search))
	oid, err := packetOID(int32(tunnels.GuildTunnelType), ss.UID(), search)
	require.NoError(t, err)
	require.Equal(t, int64(1), oid)

	badSearch := &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildV2SeqSearch, RouteId: 72}
	require.Error(t, s.validateGuildPacket(ss, badSearch))

	// Reply bounds: empty rejected, 5 KB+ accepted.
	require.Error(t, base.ValidateGuildReplyDataForSeq(base.GuildV2SeqDetail, nil))
	require.NoError(t, base.ValidateGuildReplyDataForSeq(base.GuildV2SeqDetail, bigPayload))
	require.Error(t, base.ValidateGuildReplyDataForSeq(base.GuildV2SeqDetail, make([]byte, base.MaxGuildV2PayloadBytes+1)))

	// Gating v2 off keeps v1 working while rejecting v2.
	s.SetGuildV2Disabled(true)
	require.Error(t, s.validateGuildPacket(ss, v2Detail))
	require.NoError(t, s.validateGuildPacket(ss, &pkt.Packet{Mod: base.GuildMod, Seq: base.GuildSeqDetail, RouteId: 72, Data: []byte{1}}))

	// v2 error reply encodes valid SCGuildReply Protobuf.
	raw, err := base.EncodeGuildV2ErrorReply(base.GuildCodeUnavailable)
	require.NoError(t, err)
	var sc climsg.SCGuildReply
	require.NoError(t, proto.Unmarshal(raw, &sc))
	require.Equal(t, climsg.GuildCode_GUILD_CODE_UNAVAILABLE, sc.Code)
}
