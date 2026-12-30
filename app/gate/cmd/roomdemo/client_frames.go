package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"google.golang.org/protobuf/proto"
)

const (
	clientFramesVersion  = 1
	clientFramesOKLine   = "CLIENT_FRAMES_OK"
	maxClientFramesBytes = 4 << 20

	frameKindNotice       = "notice"
	frameKindGuildRequest = "guild_request"
	frameKindGuildReply   = "guild_reply"
)

type clientFramesDocument struct {
	Version int           `json:"version"`
	Frames  []clientFrame `json:"frames"`
}

type clientFrame struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Valid     bool   `json:"valid"`
	PacketHex string `json:"packet_hex"`
	DataHex   string `json:"data_hex"`
}

type clientFramesSummary struct {
	validNotices                 []string
	seenNotices                  map[string]struct{}
	validGuildReqSeqs            map[int32]bool
	validGuildOKReplySeqs        map[int32]bool
	validGuildUnavailableReplies int
	invalidNotices               int
	invalidGuildReqs             int
	invalidGuildReplies          int
}

func runClientFramesCommand(flags *flag.FlagSet, in io.Reader, out io.Writer) error {
	var mixErr error
	flags.Visit(func(f *flag.Flag) {
		if f.Name != "client-frames" {
			mixErr = fmt.Errorf("--client-frames 不能与 --%s 同用", f.Name)
		}
	})
	if mixErr != nil {
		return mixErr
	}
	if flags.NArg() != 0 {
		return errors.New("用法: janus-room --client-frames")
	}
	return runClientFrames(in, out)
}

func runClientFrames(in io.Reader, out io.Writer) error {
	doc, err := parseClientFramesDocument(in)
	if err != nil {
		return err
	}

	summary := &clientFramesSummary{
		seenNotices:           make(map[string]struct{}),
		validGuildReqSeqs:     make(map[int32]bool, 4),
		validGuildOKReplySeqs: make(map[int32]bool, 4),
	}
	seenNames := make(map[string]struct{}, len(doc.Frames))
	for i, frame := range doc.Frames {
		if err := validateClientFrame(i, frame, seenNames, summary); err != nil {
			return err
		}
	}
	if err := summary.checkCoverage(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n%s\n%s\n", summary.validNotices[0], summary.validNotices[1], clientFramesOKLine)
	return err
}

func parseClientFramesDocument(in io.Reader) (*clientFramesDocument, error) {
	raw, err := io.ReadAll(io.LimitReader(in, maxClientFramesBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取帧样例输入失败: %w", err)
	}
	if len(raw) == 0 {
		return nil, errors.New("帧样例输入为空")
	}
	if len(raw) > maxClientFramesBytes {
		return nil, fmt.Errorf("帧样例输入超过上限 %d 字节", maxClientFramesBytes)
	}
	if !json.Valid(raw) {
		return nil, errors.New("解析帧样例 JSON 失败: 语法无效")
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := expectJSONDelim(dec, '{', "顶层必须为 JSON 对象"); err != nil {
		return nil, err
	}

	var doc clientFramesDocument
	seen := make(map[string]struct{}, 2)
	for dec.More() {
		key, err := readJSONString(dec, "顶层键")
		if err != nil {
			return nil, err
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("顶层键重复: %q", key)
		}
		seen[key] = struct{}{}

		switch key {
		case "version":
			v, err := readJSONStrictInt(dec, "version")
			if err != nil {
				return nil, err
			}
			doc.Version = v
		case "frames":
			frames, err := parseClientFramesArray(dec)
			if err != nil {
				return nil, err
			}
			doc.Frames = frames
		default:
			return nil, fmt.Errorf("顶层存在未允许键: %q", key)
		}
	}
	if err := expectJSONDelim(dec, '}', "顶层对象未正常闭合"); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("帧样例 JSON 后存在多余内容")
	}
	if _, ok := seen["version"]; !ok {
		return nil, errors.New("顶层缺少必填键 version")
	}
	if _, ok := seen["frames"]; !ok {
		return nil, errors.New("顶层缺少必填键 frames")
	}
	if doc.Version != clientFramesVersion {
		return nil, fmt.Errorf("帧样例 version 必须为 %d", clientFramesVersion)
	}
	if len(doc.Frames) == 0 {
		return nil, errors.New("帧样例 frames 不能为空")
	}
	return &doc, nil
}

func parseClientFramesArray(dec *json.Decoder) ([]clientFrame, error) {
	if err := expectJSONDelim(dec, '[', "frames 必须为 JSON 数组"); err != nil {
		return nil, err
	}
	var frames []clientFrame
	for dec.More() {
		frame, err := parseClientFrameObject(dec, len(frames))
		if err != nil {
			return nil, err
		}
		frames = append(frames, frame)
	}
	if err := expectJSONDelim(dec, ']', "frames 数组未正常闭合"); err != nil {
		return nil, err
	}
	return frames, nil
}

func parseClientFrameObject(dec *json.Decoder, idx int) (clientFrame, error) {
	if err := expectJSONDelim(dec, '{', fmt.Sprintf("frames[%d] 必须为 JSON 对象", idx)); err != nil {
		return clientFrame{}, err
	}
	var frame clientFrame
	seen := make(map[string]struct{}, 5)
	for dec.More() {
		key, err := readJSONString(dec, fmt.Sprintf("frames[%d] 键", idx))
		if err != nil {
			return clientFrame{}, err
		}
		if _, dup := seen[key]; dup {
			return clientFrame{}, fmt.Errorf("frames[%d] 键重复: %q", idx, key)
		}
		seen[key] = struct{}{}

		switch key {
		case "name":
			v, err := readJSONString(dec, fmt.Sprintf("frames[%d].name", idx))
			if err != nil {
				return clientFrame{}, err
			}
			frame.Name = v
		case "kind":
			v, err := readJSONString(dec, fmt.Sprintf("frames[%d].kind", idx))
			if err != nil {
				return clientFrame{}, err
			}
			frame.Kind = v
		case "valid":
			v, err := readJSONBool(dec, fmt.Sprintf("frames[%d].valid", idx))
			if err != nil {
				return clientFrame{}, err
			}
			frame.Valid = v
		case "packet_hex":
			v, err := readJSONString(dec, fmt.Sprintf("frames[%d].packet_hex", idx))
			if err != nil {
				return clientFrame{}, err
			}
			frame.PacketHex = v
		case "data_hex":
			v, err := readJSONString(dec, fmt.Sprintf("frames[%d].data_hex", idx))
			if err != nil {
				return clientFrame{}, err
			}
			frame.DataHex = v
		default:
			return clientFrame{}, fmt.Errorf("frames[%d] 存在未允许键: %q", idx, key)
		}
	}
	if err := expectJSONDelim(dec, '}', fmt.Sprintf("frames[%d] 对象未正常闭合", idx)); err != nil {
		return clientFrame{}, err
	}
	for _, reqKey := range []string{"name", "kind", "valid", "packet_hex", "data_hex"} {
		if _, ok := seen[reqKey]; !ok {
			return clientFrame{}, fmt.Errorf("frames[%d] 缺少必填键 %q", idx, reqKey)
		}
	}
	return frame, nil
}

func expectJSONDelim(dec *json.Decoder, want json.Delim, msg string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", msg, err)
	}
	d, ok := tok.(json.Delim)
	if !ok || d != want {
		return errors.New(msg)
	}
	return nil
}

func readJSONString(dec *json.Decoder, field string) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", fmt.Errorf("读取 %s 失败: %w", field, err)
	}
	s, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("%s 必须为非 null 字符串", field)
	}
	return s, nil
}

func readJSONBool(dec *json.Decoder, field string) (bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return false, fmt.Errorf("读取 %s 失败: %w", field, err)
	}
	b, ok := tok.(bool)
	if !ok {
		return false, fmt.Errorf("%s 必须为非 null 布尔值", field)
	}
	return b, nil
}

func readJSONStrictInt(dec *json.Decoder, field string) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, fmt.Errorf("读取 %s 失败: %w", field, err)
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s 必须为非 null 整数", field)
	}
	n, err := strconv.ParseInt(string(num), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s 必须为严格十进制整数", field)
	}
	return int(n), nil
}

func decodeLowerHex(raw string, allowEmpty bool) ([]byte, error) {
	if len(raw) == 0 {
		if !allowEmpty {
			return nil, errors.New("hex 不能为空")
		}
		return nil, nil
	}
	if len(raw)%2 != 0 {
		return nil, errors.New("hex 长度必须为偶数")
	}
	for i := range len(raw) {
		c := raw[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return nil, errors.New("hex 仅允许小写十六进制字符")
		}
	}
	return hex.DecodeString(raw)
}

func validateClientFrame(idx int, f clientFrame, seenNames map[string]struct{}, summary *clientFramesSummary) error {
	if strings.TrimSpace(f.Name) == "" {
		return fmt.Errorf("frames[%d] 缺少非空 name", idx)
	}
	name := f.Name
	if _, dup := seenNames[name]; dup {
		return fmt.Errorf("帧名重复: %q", name)
	}
	seenNames[name] = struct{}{}

	packetBytes, err := decodeLowerHex(f.PacketHex, false)
	if err != nil {
		return fmt.Errorf("帧 %q packet_hex 无效: %w", name, err)
	}
	dataBytes, err := decodeLowerHex(f.DataHex, true)
	if err != nil {
		return fmt.Errorf("帧 %q data_hex 无效: %w", name, err)
	}

	var p pkt.Packet
	if err := proto.Unmarshal(packetBytes, &p); err != nil {
		return fmt.Errorf("帧 %q Packet 解码失败: %w", name, err)
	}
	if err := validateCommonPacket(name, &p, packetBytes, dataBytes); err != nil {
		return err
	}

	switch f.Kind {
	case frameKindNotice:
		return validateNoticeFrame(name, f.Valid, &p, packetBytes, summary)
	case frameKindGuildRequest:
		return validateGuildRequestFrame(name, f.Valid, &p, packetBytes, summary)
	case frameKindGuildReply:
		return validateGuildReplyFrame(name, f.Valid, &p, packetBytes, summary)
	default:
		return fmt.Errorf("帧 %q 未知 kind=%q", name, f.Kind)
	}
}

func validateCommonPacket(name string, p *pkt.Packet, packetBytes, dataBytes []byte) error {
	if len(p.ProtoReflect().GetUnknown()) != 0 {
		return fmt.Errorf("帧 %q Packet 包含未知字段", name)
	}
	if !bytes.Equal(p.Data, dataBytes) {
		return fmt.Errorf("帧 %q Packet.Data 与 data_hex 不一致", name)
	}
	canonical, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
	if err != nil || !bytes.Equal(canonical, packetBytes) {
		return fmt.Errorf("帧 %q Packet 编码非规范", name)
	}
	if p.Compress || p.DataVersion != 0 || p.Ver != 0 || p.ConnId != 0 ||
		p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 {
		return fmt.Errorf("帧 %q Packet 包含禁止头字段", name)
	}
	return nil
}

func validateNoticeFrame(name string, valid bool, p *pkt.Packet, packetBytes []byte, summary *clientFramesSummary) error {
	if p.Mod != service.PublicNoticeMod || p.Seq != service.PublicNoticeSeq ||
		p.Index != 0 || p.Obj != 0 || p.RouteId != 0 {
		return fmt.Errorf("公告帧 %q 包头不符: mod=%d seq=%d index=%d obj=%d route=%d",
			name, p.Mod, p.Seq, p.Index, p.Obj, p.RouteId)
	}
	if valid {
		encoded, err := service.EncodePublicNoticePacket(p.Mod, p.Seq, p.Obj, p.DataVersion, p.Data)
		if err != nil {
			return fmt.Errorf("有效公告帧 %q 正式编码失败: %w", name, err)
		}
		if !bytes.Equal(encoded, packetBytes) {
			return fmt.Errorf("有效公告帧 %q 正式编码与 packet_hex 不一致", name)
		}
		noticeHex := hex.EncodeToString(encoded)
		if _, dup := summary.seenNotices[noticeHex]; dup {
			return fmt.Errorf("有效公告帧 %q 内容重复", name)
		}
		summary.seenNotices[noticeHex] = struct{}{}
		summary.validNotices = append(summary.validNotices, noticeHex)
		return nil
	}
	if err := service.ValidatePublicNoticePacket(p.Mod, p.Seq, p.Obj, p.DataVersion, p.Data); err == nil {
		return fmt.Errorf("无效公告帧 %q 未被正式校验拒绝", name)
	}
	if _, err := service.EncodePublicNoticePacket(p.Mod, p.Seq, p.Obj, p.DataVersion, p.Data); err == nil {
		return fmt.Errorf("无效公告帧 %q 未被正式编码拒绝", name)
	}
	summary.invalidNotices++
	return nil
}

func validateGuildRequestFrame(name string, valid bool, p *pkt.Packet, packetBytes []byte, summary *clientFramesSummary) error {
	if p.Mod != base.GuildMod || !base.ValidGuildSeq(p.Seq) ||
		p.Index <= 0 || p.RouteId != demoGuildID || p.Obj != 0 {
		return fmt.Errorf("公会请求帧 %q 包头不符: mod=%d seq=%d index=%d obj=%d route=%d",
			name, p.Mod, p.Seq, p.Index, p.Obj, p.RouteId)
	}
	if valid {
		if err := base.ValidateGuildRequestData(p.Seq, p.Data); err != nil {
			return fmt.Errorf("有效公会请求帧 %q 正式校验失败: %w", name, err)
		}
		targetUID := int64(0)
		if p.Seq == base.GuildSeqApprove {
			targetUID = guildApp1UID
		}
		encodedData, err := base.EncodeGuildRequest(p.Seq, targetUID)
		if err != nil {
			return fmt.Errorf("有效公会请求帧 %q 正式编码失败: %w", name, err)
		}
		if !bytes.Equal(encodedData, p.Data) {
			return fmt.Errorf("有效公会请求帧 %q 正式请求体与 data_hex 不一致", name)
		}
		rebuilt, err := proto.Marshal(&pkt.Packet{
			Mod:     p.Mod,
			Seq:     p.Seq,
			Index:   p.Index,
			Obj:     0,
			RouteId: demoGuildID,
			Data:    encodedData,
		})
		if err != nil || !bytes.Equal(rebuilt, packetBytes) {
			return fmt.Errorf("有效公会请求帧 %q 正式重编码与 packet_hex 不一致", name)
		}
		summary.validGuildReqSeqs[p.Seq] = true
		return nil
	}
	if err := base.ValidateGuildRequestData(p.Seq, p.Data); err == nil {
		return fmt.Errorf("无效公会请求帧 %q 未被正式校验拒绝", name)
	}
	summary.invalidGuildReqs++
	return nil
}

func validateGuildReplyFrame(name string, valid bool, p *pkt.Packet, packetBytes []byte, summary *clientFramesSummary) error {
	if p.Mod != base.GuildMod || !base.ValidGuildSeq(p.Seq) ||
		p.Index <= 0 || p.RouteId != demoGuildID || p.Obj != demoGuildID {
		return fmt.Errorf("公会回复帧 %q 包头不符: mod=%d seq=%d index=%d obj=%d route=%d",
			name, p.Mod, p.Seq, p.Index, p.Obj, p.RouteId)
	}
	if valid {
		reply, err := base.DecodeGuildReply(p.Data)
		if err != nil {
			return fmt.Errorf("有效公会回复帧 %q 正式解码失败: %w", name, err)
		}
		if err := base.ValidateGuildReplyData(p.Data); err != nil {
			return fmt.Errorf("有效公会回复帧 %q 正式校验失败: %w", name, err)
		}
		if reply.Code == base.GuildCodeOK {
			summary.validGuildOKReplySeqs[p.Seq] = true
		} else {
			if !bytes.Equal(base.EncodeGuildErrorReply(reply.Code), p.Data) {
				return fmt.Errorf("有效公会错误回复帧 %q 与正式编码不一致", name)
			}
			if reply.Code == base.GuildCodeUnavailable {
				summary.validGuildUnavailableReplies++
			}
		}
		rebuilt, err := proto.Marshal(&pkt.Packet{
			Mod:     p.Mod,
			Seq:     p.Seq,
			Index:   p.Index,
			Obj:     demoGuildID,
			RouteId: demoGuildID,
			Data:    p.Data,
		})
		if err != nil || !bytes.Equal(rebuilt, packetBytes) {
			return fmt.Errorf("有效公会回复帧 %q 正式重编码与 packet_hex 不一致", name)
		}
		return nil
	}
	if _, err := base.DecodeGuildReply(p.Data); err == nil {
		return fmt.Errorf("无效公会回复帧 %q 未被正式解码拒绝", name)
	}
	if err := base.ValidateGuildReplyData(p.Data); err == nil {
		return fmt.Errorf("无效公会回复帧 %q 未被正式校验拒绝", name)
	}
	summary.invalidGuildReplies++
	return nil
}

func (s *clientFramesSummary) checkCoverage() error {
	if len(s.validNotices) < 2 {
		return fmt.Errorf("有效公告帧不足 2 条，实际 %d 条", len(s.validNotices))
	}
	for _, op := range []int32{base.GuildSeqCreate, base.GuildSeqApply, base.GuildSeqApprove, base.GuildSeqDetail} {
		if !s.validGuildReqSeqs[op] {
			return fmt.Errorf("缺少有效公会请求帧 seq=%d", op)
		}
		if !s.validGuildOKReplySeqs[op] {
			return fmt.Errorf("缺少有效公会成功回复帧 seq=%d", op)
		}
	}
	if s.validGuildUnavailableReplies == 0 {
		return errors.New("缺少有效公会不可用业务失败回复帧 code=5")
	}
	if s.invalidNotices == 0 {
		return errors.New("缺少无效公告反例帧")
	}
	if s.invalidGuildReqs == 0 {
		return errors.New("缺少无效公会请求反例帧")
	}
	if s.invalidGuildReplies == 0 {
		return errors.New("缺少无效公会回复反例帧")
	}
	return nil
}
