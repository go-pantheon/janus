package probe

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOnlyCurrentConfirmedSuccessQualifies(t *testing.T) {
	t.Parallel()
	batch := []target{{boot: "a", result: failed}, {boot: "b", result: healthy}, {boot: "c", result: unknown}}
	for _, accepted := range []string{"", "a", "b", "c"} {
		require.Equal(t, accepted == "b", reportBatch(t.Context(), batch, func(v target, ev string) bool {
			require.Equal(t, "b", ev)
			return v.boot == accepted
		}))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, reportBatch(ctx, batch, func(target, string) bool { t.Error("late report"); return true }))
	require.False(t, reportBatch(t.Context(), batch[:1], func(target, string) bool { t.Error("negative without witness"); return true }))
}
