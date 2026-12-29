package main

import (
	"context"
	"crypto/ed25519"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/tcp/frame"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// The scripted peer checks only the public wire contract, independent of the gateway.
type demoPeer struct {
	conn  net.Conn
	codec xnet.Codec
	pub   [32]byte
	key   xnet.Cryptor
	index int32
}

func (p *demoPeer) read(t *testing.T) *pkt.Packet {
	t.Helper()
	data, release, err := p.codec.Decode()
	require.NoError(t, err)
	defer release()
	raw, err := p.key.Decrypt(data)
	require.NoError(t, err)
	q := new(pkt.Packet)
	require.NoError(t, proto.Unmarshal(raw, q))
	return q
}

func (p *demoPeer) expectReadError(t *testing.T, want error) {
	t.Helper()
	_, release, err := p.codec.Decode()
	if release != nil {
		release()
	}
	require.ErrorIs(t, err, want, "unexpected frame or connection state at index %d", p.index)
}

func (p *demoPeer) expectIdle(t *testing.T) {
	t.Helper()
	require.NoError(t, p.conn.SetReadDeadline(time.Now().Add(30*time.Millisecond)))
	p.expectReadError(t, os.ErrDeadlineExceeded)
	require.NoError(t, p.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
}

func (p *demoPeer) reply(t *testing.T, q *pkt.Packet, body proto.Message) {
	t.Helper()
	data, err := proto.Marshal(body)
	require.NoError(t, err)
	raw, err := proto.Marshal(&pkt.Packet{
		Mod: q.Mod, Seq: q.Seq, Index: q.Index, Obj: q.RouteId, RouteId: q.RouteId, Data: data,
	})
	require.NoError(t, err)
	wire, err := p.key.Encrypt(raw)
	require.NoError(t, err)
	require.NoError(t, p.codec.Encode(wire))
}

func (p *demoPeer) request(t *testing.T, id int64, op seq.RoomSeq, body proto.Message) *pkt.Packet {
	t.Helper()
	q := p.read(t)
	data, err := proto.Marshal(body)
	require.NoError(t, err)
	want := &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(op), Index: p.index, RouteId: id, Data: data}
	require.True(t, proto.Equal(want, q), "want %v, got %v", want, q)
	p.index++
	return q
}

func acceptDemoPeer(t *testing.T, l net.Listener, ticket string, client ed25519.PublicKey, server ed25519.PrivateKey, start int32) *demoPeer {
	t.Helper()
	conn, err := l.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	p := &demoPeer{conn: conn, codec: frame.New(conn), key: xnet.NewUnCryptor(), index: start}
	q := p.read(t)
	require.Equal(t, int32(mod.ModuleID_System), q.Mod)
	require.Equal(t, int32(seq.SystemSeq_Handshake), q.Seq)
	require.Zero(t, q.RouteId)
	require.Zero(t, q.Obj)
	var hello msg.CSHandshake
	require.NoError(t, proto.Unmarshal(q.Data, &hello))
	require.Equal(t, ticket, hello.Token)
	require.True(t, ed25519.Verify(client, hello.Pub, hello.Sign))
	p.pub, err = ecdh.ParseKey(hello.Pub)
	require.NoError(t, err)
	if server == nil {
		require.NoError(t, conn.(*net.TCPConn).CloseWrite())
		return p
	}
	info, err := xnet.NewECDHInfoWithGenSelfPair(p.pub)
	require.NoError(t, err)
	key := info.SelfPublicKey()
	p.reply(t, q, &msg.SCHandshake{Pub: key, Sign: ed25519.Sign(server, key), Timestamp: time.Now().Unix(), StartIndex: start})
	p.key, err = xnet.NewCryptor(info.SharedKey())
	require.NoError(t, err)
	return p
}

func testDemoPlay(t *testing.T, id int64, resume bool, fault string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, l.Close()) })
	require.NoError(t, l.(*net.TCPListener).SetDeadline(time.Now().Add(5*time.Second)))
	client, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	pub, server, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	done := make(chan error, 1)
	c := &credentials{tickets: [2]string{"first", "second"}, clientKey: priv, serverKey: pub}
	go func() { done <- play(ctx, l.Addr().String(), id, c, resume) }()

	if fault == "signature" {
		acceptDemoPeer(t, l, "first", client, priv, 9)
		require.ErrorContains(t, <-done, "签名")
		return
	}
	owner := acceptDemoPeer(t, l, "first", client, server, 9)
	guest := acceptDemoPeer(t, l, "second", client, server, 23)
	require.NotEqual(t, owner.key.Key(), guest.key.Key())
	peers := make([]*demoPeer, 0, 3)
	peers = append(peers, owner, guest)
	finish := func(reason string) {
		t.Helper()
		if reason == "" {
			require.NoError(t, <-done)
		} else {
			require.ErrorContains(t, <-done, reason)
		}
		require.NoError(t, ctx.Err())
		for _, p := range peers {
			p.expectReadError(t, io.EOF)
		}
		// A retry on another TCP connection must not escape the per-peer checks.
		require.NoError(t, l.(*net.TCPListener).SetDeadline(time.Now().Add(30*time.Millisecond)))
		extra, err := l.Accept()
		if extra != nil {
			require.NoError(t, extra.Close())
		}
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	}
	if resume {
		finish(resumeReplies(t, id, owner, guest, fault))
		return
	}

	create := owner.request(t, id, seq.RoomSeq_CreateRoom, &msg.CSCreateRoom{RoomType: 4})
	if fault == "lost" || fault == "cancel" {
		if fault == "cancel" {
			cancel()
		} else {
			require.NoError(t, owner.conn.(*net.TCPConn).CloseWrite())
		}
		require.ErrorContains(t, <-done, "未确认")
		owner.expectReadError(t, io.EOF)
		guest.expectReadError(t, io.EOF)
		return
	}
	owner.reply(t, create, &msg.SCCreateRoom{Code: msg.SCCreateRoom_Succeeded, Room: demoSnapshot(id, 17)})
	apply := guest.request(t, id, seq.RoomSeq_RequestToJoinRoom, &msg.CSRequestToJoinRoom{})
	guest.reply(t, apply, &msg.SCRequestToJoinRoom{Code: msg.SCRequestToJoinRoom_Succeeded})
	detail := func(p *demoPeer, r *msg.RoomProto) {
		t.Helper()
		q := p.request(t, id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{})
		p.reply(t, q, &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: r})
	}
	detail(guest, demoSnapshot(id))
	approval := &msg.CSApproveRequestToJoinRoom{UserId: 82}
	self := guest.request(t, id, seq.RoomSeq_ApproveRequestToJoinRoom, approval)
	if fault == "refusal" {
		guest.reply(t, self, &msg.SCApproveRequestToJoinRoom{Code: msg.SCApproveRequestToJoinRoom_ErrNotInRoom})
		require.ErrorContains(t, <-done, "ErrNotInRoom")
		return
	}
	guest.reply(t, self, &msg.SCApproveRequestToJoinRoom{Code: msg.SCApproveRequestToJoinRoom_ErrUnauthorized})
	pending := demoSnapshot(id, 17)
	pending.Requests = []int64{82}
	detail(owner, pending)
	owner.expectIdle(t)

	var handshakeErr string
	switch fault {
	case "reconnect-signature":
		server, handshakeErr = priv, "签名"
	case "reconnect-disconnect":
		server, handshakeErr = nil, "EOF"
	}
	next := acceptDemoPeer(t, l, "first", client, server, 41)
	require.NotEqual(t, owner.pub, next.pub)
	peers = append(peers, next)
	if handshakeErr != "" {
		finish(handshakeErr)
		return
	}
	require.NotEqual(t, owner.key.Key(), next.key.Key())
	require.NotEqual(t, guest.key.Key(), next.key.Key())
	q := next.request(t, id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{})
	// Withhold the new view. Closing or writing on the original connection is premature.
	owner.expectIdle(t)
	switch fault {
	case "pending":
		pending.Requests = []int64{81}
		next.reply(t, q, &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: pending})
		finish("视图不符")
		return
	case "skip-detail":
		q.Seq = int32(seq.RoomSeq_ApproveRequestToJoinRoom)
		next.reply(t, q, &msg.SCApproveRequestToJoinRoom{Code: msg.SCApproveRequestToJoinRoom_Succeeded})
		finish("回包不匹配")
		return
	}
	next.reply(t, q, &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: pending})
	owner.expectReadError(t, io.EOF)
	approve := next.request(t, id, seq.RoomSeq_ApproveRequestToJoinRoom, approval)
	if fault == "approval-lost" {
		require.NoError(t, next.conn.(*net.TCPConn).CloseWrite())
		finish("未确认")
		return
	}
	next.reply(t, approve, &msg.SCApproveRequestToJoinRoom{Code: msg.SCApproveRequestToJoinRoom_Succeeded})
	if fault == "owner-final" {
		detail(next, pending)
		finish("视图不符")
		return
	}
	detail(next, demoSnapshot(id, 17, 82))
	if fault == "guest-final" {
		detail(guest, demoSnapshot(id, 17))
		finish("视图不符")
		return
	}
	detail(guest, demoSnapshot(id, 17, 82))
	finish("")
}

func TestDemoEncryptedTCP(t *testing.T) {
	t.Parallel()
	for _, id := range []int64{1, 72, math.MaxInt64} {
		t.Run(strconv.FormatInt(id, 10), func(t *testing.T) {
			t.Parallel()
			testDemoPlay(t, id, false, "")
		})
	}
	for _, fault := range []string{
		"signature", "lost", "cancel", "refusal",
		"reconnect-signature", "reconnect-disconnect", "pending", "skip-detail",
		"approval-lost", "owner-final", "guest-final",
	} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			testDemoPlay(t, 72, false, fault)
		})
	}
}

func resumeReplies(t *testing.T, id int64, owner, guest *demoPeer, fault string) string {
	t.Helper()
	q := owner.request(t, id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{})
	if fault == "missing" {
		owner.reply(t, q, &msg.SCRoomDetail{Code: msg.SCRoomDetail_ErrRoomNotFound})
		return "ErrRoomNotFound"
	}
	view := demoSnapshot(id, 17, 82)
	reply := &msg.SCRoomDetail{Code: msg.SCRoomDetail_Succeeded, Room: view}
	if fault == "wrong-room" {
		view.Basic.Id++
		owner.reply(t, q, reply)
		return "房间信息不符"
	}
	owner.reply(t, q, reply)
	q = guest.request(t, id, seq.RoomSeq_RoomDetail, &msg.CSRoomDetail{})
	switch fault {
	case "lost":
		require.NoError(t, guest.conn.(*net.TCPConn).CloseWrite())
		return "未确认"
	case "member":
		delete(view.Members, 82)
	case "pending":
		view.Requests = []int64{82}
	}
	guest.reply(t, q, reply)
	if fault != "" {
		return "视图不符"
	}
	return ""
}

func TestResumeEncryptedTCP(t *testing.T) {
	t.Parallel()
	t.Run("success", func(t *testing.T) {
		t.Parallel()
		testDemoPlay(t, 73, true, "")
	})
	for _, fault := range []string{"missing", "wrong-room", "member", "pending", "lost"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			testDemoPlay(t, 73, true, fault)
		})
	}
}
