package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckInvalidConfig(t *testing.T) {
	t.Parallel()
	require.Error(t, check(nil))
	path := filepath.Join(t.TempDir(), "config.json")
	args := []string{path, "192.0.2.8", "42", "etcd-a:2379"}
	require.Error(t, check(args))
	for _, src := range []string{"{}", `{"unexpected":1}`, `{"label":{"profile":"STAGING"}}`} {
		require.NoError(t, os.WriteFile(path, []byte(src), 0600))
		require.Error(t, check(args))
	}
}
