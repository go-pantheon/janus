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
