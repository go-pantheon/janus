//go:build janus_loopback

package service

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	netconf "github.com/go-pantheon/fabrica-net/conf"
	"github.com/go-pantheon/fabrica-net/server"
	tcpframe "github.com/go-pantheon/fabrica-net/tcp/frame"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	wsframe "github.com/go-pantheon/fabrica-net/websocket/frame"
	ws "github.com/go-pantheon/fabrica-net/websocket/server"
	"github.com/go-pantheon/fabrica-net/websocket/wsconn"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	player "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Only the downstream Player is in memory. Both transports use the real
// handshake, session, tunnel queues, guarded writer and framing codecs.
type loopPlayer struct {
	opens, logins, beats atomic.Int32
}

func (p *loopPlayer) Tunnel(ctx context.Context, _ ...grpc.CallOption) (player.TunnelService_TunnelClient, error) {
	p.opens.Add(1)
	return &loopStream{ctx: ctx, player: p, requests: make(chan *player.TunnelRequest, 1)}, nil
}

type loopStream struct {
	player.TunnelService_TunnelClient
	ctx      context.Context
	player   *loopPlayer
	requests chan *player.TunnelRequest
}

func (s *loopStream) SendMsg(v any) error {
	select {
	case s.requests <- v.(*player.TunnelRequest):
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *loopStream) RecvMsg(v any) error {
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case q := <-s.requests:
		r := v.(*player.TunnelResponse)
		r.Mod, r.Seq, r.Index, r.Obj = q.Mod, q.Seq, q.Index, q.Obj
		r.Envelope = proto.CloneOf(q.Envelope)
		if r.Envelope.Bind {
			r.Envelope.BootId, r.Envelope.ActivationId, r.Envelope.Epoch = "boot", "activation", 1
			return nil
		}
		var body proto.Message
		switch {
		case q.Mod == int32(mod.ModuleID_User) && q.Seq == int32(seq.UserSeq_Login):
			s.player.logins.Add(1)
			id, err := xid.EncodeID(q.Obj)
			if err != nil {
				return err
			}
			body = &msg.SCLogin{Code: msg.SCLogin_Succeeded, User: &msg.UserProto{Basic: &msg.UserBasicProto{Id: id}}}
		case q.Mod == int32(mod.ModuleID_System) && q.Seq == int32(seq.SystemSeq_Heartbeat):
			s.player.beats.Add(1)
			body = &msg.SCHeartbeat{Code: msg.SCHeartbeat_Succeeded, ServerTime: time.Now().Unix()}
		default:
			return errors.New("unexpected downstream operation")
		}
		var err error
		r.Data, err = proto.Marshal(body)
		return err
	}
}

type loopSession struct {
	conn  net.Conn
	codec xnet.Codec
	key   xnet.Cryptor
	index int32
}

func (s *loopSession) send(t *testing.T, q *pkt.Packet) {
	t.Helper()
	q.Index = s.index
	s.index++
	data, err := s.key.Encrypt(encode(t, q))
	require.NoError(t, err)
	require.NoError(t, s.codec.Encode(data))
}

func (s *loopSession) read(t *testing.T) *pkt.Packet {
	t.Helper()
	frame, free, err := s.codec.Decode()
	require.NoError(t, err)
	defer free()
	data, err := s.key.Decrypt(frame)
	require.NoError(t, err)
	r := new(pkt.Packet)
	require.NoError(t, proto.Unmarshal(data, r))
	return r
}

func (s *loopSession) handshake(t *testing.T) {
	t.Helper()
	c, err := tokenCipher()
	require.NoError(t, err)
	token, err := c.Encrypt(encode(t, &gate.AuthToken{AccountId: 17, Color: "blue", ServerId: 1, Location: 1, Status: 1, Timeout: time.Now().Add(time.Minute).Unix()}))
	require.NoError(t, err)
	private, pub, err := ecdh.GenKeyPair()
	require.NoError(t, err)
	// tokenCipher creates a fresh self-signed test pair for both roles.
	sig, err := security.SignECDHSvrPubKey(pub[:])
	require.NoError(t, err)
	body := &msg.CSHandshake{Token: base64.URLEncoding.EncodeToString(token), Pub: pub[:], Sign: sig, Timestamp: time.Now().Unix()}
	s.send(t, &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Handshake), Data: encode(t, body)})
	r := s.read(t)
	require.Equal(t, int32(seq.SystemSeq_Handshake), r.Seq)
	var hello msg.SCHandshake
	require.NoError(t, proto.Unmarshal(r.Data, &hello))
	require.NoError(t, security.VerifyECDHCliPubKey(hello.Pub, hello.Sign))
	peer, err := ecdh.ParseKey(hello.Pub)
	require.NoError(t, err)
	info, err := xnet.NewECDHInfo(private, peer)
	require.NoError(t, err)
	s.key, err = xnet.NewCryptor(info.SharedKey())
	require.NoError(t, err)
	s.index = hello.StartIndex
	require.Positive(t, s.index)
}

func dialGateway(t *testing.T, transport string, svc xnet.Service, wantCloseTimeout bool) *loopSession {
	t.Helper()
	const origin = "http://localhost:7002"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	reserved, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := reserved.Addr().String()
	require.NoError(t, reserved.Close())
	cfg := netconf.Default()
	cfg.Worker.WorkerSize = 1
	cfg.WebSocket.AllowOrigins = []string{origin}
	opts := []server.Option{server.WithConf(cfg), server.WithLogger(slog.New(slog.DiscardHandler))}
	var srv xnet.Server
	if transport == "tcp" {
		srv, err = tcp.NewServer(addr, svc, opts...)
	} else {
		srv, err = ws.NewServer(addr, "/ws", svc, opts...)
	}
	require.NoError(t, err)
	require.NoError(t, srv.Start(ctx))
	t.Cleanup(func() {
		err := srv.Stop(ctx)
		if !wantCloseTimeout {
			require.NoError(t, err)
			return
		}
		// Gorilla reuses the injected write timeout for the close frame.
		require.ErrorContains(t, err, "write close message failed: write tcp")
		var timeout net.Error
		require.ErrorAs(t, err, &timeout)
		require.True(t, timeout.Timeout())
	})
	s := &loopSession{key: xnet.NewUnCryptor()}
	if transport == "tcp" {
		s.conn, err = (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		require.NoError(t, err)
		s.codec = tcpframe.New(s.conn)
	} else {
		socket, resp, err := new(websocket.Dialer).DialContext(ctx, "ws://"+addr+"/ws", http.Header{"Origin": {origin}})
		if resp != nil {
			_ = resp.Body.Close()
		}
		require.NoError(t, err)
		conn := wsconn.NewWebSocketConn(socket)
		s.conn, s.codec = conn, wsframe.New(conn)
	}
	t.Cleanup(func() { _ = s.conn.Close() })
	require.NoError(t, s.conn.SetDeadline(time.Now().Add(4*time.Second)))
	s.handshake(t)
	return s
}

func testGateway(p *loopPlayer) *Service {
	rt := &router.RouteTable{RouteTable: routetable.NewMasterRouteTable(nil, "test", routetable.WithTTL(time.Hour))}
	g := admission.New()
	for _, check := range []admission.Check{admission.Registration, admission.Player, admission.Room, admission.Publication} {
		g.Report(check, true)
	}
	svc, err := NewGatewayServiceForDomain(slog.New(slog.DiscardHandler), &conf.Label{Encrypted: true}, rt, p, nil, g, 1, "blue", 1)
	if err != nil {
		panic(err)
	}
	return svc
}

func TestEncryptedDrainHeartbeat(t *testing.T) {
	t.Parallel()
	for _, transport := range []string{"tcp", "ws"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			p := new(loopPlayer)
			svc := testGateway(p)
			g := svc.routes.Admission
			s := dialGateway(t, transport, svc, false)
			login := &pkt.Packet{Mod: int32(mod.ModuleID_User), Seq: int32(seq.UserSeq_Login), RouteId: 17}
			s.send(t, login)
			r := s.read(t)
			require.Equal(t, login.Index, r.Index)
			var result msg.SCLogin
			require.NoError(t, proto.Unmarshal(r.Data, &result))
			require.Equal(t, msg.SCLogin_Succeeded, result.Code)
			id, err := xid.DecodeID(result.GetUser().GetBasic().GetId())
			require.NoError(t, err)
			require.Equal(t, int64(17), id)
			st, err := g.Drain(g.ID())
			require.NoError(t, err)
			require.Equal(t, 1, st.Connections)
			detail := roomPacket(seq.RoomSeq_RoomDetail)
			detail.Data = encode(t, &msg.CSRoomDetail{RoomId: 72})
			list := roomPacket(seq.RoomSeq_RoomList)
			list.RouteId = 0
			for _, tc := range []struct {
				q   *pkt.Packet
				oid int64
			}{{detail, 72}, {list, 1}, {login, 17}} {
				s.send(t, tc.q)
				checkDrainReply(t, tc.q, s.read(t), tc.oid)
				beat := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Heartbeat), RouteId: 17,
					Data: encode(t, &msg.CSHeartbeat{ClientTime: time.Now().Unix()})}
				s.send(t, beat)
				r = s.read(t)
				require.Equal(t, beat.Index, r.Index)
				require.Equal(t, beat.Mod, r.Mod)
				require.Equal(t, beat.Seq, r.Seq)
				require.Equal(t, int64(17), r.Obj)
				require.Equal(t, int64(17), r.RouteId)
				var reply msg.SCHeartbeat
				require.NoError(t, proto.Unmarshal(r.Data, &reply))
				require.Equal(t, msg.SCHeartbeat_Succeeded, reply.Code)
			}
			require.Equal(t, int32(1), p.opens.Load())
			require.Equal(t, int32(1), p.logins.Load())
			require.Equal(t, int32(3), p.beats.Load())
			require.NoError(t, s.conn.Close())
			require.Eventually(t, func() bool { return g.Status().State == "drained" }, 2*time.Second, time.Millisecond)
		})
	}
}

// Hold the reader after forwarding the first command so the worker cannot
// renew its socket deadline while the last reply is being written.
type writeFailure struct {
	*Service
	done                  chan struct{}
	inflight              int
	deadlineErr, writeErr error
}

func (f *writeFailure) Handle(ctx context.Context, ss xnet.Session, m xnet.TunnelManager, in xnet.Pack) error {
	if err := f.Service.Handle(ctx, ss, m, in); err != nil {
		return err
	}
	select {
	case <-f.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *writeFailure) CreateAppTunnel(ctx context.Context, ss xnet.Session, tp int32, oid int64, w xnet.Worker) (xnet.AppTunnel, error) {
	link, err := f.Service.CreateAppTunnel(ctx, ss, tp, oid, w)
	if err != nil {
		return nil, err
	}
	return &expireWrite{GuardedAppTunnel: link.(xnet.GuardedAppTunnel), conn: w.Conn(), failure: f}, nil
}

type expireWrite struct {
	xnet.GuardedAppTunnel
	conn    net.Conn
	failure *writeFailure
}

func (l *expireWrite) TunnelMsgToGuardedPack(ctx context.Context, m xnet.TunnelMessage) (xnet.Pack, xnet.WriteGuard, error) {
	p, guard, err := l.GuardedAppTunnel.TunnelMsgToGuardedPack(ctx, m)
	if err != nil {
		return nil, guard, err
	}
	before, after := guard.BeforeWrite, guard.AfterWrite
	f := l.failure
	guard.BeforeWrite = func() bool {
		if !before() {
			return false
		}
		g := f.routes.Admission
		st, err := g.Drain(g.ID())
		if err != nil {
			return false
		}
		f.inflight = st.Inflight
		f.deadlineErr = l.conn.SetWriteDeadline(time.Now().Add(-time.Second))
		return true
	}
	guard.AfterWrite = func(result error) {
		after(result)
		f.writeErr = result
		close(f.done)
	}
	return p, guard, nil
}

func TestDrainEncodeFailure(t *testing.T) {
	t.Parallel()
	for _, transport := range []string{"tcp", "ws"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			f := &writeFailure{Service: testGateway(new(loopPlayer)), done: make(chan struct{})}
			g := f.routes.Admission
			s := dialGateway(t, transport, f, transport == "ws")
			s.send(t, &pkt.Packet{Mod: int32(mod.ModuleID_User), Seq: int32(seq.UserSeq_Login), RouteId: 17})
			select {
			case <-f.done:
			case <-time.After(3 * time.Second):
				t.Fatal("no write completion")
			}
			require.NoError(t, f.deadlineErr)
			require.Equal(t, 1, f.inflight)
			if transport == "tcp" {
				require.ErrorIs(t, f.writeErr, os.ErrDeadlineExceeded)
				require.ErrorContains(t, f.writeErr, "flush writer failed")
			} else {
				// Gorilla hides temporary socket errors but preserves Timeout.
				var timeout net.Error
				require.ErrorAs(t, f.writeErr, &timeout)
				require.True(t, timeout.Timeout())
				require.ErrorContains(t, f.writeErr, "write tcp")
			}
			require.Error(t, g.Err())
			require.Equal(t, "failed", g.Status().State)
			require.Zero(t, g.Status().Inflight)
			_ = s.conn.Close()
			require.Eventually(t, func() bool { return g.Status().Connections == 0 }, 2*time.Second, time.Millisecond)
			require.Equal(t, "failed", g.Status().State)
			require.Zero(t, g.Status().Inflight)
		})
	}
}
