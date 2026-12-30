package base

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type lateReply struct {
	resp *intra.TunnelResponse
	err  error
}

// lateStream ignores ctx cancellation in RecvMsg so the test can release a
// buffered late frame or transport error after idle rebind has installed a new binding.
type lateStream struct {
	grpc.ClientStream
	ctx       context.Context
	epoch     int64
	mu        sync.Mutex
	bindReply *intra.TunnelResponse
	sent      chan *intra.TunnelRequest
	recvWait  chan struct{}
	replies   chan lateReply
}

func newLateStream(ctx context.Context, epoch int64) *lateStream {
	return &lateStream{
		ctx:      ctx,
		epoch:    epoch,
		sent:     make(chan *intra.TunnelRequest, 4),
		recvWait: make(chan struct{}, 1),
		replies:  make(chan lateReply, 2),
	}
}

func (s *lateStream) SendMsg(v any) error {
	req := v.(*intra.TunnelRequest)
	if req.GetEnvelope().GetBind() {
		e := proto.CloneOf(req.Envelope)
		e.Epoch, e.BootId, e.ActivationId = s.epoch, "boot", "act"
		s.mu.Lock()
		s.bindReply = &intra.TunnelResponse{Obj: req.Obj, Envelope: e}
		s.mu.Unlock()
		return nil
	}
	s.sent <- proto.CloneOf(req)
	return nil
}

func (s *lateStream) RecvMsg(v any) error {
	s.mu.Lock()
	if s.bindReply != nil {
		reply := s.bindReply
		s.bindReply = nil
		s.mu.Unlock()
		proto.Merge(v.(*intra.TunnelResponse), reply)
		return nil
	}
	s.mu.Unlock()

	select {
	case s.recvWait <- struct{}{}:
	default:
	}
	res := <-s.replies
	if res.err != nil {
		return res.err
	}
	proto.Merge(v.(*intra.TunnelResponse), res.resp)
	return nil
}

func matchingReply(req *intra.TunnelRequest, data []byte) *intra.TunnelResponse {
	return &intra.TunnelResponse{
		Mod:      req.Mod,
		Seq:      req.Seq,
		Obj:      req.Obj,
		Index:    req.Index,
		ConnId:   req.ConnId,
		Data:     data,
		Envelope: proto.CloneOf(req.Envelope),
	}
}

func TestLateOldStreamDeliveryAfterIdleRebind(t *testing.T) {
	t.Parallel()
	const oid int64 = 17
	type recvResult struct {
		msg xnet.TunnelMessage
		err error
	}
	cases := []struct {
		name      string
		drain     bool
		staleItem func(oldReq, newReq *intra.TunnelRequest) lateReply
	}{
		{
			name: "late_old_reply",
			staleItem: func(oldReq, _ *intra.TunnelRequest) lateReply {
				return lateReply{resp: matchingReply(oldReq, []byte("stale-old"))}
			},
		},
		{
			name: "late_spoofed_new_command",
			staleItem: func(_, newReq *intra.TunnelRequest) lateReply {
				return lateReply{resp: matchingReply(newReq, []byte("stale-hijack"))}
			},
		},
		{
			name: "late_push",
			staleItem: func(oldReq, _ *intra.TunnelRequest) lateReply {
				e := proto.CloneOf(oldReq.Envelope)
				e.CommandId = ""
				return lateReply{resp: &intra.TunnelResponse{
					Mod:      int32(mod.ModuleID_Room),
					Seq:      int32(seq.RoomSeq_PushJoinedRoom),
					Obj:      oid,
					Index:    1,
					Envelope: e,
				}}
			},
		},
		{
			name: "late_error",
			staleItem: func(_, _ *intra.TunnelRequest) lateReply {
				return lateReply{err: errors.New("old stream transport reset")}
			},
		},
		{
			name: "late_eof",
			staleItem: func(_, _ *intra.TunnelRequest) lateReply {
				return lateReply{err: io.EOF}
			},
		},
		{
			name:  "late_error_during_drain",
			drain: true,
			staleItem: func(_, _ *intra.TunnelRequest) lateReply {
				return lateReply{err: errors.New("old stream reset during drain")}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				g := admission.New()
				readyGate(g)
				opened := make(chan *lateStream, 4)
				l := newTestRoomLink(t, oid, g, func(ctx context.Context) (grpc.ClientStream, error) {
					s := newLateStream(ctx, 1)
					opened <- s
					return s, nil
				}, nil)
				routes := l.routes

				// 1. Complete and settle the first command on the old binding so the link
				// becomes idle and starts its 15s idle timer.
				p1 := detailPacket()
				msg1 := l.PacketToTunnelMsg(p1)
				req1, ok := msg1.(*intra.TunnelRequest)
				require.True(t, ok, "expected bound request, got %T", msg1)
				oldStream := <-opened
				require.NoError(t, l.CSHandle(msg1))
				sent1 := <-oldStream.sent
				require.Equal(t, req1.Envelope.CommandId, sent1.Envelope.CommandId)

				oldStream.replies <- lateReply{resp: matchingReply(req1, []byte("old-reply"))}
				out1, err := l.SCHandle()
				require.NoError(t, err)
				<-oldStream.recvWait
				_, guard1, err := l.TunnelMsgToGuardedPack(t.Context(), out1)
				require.NoError(t, err)
				require.Equal(t, 1, g.Status().Inflight)
				require.True(t, guard1.BeforeWrite())
				guard1.AfterWrite(nil)
				require.Zero(t, g.Status().Inflight)

				l.mu.Lock()
				oldBinding := l.current
				l.mu.Unlock()
				require.NotNil(t, oldBinding)

				// 2. Park real Link.SCHandle inside oldStream.RecvMsg.
				recvCh := make(chan recvResult, 1)
				go func() {
					out, err := l.SCHandle()
					recvCh <- recvResult{msg: out, err: err}
				}()
				<-oldStream.recvWait
				synctest.Wait()
				require.Empty(t, recvCh)

				// 3. Expire the 15s idle binding, refresh the 3s admission freshness window,
				// and rebind the same OID via a real new request.
				time.Sleep(roomIdle)
				synctest.Wait()
				require.ErrorIs(t, oldStream.ctx.Err(), context.Canceled)
				require.True(t, l.Idle())
				require.False(t, g.Ready())
				require.Empty(t, recvCh)

				readyGate(g)
				require.True(t, g.Ready())

				p2 := detailPacket()
				p2.Index = p1.Index + 1
				msg2 := l.PacketToTunnelMsg(p2)
				req2, ok := msg2.(*intra.TunnelRequest)
				require.True(t, ok, "expected rebound request, got %T", msg2)
				newStream := <-opened
				require.Equal(t, oid, req2.Obj)
				require.NotEqual(t, req1.Envelope.Session, req2.Envelope.Session)
				require.NoError(t, newStream.ctx.Err())
				require.False(t, l.Idle())
				require.Equal(t, 1, g.Status().Inflight)

				l.mu.Lock()
				newBinding := l.current
				l.mu.Unlock()
				require.NotNil(t, newBinding)
				require.NotSame(t, oldBinding, newBinding)
				routes.mu.Lock()
				entry := routes.entries[routeKey{color: "blue", sid: 1, kind: int32(tunnels.RoomTunnelType), oid: oid}]
				var active *binding
				if entry != nil {
					active = entry.sessions[17]
				}
				routes.mu.Unlock()
				require.Same(t, newBinding, active)

				require.NoError(t, l.CSHandle(msg2))
				sent2 := <-newStream.sent
				require.Equal(t, req2.Envelope.CommandId, sent2.Envelope.CommandId)
				require.Empty(t, oldStream.sent)

				if tc.drain {
					st, err := g.Drain(g.ID())
					require.NoError(t, err)
					require.Equal(t, "draining", st.State)
					require.Equal(t, 1, st.Inflight)
				}

				// 4. Release the late frame or error on the retired stream. SCHandle must
				// ignore it via b != l.current and move on to newStream.RecvMsg.
				oldStream.replies <- tc.staleItem(req1, req2)
				select {
				case <-newStream.recvWait:
				case got := <-recvCh:
					t.Fatalf("stale stream terminated SCHandle early: msg=%v err=%v", got.msg, got.err)
				}
				synctest.Wait()

				require.Empty(t, recvCh)
				require.NoError(t, l.ctx.Err())
				require.NoError(t, newStream.ctx.Err())
				require.Equal(t, 1, g.Status().Inflight)
				if tc.drain {
					require.Equal(t, "draining", g.Status().State)
				}
				l.mu.Lock()
				cmdState, stillPending := l.pending[req2.Envelope.CommandId]
				pushIndex := l.pushIndex
				received := l.received
				l.mu.Unlock()
				require.True(t, stillPending && cmdState.sent)
				require.Zero(t, pushIndex)
				require.Nil(t, received)

				// 5. Deliver the valid reply on the new stream and settle via WriteGuard.
				newStream.replies <- lateReply{resp: matchingReply(req2, []byte("fresh-reply"))}
				got := <-recvCh
				require.NoError(t, got.err)
				gotFrame, ok := got.msg.(Frame)
				require.True(t, ok, "expected Frame, got %T", got.msg)
				require.Equal(t, req2.Envelope.Session, gotFrame.GetEnvelope().GetSession())
				require.Equal(t, req2.Envelope.CommandId, gotFrame.GetEnvelope().GetCommandId())
				require.Equal(t, []byte("fresh-reply"), gotFrame.GetData())

				pack2, guard2, err := l.TunnelMsgToGuardedPack(t.Context(), got.msg)
				require.NoError(t, err)
				var outPkt pkt.Packet
				require.NoError(t, proto.Unmarshal(pack2, &outPkt))
				require.Equal(t, oid, outPkt.Obj)
				require.Equal(t, oid, outPkt.RouteId)
				require.Equal(t, p2.Index, outPkt.Index)
				require.Equal(t, p2.Mod, outPkt.Mod)
				require.Equal(t, p2.Seq, outPkt.Seq)
				require.Equal(t, p2.ConnId, outPkt.ConnId)

				require.Equal(t, 1, g.Status().Inflight)
				require.True(t, guard2.BeforeWrite())
				guard2.AfterWrite(nil)

				require.Zero(t, g.Status().Inflight)
				if tc.drain {
					require.Equal(t, "drained", g.Status().State)
					require.NoError(t, g.BeforeStop(t.Context()))
				} else {
					require.Equal(t, "ready", g.Status().State)
				}

				l.mu.Lock()
				empty := l.empty()
				outstanding := l.outstanding
				queued := l.queued
				l.mu.Unlock()
				require.True(t, empty)
				require.Zero(t, outstanding)
				require.Zero(t, queued)

				// 6. Clean shutdown inside the synctest bubble.
				require.NoError(t, l.OnStop(t.Context(), nil))
				synctest.Wait()
				require.ErrorIs(t, newStream.ctx.Err(), context.Canceled)
				require.Zero(t, g.Status().Inflight)
			})
		})
	}
}
