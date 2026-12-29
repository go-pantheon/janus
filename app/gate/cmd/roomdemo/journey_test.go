package main

import (
	"testing"

	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestJourneyArgs(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"--resume", "--room=72"} {
		require.ErrorContains(t, run([]string{"--player-journey", arg}), "不能与")
	}
	require.ErrorContains(t, run([]string{"--player-journey", "--addr", "192.0.2.1:1234", "--boot", "demo"}), "127.0.0.1")
	require.ErrorContains(t, run([]string{"--player-journey", "--addr", "127.0.0.1:1"}), "boot")
}

func TestJourneyReplyTarget(t *testing.T) {
	t.Parallel()
	q := &pkt.Packet{Mod: int32(mod.ModuleID_System), Seq: int32(seq.SystemSeq_Heartbeat), Index: 9}
	r := proto.CloneOf(q)
	require.Error(t, matchReply(q, r, 17))
	r.Obj = 17
	require.Error(t, matchReply(q, r, 17))
	r.RouteId = 17
	require.NoError(t, matchReply(q, r, 17))
	r.Obj = 82
	require.Error(t, matchReply(q, r, 17))
}

func TestJourneyTimeWindow(t *testing.T) {
	t.Parallel()
	const now int64 = 1700000000
	require.NoError(t, checkSeconds("Login", now, now, now+1))
	require.NoError(t, checkSeconds("Heartbeat", now+1, now, now+1))
	require.Error(t, checkSeconds("Heartbeat", now+1800, now, now+1))
	require.Error(t, checkSeconds("Show current time", now+30, now+1800, now+1801))
	require.NoError(t, checkSeconds("Show current time", now+1800, now+1800, now+1801))
}
