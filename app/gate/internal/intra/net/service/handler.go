package service

import (
	"bytes"
	"compress/zlib"
	"context"
	"io"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/pool"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	climsg "github.com/go-pantheon/janus/gen/api/client/message"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

func packetOp(tp int32, p *clipkt.Packet) slimetric.Op {
	if base.Heartbeat(p) {
		return slimetric.OpHeartbeat
	}
	if tunnels.TunnelType(tp) == tunnels.RoomTunnelType || tunnels.TunnelType(tp) == tunnels.GuildTunnelType {
		return slimetric.OpRoomForward
	}
	return slimetric.OpPlayerForward
}

func recordReject(rec *slimetric.Recorder, cont bool, op slimetric.Op, start time.Time) {
	if !cont {
		rec.RecordRejected(op, slimetric.ReasonInvalidPacket, time.Since(start))
	}
}

func recordErr(rec *slimetric.Recorder, cont bool, op slimetric.Op, cls slimetric.ErrorClass, start time.Time) {
	if !cont {
		rec.RecordError(op, cls, time.Since(start))
	}
}

func recordRefusal(rec *slimetric.Recorder, cont bool, op slimetric.Op, reason slimetric.Reason, err error, start time.Time) {
	if cont {
		return
	}
	if err == nil {
		rec.RecordRejected(op, reason, time.Since(start))
		return
	}
	cls := slimetric.ErrorUnavailable
	if reason == slimetric.ReasonRoomBindRejected {
		cls = slimetric.ClassifyError(err)
	}
	rec.RecordError(op, cls, time.Since(start))
}

func (s *Service) Handle(ctx context.Context, ss xnet.Session, th xnet.TunnelManager, in xnet.Pack) (err error) {
	start := time.Now()
	rec := s.recorder()
	if err := s.checkSession(ss); err != nil {
		// Distinguish admission closure from inactive/unauthenticated session failures.
		reason := slimetric.ReasonOther
		if errors.Is(err, admission.ErrClosed) {
			reason = slimetric.ReasonAdmissionClosed
		}
		rec.RecordRejected(slimetric.OpOther, reason, time.Since(start))
		return err
	}
	p := pool.GetPacket()
	defer pool.PutPacket(p)

	if err = proto.Unmarshal(in, p); err != nil {
		rec.RecordRejected(slimetric.OpOther, slimetric.ReasonInvalidPacket, time.Since(start))
		return errors.Wrap(err, "packet unmarshal failed")
	}

	// Continuation fragments never count as logical requests, errors, or duration
	// regardless of success or failure; only the initial fragment is observed here.
	cont := p.FragId != 0 && p.FragIndex > 0

	defer func() {
		if err != nil {
			err = errors.WithMessagef(err, "mod=%d seq=%d obj=%d", p.Mod, p.Seq, p.Obj)
		}
	}()

	// Reject disabled, compressed, or fragmented mod=8 packets BEFORE decompression
	// so mod=8 can never decompress untrusted frames or fall through to Player.
	if p.Mod == base.GuildMod {
		if !s.guildEnabled {
			recordReject(rec, cont, slimetric.OpOther, start)
			return errors.New("guild module is disabled")
		}
		if p.Compress || p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 {
			recordReject(rec, cont, slimetric.OpOther, start)
			return errors.New("guild packet forbids compression and fragmentation")
		}
	}

	// Reject fragmented or misrouted (User, 5) cross-server profile frames BEFORE
	// decompression so malformed packets never decompress or touch Player tunnels.
	if isCrossServerProfilePacket(p) {
		if p.FragId != 0 || p.FragCount != 0 || p.FragIndex != 0 {
			recordReject(rec, cont, slimetric.OpOther, start)
			return errors.New("cross-server profile forbids fragmentation")
		}
		if p.RouteId != 0 {
			recordReject(rec, cont, slimetric.OpOther, start)
			return errors.New("cross-server profile requires route_id 0")
		}
		if p.DataVersion != 0 {
			recordReject(rec, cont, slimetric.OpOther, start)
			return errors.New("cross-server profile requires data_version 0")
		}
	}

	if err = decodePacket(ss, p); err != nil {
		recordReject(rec, cont, slimetric.OpOther, start)
		return err
	}

	if isCrossServerProfilePacket(p) {
		return s.handleCrossServerProfile(ctx, ss, th, p, start)
	}

	tp, _, err := s.TunnelType(p.Mod)
	if err != nil {
		recordReject(rec, cont, slimetric.OpOther, start)
		return err
	}

	op := packetOp(tp, p)
	if tunnels.TunnelType(tp) == tunnels.GuildTunnelType {
		if err = s.validateGuildPacket(ss, p); err != nil {
			recordReject(rec, cont, op, start)
			return err
		}
	}
	p.Obj, err = packetOID(tp, ss.UID(), p)
	if err != nil {
		recordReject(rec, cont, op, start)
		return err
	}

	return s.dispatchPacket(ctx, ss, th, p, tp, op, cont, start)
}

func decodePacket(ss xnet.Session, p *clipkt.Packet) error {
	if ss.IsCrypto() {
		index := ss.CSIndex()
		if index != p.Index {
			return errors.Errorf("csindex validation failed. want=%d give=%d", index, p.Index)
		}
		ss.IncreaseCSIndex()
	}
	if p.Compress {
		var err error
		p.Data, err = boundedDecompress(p.Data)
		if err != nil {
			return err
		}
	}
	return nil
}

func boundedDecompress(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return []byte{}, nil
	}
	reader, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, errors.Wrap(err, "create zlib reader failed")
	}
	out, err := io.ReadAll(io.LimitReader(reader, maxRoomRequestBytes+1))
	if err != nil {
		_ = reader.Close()
		return nil, errors.Wrap(err, "read from decompressor failed")
	}
	if int64(len(out)) > maxRoomRequestBytes {
		_ = reader.Close()
		return nil, errors.Errorf("decompressed payload exceeds limit %d bytes", maxRoomRequestBytes)
	}
	if err := reader.Close(); err != nil {
		return nil, errors.Wrap(err, "close decompressor failed")
	}
	return out, nil
}

func (s *Service) dispatchPacket(
	ctx context.Context, ss xnet.Session, th xnet.TunnelManager,
	p *clipkt.Packet, tp int32, op slimetric.Op, cont bool, start time.Time,
) error {
	rec := s.recorder()
	if g := s.routes.Admission; g != nil && !g.Serving() && !base.Heartbeat(p) {
		err := s.unavailable(ctx, ss, th, p)
		recordRefusal(rec, cont, op, slimetric.ReasonAdmissionClosed, err, start)
		return err
	}
	if tunnels.TunnelType(tp) == tunnels.RoomTunnelType {
		if partial, ok := refusedRooms.Load(ss); ok {
			// Continuation of an already-counted refused multi-fragment room request.
			return s.finishRefusal(ctx, ss, partial.(*refusedRoom), p)
		}
	}

	t, err := th.Tunnel(ctx, p.Mod, p.Obj)
	if errors.Is(err, admission.ErrClosed) {
		err = s.unavailable(ctx, ss, th, p)
		recordRefusal(rec, cont, op, slimetric.ReasonAdmissionClosed, err, start)
		return err
	}
	if err != nil {
		recordErr(rec, cont, op, slimetric.ClassifyError(err), start)
		return err
	}

	if bound, ok := t.(xnet.AppBaseTunnel); ok && (bound.Type() != tp || bound.OID() != p.Obj || bound.UID() != ss.UID() || bound.Color() != ss.Color()) {
		recordErr(rec, cont, op, slimetric.ErrorInternal, start)
		return errors.New("cached tunnel does not match session and route")
	}

	msg := t.PacketToTunnelMsg(p)
	if rejected, ok := msg.(*base.Rejected); ok {
		return s.handleRejected(ctx, ss, th, t, p, tp, op, cont, start, rejected.Err)
	}

	err = t.Forward(ctx, msg)
	if !cont {
		if err == nil {
			rec.RecordOK(op, time.Since(start))
		} else {
			rec.RecordError(op, slimetric.ClassifyError(err), time.Since(start))
		}
	}
	return err
}

func (s *Service) handleRejected(
	ctx context.Context, ss xnet.Session, th xnet.TunnelManager, t xnet.Tunnel,
	p *clipkt.Packet, tp int32, op slimetric.Op, cont bool, start time.Time, rejErr error,
) error {
	rec := s.recorder()
	if errors.Is(rejErr, admission.ErrClosed) {
		err := s.unavailable(ctx, ss, th, p)
		recordRefusal(rec, cont, op, slimetric.ReasonAdmissionClosed, err, start)
		return err
	}
	if tunnels.TunnelType(tp) == tunnels.RoomTunnelType && errors.Is(rejErr, base.ErrRoomBindRejected) {
		err := s.rejectRoom(ctx, ss, th, t, p)
		recordRefusal(rec, cont, op, slimetric.ReasonRoomBindRejected, err, start)
		return err
	}
	if tunnels.TunnelType(tp) == tunnels.GuildTunnelType {
		if errors.Is(rejErr, base.ErrGuildBindRejected) {
			err := s.rejectGuild(ctx, ss, th, t, p, base.GuildCodeNotFound)
			recordRefusal(rec, cont, op, slimetric.ReasonRoomBindRejected, err, start)
			return err
		}
		if errors.Is(rejErr, base.ErrGuildBindUnavailable) {
			err := s.rejectGuild(ctx, ss, th, t, p, base.GuildCodeUnavailable)
			recordRefusal(rec, cont, op, slimetric.ReasonRoomBindRejected, err, start)
			return err
		}
	}
	recordErr(rec, cont, op, slimetric.ClassifyError(rejErr), start)
	return rejErr
}

// A handler error tears down the entire worker, including any queued replies.
// Refuse the packet locally without opening or evicting a tunnel.
func (s *Service) unavailable(ctx context.Context, ss xnet.Session, th xnet.TunnelManager, p *clipkt.Packet) error {
	w, ok := th.(guardedPusher)
	if !ok {
		return admission.ErrClosed
	}
	reason := "gateway unavailable"
	if g := s.routes.Admission; g != nil && g.Status().State == "draining" {
		reason = "gateway draining"
	}
	data, err := proto.Marshal(&climsg.SCServerUnexpectedErr{Mod: p.Mod, Seq: p.Seq, Msg: reason})
	if err != nil {
		return err
	}
	// A system response keeps the normalized tunnel OID, including list OID 1.
	out, err := proto.Marshal(&clipkt.Packet{
		Mod: int32(climod.ModuleID_System), Seq: int32(cliseq.SystemSeq_ServerUnexpectedErr),
		Index: p.Index, ConnId: p.ConnId, Obj: p.Obj, RouteId: p.Obj, Data: data,
	})
	if err != nil {
		return err
	}
	return w.PushGuarded(ctx, out, xnet.WriteGuard{BeforeWrite: func() bool { return s.checkSession(ss) == nil }})
}

type roomResponder interface {
	ForgetTunnel(xnet.Tunnel)
	PushGuarded(context.Context, xnet.Pack, xnet.WriteGuard) error
}

// The worker reads serially. Once the first fragment is refused, the rest
// belong to that request even if a later bind would now succeed.
var refusedRooms sync.Map // authenticated session -> *refusedRoom

type refusedRoom struct {
	first  *clipkt.Packet
	worker roomResponder
	stop   func() bool
}

const maxRoomRequestBytes = 4 << 20

func (s *Service) rejectRoom(ctx context.Context, ss xnet.Session, th xnet.TunnelManager, t xnet.Tunnel, p *clipkt.Packet) error {
	w, ok := th.(roomResponder)
	if !ok {
		return errors.New("worker cannot deliver room refusal")
	}
	// PacketToTunnelMsg already canceled this link. Evict it before a retry
	// can race the receive loop's asynchronous shutdown.
	w.ForgetTunnel(t)
	if err := s.checkSession(ss); err != nil {
		return err
	}
	if p.FragIndex != 0 || len(p.Data) > maxRoomRequestBytes || p.FragId == 0 && p.FragCount != 0 {
		return errors.New("invalid initial room packet")
	}
	if p.FragId != 0 {
		if p.FragCount < 2 || p.FragCount > 256 || len(p.Data) == 0 {
			return errors.New("invalid first room fragment")
		}
		partial := &refusedRoom{first: proto.CloneOf(p), worker: w}
		refusedRooms.Store(ss, partial)
		partial.stop = context.AfterFunc(ctx, func() { refusedRooms.CompareAndDelete(ss, partial) })
		return nil
	}
	return s.replyRoomRefusal(ctx, ss, w, p)
}

func (s *Service) finishRefusal(ctx context.Context, ss xnet.Session, partial *refusedRoom, p *clipkt.Packet) error {
	first := partial.first
	if p.FragIndex != first.FragIndex+1 || p.Index != first.Index+p.FragIndex ||
		p.FragId != first.FragId || p.FragCount != first.FragCount || p.ConnId != first.ConnId ||
		p.Seq != first.Seq || p.RouteId != first.RouteId || p.DataVersion != first.DataVersion ||
		len(p.Data) == 0 || len(p.Data) > maxRoomRequestBytes-len(first.Data) {
		partial.stop()
		refusedRooms.Delete(ss)
		return errors.New("unexpected room fragment")
	}
	first.FragIndex++
	first.Data = append(first.Data, p.Data...)
	if first.FragIndex+1 < first.FragCount {
		return nil
	}
	partial.stop()
	refusedRooms.Delete(ss)
	if err := checkRoomID(cliseq.RoomSeq(first.Seq), first.Data, first.RouteId); err != nil {
		return err
	}
	return s.replyRoomRefusal(ctx, ss, partial.worker, first)
}

func (s *Service) replyRoomRefusal(ctx context.Context, ss xnet.Session, w roomResponder, p *clipkt.Packet) error {
	body := roomRefusal(cliseq.RoomSeq(p.Seq))
	if body == nil {
		return errors.Errorf("unexpected room refusal for seq=%d", p.Seq)
	}
	data, err := proto.Marshal(body)
	if err != nil {
		return err
	}
	out, err := proto.Marshal(&clipkt.Packet{
		Mod: p.Mod, Seq: p.Seq, Obj: p.Obj, RouteId: p.RouteId,
		Index: p.Index, ConnId: p.ConnId, Data: data,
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

// Match Roma's RoomService responses for missing rooms and closed tombstones.
func roomRefusal(op cliseq.RoomSeq) proto.Message {
	switch op {
	case cliseq.RoomSeq_RoomDetail:
		return &climsg.SCRoomDetail{Code: climsg.SCRoomDetail_ErrRoomNotFound}
	case cliseq.RoomSeq_CreateRoom:
		return &climsg.SCCreateRoom{Code: climsg.SCCreateRoom_ErrAlreadyInRoom}
	case cliseq.RoomSeq_InviteToJoinRoom:
		return &climsg.SCInviteToJoinRoom{Code: climsg.SCInviteToJoinRoom_ErrNotInRoom}
	case cliseq.RoomSeq_AgreeToInviteJoinRoom:
		return &climsg.SCAgreeToInviteJoinRoom{Code: climsg.SCAgreeToInviteJoinRoom_ErrNotInRoom}
	case cliseq.RoomSeq_RequestToJoinRoom:
		return &climsg.SCRequestToJoinRoom{Code: climsg.SCRequestToJoinRoom_ErrRoomNotFound}
	case cliseq.RoomSeq_ApproveRequestToJoinRoom:
		return &climsg.SCApproveRequestToJoinRoom{Code: climsg.SCApproveRequestToJoinRoom_ErrNotInRoom}
	case cliseq.RoomSeq_KickUserFromRoom:
		return &climsg.SCKickUserFromRoom{Code: climsg.SCKickUserFromRoom_ErrNotInRoom}
	case cliseq.RoomSeq_CloseRoom:
		return &climsg.SCCloseRoom{Code: climsg.SCCloseRoom_ErrNotInRoom}
	case cliseq.RoomSeq_LeaveRoom:
		return &climsg.SCLeaveRoom{Code: climsg.SCLeaveRoom_ErrNotInRoom}
	default:
		return nil
	}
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
	if tunnels.TunnelType(tp) == tunnels.GuildTunnelType && base.IsGuildSearchSeq(p.Seq) {
		if route != 0 {
			return 0, errors.Errorf("guild search requires route 0, got %d", route)
		}
		route = 1
	}
	return routeOID(tp, uid, route)
}

func checkRoomID(op cliseq.RoomSeq, data []byte, route int64) error {
	var body proto.Message
	switch op {
	case cliseq.RoomSeq_CreateRoom:
		body = new(climsg.CSCreateRoom)
	case cliseq.RoomSeq_InviteToJoinRoom:
		body = new(climsg.CSInviteToJoinRoom)
	case cliseq.RoomSeq_ApproveRequestToJoinRoom:
		body = new(climsg.CSApproveRequestToJoinRoom)
	case cliseq.RoomSeq_KickUserFromRoom:
		body = new(climsg.CSKickUserFromRoom)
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
	if target, ok := body.(interface{ GetRoomId() int64 }); ok {
		if id := target.GetRoomId(); id != 0 && id != route {
			return errors.Errorf("room_id=%d does not match route=%d", id, route)
		}
	}
	return nil
}

func (s *Service) Tick(ctx context.Context, ss xnet.Session) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkSession(ss); err != nil {
		return err
	}
	return s.renewRouteTable(ctx, ss)
}

func (s *Service) renewRouteTable(ctx context.Context, ss xnet.Session) (err error) {
	if s.gateRT == nil || s.gateRT.RouteTable == nil {
		return errors.New("route table is nil")
	}
	ttl := s.gateRT.TTL()
	if ttl <= 0 {
		return s.publishRoute(ctx, ss, true)
	}
	nt := ss.NextRenewTime()
	if nt.IsZero() {
		ss.UpdateNextRenewTime(time.Now().Add(ttl / time.Duration(2)))
		return nil
	}

	now := time.Now()

	if now.Before(nt) {
		return nil
	}

	ss.UpdateNextRenewTime(now.Add(ttl / time.Duration(2)))

	return s.publishRoute(ctx, ss, true)
}

func (s *Service) OnConnected(ctx context.Context, ss xnet.Session) (err error) {
	if err := s.connected(ctx, ss); err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "client connected", "session", ss.LogInfo())
	return nil
}

func (s *Service) OnDisconnect(ctx context.Context, ss xnet.Session) (err error) {
	s.logger.DebugContext(ctx, "client disconnected", "session", ss.LogInfo())
	return nil
}
