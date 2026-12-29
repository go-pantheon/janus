package probe

import (
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/stretchr/testify/require"
)

func TestLoopbackGateIsolation(t *testing.T) {
	t.Parallel()
	empty, release := NewLoopbackGate("", "", time.Now().Add(time.Second))
	require.False(t, empty.Ready())
	release()
	long, stop := NewLoopbackGate("p", "r", time.Now().Add(time.Hour))
	require.False(t, long.Ready())
	require.False(t, Eligible(long, room, "r"))
	stop()
	until := time.Now().Add(20 * time.Second)
	gate, withdraw := NewLoopbackGate("", "room-1", until)
	other, closeOther := NewLoopbackGate("player-1", "room-2", until)
	defer closeOther()
	require.True(t, gate.Ready())
	require.True(t, Eligible(gate, room, "room-1"))
	require.False(t, Eligible(gate, player, ""))
	require.False(t, Eligible(other, room, "room-1"))
	require.False(t, Eligible(gate, room, "room-2"))
	gate.Report(admission.Registration, false)
	require.False(t, gate.Ready())
	require.True(t, Eligible(gate, room, "room-1"))
	gate.ReportUntil(admission.Registration, until, nil)
	require.True(t, gate.Ready())
	_, err := gate.Drain(gate.ID())
	require.NoError(t, err)
	gate.ReportUntil(admission.Registration, until, nil)
	require.False(t, gate.Ready())
	withdraw()
	withdraw()
	require.False(t, Eligible(gate, room, "room-1"))
	require.True(t, other.Ready())
	require.True(t, Eligible(other, player, "player-1"))
	expired, cleanup := NewLoopbackGate("p", "r", time.Now().Add(-time.Second))
	defer cleanup()
	require.False(t, expired.Ready())
	require.False(t, Eligible(expired, room, "r"))
}
