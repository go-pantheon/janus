package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/go-pantheon/fabrica-net/tcp/frame"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/compress"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/fabrica-util/security/ecdh"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

type roomClient struct {
	uid, roomID     int64
	codec           xnet.Codec
	cipher          xnet.Cryptor
	index           int32
	playerPushLimit int
}

func dialRoomClient(ctx context.Context, addr string, uid, roomID int64, ticket string, clientKey ed25519.PrivateKey, serverKey ed25519.PublicKey) (*roomClient, func(), error) {
	endpoint, err := netip.ParseAddrPort(addr)
	if err != nil || endpoint.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || endpoint.Port() == 0 {
		return nil, nil, errors.New("网关必须使用 127.0.0.1 回环地址和非零端口")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, nil, err
	}
	closeConn := func() { _ = conn.Close() }
	stop := context.AfterFunc(ctx, closeConn)
	cleanup := func() {
		if stop() {
			closeConn()
		}
	}
	c := &roomClient{uid: uid, roomID: roomID, codec: frame.New(conn), cipher: xnet.NewUnCryptor()}
	if err := c.handshake(ctx, ticket, clientKey, serverKey); err != nil {
		cleanup()
		return nil, nil, err
	}
	return c, cleanup, nil
}

func (c *roomClient) handshake(ctx context.Context, ticket string, clientKey ed25519.PrivateKey, serverKey ed25519.PublicKey) error {
	private, public, err := ecdh.GenKeyPair()
	if err != nil {
		return err
	}
	sig, err := certificate.Sign(clientKey, public[:])
	if err != nil {
		return err
	}
	q := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Handshake)}
	hello := &msg.CSHandshake{Token: ticket, Pub: public[:], Sign: sig.Sign, Timestamp: time.Now().Unix()}
	var reply msg.SCHandshake
	if err := c.exchange(ctx, q, 0, hello, &reply); err != nil {
		return err
	}
	if !certificate.Verify(serverKey, reply.Pub, reply.Sign) {
		return errors.New("网关握手签名校验失败")
	}
	now := time.Now().Unix()
	if reply.StartIndex <= 0 || reply.Timestamp < now-5 || reply.Timestamp > now+5 {
		return errors.New("网关握手序号或时间无效")
	}
	peer, err := ecdh.ParseKey(reply.Pub)
	if err != nil {
		return err
	}
	info, err := xnet.NewECDHInfo(private, peer)
	if err != nil {
		return err
	}
	c.index = reply.StartIndex
	c.cipher, err = xnet.NewCryptor(info.SharedKey())
	return err
}

func (c *roomClient) call(ctx context.Context, op seq.RoomSeq, in, out proto.Message) error {
	q := &pkt.Packet{Mod: int32(mod.ModuleID_Room), Seq: int32(op), Index: c.index, RouteId: c.roomID}
	if err := c.exchangeWithPush(ctx, q, c.roomID, in, out, c.playerPushLimit); err != nil {
		return fmt.Errorf("用户 %d 房间 %d %s 序号 %d 未确认，停止且不重试：%w", c.uid, c.roomID, op, q.Index, err)
	}
	c.index++
	return nil
}

func (c *roomClient) exchange(ctx context.Context, q *pkt.Packet, target int64, in, out proto.Message) error {
	return c.exchangeWithPush(ctx, q, target, in, out, 0)
}

func (c *roomClient) exchangeWithPush(ctx context.Context, q *pkt.Packet, target int64, in, out proto.Message, remaining int) error {
	if err := c.sendPacket(ctx, q, in); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var reply pkt.Packet
		if err := c.readPacket(&reply); err != nil {
			return err
		}
		if remaining > 0 && reply.Index == 0 {
			if err := checkPlayerPush(&reply, c.uid); err != nil {
				return err
			}
			remaining--
			continue
		}
		if err := matchReply(q, &reply, target); err != nil {
			return err
		}
		return decodeBody(&reply, out)
	}
}

func (c *roomClient) sendPacket(ctx context.Context, q *pkt.Packet, in proto.Message) error {
	var err error
	q.Data, err = proto.Marshal(in)
	if err != nil {
		return err
	}
	raw, err := proto.Marshal(q)
	if err != nil {
		return err
	}
	wire, err := c.cipher.Encrypt(raw)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.codec.Encode(wire)
}

func (c *roomClient) readPacket(reply *pkt.Packet) error {
	data, release, err := c.codec.Decode()
	if err != nil {
		return err
	}
	defer release()
	raw, err := c.cipher.Decrypt(data)
	if err != nil {
		return err
	}
	return proto.Unmarshal(raw, reply)
}

func decodeBody(reply *pkt.Packet, out proto.Message) error {
	if reply.Compress {
		var err error
		reply.Data, err = compress.Decompress(reply.Data)
		if err != nil {
			return err
		}
	}
	return proto.Unmarshal(reply.Data, out)
}

func matchReply(q, r *pkt.Packet, target int64) error {
	if r.Mod != q.Mod || r.Seq != q.Seq || r.Index != q.Index || r.ConnId != q.ConnId ||
		r.RouteId != target || r.Obj != target || r.FragId != 0 || r.FragCount != 0 || r.FragIndex != 0 {
		return fmt.Errorf("回包不匹配，mod=%d seq=%d index=%d conn=%d route_id=%d obj=%d frag=%d/%d/%d",
			r.Mod, r.Seq, r.Index, r.ConnId, r.RouteId, r.Obj, r.FragId, r.FragIndex, r.FragCount)
	}
	return nil
}
