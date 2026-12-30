package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func encodeTestClientGuildOK(ver int64, role byte, members, applicants []base.GuildActor) []byte {
	buf := make([]byte, 0, 13+len(members)*16+len(applicants)*16)
	buf = append(buf, base.GuildWireVersion, base.GuildCodeOK)
	buf = binary.BigEndian.AppendUint64(buf, uint64(ver))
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

func makeTestFrame(t *testing.T, name, kind string, valid bool, p *pkt.Packet) clientFrame {
	t.Helper()
	raw, err := proto.Marshal(p)
	require.NoError(t, err)
	return clientFrame{
		Name:      name,
		Kind:      kind,
		Valid:     valid,
		PacketHex: hex.EncodeToString(raw),
		DataHex:   hex.EncodeToString(p.Data),
	}
}

func makeValidContractDoc(t *testing.T) clientFramesDocument {
	t.Helper()
	leader := base.GuildActor{UID: guildLeaderUID, SID: guildLeaderSID}
	member := base.GuildActor{UID: guildApp1UID, SID: guildApp1SID}
	applicant := base.GuildActor{UID: guildApp2UID, SID: guildApp2SID}

	n1Raw, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("公告一"))
	require.NoError(t, err)
	n2Raw, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("公告二"))
	require.NoError(t, err)
	var n1Pkt, n2Pkt pkt.Packet
	require.NoError(t, proto.Unmarshal(n1Raw, &n1Pkt))
	require.NoError(t, proto.Unmarshal(n2Raw, &n2Pkt))

	reqCreate, err := base.EncodeGuildRequest(base.GuildSeqCreate, 0)
	require.NoError(t, err)
	reqApply, err := base.EncodeGuildRequest(base.GuildSeqApply, 0)
	require.NoError(t, err)
	reqApprove, err := base.EncodeGuildRequest(base.GuildSeqApprove, guildApp1UID)
	require.NoError(t, err)
	reqDetail, err := base.EncodeGuildRequest(base.GuildSeqDetail, 0)
	require.NoError(t, err)

	okCreate := encodeTestClientGuildOK(1, base.GuildRoleLeader, []base.GuildActor{leader}, nil)
	okApply := encodeTestClientGuildOK(2, base.GuildRoleApplicant, nil, nil)
	okApprove := encodeTestClientGuildOK(4, base.GuildRoleLeader, []base.GuildActor{leader, member}, []base.GuildActor{applicant})
	okDetail := encodeTestClientGuildOK(4, base.GuildRoleMember, []base.GuildActor{leader, member}, nil)
	errUnavailable := base.EncodeGuildErrorReply(base.GuildCodeUnavailable)

	return clientFramesDocument{
		Version: clientFramesVersion,
		Frames: []clientFrame{
			makeTestFrame(t, "notice_1", frameKindNotice, true, &n1Pkt),
			makeTestFrame(t, "notice_2", frameKindNotice, true, &n2Pkt),
			makeTestFrame(t, "guild_req_create", frameKindGuildRequest, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqCreate, Index: 1, RouteId: demoGuildID, Data: reqCreate,
			}),
			makeTestFrame(t, "guild_req_apply", frameKindGuildRequest, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqApply, Index: 2, RouteId: demoGuildID, Data: reqApply,
			}),
			makeTestFrame(t, "guild_req_approve", frameKindGuildRequest, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqApprove, Index: 3, RouteId: demoGuildID, Data: reqApprove,
			}),
			makeTestFrame(t, "guild_req_detail", frameKindGuildRequest, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 4, RouteId: demoGuildID, Data: reqDetail,
			}),
			makeTestFrame(t, "guild_reply_create_ok", frameKindGuildReply, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqCreate, Index: 1, Obj: demoGuildID, RouteId: demoGuildID, Data: okCreate,
			}),
			makeTestFrame(t, "guild_reply_apply_ok", frameKindGuildReply, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqApply, Index: 2, Obj: demoGuildID, RouteId: demoGuildID, Data: okApply,
			}),
			makeTestFrame(t, "guild_reply_approve_ok", frameKindGuildReply, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqApprove, Index: 3, Obj: demoGuildID, RouteId: demoGuildID, Data: okApprove,
			}),
			makeTestFrame(t, "guild_reply_detail_ok", frameKindGuildReply, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 4, Obj: demoGuildID, RouteId: demoGuildID, Data: okDetail,
			}),
			makeTestFrame(t, "guild_reply_unavailable", frameKindGuildReply, true, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 5, Obj: demoGuildID, RouteId: demoGuildID, Data: errUnavailable,
			}),
			makeTestFrame(t, "notice_invalid_ctrl", frameKindNotice, false, &pkt.Packet{
				Mod: service.PublicNoticeMod, Seq: service.PublicNoticeSeq, Data: []byte("bad\nctrl"),
			}),
			makeTestFrame(t, "guild_req_invalid_len", frameKindGuildRequest, false, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqCreate, Index: 6, RouteId: demoGuildID, Data: []byte{base.GuildWireVersion, 0},
			}),
			makeTestFrame(t, "guild_reply_invalid_code", frameKindGuildReply, false, &pkt.Packet{
				Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 6, Obj: demoGuildID, RouteId: demoGuildID, Data: []byte{base.GuildWireVersion, 7},
			}),
		},
	}
}

func marshalDoc(t *testing.T, doc clientFramesDocument) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func TestRunClientFramesValidAndOrder(t *testing.T) {
	t.Parallel()

	doc := makeValidContractDoc(t)
	var out bytes.Buffer
	require.NoError(t, runClientFrames(bytes.NewReader(marshalDoc(t, doc)), &out))

	got := out.String()
	require.True(t, strings.HasSuffix(got, "\n"))
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	require.Len(t, lines, 3)
	require.Equal(t, doc.Frames[0].PacketHex, lines[0])
	require.Equal(t, doc.Frames[1].PacketHex, lines[1])
	require.Equal(t, clientFramesOKLine, lines[2])

	// Adding a third distinct valid notice still forwards only the first two in order.
	n3Raw, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("公告三"))
	require.NoError(t, err)
	var n3Pkt pkt.Packet
	require.NoError(t, proto.Unmarshal(n3Raw, &n3Pkt))
	doc.Frames = append(doc.Frames, makeTestFrame(t, "notice_3", frameKindNotice, true, &n3Pkt))

	out.Reset()
	require.NoError(t, runClientFrames(bytes.NewReader(marshalDoc(t, doc)), &out))
	lines = strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	require.Len(t, lines, 3)
	require.Equal(t, doc.Frames[0].PacketHex, lines[0])
	require.Equal(t, doc.Frames[1].PacketHex, lines[1])
	require.Equal(t, clientFramesOKLine, lines[2])
}

func TestRunClientFramesRejectsMalformedDocuments(t *testing.T) {
	t.Parallel()

	validJSON := string(marshalDoc(t, makeValidContractDoc(t)))
	badInputs := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"bad_json", "{"},
		{"null_root", "null"},
		{"array_root", "[]"},
		{"wrong_version", `{"version":2,"frames":[]}`},
		{"float_version", strings.Replace(validJSON, `"version":1`, `"version":1.0`, 1)},
		{"string_version", strings.Replace(validJSON, `"version":1`, `"version":"1"`, 1)},
		{"null_version", strings.Replace(validJSON, `"version":1`, `"version":null`, 1)},
		{"missing_version", strings.Replace(validJSON, `"version":1,`, "", 1)},
		{"uppercase_top_version", strings.Replace(validJSON, `"version":1`, `"Version":1`, 1)},
		{"duplicate_top_version", strings.Replace(validJSON, `"version":1`, `"version":2,"version":1`, 1)},
		{"duplicate_top_version_same", strings.Replace(validJSON, `"version":1`, `"version":1,"version":1`, 1)},
		{"uppercase_top_frames", strings.Replace(validJSON, `"frames":[`, `"Frames":[`, 1)},
		{"null_frames", `{"version":1,"frames":null}`},
		{"missing_frames", `{"version":1}`},
		{"empty_frames", `{"version":1,"frames":[]}`},
		{"null_frame_element", strings.Replace(validJSON, `"frames":[`, `"frames":[null,`, 1)},
		{"unknown_top_field", strings.Replace(validJSON, `"version":1`, `"version":1,"extra":true`, 1)},
		{"trailing_token", validJSON + " {}"},
		// Case-sensitive frame keys, duplicate frame keys, escaped duplicate keys, missing keys, null fields.
		{"frame_uppercase_valid", strings.Replace(validJSON, `"valid":true`, `"Valid":true`, 1)},
		{"frame_mixed_case_override", strings.Replace(validJSON, `"valid":true`, `"valid":false,"Valid":true`, 1)},
		{"frame_duplicate_valid", strings.Replace(validJSON, `"valid":true`, `"valid":false,"valid":true`, 1)},
		{"frame_escaped_duplicate_valid", strings.Replace(validJSON, `"valid":true`, `"valid":false,"\u0076alid":true`, 1)},
		{"frame_uppercase_name", strings.Replace(validJSON, `"name":"notice_1"`, `"Name":"notice_1"`, 1)},
		{"frame_uppercase_kind", strings.Replace(validJSON, `"kind":"notice"`, `"Kind":"notice"`, 1)},
		{"frame_uppercase_packet_hex", strings.Replace(validJSON, `"packet_hex":`, `"Packet_Hex":`, 1)},
		{"frame_uppercase_data_hex", strings.Replace(validJSON, `"data_hex":`, `"Data_Hex":`, 1)},
		{"frame_missing_valid", strings.Replace(validJSON, `,"valid":true`, "", 1)},
		{"frame_missing_name", strings.Replace(validJSON, `"name":"notice_1",`, "", 1)},
		{"frame_missing_kind", strings.Replace(validJSON, `,"kind":"notice"`, "", 1)},
		{"frame_missing_packet_hex", strings.Replace(validJSON, `,"packet_hex":"`+makeValidContractDoc(t).Frames[0].PacketHex+`"`, "", 1)},
		{"frame_missing_data_hex", strings.Replace(validJSON, `,"data_hex":"`+makeValidContractDoc(t).Frames[0].DataHex+`"`, "", 1)},
		{"frame_null_valid", strings.Replace(validJSON, `"valid":true`, `"valid":null`, 1)},
		{"frame_null_name", strings.Replace(validJSON, `"name":"notice_1"`, `"name":null`, 1)},
		{"frame_null_kind", strings.Replace(validJSON, `"kind":"notice"`, `"kind":null`, 1)},
		{"frame_null_packet_hex", strings.Replace(validJSON, `"packet_hex":"`+makeValidContractDoc(t).Frames[0].PacketHex+`"`, `"packet_hex":null`, 1)},
		{"frame_null_data_hex", strings.Replace(validJSON, `"data_hex":"`+makeValidContractDoc(t).Frames[0].DataHex+`"`, `"data_hex":null`, 1)},
		{"frame_string_valid", strings.Replace(validJSON, `"valid":true`, `"valid":"true"`, 1)},
		{"frame_unknown_key", strings.Replace(validJSON, `"valid":true`, `"valid":true,"extra":1`, 1)},
	}
	for _, tc := range badInputs {
		var out bytes.Buffer
		err := runClientFrames(strings.NewReader(tc.raw), &out)
		require.Error(t, err, tc.name)
		require.Empty(t, out.String(), tc.name)
	}
}

func TestRunClientFramesRejectsMutationsAndMissingCoverage(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mutate func(*clientFramesDocument)
	}{
		{
			name: "uppercase_packet_hex",
			mutate: func(d *clientFramesDocument) {
				d.Frames[0].PacketHex = strings.ToUpper(d.Frames[0].PacketHex)
			},
		},
		{
			name: "mismatched_data_hex",
			mutate: func(d *clientFramesDocument) {
				d.Frames[0].DataHex = "00"
			},
		},
		{
			name: "duplicate_frame_name",
			mutate: func(d *clientFramesDocument) {
				d.Frames[1].Name = d.Frames[0].Name
			},
		},
		{
			name: "duplicate_valid_notice_payload",
			mutate: func(d *clientFramesDocument) {
				d.Frames[1].PacketHex = d.Frames[0].PacketHex
				d.Frames[1].DataHex = d.Frames[0].DataHex
			},
		},
		{
			name: "compressed_header_forbidden",
			mutate: func(d *clientFramesDocument) {
				d.Frames[0] = makeTestFrame(t, "notice_1", frameKindNotice, true, &pkt.Packet{
					Mod: service.PublicNoticeMod, Seq: service.PublicNoticeSeq, Compress: true, Data: []byte("公告一"),
				})
			},
		},
		{
			name: "notice_nonzero_index",
			mutate: func(d *clientFramesDocument) {
				d.Frames[0] = makeTestFrame(t, "notice_1", frameKindNotice, true, &pkt.Packet{
					Mod: service.PublicNoticeMod, Seq: service.PublicNoticeSeq, Index: 1, Data: []byte("公告一"),
				})
			},
		},
		{
			name: "guild_request_nonzero_obj",
			mutate: func(d *clientFramesDocument) {
				d.Frames[2] = makeTestFrame(t, "guild_req_create", frameKindGuildRequest, true, &pkt.Packet{
					Mod: base.GuildMod, Seq: base.GuildSeqCreate, Index: 1, Obj: demoGuildID, RouteId: demoGuildID, Data: []byte{base.GuildWireVersion},
				})
			},
		},
		{
			name: "guild_request_wrong_approve_uid",
			mutate: func(d *clientFramesDocument) {
				wrongApprove, err := base.EncodeGuildRequest(base.GuildSeqApprove, 19)
				require.NoError(t, err)
				d.Frames[4] = makeTestFrame(t, "guild_req_approve", frameKindGuildRequest, true, &pkt.Packet{
					Mod: base.GuildMod, Seq: base.GuildSeqApprove, Index: 3, RouteId: demoGuildID, Data: wrongApprove,
				})
			},
		},
		{
			name: "guild_reply_zero_obj",
			mutate: func(d *clientFramesDocument) {
				d.Frames[10] = makeTestFrame(t, "guild_reply_unavailable", frameKindGuildReply, true, &pkt.Packet{
					Mod: base.GuildMod, Seq: base.GuildSeqDetail, Index: 5, Obj: 0, RouteId: demoGuildID, Data: base.EncodeGuildErrorReply(base.GuildCodeUnavailable),
				})
			},
		},
		{
			name: "invalid_notice_marked_valid",
			mutate: func(d *clientFramesDocument) {
				d.Frames[11].Valid = true
			},
		},
		{
			name: "valid_notice_marked_invalid",
			mutate: func(d *clientFramesDocument) {
				d.Frames[0].Valid = false
			},
		},
		{
			name: "invalid_guild_req_marked_valid",
			mutate: func(d *clientFramesDocument) {
				d.Frames[12].Valid = true
			},
		},
		{
			name: "valid_guild_req_marked_invalid",
			mutate: func(d *clientFramesDocument) {
				d.Frames[2].Valid = false
			},
		},
		{
			name: "invalid_guild_reply_marked_valid",
			mutate: func(d *clientFramesDocument) {
				d.Frames[13].Valid = true
			},
		},
		{
			name: "valid_guild_reply_marked_invalid",
			mutate: func(d *clientFramesDocument) {
				d.Frames[6].Valid = false
			},
		},
		{
			name: "missing_second_notice",
			mutate: func(d *clientFramesDocument) {
				d.Frames = append(d.Frames[:1], d.Frames[2:]...)
			},
		},
		{
			name: "missing_guild_request_op",
			mutate: func(d *clientFramesDocument) {
				d.Frames = append(d.Frames[:5], d.Frames[6:]...)
			},
		},
		{
			name: "missing_guild_ok_reply_op",
			mutate: func(d *clientFramesDocument) {
				d.Frames = append(d.Frames[:9], d.Frames[10:]...)
			},
		},
		{
			name: "missing_guild_unavailable_reply",
			mutate: func(d *clientFramesDocument) {
				d.Frames = append(d.Frames[:10], d.Frames[11:]...)
			},
		},
		{
			name: "missing_invalid_notice",
			mutate: func(d *clientFramesDocument) {
				d.Frames = append(d.Frames[:11], d.Frames[12:]...)
			},
		},
		{
			name: "missing_invalid_guild_req",
			mutate: func(d *clientFramesDocument) {
				d.Frames = append(d.Frames[:12], d.Frames[13:]...)
			},
		},
		{
			name: "missing_invalid_guild_reply",
			mutate: func(d *clientFramesDocument) {
				d.Frames = d.Frames[:13]
			},
		},
	}

	for _, tc := range cases {
		doc := makeValidContractDoc(t)
		tc.mutate(&doc)
		var out bytes.Buffer
		err := runClientFrames(bytes.NewReader(marshalDoc(t, doc)), &out)
		require.Error(t, err, tc.name)
		require.Empty(t, out.String(), tc.name)
	}
}
