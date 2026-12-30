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

// SetGuildEnabled explicitly enables or disables mod=8 guild routing on this Service instance.
func (s *Service) SetGuildEnabled(enabled bool) {
	s.guildEnabled = enabled
}

// GuildEnabled reports whether mod=8 guild routing is active on this Service instance.
func (s *Service) GuildEnabled() bool {
	return s.guildEnabled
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
	if p.RouteId <= 0 {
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
	if p.Mod != base.GuildMod || !base.ValidGuildSeq(p.Seq) ||
		(code == base.GuildCodeNotFound && p.Seq == base.GuildSeqCreate) ||
		p.Compress || p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 ||
		p.DataVersion != 0 || p.RouteId <= 0 || p.Obj != p.RouteId {
		return errors.New("invalid guild refusal packet")
	}
	out, err := proto.Marshal(&clipkt.Packet{
		Mod: p.Mod, Seq: p.Seq, Obj: p.Obj, RouteId: p.RouteId,
		Index: p.Index, ConnId: p.ConnId, Data: base.EncodeGuildErrorReply(code),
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
