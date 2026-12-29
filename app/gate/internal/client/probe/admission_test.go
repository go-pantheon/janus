package probe

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/stretchr/testify/require"
)

func TestOnlyCurrentConfirmedSuccessQualifies(t *testing.T) {
	t.Parallel()
	until := time.Now().Add(admission.Freshness)
	batch := []target{{boot: "a", result: failed}, {boot: "b", result: healthy, until: until}, {boot: "c", result: unknown}}
	for _, accepted := range []string{"", "a", "b", "c"} {
		got := reportBatch(t.Context(), batch, func(v target, ev string) bool {
			require.Equal(t, "b", ev)
			return v.boot == accepted
		})
		if accepted == "b" {
			require.Equal(t, map[string]time.Time{"b": until}, got)
		} else {
			require.Empty(t, got)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	require.Empty(t, reportBatch(ctx, batch[1:2], func(target, string) bool {
		cancel()
		return true
	}))
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Empty(t, reportBatch(ctx, batch, func(target, string) bool { t.Error("late report"); return true }))
	require.Empty(t, reportBatch(t.Context(), batch[:1], func(target, string) bool { t.Error("negative without witness"); return true }))
}

func TestBootEligibility(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		g := admission.New()
		g.Report(admission.Publication, true)
		g.Report(admission.Registration, true)
		g.Report(admission.Player, true)
		k := scopeKey{g, room}
		defer k.publish(admission.Room, nil)
		now := time.Now()
		batch := []target{
			{boot: "closed-boot", result: healthy},
			{boot: "down", result: failed},
			{boot: "a", result: healthy, until: now.Add(2 * time.Second)},
			{boot: "b", result: healthy, until: now.Add(3 * time.Second)},
		}
		accept := func(v target, ev string) bool {
			if v.result == failed {
				require.Equal(t, "closed-boot", ev)
			} else {
				require.Equal(t, v.boot, ev)
			}
			return true
		}
		require.False(t, Eligible(g, room, "a"))
		k.publish(admission.Room, reportBatch(t.Context(), batch, accept))
		require.True(t, g.Ready())
		require.False(t, Eligible(g, room, "down"))
		require.False(t, Eligible(g, room, "closed-boot"))
		require.False(t, Eligible(g, player, "a"))
		require.False(t, Eligible(admission.New(), room, "a"))
		require.True(t, Eligible(g, room, "a"))
		time.Sleep(2 * time.Second)
		require.False(t, Eligible(g, room, "a"))
		require.True(t, Eligible(g, room, "b"))
		k.publish(admission.Room, reportBatch(t.Context(), batch, func(v target, _ string) bool {
			return v.boot != "b"
		}))
		require.False(t, Eligible(g, room, "b"))
		require.False(t, g.Ready())
		k.publish(admission.Room, reportBatch(t.Context(), batch[:2], accept))
		require.False(t, Eligible(g, room, "b"))
		require.False(t, g.Ready())
		k.publish(admission.Room, reportBatch(t.Context(), batch, accept))
		require.True(t, g.Ready())
		time.Sleep(time.Second - time.Nanosecond)
		require.True(t, Eligible(g, room, "b"))
		time.Sleep(time.Nanosecond)
		require.False(t, Eligible(g, room, "b"))
		require.Empty(t, reportBatch(t.Context(), batch, accept))
	})
}

func TestPublishedDeadline(t *testing.T) {
	t.Parallel()
	for _, multiple := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			g := admission.New()
			k := scopeKey{g, room}
			defer k.publish(admission.Room, nil)
			now := time.Now()
			boots := map[string]time.Time{"last": now.Add(admission.Freshness), "expired": now}
			if multiple {
				boots["first"] = now.Add(2 * time.Second)
			}
			time.Sleep(400 * time.Millisecond)
			g.Report(admission.Player, true)
			g.Report(admission.Publication, true)
			g.Report(admission.Registration, true)
			k.publish(admission.Room, boots)
			time.Sleep(1600 * time.Millisecond)
			require.False(t, Eligible(g, room, "first"))
			require.True(t, g.Ready())
			time.Sleep(time.Second - time.Nanosecond)
			require.True(t, g.Ready())
			time.Sleep(time.Nanosecond)
			require.False(t, Eligible(g, room, "last"))
			require.False(t, g.Ready())
			require.False(t, g.Connection(t.Context()))
			require.ErrorIs(t, g.Commit(func() error { return nil }), admission.ErrClosed)
			k.publish(admission.Room, map[string]time.Time{"late": time.Now()})
			require.False(t, g.Ready())
			_, ok := grants.Load(k)
			require.False(t, ok)
		})
	}
}
