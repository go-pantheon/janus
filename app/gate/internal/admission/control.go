package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	rootDir = "/run/pantheon"
	socket  = "ops.sock"
	timeout = time.Second
)

var errControl = errors.New("gateway control unavailable")

type Control struct {
	listener *net.UnixListener
	lock     *os.File
	done     chan struct{}
}

func owned(info os.FileInfo, kind, perm os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	// Linux emptyDir may propagate setgid from the volume. It grants no
	// access to the group while the directory permissions remain 0700.
	mode := info.Mode()
	if kind == os.ModeDir {
		mode &^= os.ModeSetgid
	}
	return ok && stat.Uid == uint32(os.Geteuid()) && mode == kind|perm
}

func directory(root string) (string, error) {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", errControl
	}
	return filepath.Join(root, "control"), nil
}

func (g *Gate) Listen() (*Control, error) { return listen(rootDir, g) }

func listen(root string, g *Gate) (*Control, error) {
	dir, err := directory(root)
	if err != nil {
		return nil, err
	}
	if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Clean(dir), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	info, err := lock.Stat()
	if err != nil || !owned(info, os.ModeDir, 0700) || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, errors.Join(errControl, lock.Close())
	}
	path := filepath.Join(dir, socket)
	if err = removeStale(path); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	if err = os.Chmod(path, 0600); err != nil {
		return nil, errors.Join(err, l.Close(), lock.Close())
	}
	c := &Control{listener: l, lock: lock, done: make(chan struct{})}
	go c.serve(g)
	return c, nil
}

func removeStale(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !owned(info, os.ModeSocket, 0600) {
		return errControl
	}
	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(context.Background(), "unix", path)
	if err == nil {
		return errors.Join(errControl, conn.Close())
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return errControl
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, current) {
		return errControl
	}
	return os.Remove(path)
}

func (c *Control) Close() error {
	err := c.listener.Close()
	<-c.done
	return errors.Join(err, c.lock.Close())
}

func (c *Control) serve(g *Gate) {
	defer close(c.done)
	for {
		conn, err := c.listener.AcceptUnix()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				g.Fail(errControl)
			}
			return
		}
		respond(conn, g)
		if err := conn.Close(); err != nil {
			g.Fail(errControl)
		}
	}
}

// One bounded request per connection. A lost reply must never undo a drain.
func respond(conn *net.UnixConn, g *Gate) {
	if conn.SetDeadline(time.Now().Add(timeout)) != nil {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(conn, 128))
	if err != nil {
		return
	}
	var s Status
	switch string(raw) {
	case "status":
		s = g.Status()
	case "drain " + g.ID():
		s, err = g.Drain(g.ID())
		if err != nil {
			return
		}
	default:
		return
	}
	if err = json.NewEncoder(conn).Encode(s); err != nil {
		return
	}
}

func Command(args []string) error { return command(rootDir, args, os.Stdout) }

func command(root string, args []string, out io.Writer) error {
	var req, id string
	switch {
	case len(args) == 1 && args[0] == "-drain-status":
		req = "status"
	case len(args) == 2 && args[0] == "-drain" && args[1] != "" && !strings.ContainsAny(args[1], " \r\n\t"):
		id = args[1]
		req = "drain " + id
	default:
		return errControl
	}
	dir, err := directory(root)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !owned(info, os.ModeDir, 0700) {
		return errControl
	}
	path := filepath.Join(dir, socket)
	info, err = os.Lstat(path)
	if err != nil || !owned(info, os.ModeSocket, 0600) {
		return errControl
	}
	s, err := request(path, req)
	if err != nil || s.ID == "" || (id != "" && s.ID != id) {
		return errControl
	}
	return json.NewEncoder(out).Encode(s)
}

func request(path, req string) (s Status, err error) {
	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(context.Background(), "unix", path)
	if err != nil {
		return s, err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	if err = conn.SetDeadline(time.Now().Add(2 * timeout)); err != nil {
		return s, err
	}
	if _, err = io.WriteString(conn, req); err != nil {
		return s, err
	}
	if err = conn.(*net.UnixConn).CloseWrite(); err != nil {
		return s, err
	}
	data, err := io.ReadAll(io.LimitReader(conn, 512))
	if err != nil {
		return s, err
	}
	if err = json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		return s, errControl
	}
	return s, nil
}
