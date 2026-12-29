package base

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/compress"
	"github.com/go-pantheon/fabrica-util/errors"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/pool"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

var _ xnet.AppBaseTunnel = (*BaseTunnel)(nil)

type BaseTunnel struct {
	log *slog.Logger

	tunnelType tunnels.TunnelType
	session    xnet.Session
	oid        int64
}

func New(tp tunnels.TunnelType, oid int64, ss xnet.Session, logger *slog.Logger) *BaseTunnel {
	t := &BaseTunnel{
		log:        logger.With("module", fmt.Sprintf("gate/tunnel/%d", tp)),
		tunnelType: tp,
		session:    ss,
		oid:        oid,
	}

	return t
}

func (t *BaseTunnel) TunnelMsgToPack(ctx context.Context, msg xnet.TunnelMessage) (pack xnet.Pack, err error) {
	p := pool.GetPacket()
	defer pool.PutPacket(p)

	p.Mod = msg.GetMod()
	p.Seq = msg.GetSeq()
	p.Obj = msg.GetObj()
	p.RouteId = t.oid
	if t.tunnelType == tunnels.RoomTunnelType && p.Mod == int32(climod.ModuleID_Room) && p.Seq == int32(cliseq.RoomSeq_RoomList) {
		p.RouteId = 0
	}
	p.Index = msg.GetIndex()
	if frame, ok := msg.(Frame); ok && frame.GetEnvelope().GetCommandId() == "" {
		p.Index = 0
	}

	if smuxMsg, ok := msg.(xnet.SmuxParam); ok {
		p.ConnId = smuxMsg.GetConnId()
		p.FragId = smuxMsg.GetFragId()
		p.FragCount = smuxMsg.GetFragCount()
		p.FragIndex = smuxMsg.GetFragIndex()
	}

	if t.tunnelType == tunnels.GuildTunnelType {
		p.Data = msg.GetData()
		p.Compress = false
	} else {
		p.Data, p.Compress, err = compress.Compress(msg.GetData())
		if err != nil {
			return nil, errors.Wrapf(err, "compress data failed")
		}
	}

	pack, err = proto.Marshal(p)
	if err != nil {
		return nil, errors.Wrapf(err, "packet marshal failed")
	}

	return pack, nil
}

func (t *BaseTunnel) Type() int32 {
	return int32(t.tunnelType)
}

func (t *BaseTunnel) Log() *slog.Logger {
	return t.log
}

func (t *BaseTunnel) UID() int64 {
	return t.session.UID()
}

func (t *BaseTunnel) OID() int64 {
	return t.oid
}

func (t *BaseTunnel) Color() string {
	return t.session.Color()
}

func (t *BaseTunnel) Session() xnet.Session {
	return t.session
}
