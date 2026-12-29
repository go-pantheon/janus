package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/conf"
	pushservice "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	push "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestStandalonePushGRPC(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.DiscardHandler)
	s := NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{}}, logger, pushservice.NewPushService(logger, nil), active())
	t.Cleanup(func() { require.NoError(t, s.Stop(context.Background())) })

	// An unregistered method also returns Unimplemented.
	info := s.GetServiceInfo()["gate.service.push.v1.PushService"]
	require.Contains(t, info.Methods, grpc.MethodInfo{Name: "Push"})

	lis := bufconn.Listen(1 << 20)
	go func() {
		if err := s.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve Push: %v", err)
		}
	}()
	conn, err := grpc.NewClient("passthrough:///gate",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := &push.PushRequest{Body: &push.PushBody{Obj: 17, Mod: 1, Seq: 1, Data: []byte("sample")}}
	reply, err := push.NewPushServiceClient(conn).Push(ctx, req)
	require.Equal(t, codes.Unimplemented, status.Code(err), "reply=%v err=%v", reply, err)
	require.Nil(t, reply)
}

func TestStandalonePushHTTP(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.DiscardHandler)
	s := NewHTTPServer(&conf.Server{Http: &conf.Server_HTTP{}}, logger, pushservice.NewPushService(logger, nil), active())
	const body = `{"body":{"obj":"17","mod":1,"seq":1,"data":"c2FtcGxl"}}`
	for _, mediaType := range []string{"application/json", "application/protojson"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/push", strings.NewReader(body))
		r.Header.Set("Content-Type", mediaType)
		r.Header.Set("Accept", mediaType)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusNotImplemented {
			t.Errorf("POST /push (%s) returned %d, want 501: %s", mediaType, w.Code, w.Body)
		}
	}
}
