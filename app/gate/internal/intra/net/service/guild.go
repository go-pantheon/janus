package service

import (
	"context"
	"fmt"
	"os"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	"google.golang.org/protobuf/proto"
)

// GuildEnabledEnv enables mod=8 guild routing when set strictly to "1".
// Unset or "0" keeps guild disabled; any other value (including empty string) is rejected.
const GuildEnabledEnv = "PANTHEON_GUILD"

// GuildV2EnabledEnv controls Mod 8 v2 (seq=201..213) routing independently during
// rolling upgrades. Unset or "1" enables v2 when PANTHEON_GUILD=1; "0" disables v2;
// any other value is rejected fail-closed.
const GuildV2EnabledEnv = "PANTHEON_GUILD_V2"

// GuildEnabled parses PANTHEON_GUILD strictly: unset or "0" -> false, "1" -> true, all others -> error.
func GuildEnabled() (bool, error) {
	raw, ok := os.LookupEnv(GuildEnabledEnv)
	if !ok || raw == "0" {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s=%q: must be unset, 0, or 1", GuildEnabledEnv, raw)
}

// GuildV2Enabled parses PANTHEON_GUILD_V2 strictly: unset or "1" -> true, "0" -> false, all others -> error.
func GuildV2Enabled() (bool, error) {
	raw, ok := os.LookupEnv(GuildV2EnabledEnv)
	if !ok || raw == "1" {
		return true, nil
	}
	if raw == "0" {
		return false, nil
	}
	return false, fmt.Errorf("invalid %s=%q: must be unset, 0, or 1", GuildV2EnabledEnv, raw)
}

// SetGuildEnabled explicitly enables or disables mod=8 guild routing on this Service instance.
func (s *Service) SetGuildEnabled(enabled bool) {
	s.guildEnabled = enabled
}

// GuildEnabled reports whether mod=8 guild routing is active on this Service instance.
func (s *Service) GuildEnabled() bool {
	return s.guildEnabled
}

// SetGuildV2Disabled disables or re-enables Mod 8 v2 operations independently of v1.
func (s *Service) SetGuildV2Disabled(disabled bool) {
	s.guildV2Disabled = disabled
}

func (s *Service) validateGuildPacket(ss xnet.Session, p *clipkt.Packet) error {
	if err := validateGuildPacket(ss, p); err != nil {
		return err
	}
	if s.guildV2Disabled && base.IsGuildV2Seq(p.Seq) {
		return errors.New("guild v2 protocol is disabled")
	}
	return nil
}

func validateGuildPacket(ss xnet.Session, p *clipkt.Packet) error {
	if ss == nil || ss.UID() <= 0 || ss.SID() <= 0 {
		return errors.New("guild requires positive authenticated uid and sid")
	}
	if p.Mod != base.GuildMod || !base.ValidGuildSeq(p.Seq) {
		return errors.Errorf("invalid guild packet mod=%d seq=%d", p.Mod, p.Seq)
	}
	if p.Compress || p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 {
		return errors.New("guild packet forbids compression and fragmentation")
	}
	if p.DataVersion != 0 {
		return errors.Errorf("guild packet requires data_version=0, got %d", p.DataVersion)
	}
	if base.IsGuildSearchSeq(p.Seq) {
		if p.RouteId != 0 {
			return errors.Errorf("guild search requires route_id=0, got %d", p.RouteId)
		}
	} else if p.RouteId <= 0 {
		return errors.Errorf("guild packet requires positive route_id, got %d", p.RouteId)
	}
	return base.ValidateGuildRequestData(p.Seq, p.Data)
}

func (s *Service) rejectGuild(ctx context.Context, ss xnet.Session, th xnet.TunnelManager, t xnet.Tunnel, p *clipkt.Packet, code byte) error {
	w, ok := th.(roomResponder)
	if !ok {
		return errors.New("worker cannot deliver guild refusal")
	}
	// PacketToTunnelMsg already canceled this link. Evict it before a retry
	// can race the receive loop's asynchronous shutdown.
	w.ForgetTunnel(t)
	if err := s.checkSession(ss); err != nil {
		return err
	}
	if code != base.GuildCodeNotFound && code != base.GuildCodeUnavailable {
		return errors.Errorf("invalid guild refusal code=%d", code)
	}
	validRoute := (base.IsGuildSearchSeq(p.Seq) && p.RouteId == 0 && p.Obj == 1) ||
		(!base.IsGuildSearchSeq(p.Seq) && p.RouteId > 0 && p.Obj == p.RouteId)
	if p.Mod != base.GuildMod || !base.ValidGuildSeq(p.Seq) ||
		(code == base.GuildCodeNotFound && base.IsGuildCreateSeq(p.Seq)) ||
		p.Compress || p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 ||
		p.DataVersion != 0 || !validRoute {
		return errors.New("invalid guild refusal packet")
	}
	var (
		replyData []byte
		err       error
	)
	if base.IsGuildV2Seq(p.Seq) {
		replyData, err = base.EncodeGuildV2ErrorReply(code)
		if err != nil {
			return err
		}
	} else {
		replyData = base.EncodeGuildErrorReply(code)
	}
	out, err := proto.Marshal(&clipkt.Packet{
		Mod: p.Mod, Seq: p.Seq, Obj: p.Obj, RouteId: p.RouteId,
		Index: p.Index, ConnId: p.ConnId, Data: replyData,
	})
	if err != nil {
		return err
	}
	enqueue, release, err := s.routes.TunnelContext(ctx, ss)
	if err != nil {
		return err
	}
	defer release()
	return w.PushGuarded(enqueue, out, xnet.WriteGuard{
		BeforeWrite: func() bool { return s.checkSession(ss) == nil },
	})
}
