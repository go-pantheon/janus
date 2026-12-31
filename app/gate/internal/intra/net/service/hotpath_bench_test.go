package service

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	"google.golang.org/protobuf/proto"
)

func TestPrincipalLocksConcurrentHotPath(t *testing.T) {
	t.Parallel()

	var locks principalLocks
	const goroutines = 16
	const iters = 64

	var active atomic.Int32
	var maxActive atomic.Int32
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			key := principalKey{color: "blue", uid: 1}
			if id%2 == 1 {
				key.uid = int64(2 + (id % 4))
			}
			for i := 0; i < iters; i++ {
				release, err := locks.acquire(t.Context(), key)
				if err != nil {
					t.Errorf("acquire failed: %v", err)
					return
				}
				if key.uid == 1 {
					cur := active.Add(1)
					for {
						prev := maxActive.Load()
						if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
							break
						}
					}
					active.Add(-1)
				}
				release()
			}
		}(g)
	}
	wg.Wait()

	if maxActive.Load() != 1 {
		t.Fatalf("expected strict mutual exclusion on shared key, got maxActive=%d", maxActive.Load())
	}

	// Verify canceled context never leaks a slot reference.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := locks.acquire(ctx, principalKey{color: "blue", uid: 99}); err == nil {
		t.Fatal("expected canceled context error")
	}

	locks.mu.Lock()
	remaining := len(locks.slots)
	locks.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected zero leaked principalLock slots, got %d", remaining)
	}
}

func BenchmarkPrincipalLocksDisjoint(b *testing.B) {
	var locks principalLocks
	var seqID atomic.Int64
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		uid := seqID.Add(1)
		key := principalKey{color: "blue", uid: uid}
		for pb.Next() {
			release, err := locks.acquire(ctx, key)
			if err != nil {
				b.Fatal(err)
			}
			release()
		}
	})
}

func BenchmarkPrincipalLocksContended(b *testing.B) {
	var locks principalLocks
	ctx := context.Background()
	key := principalKey{color: "blue", uid: 1}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			release, err := locks.acquire(ctx, key)
			if err != nil {
				b.Fatal(err)
			}
			release()
		}
	})
}

type benchTunnel struct {
	xnet.Tunnel
}

func (benchTunnel) PacketToTunnelMsg(p xnet.PacketMessage) xnet.TunnelMessage { return p }
func (benchTunnel) Forward(context.Context, xnet.TunnelMessage) error         { return nil }

type benchManager struct {
	xnet.TunnelManager
	t xnet.Tunnel
}

func (m benchManager) Tunnel(_ context.Context, _ int32, _ int64) (xnet.Tunnel, error) {
	return m.t, nil
}

func BenchmarkServiceHandleHeartbeat(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	svc := sessionService(new(sessionClient))
	ss := svc.routes.Authenticated(ctx, xnet.NewSession(1001, "blue", 1, xnet.WithSID(5)))
	if err := svc.routes.Connect(ss); err != nil {
		b.Fatal(err)
	}
	th := benchManager{t: benchTunnel{}}
	raw, err := proto.Marshal(&pkt.Packet{Seq: int32(seq.SystemSeq_Heartbeat), ConnId: 1})
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := svc.Handle(ctx, ss, th, raw); err != nil {
				b.Fatal(fmt.Errorf("heartbeat handle failed: %w", err))
			}
		}
	})
}
