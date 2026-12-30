package probe

import (
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/stretchr/testify/require"
)

func TestPeersSIDParsingAndScopedReadiness(t *testing.T) {
	t.Parallel()

	entry := func(boot, addr string, sid string, hasSID bool) *registry.ServiceInstance {
		md := map[string]string{
			"pantheon.boot":    boot,
			profile.ProfileKey: "DEV",
			profile.ColorKey:   "blue",
		}
		if hasSID {
			md[sidKey] = sid
		}
		return &registry.ServiceInstance{
			Name:      player,
			Endpoints: []string{"grpc://" + addr},
			Metadata:  md,
		}
	}

	candidates := []*registry.ServiceInstance{
		entry("s1", "127.0.0.1:10001", "1", true),
		entry("legacy", "127.0.0.1:10002", "", false),
		entry("s7", "127.0.0.1:10007", "7", true),
		entry("bad-empty", "127.0.0.1:10010", "", true),
		entry("bad-zero", "127.0.0.1:10011", "0", true),
		entry("bad-pad", "127.0.0.1:10012", "01", true),
		entry("bad-neg", "127.0.0.1:10013", "-1", true),
		entry("bad-text", "127.0.0.1:10014", "abc", true),
	}

	got := peersWithSID(candidates, "DEV", "blue", player)
	require.Len(t, got, 3)
	require.Equal(t, int64(1), got["s1"].sid)
	require.Equal(t, int64(1), got["legacy"].sid)
	require.Equal(t, int64(7), got["s7"].sid)

	// Cross-SID target boot eligibility must not mark own-SID admission ready when own SID is down.
	g := admission.New()
	g.Report(admission.Registration, true)
	g.Report(admission.Publication, true)
	g.Report(admission.Room, true)
	k := scopeKey{g, player}
	defer k.publish(admission.Player, nil)

	until := time.Now().Add(admission.Freshness)
	k.publishScoped(admission.Player, map[string]time.Time{"s7": until}, map[string]bool{"s1": true})
	require.True(t, Eligible(g, player, "s7"))
	require.False(t, Eligible(g, player, "s1"))
	require.False(t, g.Ready(), "healthy cross-SID boot alone must not open local admission")

	k.publishScoped(admission.Player, map[string]time.Time{"s1": until, "s7": until}, map[string]bool{"s1": true})
	require.True(t, Eligible(g, player, "s1"))
	require.True(t, Eligible(g, player, "s7"))
	require.True(t, g.Ready())
}

func TestLoopbackGateWithMultipleBoots(t *testing.T) {
	t.Parallel()

	g, withdraw := NewLoopbackGateWithBoots([]string{"p1", "p7"}, []string{"r1"}, time.Now().Add(5*time.Second))
	require.True(t, g.Ready())
	require.True(t, Eligible(g, player, "p1"))
	require.True(t, Eligible(g, player, "p7"))
	require.False(t, Eligible(g, player, "p9"))
	require.True(t, Eligible(g, room, "r1"))

	withdraw()
	require.False(t, g.Ready())
	require.False(t, Eligible(g, player, "p1"))
	require.False(t, Eligible(g, player, "p7"))
}

func TestReportBatchGroupsWitnessBySID(t *testing.T) {
	t.Parallel()

	t.Run("sid1 all failed while sid7 healthy emits zero sid1 failure votes and certifies sid7", func(t *testing.T) {
		t.Parallel()

		until := time.Now().Add(admission.Freshness)
		batch := []target{
			{boot: "p1-a", sid: 1, result: failed},
			{boot: "p1-b", sid: 1, result: failed},
			{boot: "p7-a", sid: 7, result: healthy, until: until},
		}

		type vote struct {
			boot     string
			sid      int64
			evidence string
		}
		var votes []vote
		boots := reportBatch(t.Context(), batch, func(v target, ev string) bool {
			votes = append(votes, vote{boot: v.boot, sid: v.sid, evidence: ev})
			return true
		})

		require.Equal(t, []vote{{boot: "p7-a", sid: 7, evidence: "p7-a"}}, votes)
		require.Equal(t, map[string]time.Time{"p7-a": until}, boots)

		// Preserve cross-SID probing eligibility while keeping SID 1 local admission closed.
		g := admission.New()
		g.Report(admission.Registration, true)
		g.Report(admission.Publication, true)
		g.Report(admission.Room, true)
		k := scopeKey{g, player}
		defer k.publish(admission.Player, nil)

		k.publishScoped(admission.Player, boots, map[string]bool{"p1-a": true, "p1-b": true})
		require.True(t, Eligible(g, player, "p7-a"))
		require.False(t, Eligible(g, player, "p1-a"))
		require.False(t, g.Ready())
	})

	t.Run("closed node witnesses only its own SID and never witnesses another SID", func(t *testing.T) {
		t.Parallel()

		batch := []target{
			{boot: "p1-closed", sid: 1, result: healthy},
			{boot: "p1-down", sid: 1, result: failed},
			{boot: "p7-down", sid: 7, result: failed},
		}

		reported := make(map[string]string)
		boots := reportBatch(t.Context(), batch, func(v target, ev string) bool {
			reported[v.boot] = ev
			return true
		})

		require.Equal(t, map[string]string{
			"p1-closed": "p1-closed",
			"p1-down":   "p1-closed",
		}, reported)
		require.Empty(t, boots)
	})

	t.Run("multiple healthy SIDs isolate witnesses per SID", func(t *testing.T) {
		t.Parallel()

		until := time.Now().Add(admission.Freshness)
		batch := []target{
			{boot: "p1-ok", sid: 1, result: healthy, until: until},
			{boot: "p1-fail", sid: 1, result: failed},
			{boot: "p7-ok", sid: 7, result: healthy, until: until},
			{boot: "p7-fail", sid: 7, result: failed},
			{boot: "p9-unknown", sid: 9, result: unknown},
		}

		reported := make(map[string]string)
		boots := reportBatch(t.Context(), batch, func(v target, ev string) bool {
			reported[v.boot] = ev
			return true
		})

		require.Equal(t, map[string]string{
			"p1-ok":   "p1-ok",
			"p1-fail": "p1-ok",
			"p7-ok":   "p7-ok",
			"p7-fail": "p7-ok",
		}, reported)
		require.Equal(t, map[string]time.Time{"p1-ok": until, "p7-ok": until}, boots)
	})

	t.Run("unscoped or invalid SID never borrows positive SID witness", func(t *testing.T) {
		t.Parallel()

		until := time.Now().Add(admission.Freshness)
		batch := []target{
			{boot: "p1-ok", sid: 1, result: healthy, until: until},
			{boot: "p0-fail", sid: 0, result: failed},
			{boot: "pneg-ok", sid: -1, result: healthy, until: until},
			{boot: "pneg-fail", sid: -1, result: failed},
		}

		reported := make(map[string]string)
		boots := reportBatch(t.Context(), batch, func(v target, ev string) bool {
			reported[v.boot] = ev
			return true
		})

		require.Equal(t, map[string]string{"p1-ok": "p1-ok"}, reported)
		require.Equal(t, map[string]time.Time{"p1-ok": until}, boots)
	})
}
