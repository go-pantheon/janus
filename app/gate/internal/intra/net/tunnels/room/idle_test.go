package room

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	intra "github.com/go-pantheon/janus/gen/api/server/room/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// All IDs in this workload are distinct. Model Roma's capacity and its
// additional 30-second delay between the last unbind and unloading a room.
type capacityClient struct {
	active, streams atomic.Int64
}

func (c *capacityClient) Tunnel(ctx context.Context, _ ...grpc.CallOption) (intra.TunnelService_TunnelClient, error) {
	if c.active.Add(1) > 4096 {
		c.active.Add(-1)
		return nil, status.Error(codes.ResourceExhausted, "room capacity reached")
	}
	c.streams.Add(1)
	context.AfterFunc(ctx, func() {
		c.streams.Add(-1)
		time.AfterFunc(30*time.Second, func() { c.active.Add(-1) })
	})
	return &replyStream{epoch: 1}, nil
}

func roundTrip(t testing.TB, l *Tunnel, id int64) xnet.WriteGuard {
	t.Helper()
	p := roomPacket(seq.RoomSeq_RoomDetail)
	p.Obj = id
	in := l.PacketToTunnelMsg(p)
	if rejected, ok := in.(*base.Rejected); ok {
		t.Fatalf("room %d: %v", id, rejected.Err)
	}
	require.NoError(t, l.CSHandle(in))
	out, err := l.SCHandle()
	require.NoError(t, err)
	_, guard, err := l.TunnelMsgToGuardedPack(t.Context(), out)
	require.NoError(t, err)
	return guard
}

func TestOnlineSessionReleasesVisitedRooms(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := new(capacityClient)
		routes := new(base.Routes)
		ss := xnet.NewSession(17, "blue", 0)
		var peak int64
		for id := int64(1); id <= 8192; id++ {
			l, err := NewTunnel(t.Context(), id, client, ss, slog.Default(), routes)
			require.NoError(t, err)
			guard := roundTrip(t, l, id)
			require.True(t, guard.BeforeWrite())
			guard.AfterWrite(nil)
			peak = max(peak, client.active.Load())
			if id%64 == 0 {
				time.Sleep(time.Second)
				synctest.Wait()
			}
		}
		t.Logf("8192 rooms, 64/s, peak activations %d", peak)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Zero(t, client.streams.Load())
		require.Zero(t, client.active.Load())
		require.NoError(t, t.Context().Err())
	})
}

func TestRoomIdleRebindAfterWriterDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		l := openRoom(t, t.Context(), new(base.Routes), 17, 1)
		require.False(t, l.Idle())
		first := roundTrip(t, l, 1)
		require.True(t, first.BeforeWrite())
		first.AfterWrite(nil)
		time.Sleep(10 * time.Second)
		second := roundTrip(t, l, 1)
		require.Equal(t, first.Retired, second.Retired)
		time.Sleep(time.Minute)
		require.False(t, l.Idle())
		require.True(t, second.BeforeWrite())
		second.AfterWrite(nil)
		time.Sleep(10 * time.Second)
		third := roundTrip(t, l, 1)
		require.Equal(t, first.Retired, third.Retired)
		require.True(t, third.BeforeWrite())
		third.AfterWrite(nil)
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case <-first.Retired:
		default:
			t.Fatal("idle room still bound")
		}
		require.True(t, l.Idle())
		next := roundTrip(t, l, 1)
		require.False(t, l.Idle())
		require.NotEqual(t, first.Retired, next.Retired)
		require.True(t, next.BeforeWrite())
		next.AfterWrite(nil)
	})
}

func BenchmarkWarmRoomReply(b *testing.B) {
	l := openRoom(b, b.Context(), new(base.Routes), 17, 1)
	defer func() { require.NoError(b, l.OnStop(b.Context(), nil)) }()
	p := roomPacket(seq.RoomSeq_RoomDetail)
	first := roundTrip(b, l, 1)
	require.True(b, first.BeforeWrite())
	first.AfterWrite(nil)
	b.ReportAllocs()
	for b.Loop() {
		if err := l.CSHandle(l.PacketToTunnelMsg(p)); err != nil {
			b.Fatal(err)
		}
		out, err := l.SCHandle()
		if err != nil {
			b.Fatal(err)
		}
		_, guard, err := l.TunnelMsgToGuardedPack(b.Context(), out)
		if err != nil || guard.Retired != first.Retired || !guard.BeforeWrite() {
			b.Fatalf("warm reply lost or rebound: %v", err)
		}
		guard.AfterWrite(nil)
	}
}

func TestFailedRoomStreamCanBeEvicted(t *testing.T) {
	t.Parallel()
	link := openRoom(t, t.Context(), new(base.Routes), 17, 1)
	guard := roundTrip(t, link, 1)
	require.True(t, guard.BeforeWrite())
	guard.AfterWrite(nil)
	require.False(t, link.Idle())
	require.NoError(t, link.OnStop(t.Context(), context.Canceled))
	require.True(t, link.Idle())
}
