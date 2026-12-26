package admission

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func testDir(t *testing.T) string {
	t.Helper()
	// Keep the socket below the Darwin sockaddr_un limit.
	root, err := os.MkdirTemp(".", "control-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	return root
}

func TestPrivateControlRoundTrip(t *testing.T) {
	t.Parallel()
	root := testDir(t)
	g := New()
	healthy(g)
	c, err := listen(root, g)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	path := filepath.Join(root, "control", "ops.sock")
	for p, mode := range map[string]os.FileMode{filepath.Dir(path): 0700, path: 0600} {
		info, err := os.Lstat(p)
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode().Perm())
	}
	_, err = listen(root, New())
	require.Error(t, err)
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		return command(root, args, &out)
	}
	for _, args := range [][]string{{"-drain", "old"}, {"-drain", ""}, {"-drain-status", "extra"}, {"-drain", "bad\nstatus"}, {"-open"}} {
		require.Error(t, run(args...))
		require.Empty(t, out.String())
		require.True(t, g.Ready())
	}
	require.NoError(t, run("-drain-status"))
	var s Status
	require.NoError(t, json.Unmarshal(out.Bytes(), &s))
	require.Equal(t, g.Status(), s)
	for range 2 {
		require.NoError(t, run("-drain", s.ID))
		require.Equal(t, "{\"id\":\""+s.ID+"\",\"state\":\"drained\",\"inflight\":0,\"connections\":0}\n", out.String())
	}
}

func TestControlRefusesAmbiguousPaths(t *testing.T) {
	t.Parallel()
	root := testDir(t)
	dir := filepath.Join(root, "control")
	path := filepath.Join(dir, "ops.sock")
	refuse := func() {
		t.Helper()
		_, err := listen(root, New())
		require.Error(t, err)
	}
	require.NoError(t, os.Symlink(".", dir))
	refuse()
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Mkdir(dir, 0500))

	refuse()
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, os.Symlink(".", path))
	refuse()
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	refuse()
	data, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
	require.NoError(t, os.Remove(path))
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	old.SetUnlinkOnClose(false)
	require.NoError(t, os.Chmod(path, 0600))
	refuse()
	require.NoError(t, old.Close())
	c, err := listen(root, New())
	require.NoError(t, err)
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "unix", path)
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.Error(t, err)
	require.False(t, os.IsTimeout(err))
	require.NoError(t, conn.Close())
	require.NoError(t, c.Close())
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestDrainCannotCrossSocketReplacement(t *testing.T) {
	t.Parallel()
	root := testDir(t)
	old := New()
	first, err := listen(root, old)
	require.NoError(t, err)
	require.NoError(t, first.Close())
	next := New()
	healthy(next)
	second, err := listen(root, next)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	var out bytes.Buffer
	require.Error(t, command(root, []string{"-drain", old.ID()}, &out))
	require.Empty(t, out.String())
	require.True(t, next.Ready())
	require.NoError(t, command(root, []string{"-drain-status"}, &out))
	var s Status
	require.NoError(t, json.Unmarshal(out.Bytes(), &s))
	require.Equal(t, next.Status(), s)
}

func TestFailedDrainRemainsQueryable(t *testing.T) {
	t.Parallel()
	root := testDir(t)
	g := New()
	healthy(g)
	c, err := listen(root, g)
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close()) }()
	require.True(t, g.Enter())
	var out bytes.Buffer
	require.NoError(t, command(root, []string{"-drain", g.ID()}, &out))
	g.Abandon(1)
	first := g.Err()
	require.Error(t, first)
	for _, args := range [][]string{{"-drain-status"}, {"-drain", g.ID()}} {
		out.Reset()
		require.NoError(t, command(root, args, &out))
		var status Status
		require.NoError(t, json.Unmarshal(out.Bytes(), &status))
		require.Equal(t, Status{ID: g.ID(), State: "failed"}, status)
		require.ErrorIs(t, g.Err(), first)
	}
	require.ErrorIs(t, g.BeforeStop(t.Context()), first)
}
