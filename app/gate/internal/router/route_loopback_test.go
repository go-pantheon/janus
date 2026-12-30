//go:build janus_loopback

package router

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
)

// Only the wire peer is substituted. NewData still has to discover slots and PING.
func routePeer(t *testing.T, reply func([]string) string) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				serveRouteConn(conn, port, reply)
			})
		}
	})
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	return ln.Addr().String()
}

func serveRouteConn(conn net.Conn, port int, reply func([]string) string) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)
	for {
		args, err := readRequest(reader)
		if err != nil {
			return
		}
		var result string
		switch strings.ToLower(args[0]) {
		case "hello":
			result = "-ERR unknown command 'hello'\r\n"
		case "client", "asking":
			result = "+OK\r\n"
		case "ping":
			result = "+PONG\r\n"
		case "cluster":
			result = "-ERR unsupported subcommand\r\n"
			if len(args) > 1 && strings.EqualFold(args[1], "slots") {
				result = fmt.Sprintf("*1\r\n*3\r\n:0\r\n:16383\r\n*2\r\n$9\r\n127.0.0.1\r\n:%d\r\n", port)
			}
		default:
			result = reply(args)
		}
		if result == "" { // Drop the reply after reading the complete request.
			return
		}
		if _, err := io.WriteString(conn, result); err != nil {
			return
		}
	}
}

func readRequest(r *bufio.Reader) ([]string, error) {
	var n int
	if _, err := fmt.Fscanf(r, "*%d\r\n", &n); err != nil {
		return nil, err
	}
	if n < 1 || n > 64 {
		return nil, fmt.Errorf("invalid array length %d", n)
	}
	args := make([]string, n)
	for i := range args {
		var size int
		_, err := fmt.Fscanf(r, "$%d\r\n", &size)
		if err != nil || size < 0 || size > 4096 {
			return nil, fmt.Errorf("invalid bulk length %d", size)
		}
		buf := make([]byte, size+2)
		if _, err = io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:size])
	}
	return args, nil
}

func connectRoutes(t *testing.T, addr string, cluster bool) *RouteTable {
	t.Helper()
	timeout := durationpb.New(2 * time.Second)
	d, closeClient, err := data.NewData(&conf.Data{
		Redis:                          &conf.Data_Redis{Addr: addr, Cluster: cluster, DialTimeout: timeout, ReadTimeout: timeout, WriteTimeout: timeout},
		GatewayRouteTableAliveDuration: durationpb.New(1500 * time.Millisecond),
	})
	if closeClient != nil {
		t.Cleanup(closeClient)
	}
	require.NoError(t, err)
	rt, err := NewRouteTableFromEnv(d, "janus.gate.interface")
	require.NoError(t, err)
	return rt
}

func TestRouteWriteLostReply(t *testing.T) {
	t.Parallel()
	for _, cluster := range []bool{false, true} {
		for _, op := range []string{"set", "eval"} {
			t.Run(fmt.Sprintf("cluster=%t/%s", cluster, op), func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int32
				addr := routePeer(t, func(args []string) string {
					if !strings.EqualFold(args[0], op) {
						return "-ERR unexpected command\r\n"
					}
					calls.Add(1)
					return ""
				})
				rt := connectRoutes(t, addr, cluster)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var err error
				if op == "set" {
					err = AddRouteTable(ctx, rt, "blue", 17)
				} else {
					err = rt.RenewSelf(ctx, "blue", 17, "gate-a")
				}
				require.ErrorIs(t, err, io.EOF)
				require.Equal(t, int32(1), calls.Load())
			})
		}
	}
}

func TestRouteClusterRedirect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ kind, outcome string }{
		{"MOVED", "ok"}, {"ASK", "ok"}, {"READONLY", "rejected"},
		{"MOVED", "lost"}, {"ASK", "lost"}, {"ASK", "readonly"},
	} {
		t.Run(tc.kind+"/"+tc.outcome, func(t *testing.T) {
			t.Parallel()
			var sends, arrivals atomic.Int32
			target := routePeer(t, func(args []string) string {
				if strings.EqualFold(args[0], "set") {
					arrivals.Add(1)
					switch tc.outcome {
					case "lost":
						return ""
					case "readonly":
						return "-READONLY replica\r\n"
					}
					return "+OK\r\n"
				}
				return "-ERR unexpected command\r\n"
			})
			addr := routePeer(t, func(args []string) string {
				if !strings.EqualFold(args[0], "set") {
					return "-ERR unexpected command\r\n"
				}
				sends.Add(1)
				return fmt.Sprintf("-%s 10 %s\r\n", tc.kind, target)
			})
			err := AddRouteTable(t.Context(), connectRoutes(t, addr, true), "blue", 17)
			switch tc.outcome {
			case "rejected":
				require.Error(t, err)
				require.Zero(t, arrivals.Load())
			case "lost":
				require.ErrorIs(t, err, io.EOF)
				require.Equal(t, int32(1), arrivals.Load())
			case "readonly":
				require.Error(t, err)
				require.Equal(t, int32(1), arrivals.Load())
			default:
				require.NoError(t, err)
				require.Equal(t, int32(1), arrivals.Load())
			}
			require.Equal(t, int32(1), sends.Load())
		})
	}
}

func TestRouteDeadlineAndACL(t *testing.T) {
	t.Parallel()
	for _, cluster := range []bool{false, true} {
		t.Run(fmt.Sprintf("cluster=%t", cluster), func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			var sends atomic.Int32
			addr := routePeer(t, func(args []string) string {
				if strings.EqualFold(args[0], "set") {
					sends.Add(1)
					<-release
					return "+OK\r\n"
				}
				return "-NOPERM denied\r\n"
			})
			defer close(release)
			rt := connectRoutes(t, addr, cluster)
			var rejected redis.Error
			err := rt.RenewSelf(t.Context(), "blue", 17, "gate-a")
			require.ErrorAs(t, err, &rejected)
			require.ErrorContains(t, err, "NOPERM")
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
			defer cancel()
			start := time.Now()
			err = AddRouteTable(ctx, rt, "blue", 17)
			require.Error(t, err)
			require.Less(t, time.Since(start), time.Second)
			require.Equal(t, int32(1), sends.Load())
		})
	}
}
