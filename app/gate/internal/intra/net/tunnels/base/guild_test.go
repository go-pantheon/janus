package base

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	bindingv1 "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func encodeTestGuildOKReply(ver int64, role byte, members, applicants []GuildActor) []byte {
	buf := make([]byte, 0, 13+len(members)*16+len(applicants)*16)
	buf = append(buf, GuildWireVersion, GuildCodeOK)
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

func TestGuildWireCodecValidation(t *testing.T) {
	t.Parallel()

	require.Equal(t, int32(8), GuildMod)
	require.Equal(t, int32(climod.ModuleID_Guild), GuildMod)
	require.Equal(t, int32(101), GuildSeqCreate)
	require.Equal(t, int32(cliseq.GuildSeq_GuildCreate), GuildSeqCreate)
	require.Equal(t, int32(102), GuildSeqApply)
	require.Equal(t, int32(cliseq.GuildSeq_GuildApply), GuildSeqApply)
	require.Equal(t, int32(103), GuildSeqApprove)
	require.Equal(t, int32(cliseq.GuildSeq_GuildApprove), GuildSeqApprove)
	require.Equal(t, int32(104), GuildSeqDetail)
	require.Equal(t, int32(cliseq.GuildSeq_GuildDetail), GuildSeqDetail)

	for _, op := range []int32{GuildSeqCreate, GuildSeqApply, GuildSeqDetail} {
		req, err := EncodeGuildRequest(op, 0)
		require.NoError(t, err)
		require.Equal(t, []byte{1}, req)
		require.NoError(t, ValidateGuildRequestData(op, req))
		_, err = EncodeGuildRequest(op, 18)
		require.Error(t, err)
		require.Error(t, ValidateGuildRequestData(op, []byte{1, 0}))
		require.Error(t, ValidateGuildRequestData(op, []byte{2}))
		require.Error(t, ValidateGuildRequestData(op, nil))
	}

	req, err := EncodeGuildRequest(GuildSeqApprove, 18)
	require.NoError(t, err)
	require.Len(t, req, 9)
	require.NoError(t, ValidateGuildRequestData(GuildSeqApprove, req))
	_, err = EncodeGuildRequest(GuildSeqApprove, 0)
	require.Error(t, err)
	_, err = EncodeGuildRequest(GuildSeqApprove, -1)
	require.Error(t, err)
	require.Error(t, ValidateGuildRequestData(GuildSeqApprove, []byte{1}))
	neg := make([]byte, 9)
	neg[0] = 1
	binary.BigEndian.PutUint64(neg[1:9], ^uint64(0))
	require.Error(t, ValidateGuildRequestData(GuildSeqApprove, neg))

	for code := GuildCodeForbidden; code <= GuildCodeInvalid; code++ {
		raw := EncodeGuildErrorReply(code)
		got, err := DecodeGuildReply(raw)
		require.NoError(t, err)
		require.Equal(t, code, got.Code)
		require.Error(t, ValidateGuildReplyData(append(raw, 0)))
	}
	require.Error(t, ValidateGuildReplyData([]byte{1}))
	require.Error(t, ValidateGuildReplyData([]byte{2, 1}))
	require.Error(t, ValidateGuildReplyData([]byte{1, 7}))

	leader := GuildActor{UID: 17, SID: 1}
	member := GuildActor{UID: 18, SID: 2}
	app := GuildActor{UID: 19, SID: 3}
	okRaw := encodeTestGuildOKReply(4, GuildRoleLeader, []GuildActor{leader, member}, []GuildActor{app})
	got, err := DecodeGuildReply(okRaw)
	require.NoError(t, err)
	require.Equal(t, GuildCodeOK, got.Code)
	require.Equal(t, int64(4), got.Version)
	require.Equal(t, GuildRoleLeader, got.Role)
	require.Equal(t, []GuildActor{leader, member}, got.Members)
	require.Equal(t, []GuildActor{app}, got.Applicants)

	// Invalid snapshots: version<=0, visibility leak, duplicate UID, trailing byte, count overflow.
	require.Error(t, ValidateGuildReplyData(encodeTestGuildOKReply(0, GuildRoleGuest, nil, nil)))
	require.Error(t, ValidateGuildReplyData(encodeTestGuildOKReply(1, GuildRoleGuest, []GuildActor{leader}, nil)))
	require.Error(t, ValidateGuildReplyData(encodeTestGuildOKReply(1, GuildRoleApplicant, []GuildActor{leader}, nil)))
	require.Error(t, ValidateGuildReplyData(encodeTestGuildOKReply(1, GuildRoleMember, []GuildActor{leader}, []GuildActor{app})))
	require.Error(t, ValidateGuildReplyData(encodeTestGuildOKReply(1, GuildRoleLeader, nil, nil)))
	require.Error(t, ValidateGuildReplyData(encodeTestGuildOKReply(1, GuildRoleLeader, []GuildActor{leader, leader}, nil)))
	require.Error(t, ValidateGuildReplyData(encodeTestGuildOKReply(1, GuildRoleLeader, []GuildActor{leader}, []GuildActor{leader})))
	require.Error(t, ValidateGuildReplyData(append(okRaw, 0)))
}

type guildStubStream struct {
	grpc.ClientStream
	ctx       context.Context
	bindReply func(*intra.TunnelRequest) (*intra.TunnelResponse, error)
	resp      func(*intra.TunnelRequest) (*intra.TunnelResponse, error)
	sent      []*intra.TunnelRequest
	in        chan *intra.TunnelResponse
	recvErr   error
}

func (s *guildStubStream) Context() context.Context { return s.ctx }

func (s *guildStubStream) SendMsg(m any) error {
	req := m.(*intra.TunnelRequest)
	s.sent = append(s.sent, req)
	if req.GetEnvelope().GetBind() {
		if s.bindReply != nil {
			r, err := s.bindReply(req)
			if err != nil {
				s.recvErr = err
				return nil
			}
			s.in <- r
			return nil
		}
		s.in <- &intra.TunnelResponse{
			Obj: req.Obj, Mod: req.Mod, Seq: req.Seq,
			Envelope: &bindingv1.Envelope{
				Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session,
				Epoch: 1, BootId: "boot-a", ActivationId: "act-1",
			},
		}
		return nil
	}
	if s.resp != nil {
		r, err := s.resp(req)
		if err != nil {
			s.recvErr = err
			return nil
		}
		if r != nil {
			s.in <- r
		}
	}
	return nil
}

func (s *guildStubStream) RecvMsg(m any) error {
	if s.recvErr != nil {
		return s.recvErr
	}
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case r := <-s.in:
		proto.Merge(m.(*intra.TunnelResponse), r)
		return nil
	}
}

func newTestGuildLink(t *testing.T, sid int64, open func(context.Context) (grpc.ClientStream, error), g *admission.Gate) *Link {
	t.Helper()
	const oid, uid int64 = 72, 17
	ss := xnet.NewSession(uid, "blue", 1, xnet.WithSID(sid))
	return NewLink(t.Context(), New(tunnels.GuildTunnelType, oid, ss, slog.New(slog.DiscardHandler)), &Routes{Admission: g}, Protocol{
		Open: open,
		Hello: func(mod, seq int32, e *bindingv1.Envelope) Frame {
			return &intra.TunnelRequest{Obj: oid, Mod: mod, Seq: seq, Envelope: e}
		},
		Response: func() Frame { return new(intra.TunnelResponse) },
		Request: func(p xnet.PacketMessage, e *bindingv1.Envelope) Frame {
			return &intra.TunnelRequest{
				Mod: p.GetMod(), Seq: p.GetSeq(), Obj: oid, Index: p.GetIndex(),
				Data: p.GetData(), DataVersion: p.GetDataVersion(), Envelope: e,
				ConnId: p.GetConnId(), FragId: p.GetFragId(), FragCount: p.GetFragCount(), FragIndex: p.GetFragIndex(),
			}
		},
	})
}

func TestGuildLinkHandshakeValidationAndMissingRefusal(t *testing.T) {
	t.Parallel()

	// Exact NotFound "guild missing" wraps ErrGuildBindRejected without retry.
	opens := 0
	l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
		opens++
		return &guildStubStream{
			ctx: ctx,
			in:  make(chan *intra.TunnelResponse, 2),
			bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
				return nil, status.Error(codes.NotFound, "guild missing")
			},
		}, nil
	}, nil)
	msg := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
	rej, ok := msg.(*Rejected)
	require.True(t, ok)
	require.ErrorIs(t, rej.Err, ErrGuildBindRejected)
	require.Equal(t, 1, opens)

	// Other errors MUST NOT be disguised as ErrGuildBindRejected.
	for _, err := range []error{
		status.Error(codes.NotFound, "room not found"),
		status.Error(codes.FailedPrecondition, "room closed"),
		status.Error(codes.Unavailable, "db down"),
	} {
		l2 := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
			return &guildStubStream{
				ctx: ctx,
				in:  make(chan *intra.TunnelResponse, 2),
				bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
					return nil, err
				},
			}, nil
		}, nil)
		out := l2.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
		r, ok := out.(*Rejected)
		require.True(t, ok)
		require.NotErrorIs(t, r.Err, ErrGuildBindRejected)
	}

	// Bad bind replies: wrong mod/seq, redirect carrying token, non-zero index.
	badReplies := []func(*intra.TunnelRequest) *intra.TunnelResponse{
		func(req *intra.TunnelRequest) *intra.TunnelResponse {
			return &intra.TunnelResponse{Obj: req.Obj, Mod: int32(climod.ModuleID_Room), Seq: req.Seq, Envelope: &bindingv1.Envelope{Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session, Epoch: 1, BootId: "boot-a", ActivationId: "act-1"}}
		},
		func(req *intra.TunnelRequest) *intra.TunnelResponse {
			return &intra.TunnelResponse{Obj: req.Obj, Mod: req.Mod, Seq: GuildSeqCreate, Envelope: &bindingv1.Envelope{Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session, Epoch: 1, BootId: "boot-a", ActivationId: "act-1"}}
		},
		func(req *intra.TunnelRequest) *intra.TunnelResponse {
			return &intra.TunnelResponse{Obj: req.Obj, Mod: req.Mod, Seq: req.Seq, Envelope: &bindingv1.Envelope{Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session, RedirectBoot: "boot-b", Epoch: 1, BootId: "boot-a", ActivationId: "act-1"}}
		},
		func(req *intra.TunnelRequest) *intra.TunnelResponse {
			return &intra.TunnelResponse{Obj: req.Obj, Mod: req.Mod, Seq: req.Seq, Index: 1, Envelope: &bindingv1.Envelope{Bind: true, Uid: req.Envelope.Uid, Session: req.Envelope.Session, Epoch: 1, BootId: "boot-a", ActivationId: "act-1"}}
		},
	}
	for _, makeBad := range badReplies {
		l3 := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
			return &guildStubStream{
				ctx: ctx,
				in:  make(chan *intra.TunnelResponse, 2),
				bindReply: func(req *intra.TunnelRequest) (*intra.TunnelResponse, error) {
					return makeBad(req), nil
				},
			}, nil
		}, nil)
		out := l3.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
		r, ok := out.(*Rejected)
		require.True(t, ok)
		require.Equal(t, codes.FailedPrecondition, status.Code(r.Err))
	}
}

func TestGuildLinkCrossTunnelIsolationPushRejectionAndNoCompression(t *testing.T) {
	t.Parallel()

	// mod=8 must be rejected on Room and Player links.
	for _, kind := range []tunnels.TunnelType{tunnels.RoomTunnelType, tunnels.PlayerTunnelType} {
		l := boundLink(t, kind)
		out := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 17, RouteId: 17, Index: 1, Data: []byte{1}})
		_, ok := out.(*Rejected)
		require.True(t, ok, "kind=%d must reject mod=8", kind)
	}

	// Non-guild mod, bad SID, DataVersion!=0, and fragments must be rejected on Guild link.
	for _, tc := range []struct {
		sid int64
		p   *pkt.Packet
	}{
		{0, &pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Data: []byte{1}}},
		{1, &pkt.Packet{Mod: int32(climod.ModuleID_Room), Seq: int32(cliseq.RoomSeq_RoomDetail), Obj: 72, RouteId: 72}},
		{1, &pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, DataVersion: 1, Data: []byte{1}}},
		{1, &pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, FragId: 1, FragCount: 2, Data: []byte{1}}},
		{1, &pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Data: []byte{1, 9}}},
	} {
		l := newTestGuildLink(t, tc.sid, func(ctx context.Context) (grpc.ClientStream, error) {
			return &guildStubStream{ctx: ctx, in: make(chan *intra.TunnelResponse, 2)}, nil
		}, nil)
		out := l.PacketToTunnelMsg(tc.p)
		_, ok := out.(*Rejected)
		require.True(t, ok)
	}

	// Valid guild roundtrip produces uncompressed Packet even for large compressible payload (32 applicants).
	apps := make([]GuildActor, 32)
	for i := range apps {
		apps[i] = GuildActor{UID: int64(100 + i), SID: 2}
	}
	largeReply := encodeTestGuildOKReply(1, GuildRoleLeader, []GuildActor{{UID: 17, SID: 1}}, apps)
	var stream *guildStubStream
	l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
		stream = &guildStubStream{
			ctx: ctx,
			in:  make(chan *intra.TunnelResponse, 4),
			resp: func(req *intra.TunnelRequest) (*intra.TunnelResponse, error) {
				return &intra.TunnelResponse{
					Mod: req.Mod, Seq: req.Seq, Obj: req.Obj, Index: req.Index, ConnId: req.ConnId,
					Data: largeReply,
					Envelope: &bindingv1.Envelope{
						Uid: req.Envelope.Uid, Session: req.Envelope.Session,
						Epoch: req.Envelope.Epoch, BootId: req.Envelope.BootId, ActivationId: req.Envelope.ActivationId,
						CommandId: req.Envelope.CommandId,
					},
				}, nil
			},
		}
		return stream, nil
	}, nil)
	msg := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 7, ConnId: 3, Data: []byte{1}})
	require.NoError(t, l.CSHandle(msg))
	reply, err := l.SCHandle()
	require.NoError(t, err)
	pack, guard, err := l.TunnelMsgToGuardedPack(t.Context(), reply)
	require.NoError(t, err)
	require.True(t, guard.BeforeWrite())
	guard.AfterWrite(nil)

	var wirePkt pkt.Packet
	require.NoError(t, proto.Unmarshal(pack, &wirePkt))
	require.False(t, wirePkt.Compress, "guild reply must never be compressed")
	require.Equal(t, int64(72), wirePkt.RouteId)
	require.Equal(t, int64(72), wirePkt.Obj)
	require.Equal(t, largeReply, wirePkt.Data)

	// Push frames (empty CommandId) are always rejected on Guild links.
	require.False(t, isPush(&intra.TunnelResponse{Mod: GuildMod, Seq: GuildSeqDetail, Index: 1}, tunnels.GuildTunnelType))
	stream.in <- &intra.TunnelResponse{
		Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, Index: 1, Data: EncodeGuildErrorReply(GuildCodeOK),
		Envelope: &bindingv1.Envelope{Uid: 17, Session: stream.sent[0].Envelope.Session, Epoch: 1, BootId: "boot-a", ActivationId: "act-1"},
	}
	_, err = l.SCHandle()
	require.Error(t, err)
}

func TestGuildLinkIdleAndParkParity(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := admission.New()
		until := time.Now().Add(time.Minute)
		for _, c := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
			g.ReportUntil(c, until, nil)
		}
		l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
			return &guildStubStream{
				ctx: ctx,
				in:  make(chan *intra.TunnelResponse, 4),
				resp: func(req *intra.TunnelRequest) (*intra.TunnelResponse, error) {
					return &intra.TunnelResponse{
						Mod: req.Mod, Seq: req.Seq, Obj: req.Obj, Index: req.Index,
						Data: EncodeGuildErrorReply(GuildCodeForbidden),
						Envelope: &bindingv1.Envelope{
							Uid: req.Envelope.Uid, Session: req.Envelope.Session,
							Epoch: req.Envelope.Epoch, BootId: req.Envelope.BootId, ActivationId: req.Envelope.ActivationId,
							CommandId: req.Envelope.CommandId,
						},
					}, nil
				},
			}, nil
		}, g)

		// Admission closed before bind parks the guild link as Idle.
		g.Report(admission.Room, false)
		out := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
		rej, ok := out.(*Rejected)
		require.True(t, ok)
		require.ErrorIs(t, rej.Err, admission.ErrClosed)
		require.True(t, l.Idle())

		// Restore admission, complete one roundtrip, then verify idle timer detaches after roomIdle.
		g.ReportUntil(admission.Room, time.Now().Add(time.Minute), nil)
		msg := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 2, Data: []byte{1}})
		require.NoError(t, l.CSHandle(msg))
		reply, err := l.SCHandle()
		require.NoError(t, err)
		_, guard, err := l.TunnelMsgToGuardedPack(t.Context(), reply)
		require.NoError(t, err)
		require.True(t, guard.BeforeWrite())
		guard.AfterWrite(nil)
		require.False(t, l.Idle())

		time.Sleep(roomIdle + time.Millisecond)
		synctest.Wait()
		require.True(t, l.Idle())
		require.NoError(t, l.OnStop(t.Context(), errors.New("done")))
	})
}

func TestGuildLinkBindDependencyUnavailableExactAndNoRetry(t *testing.T) {
	t.Parallel()

	// Exact FailedPrecondition "guild dependency unavailable" wraps ErrGuildBindUnavailable
	// without retry across all valid guild ops, including Create (101).
	for _, op := range []int32{GuildSeqCreate, GuildSeqApply, GuildSeqApprove, GuildSeqDetail} {
		target := int64(0)
		if op == GuildSeqApprove {
			target = 18
		}
		reqData, err := EncodeGuildRequest(op, target)
		require.NoError(t, err)

		opens := 0
		l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
			opens++
			return &guildStubStream{
				ctx: ctx,
				in:  make(chan *intra.TunnelResponse, 2),
				bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
					return nil, status.Error(codes.FailedPrecondition, GuildBindUnavailableMessage)
				},
			}, nil
		}, nil)
		out := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: op, Obj: 72, RouteId: 72, Index: 1, Data: reqData})
		rej, ok := out.(*Rejected)
		require.True(t, ok, "op=%d", op)
		require.ErrorIs(t, rej.Err, ErrGuildBindUnavailable, "op=%d", op)
		require.NotErrorIs(t, rej.Err, ErrGuildBindRejected, "op=%d", op)
		require.Equal(t, 1, opens, "op=%d must not retry", op)
	}

	// Non-exact errors MUST NOT be widened into ErrGuildBindUnavailable.
	nonMatching := []error{
		status.Error(codes.FailedPrecondition, GuildBindUnavailableMessage+" "),
		status.Error(codes.FailedPrecondition, " "+GuildBindUnavailableMessage),
		status.Error(codes.FailedPrecondition, "room closed"),
		status.Error(codes.FailedPrecondition, "invalid bind reply"),
		status.Error(codes.FailedPrecondition, ""),
		status.Error(codes.Unavailable, GuildBindUnavailableMessage),
		status.Error(codes.Internal, GuildBindUnavailableMessage),
		status.Error(codes.DeadlineExceeded, GuildBindUnavailableMessage),
		status.Error(codes.NotFound, GuildBindUnavailableMessage),
		status.Error(codes.NotFound, GuildBindMissingMessage),
	}
	for _, err := range nonMatching {
		l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
			return &guildStubStream{
				ctx: ctx,
				in:  make(chan *intra.TunnelResponse, 2),
				bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
					return nil, err
				},
			}, nil
		}, nil)
		out := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqCreate, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
		rej, ok := out.(*Rejected)
		require.True(t, ok, "err=%v", err)
		require.NotErrorIs(t, rej.Err, ErrGuildBindUnavailable, "err=%v must not match", err)
	}

	// Non-guild tunnels must never classify FailedPrecondition "guild dependency unavailable".
	for _, kind := range []tunnels.TunnelType{tunnels.RoomTunnelType, tunnels.PlayerTunnelType} {
		l := NewLink(t.Context(), New(kind, 72, xnet.NewSession(17, "blue", 1, xnet.WithSID(1)), slog.New(slog.DiscardHandler)), &Routes{}, Protocol{})
		got := l.classifyBindRecvErr(status.Error(codes.FailedPrecondition, GuildBindUnavailableMessage), false)
		require.NotErrorIs(t, got, ErrGuildBindUnavailable, "kind=%d", kind)
		require.NotErrorIs(t, got, ErrRoomBindRejected, "kind=%d", kind)
	}

	// Gateway admission closure takes priority over ErrGuildBindUnavailable.
	g := admission.New()
	until := time.Now().Add(time.Minute)
	for _, c := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.ReportUntil(c, until, nil)
	}
	l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
		return &guildStubStream{
			ctx: ctx,
			in:  make(chan *intra.TunnelResponse, 2),
			bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
				g.Report(admission.Room, false)
				return nil, status.Error(codes.FailedPrecondition, GuildBindUnavailableMessage)
			},
		}, nil
	}, g)
	out := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqCreate, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
	rej, ok := out.(*Rejected)
	require.True(t, ok)
	require.ErrorIs(t, rej.Err, admission.ErrClosed)
	require.NotErrorIs(t, rej.Err, ErrGuildBindUnavailable)
}

func TestGuildLinkBoundStreamDegradedCode5AndMidStreamErrorSafety(t *testing.T) {
	t.Parallel()

	okReply := encodeTestGuildOKReply(1, GuildRoleLeader, []GuildActor{{UID: 17, SID: 1}}, nil)
	degraded := true
	opens := 0
	var stream *guildStubStream
	l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
		opens++
		stream = &guildStubStream{
			ctx: ctx,
			in:  make(chan *intra.TunnelResponse, 4),
			resp: func(req *intra.TunnelRequest) (*intra.TunnelResponse, error) {
				data := okReply
				if degraded {
					data = EncodeGuildErrorReply(GuildCodeUnavailable)
				}
				return &intra.TunnelResponse{
					Mod: req.Mod, Seq: req.Seq, Obj: req.Obj, Index: req.Index, ConnId: req.ConnId,
					Data: data,
					Envelope: &bindingv1.Envelope{
						Uid: req.Envelope.Uid, Session: req.Envelope.Session,
						Epoch: req.Envelope.Epoch, BootId: req.Envelope.BootId, ActivationId: req.Envelope.ActivationId,
						CommandId: req.Envelope.CommandId,
					},
				}, nil
			},
		}
		return stream, nil
	}, nil)

	// Bound stream delivers Roma's code=5 uncompressed and remains open for post-recovery reuse.
	msg1 := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
	require.NoError(t, l.CSHandle(msg1))
	reply1, err := l.SCHandle()
	require.NoError(t, err)
	pack1, guard1, err := l.TunnelMsgToGuardedPack(t.Context(), reply1)
	require.NoError(t, err)
	require.True(t, guard1.BeforeWrite())
	guard1.AfterWrite(nil)

	var p1 pkt.Packet
	require.NoError(t, proto.Unmarshal(pack1, &p1))
	require.False(t, p1.Compress)
	require.Equal(t, []byte{GuildWireVersion, GuildCodeUnavailable}, p1.Data)

	degraded = false
	msg2 := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 2, Data: []byte{1}})
	require.NoError(t, l.CSHandle(msg2))
	reply2, err := l.SCHandle()
	require.NoError(t, err)
	pack2, guard2, err := l.TunnelMsgToGuardedPack(t.Context(), reply2)
	require.NoError(t, err)
	require.True(t, guard2.BeforeWrite())
	guard2.AfterWrite(nil)

	var p2 pkt.Packet
	require.NoError(t, proto.Unmarshal(pack2, &p2))
	require.Equal(t, okReply, p2.Data)
	require.Equal(t, 1, opens, "bound stream must be reused after recovery")

	// Mid-stream gRPC FailedPrecondition after a command is sent must fail SCHandle, never wrap ErrGuildBindUnavailable.
	stream.resp = func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
		return nil, status.Error(codes.FailedPrecondition, GuildBindUnavailableMessage)
	}
	msg3 := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 3, Data: []byte{1}})
	require.NoError(t, l.CSHandle(msg3))
	_, err = l.SCHandle()
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrGuildBindUnavailable)
}

type guildSendErrStream struct {
	grpc.ClientStream
	ctx     context.Context
	sendErr error
}

func (s *guildSendErrStream) Context() context.Context { return s.ctx }
func (s *guildSendErrStream) SendMsg(any) error        { return s.sendErr }

func TestGuildLinkBindDisabledExactAndNoRetry(t *testing.T) {
	t.Parallel()

	// Exact FailedPrecondition "guild disabled" wraps ErrGuildBindUnavailable
	// without retry across all four guild operations (101..104).
	for _, op := range []int32{GuildSeqCreate, GuildSeqApply, GuildSeqApprove, GuildSeqDetail} {
		target := int64(0)
		if op == GuildSeqApprove {
			target = 18
		}
		reqData, err := EncodeGuildRequest(op, target)
		require.NoError(t, err)

		opens := 0
		l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
			opens++
			return &guildStubStream{
				ctx: ctx,
				in:  make(chan *intra.TunnelResponse, 2),
				bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
					return nil, status.Error(codes.FailedPrecondition, GuildBindDisabledMessage)
				},
			}, nil
		}, nil)
		out := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: op, Obj: 72, RouteId: 72, Index: 1, Data: reqData})
		rej, ok := out.(*Rejected)
		require.True(t, ok, "op=%d", op)
		require.ErrorIs(t, rej.Err, ErrGuildBindUnavailable, "op=%d", op)
		require.NotErrorIs(t, rej.Err, ErrGuildBindRejected, "op=%d", op)
		require.Equal(t, 1, opens, "op=%d must not retry", op)
	}

	// Near-match messages and wrong gRPC codes MUST NOT map to ErrGuildBindUnavailable.
	nonMatching := []error{
		status.Error(codes.FailedPrecondition, GuildBindDisabledMessage+" "),
		status.Error(codes.FailedPrecondition, " "+GuildBindDisabledMessage),
		status.Error(codes.FailedPrecondition, "Guild disabled"),
		status.Error(codes.FailedPrecondition, "guild disable"),
		status.Error(codes.FailedPrecondition, "guild disabled: off"),
		status.Error(codes.FailedPrecondition, "disabled"),
		status.Error(codes.Unavailable, GuildBindDisabledMessage),
		status.Error(codes.Internal, GuildBindDisabledMessage),
		status.Error(codes.DeadlineExceeded, GuildBindDisabledMessage),
		status.Error(codes.NotFound, GuildBindDisabledMessage),
		status.Error(codes.PermissionDenied, GuildBindDisabledMessage),
		status.Error(codes.Unimplemented, GuildBindDisabledMessage),
		status.Error(codes.InvalidArgument, GuildBindDisabledMessage),
	}
	for _, err := range nonMatching {
		l := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
			return &guildStubStream{
				ctx: ctx,
				in:  make(chan *intra.TunnelResponse, 2),
				bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
					return nil, err
				},
			}, nil
		}, nil)
		out := l.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqCreate, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
		rej, ok := out.(*Rejected)
		require.True(t, ok, "err=%v", err)
		require.NotErrorIs(t, rej.Err, ErrGuildBindUnavailable, "err=%v must not match", err)
	}

	// Non-guild tunnels must never classify FailedPrecondition "guild disabled".
	for _, kind := range []tunnels.TunnelType{tunnels.RoomTunnelType, tunnels.PlayerTunnelType} {
		l := NewLink(t.Context(), New(kind, 72, xnet.NewSession(17, "blue", 1, xnet.WithSID(1)), slog.New(slog.DiscardHandler)), &Routes{}, Protocol{})
		got := l.classifyBindRecvErr(status.Error(codes.FailedPrecondition, GuildBindDisabledMessage), false)
		require.NotErrorIs(t, got, ErrGuildBindUnavailable, "kind=%d", kind)
		require.NotErrorIs(t, got, ErrRoomBindRejected, "kind=%d", kind)
	}

	// SendMsg/Open errors outside bind recv must not be classified as ErrGuildBindUnavailable.
	lSendErr := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
		return &guildSendErrStream{
			ctx:     ctx,
			sendErr: status.Error(codes.FailedPrecondition, GuildBindDisabledMessage),
		}, nil
	}, nil)
	sendRej, ok := lSendErr.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqCreate, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}}).(*Rejected)
	require.True(t, ok)
	require.NotErrorIs(t, sendRej.Err, ErrGuildBindUnavailable)

	// Mid-stream gRPC FailedPrecondition "guild disabled" after bind must fail SCHandle, never wrap ErrGuildBindUnavailable.
	var stream *guildStubStream
	lMid := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
		stream = &guildStubStream{
			ctx: ctx,
			in:  make(chan *intra.TunnelResponse, 2),
			resp: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
				return nil, status.Error(codes.FailedPrecondition, GuildBindDisabledMessage)
			},
		}
		return stream, nil
	}, nil)
	msg := lMid.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqDetail, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}})
	require.NoError(t, lMid.CSHandle(msg))
	_, err := lMid.SCHandle()
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrGuildBindUnavailable)

	// Gateway admission closure still takes priority over guild disabled.
	g := admission.New()
	until := time.Now().Add(time.Minute)
	for _, c := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.ReportUntil(c, until, nil)
	}
	lGate := newTestGuildLink(t, 1, func(ctx context.Context) (grpc.ClientStream, error) {
		return &guildStubStream{
			ctx: ctx,
			in:  make(chan *intra.TunnelResponse, 2),
			bindReply: func(*intra.TunnelRequest) (*intra.TunnelResponse, error) {
				g.Report(admission.Room, false)
				return nil, status.Error(codes.FailedPrecondition, GuildBindDisabledMessage)
			},
		}, nil
	}, g)
	gateRej, ok := lGate.PacketToTunnelMsg(&pkt.Packet{Mod: GuildMod, Seq: GuildSeqCreate, Obj: 72, RouteId: 72, Index: 1, Data: []byte{1}}).(*Rejected)
	require.True(t, ok)
	require.ErrorIs(t, gateRej.Err, admission.ErrClosed)
	require.NotErrorIs(t, gateRej.Err, ErrGuildBindUnavailable)
}
