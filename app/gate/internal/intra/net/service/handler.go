package service

import (
	"context"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/compress"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/pool"
	climsg "github.com/go-pantheon/janus/gen/api/client/message"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

func (s *Service) Handle(ctx context.Context, ss xnet.Session, th xnet.TunnelManager, in xnet.Pack) (err error) {
	p := pool.GetPacket()
	defer pool.PutPacket(p)

	if err = proto.Unmarshal(in, p); err != nil {
		return errors.Wrap(err, "packet unmarshal failed")
	}

	defer func() {
		if err != nil {
			err = errors.WithMessagef(err, "mod=%d seq=%d obj=%d", p.Mod, p.Seq, p.Obj)
		}
	}()

	if ss.IsCrypto() {
		index := ss.CSIndex()
		if index != p.Index {
			return errors.Errorf("csindex validation failed. want=%d give=%d", index, p.Index)
		}

		ss.IncreaseCSIndex()
	}

	if p.Compress {
		p.Data, err = compress.Decompress(p.Data)
		if err != nil {
			return err
		}
	}

	tp, _, err := s.TunnelType(p.Mod)
	if err != nil {
		return err
	}

	p.Obj, err = packetOID(tp, ss.UID(), p)
	if err != nil {
		return err
	}

	t, err := th.Tunnel(ctx, p.Mod, p.Obj)
	if err != nil {
		return err
	}

	if bound, ok := t.(xnet.AppBaseTunnel); ok && (bound.Type() != tp || bound.OID() != p.Obj || bound.UID() != ss.UID() || bound.Color() != ss.Color()) {
		return errors.New("cached tunnel does not match session and route")
	}
	msg := t.PacketToTunnelMsg(p)
	if rejected, ok := msg.(*base.Rejected); ok {
		return rejected.Err
	}
	return t.Forward(ctx, msg)
}

func packetOID(tp int32, uid int64, p *clipkt.Packet) (int64, error) {
	route := p.RouteId
	if tunnels.TunnelType(tp) == tunnels.RoomTunnelType {
		if cliseq.RoomSeq(p.Seq) == cliseq.RoomSeq_RoomList {
			if route != 0 {
				return 0, errors.Errorf("room list requires route 0, got %d", route)
			}
			route = 1
		} else if p.FragId == 0 {
			if err := checkRoomID(cliseq.RoomSeq(p.Seq), p.Data, route); err != nil {
				return 0, err
			}
		}
	}
	return routeOID(tp, uid, route)
}

func checkRoomID(op cliseq.RoomSeq, data []byte, route int64) error {
	var body interface {
		proto.Message
		GetRoomId() int64
	}
	switch op {
	case cliseq.RoomSeq_RoomDetail:
		body = new(climsg.CSRoomDetail)
	case cliseq.RoomSeq_AgreeToInviteJoinRoom:
		body = new(climsg.CSAgreeToInviteJoinRoom)
	case cliseq.RoomSeq_RequestToJoinRoom:
		body = new(climsg.CSRequestToJoinRoom)
	case cliseq.RoomSeq_CloseRoom:
		body = new(climsg.CSCloseRoom)
	case cliseq.RoomSeq_LeaveRoom:
		body = new(climsg.CSLeaveRoom)
	default:
		return nil
	}
	if err := proto.Unmarshal(data, body); err != nil {
		return errors.Wrap(err, "decode room request")
	}
	if id := body.GetRoomId(); id != 0 && id != route {
		return errors.Errorf("room_id=%d does not match route=%d", id, route)
	}
	return nil
}

func (s *Service) Tick(ctx context.Context, ss xnet.Session) (err error) {
	if renewErr := s.renewRouteTable(ctx, ss); renewErr != nil {
		err = errors.Join(err, renewErr)
	}

	// TODO: check black list

	return err
}

func (s *Service) renewRouteTable(ctx context.Context, ss xnet.Session) (err error) {
	nt := ss.NextRenewTime()
	if nt.IsZero() {
		ss.UpdateNextRenewTime(time.Now().Add(s.gateRT.TTL() / time.Duration(2)))
		return nil
	}

	now := time.Now()

	if now.Before(nt) {
		return nil
	}

	ss.UpdateNextRenewTime(now.Add(s.gateRT.TTL() / time.Duration(2)))

	return s.gateRT.RenewSelf(ctx, ss.Color(), ss.UID(), profile.GRPCEndpoint())
}

func (s *Service) OnConnected(ctx context.Context, ss xnet.Session) (err error) {
	s.logger.DebugContext(ctx, "client connected", "session", ss.LogInfo())
	return nil
}

func (s *Service) OnDisconnect(ctx context.Context, ss xnet.Session) (err error) {
	s.logger.DebugContext(ctx, "client disconnected", "session", ss.LogInfo())
	return nil
}
