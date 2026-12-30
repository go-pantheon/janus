package base

import (
	"encoding/binary"
	"errors"
	"fmt"

	climod "github.com/go-pantheon/janus/gen/api/client/module"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
)

const (
	// GuildMod is the registered client/server packet module ID for the independent guild domain.
	GuildMod = int32(climod.ModuleID_Guild)

	GuildSeqCreate  = int32(cliseq.GuildSeq_GuildCreate)
	GuildSeqApply   = int32(cliseq.GuildSeq_GuildApply)
	GuildSeqApprove = int32(cliseq.GuildSeq_GuildApprove)
	GuildSeqDetail  = int32(cliseq.GuildSeq_GuildDetail)

	GuildWireVersion byte = 1

	GuildCodeOK          byte = 0
	GuildCodeForbidden   byte = 1
	GuildCodeConflict    byte = 2
	GuildCodeFull        byte = 3
	GuildCodeNotFound    byte = 4
	GuildCodeUnavailable byte = 5
	GuildCodeInvalid     byte = 6

	GuildRoleGuest     byte = 0
	GuildRoleLeader    byte = 1
	GuildRoleMember    byte = 2
	GuildRoleApplicant byte = 3

	GuildMaxMembers    = 2
	GuildMaxApplicants = 32

	GuildBindMissingMessage     = "guild missing"
	GuildBindUnavailableMessage = "guild dependency unavailable"
	GuildBindDisabledMessage    = "guild disabled"
)

var (
	ErrGuildBindRejected    = errors.New("guild bind rejected")
	ErrGuildBindUnavailable = errors.New("guild bind dependency unavailable")
)

// GuildActor represents a (UID, SID) identity pair in a guild snapshot reply.
type GuildActor struct {
	UID int64
	SID int64
}

// GuildReply is the decoded compact binary reply frame for mod=8 operations.
type GuildReply struct {
	Code       byte
	Version    int64
	Role       byte
	Members    []GuildActor
	Applicants []GuildActor
}

// ValidGuildSeq reports whether seq is one of the four frozen guild operations.
func ValidGuildSeq(seq int32) bool {
	switch seq {
	case GuildSeqCreate, GuildSeqApply, GuildSeqApprove, GuildSeqDetail:
		return true
	default:
		return false
	}
}

// EncodeGuildRequest builds the exact compact binary request Data for a guild operation.
// For Approve (103), targetUID must be a positive int64; for 101/102/104, targetUID must be 0.
func EncodeGuildRequest(seq int32, targetUID int64) ([]byte, error) {
	switch seq {
	case GuildSeqCreate, GuildSeqApply, GuildSeqDetail:
		if targetUID != 0 {
			return nil, fmt.Errorf("guild seq=%d forbids target uid", seq)
		}
		return []byte{GuildWireVersion}, nil
	case GuildSeqApprove:
		if targetUID <= 0 {
			return nil, fmt.Errorf("guild approve requires positive target uid, got %d", targetUID)
		}
		buf := make([]byte, 9)
		buf[0] = GuildWireVersion
		binary.BigEndian.PutUint64(buf[1:9], uint64(targetUID))
		return buf, nil
	default:
		return nil, fmt.Errorf("invalid guild seq=%d", seq)
	}
}

// ValidateGuildRequestData strictly validates inbound guild request Data bytes.
func ValidateGuildRequestData(seq int32, data []byte) error {
	switch seq {
	case GuildSeqCreate, GuildSeqApply, GuildSeqDetail:
		if len(data) != 1 || data[0] != GuildWireVersion {
			return fmt.Errorf("invalid guild request data for seq=%d", seq)
		}
		return nil
	case GuildSeqApprove:
		if len(data) != 9 || data[0] != GuildWireVersion {
			return errors.New("invalid guild approve request data")
		}
		raw := binary.BigEndian.Uint64(data[1:9])
		if raw == 0 || int64(raw) <= 0 {
			return errors.New("guild approve target uid must be positive")
		}
		return nil
	default:
		return fmt.Errorf("invalid guild seq=%d", seq)
	}
}

// EncodeGuildErrorReply encodes a strict 2-byte non-OK guild reply frame.
func EncodeGuildErrorReply(code byte) []byte {
	return []byte{GuildWireVersion, code}
}

// DecodeGuildReply parses and strictly validates a compact binary guild reply frame.
func DecodeGuildReply(data []byte) (GuildReply, error) {
	if len(data) < 2 {
		return GuildReply{}, errors.New("guild reply too short")
	}
	if data[0] != GuildWireVersion {
		return GuildReply{}, fmt.Errorf("unsupported guild reply version=%d", data[0])
	}
	code := data[1]
	if code > GuildCodeInvalid {
		return GuildReply{}, fmt.Errorf("invalid guild reply code=%d", code)
	}
	if code != GuildCodeOK {
		if len(data) != 2 {
			return GuildReply{}, fmt.Errorf("non-ok guild reply must be 2 bytes, got %d", len(data))
		}
		return GuildReply{Code: code}, nil
	}
	if len(data) < 13 {
		return GuildReply{}, fmt.Errorf("ok guild reply too short: %d", len(data))
	}
	rawVer := binary.BigEndian.Uint64(data[2:10])
	ver := int64(rawVer)
	if rawVer == 0 || ver <= 0 {
		return GuildReply{}, errors.New("guild reply version must be positive")
	}
	role := data[10]
	if role > GuildRoleApplicant {
		return GuildReply{}, fmt.Errorf("invalid guild reply role=%d", role)
	}
	memberCount := int(data[11])
	if memberCount > GuildMaxMembers {
		return GuildReply{}, fmt.Errorf("guild reply member count=%d exceeds max", memberCount)
	}
	switch role {
	case GuildRoleGuest, GuildRoleApplicant:
		if memberCount != 0 {
			return GuildReply{}, fmt.Errorf("guild role=%d must have empty members, got %d", role, memberCount)
		}
	case GuildRoleLeader, GuildRoleMember:
		if memberCount == 0 {
			return GuildReply{}, fmt.Errorf("guild role=%d requires at least one member", role)
		}
	}
	offset := 12 + memberCount*16
	if len(data) < offset+1 {
		return GuildReply{}, errors.New("guild reply truncated in members")
	}
	members, err := decodeGuildActors(data[12:offset], memberCount)
	if err != nil {
		return GuildReply{}, fmt.Errorf("guild reply members: %w", err)
	}
	applicantCount := int(data[offset])
	if applicantCount > GuildMaxApplicants {
		return GuildReply{}, fmt.Errorf("guild reply applicant count=%d exceeds max", applicantCount)
	}
	if role != GuildRoleLeader && applicantCount != 0 {
		return GuildReply{}, fmt.Errorf("guild role=%d must have empty applicants, got %d", role, applicantCount)
	}
	end := offset + 1 + applicantCount*16
	if len(data) != end {
		return GuildReply{}, fmt.Errorf("guild reply length mismatch: got %d want %d", len(data), end)
	}
	applicants, err := decodeGuildActors(data[offset+1:end], applicantCount)
	if err != nil {
		return GuildReply{}, fmt.Errorf("guild reply applicants: %w", err)
	}
	for _, m := range members {
		for _, a := range applicants {
			if m.UID == a.UID {
				return GuildReply{}, fmt.Errorf("guild reply uid=%d present in both members and applicants", m.UID)
			}
		}
	}
	return GuildReply{
		Code:       code,
		Version:    ver,
		Role:       role,
		Members:    members,
		Applicants: applicants,
	}, nil
}

// ValidateGuildReplyData strictly validates outbound guild reply Data bytes.
func ValidateGuildReplyData(data []byte) error {
	_, err := DecodeGuildReply(data)
	return err
}

func decodeGuildActors(raw []byte, count int) ([]GuildActor, error) {
	if count == 0 {
		return nil, nil
	}
	out := make([]GuildActor, count)
	seen := make(map[int64]struct{}, count)
	for i := range count {
		base := i * 16
		uidRaw := binary.BigEndian.Uint64(raw[base : base+8])
		sidRaw := binary.BigEndian.Uint64(raw[base+8 : base+16])
		uid, sid := int64(uidRaw), int64(sidRaw)
		if uidRaw == 0 || uid <= 0 || sidRaw == 0 || sid <= 0 {
			return nil, fmt.Errorf("actor[%d] has non-positive identity", i)
		}
		if _, dup := seen[uid]; dup {
			return nil, fmt.Errorf("duplicate actor uid=%d", uid)
		}
		seen[uid] = struct{}{}
		out[i] = GuildActor{UID: uid, SID: sid}
	}
	return out, nil
}
