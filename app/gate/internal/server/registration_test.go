package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/stretchr/testify/require"
	etcd "go.etcd.io/etcd/client/v3"
)

type instanceReader struct {
	row *etcd.GetResponse
	ttl *etcd.LeaseTimeToLiveResponse
	err error
}

func (r instanceReader) Get(_ context.Context, key string, _ ...etcd.OpOption) (*etcd.GetResponse, error) {
	if key != "/microservices/janus.gate.interface/this-boot" {
		return nil, errors.New("wrong key")
	}
	return r.row, r.err
}
func (r instanceReader) TimeToLive(_ context.Context, id etcd.LeaseID, _ ...etcd.LeaseOption) (*etcd.LeaseTimeToLiveResponse, error) {
	if id != 27 {
		return nil, errors.New("wrong lease")
	}
	return r.ttl, nil
}

func TestRegisteredRequiresOwnEndpointsAndLiveLease(t *testing.T) {
	t.Parallel()
	expected := &registry.ServiceInstance{ID: "this-boot", Name: "janus.gate.interface", Endpoints: []string{"grpc://127.0.0.1:9001"}}
	reader := instanceReader{row: new(etcd.GetResponse), ttl: &etcd.LeaseTimeToLiveResponse{ID: 27, TTL: 10}}
	require.False(t, registered(t.Context(), reader, expected))
	require.NoError(t, json.Unmarshal([]byte(`{"kvs":[{"lease":27}]}`), reader.row))
	row := reader.row.Kvs[0]
	data, err := json.Marshal(expected)
	require.NoError(t, err)
	row.Value = data
	require.True(t, registered(t.Context(), reader, expected))
	expected.Endpoints[0] = "grpc://127.0.0.1:9002"
	require.False(t, registered(t.Context(), reader, expected))
	expected.Endpoints[0] = "grpc://127.0.0.1:9001"
	row.Lease = 0
	require.False(t, registered(t.Context(), reader, expected))
	row.Lease = 27
	reader.ttl.ID = 28
	require.False(t, registered(t.Context(), reader, expected))
	reader.ttl.ID = 27
	for _, ttl := range []int64{-1, 0, 1} {
		reader.ttl.TTL = ttl
		require.False(t, registered(t.Context(), reader, expected))
	}
	reader.ttl.TTL = 10
	reader.err = context.DeadlineExceeded
	require.False(t, registered(t.Context(), reader, expected))
}

func TestHealthIndependentOfReadiness(t *testing.T) {
	t.Parallel()
	g := admission.New()
	h := health.NewServer("127.0.0.1:0")
	h.HandleFunc("/readyz", g.Readyz)
	check := func(ready int) {
		t.Helper()
		for path, code := range map[string]int{"/health": 200, "/readyz": ready} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			require.Equal(t, code, w.Code)
		}
	}
	check(503)
	for _, k := range []admission.Check{admission.Registration, admission.Player, admission.Room} {
		g.Report(k, true)
	}
	check(200)
	g.Report(admission.Registration, false)
	check(503)
	g.Report(admission.Registration, true)
	check(200)
	_, err := g.Drain(g.ID())
	require.NoError(t, err)
	check(503)
}

func TestRegistrationRejectsUnusableAddresses(t *testing.T) {
	t.Parallel()
	for _, ep := range []string{"", "ws://:7002/ws", "tcp://0.0.0.0:7001", "kcp://[::]:7003", "tcp://127.0.0.1:0", "grpc://127.0.0.1:65536"} {
		require.False(t, validEndpoints([]string{"http://127.0.0.1:9001", ep}))
	}
	require.True(t, validEndpoints([]string{"tcp://127.0.0.1:7001", "ws://127.0.0.1:7002/ws", "kcp://127.0.0.1:7003", "grpc://127.0.0.1:9002?isSecure=false"}))
}

type failedRegistration struct {
	registrations
	startErr, stopErr error
}

func (r *failedRegistration) Register(context.Context, *registry.ServiceInstance) error {
	return r.startErr
}
func (r *failedRegistration) Deregister(context.Context, *registry.ServiceInstance) error {
	r.deleted.Add(1)
	return r.stopErr
}

func TestUnknownRegistrationIsWithdrawnAndBothErrorsSurvive(t *testing.T) {
	t.Parallel()
	g := admission.New()
	rr := &failedRegistration{startErr: errors.New("register unknown"), stopErr: errors.New("deregister failed")}
	r := newRegistration(g, rr, func(context.Context) bool { return true }, func(context.Context, *registry.ServiceInstance) bool {
		t.Error("validated unknown registration")
		return true
	})
	endpoint, err := url.Parse("tcp://127.0.0.1:7001")
	require.NoError(t, err)
	app := kratos.New(kratos.ID(g.ID()), kratos.Endpoint(endpoint), kratos.Server(r))
	err = app.Run()
	require.ErrorIs(t, err, rr.startErr)
	require.ErrorIs(t, err, rr.stopErr)
	require.Equal(t, int32(1), rr.deleted.Load())
	require.False(t, g.Ready())
	require.ErrorIs(t, g.Err(), rr.startErr)
}
