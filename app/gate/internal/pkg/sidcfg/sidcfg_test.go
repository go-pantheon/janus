package sidcfg

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseServerID(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"1", "7", "9223372036854775807"} {
		got, err := ParseServerID(ok)
		require.NoError(t, err, ok)
		require.Positive(t, got)
	}

	for _, bad := range []string{"", "0", "-1", "+1", "01", " 1", "1 ", "9223372036854775808", "abc"} {
		_, err := ParseServerID(bad)
		require.Error(t, err, bad)
	}
}

func TestResolveServerIDAndMultiSID(t *testing.T) {
	t.Parallel()

	cfg, err := ResolveServerID("", false)
	require.NoError(t, err)
	require.Equal(t, ServerIDConfig{ID: DefaultServerID, Explicit: false}, cfg)

	cfg, err = ResolveServerID("1", true)
	require.NoError(t, err)
	require.Equal(t, ServerIDConfig{ID: 1, Explicit: true}, cfg)

	_, err = ResolveServerID("", true)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret")

	_, err = ResolveServerID("bad-secret", true)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "bad-secret")

	multi, err := ParseMultiSID("", false)
	require.NoError(t, err)
	require.False(t, multi)

	multi, err = ParseMultiSID("1", true)
	require.NoError(t, err)
	require.True(t, multi)

	for _, bad := range []string{"", "0", "true", " 1"} {
		_, err = ParseMultiSID(bad, true)
		require.Error(t, err, bad)
	}
}
