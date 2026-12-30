package main

import (
	"bytes"
	"context"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/data"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	"github.com/go-pantheon/janus/app/gate/internal/server"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
)

type stubConfigSource struct {
	load       func() ([]*config.KeyValue, error)
	watchCalls atomic.Int32
}

func (s *stubConfigSource) Load() ([]*config.KeyValue, error) {
	return s.load()
}

func (s *stubConfigSource) Watch() (config.Watcher, error) {
	s.watchCalls.Add(1)
	return nil, errors.New("underlying Watch must not be called")
}

type fakeConfigHandle struct {
	loadErr  error
	scanErr  error
	closeErr error
	closed   bool
}

func (f *fakeConfigHandle) Load() error    { return f.loadErr }
func (f *fakeConfigHandle) Scan(any) error { return f.scanErr }
func (f *fakeConfigHandle) Close() error {
	f.closed = true
	return f.closeErr
}

type fakeCloser struct {
	closed atomic.Int32
	onCall func()
}

func (c *fakeCloser) Close() error {
	c.closed.Add(1)
	if c.onCall != nil {
		c.onCall()
	}
	return nil
}

type lifecycleTestServer struct {
	logger   *slog.Logger
	startErr error
	stopped  atomic.Int32
	stopCh   chan struct{}
}

func (s *lifecycleTestServer) Start(ctx context.Context) error {
	s.logger.Info("listening on profile/node sentinel", "profile", "DEV", "node", "gate-secret-node")
	if s.startErr != nil {
		return s.startErr
	}
	select {
	case <-ctx.Done():
		return nil
	case <-s.stopCh:
		return nil
	}
}

func (s *lifecycleTestServer) Stop(context.Context) error {
	s.stopped.Add(1)
	s.logger.Info("stopping server sentinel", "profile", "DEV", "node", "gate-secret-node")
	if s.stopCh != nil {
		select {
		case <-s.stopCh:
		default:
			close(s.stopCh)
		}
	}
	return nil
}

func validTestSnapshot() *gateSnapshot {
	return &gateSnapshot{
		bootstrap: conf.Bootstrap{
			Label: &conf.Label{
				Service:  "janus.gate.interface",
				Profile:  "DEV",
				Color:    "local",
				Version:  "v0.0.1",
				Zone:     1,
				Node:     "gate-a",
				Language: "en",
			},
			Trace:    &conf.Trace{Endpoint: "localhost:4318"},
			Log:      &conf.Log{Type: "json", Level: "info"},
			Compress: &conf.Compress{Weak: 1024, Strong: 10240},
			Server: &conf.Server{
				Health: "127.0.0.1:8000",
				Tcp:    &conf.Server_TCP{Addr: "127.0.0.1:7001"},
				Ws:     &conf.Server_WebSocket{Addr: "127.0.0.1:7002", Path: "/ws"},
				Kcp:    &conf.Server_KCP{Addr: "127.0.0.1:7003"},
				Http:   &conf.Server_HTTP{Addr: "127.0.0.1:8100"},
				Grpc:   &conf.Server_GRPC{Addr: "127.0.0.1:9100"},
			},
			Data: &conf.Data{
				Redis: &conf.Data_Redis{Addr: "127.0.0.1:6379"},
			},
		},
		registry: conf.Registry{
			Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}},
		},
		secret: conf.Secret{
			AccountAesKey:        "0123456789abcdef0123456789abcdef",
			ServerCertPrivateKey: "dummy-key",
			ClientCert:           "dummy-cert",
		},
	}
}

func clearGateStartupEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"PANTHEON_SCHEMA_MODE",
		service.ServerIDEnv,
		service.MultiSIDEnv,
		service.ProfileTargetsEnv,
		"PANTHEON_GATE_BROADCAST_CALLERS",
		service.GuildEnabledEnv,
		"PANTHEON_POD_IP",
		"PANTHEON_GATE_CLUSTER_ID",
		"PANTHEON_SERVICE",
		"PANTHEON_PROFILE",
		"PANTHEON_COLOR",
		"PANTHEON_NODE",
		"PANTHEON_LANGUAGE",
	} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
}

func TestSnapshotConfigNeverCallsWatchAndClosesCleanly(t *testing.T) {
	t.Parallel()

	underlying := &stubConfigSource{
		load: func() ([]*config.KeyValue, error) {
			return []*config.KeyValue{{Key: "k", Value: []byte("v")}}, nil
		},
	}
	c := newSnapshotConfig(underlying)
	require.NoError(t, c.Load())
	require.Zero(t, underlying.watchCalls.Load())

	var out map[string]string
	require.NoError(t, c.Scan(&out))
	require.Equal(t, map[string]string{"k": "v"}, out)
	require.NoError(t, c.Close())
	require.Zero(t, underlying.watchCalls.Load())
	require.Error(t, c.Scan(&out))

	failing := &stubConfigSource{
		load: func() ([]*config.KeyValue, error) {
			return nil, errors.New("load boom")
		},
	}
	c2 := newSnapshotConfig(underlying, failing)
	require.Error(t, c2.Load())
	require.Zero(t, underlying.watchCalls.Load())
	require.Zero(t, failing.watchCalls.Load())
}

//nolint:paralleltest // mutates process-wide env and default loggers
func TestLoadGateConfigEnvPriorityStagesAndLogSilence(t *testing.T) {
	clearGateStartupEnv(t)

	// Env -> File priority must remain intact.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(`
label:
  service: "${SERVICE:janus.gate.interface}"
  profile: "${PROFILE:DEV}"
  color: "${COLOR:local}"
  language: "${LANGUAGE:en}"
trace:
  endpoint: localhost:4318
log:
  type: zap
  level: info
compress:
  weak: 1024
  strong: 2048
server:
  health: "127.0.0.1:8000"
  tcp: { addr: "127.0.0.1:7001" }
  ws: { addr: "127.0.0.1:7002", path: "/ws" }
  kcp: { addr: "127.0.0.1:7003" }
  http: { addr: "127.0.0.1:8100" }
  grpc: { addr: "127.0.0.1:9100" }
data:
  redis: { addr: "127.0.0.1:6379" }
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "registry.yaml"), []byte("etcd:\n  endpoints:\n    - 127.0.0.1:2379\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.yaml"), []byte("account_aes_key: k\nserver_cert_private_key: p\nclient_cert: c\n"), 0o600))

	t.Setenv("PANTHEON_PROFILE", "STAGE")
	t.Setenv("PANTHEON_COLOR", "blue")

	snap, stage, err := loadGateConfig(dir)
	require.NoError(t, err)
	require.Empty(t, stage)
	require.Equal(t, "STAGE", snap.bootstrap.GetLabel().GetProfile())
	require.Equal(t, "blue", snap.bootstrap.GetLabel().GetColor())
	require.Equal(t, "janus.gate.interface", snap.bootstrap.GetLabel().GetService())
	require.NoError(t, validateRequiredConfig(snap))

	// Corrupt YAML -> stage=config_load and zero leaked output to slog/stdlog.
	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevStd := log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevStd)
	})

	badYAML := t.TempDir()
	const loadSentinel = "SECRET_LOAD_DSN_9911"
	require.NoError(t, os.WriteFile(filepath.Join(badYAML, "config.yaml"), []byte("label: [unterminated\nredis: "+loadSentinel+"\n"), 0o600))
	_, stage, err = loadGateConfig(badYAML)
	require.Error(t, err)
	require.Equal(t, stageConfigLoad, stage)
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())

	// Valid YAML with string data field -> stage=config_scan and zero leak.
	badScan := t.TempDir()
	const scanSentinel = "SECRET_SCAN_DSN_8822"
	require.NoError(t, os.WriteFile(filepath.Join(badScan, "config.yaml"), []byte("data: \""+scanSentinel+"\"\n"), 0o600))
	_, stage, err = loadGateConfig(badScan)
	require.Error(t, err)
	require.Equal(t, stageConfigScan, stage)
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())

	// Close failure -> stage=config_close.
	h := &fakeConfigHandle{closeErr: errors.New("close failed")}
	_, stage, err = loadGateConfigHandle(h)
	require.Error(t, err)
	require.Equal(t, stageConfigClose, stage)
	require.True(t, h.closed)

	// Loggers must be restored after loadGateConfig returns.
	slog.Info("post-load-slog")
	log.Print("post-load-stdlog")
	require.Contains(t, slogBuf.String(), "post-load-slog")
	require.Contains(t, stdBuf.String(), "post-load-stdlog")
}

//nolint:paralleltest // mutates process-wide env and default loggers
func TestStartGateValidationBeforeControlListener(t *testing.T) {
	clearGateStartupEnv(t)

	emptyDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(emptyDir, "config.yaml"), []byte("{}\n"), 0o600))

	listenCalls := 0
	deps := startupDeps{
		loadConfig:   loadGateConfig,
		initSecurity: func(*conf.Secret) error { return nil },
		initTrace:    func(string, string, string, string) error { return nil },
		initXLog:     func(string, string, string, string, string, string, string) *slog.Logger { return slog.Default() },
		listen: func(*admission.Gate) (io.Closer, error) {
			listenCalls++
			return &fakeCloser{}, nil
		},
		buildApp: func(*conf.Server, *conf.Label, *conf.Registry, *conf.Data, *slog.Logger, *health.Server, *admission.Gate, *server.Deployment) (*kratos.App, func(), error) {
			t.Fatal("buildApp must not run when required config fails")
			return nil, nil, nil
		},
	}

	_, stage, err := startGate([]string{"-conf", emptyDir}, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls, "control listener must not start before config validation")

	// Invalid PANTHEON_SID must fail before loadConfig and control listen without leaking value.
	t.Setenv(service.ServerIDEnv, "01")
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)
	t.Setenv(service.ServerIDEnv, "1")
	require.NoError(t, os.Unsetenv(service.ServerIDEnv))

	// Invalid PANTHEON_MULTI_SID and PANTHEON_PROFILE_TARGETS must fail before control listen.
	t.Setenv(service.MultiSIDEnv, "0")
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)
	require.NoError(t, os.Unsetenv(service.MultiSIDEnv))

	t.Setenv(service.ProfileTargetsEnv, "7")
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)

	t.Setenv(service.MultiSIDEnv, "1")
	t.Setenv(service.ProfileTargetsEnv, "1")
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)
	require.NoError(t, os.Unsetenv(service.MultiSIDEnv))
	require.NoError(t, os.Unsetenv(service.ProfileTargetsEnv))

	// Invalid label color or out-of-range zone must fail before control listen.
	badColorSnap := validTestSnapshot()
	badColorSnap.bootstrap.Label.Color = "BAD_COLOR"
	deps.loadConfig = func(string) (*gateSnapshot, string, error) { return badColorSnap, "", nil }
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)

	badZoneSnap := validTestSnapshot()
	badZoneSnap.bootstrap.Label.Zone = 1 << 31
	deps.loadConfig = func(string) (*gateSnapshot, string, error) { return badZoneSnap, "", nil }
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)

	// Invalid label.service or negative route table TTL must fail before control listen.
	for _, badSvc := range []string{"", "bad_service", "janus.gate.interface.sid.1"} {
		badSvcSnap := validTestSnapshot()
		badSvcSnap.bootstrap.Label.Service = badSvc
		deps.loadConfig = func(string) (*gateSnapshot, string, error) { return badSvcSnap, "", nil }
		_, stage, err = startGate(nil, deps)
		require.Error(t, err, "service=%q", badSvc)
		require.Equal(t, stageConfigRequired, stage)
		require.Zero(t, listenCalls)
	}

	badTTLSnap := validTestSnapshot()
	badTTLSnap.bootstrap.Data.GatewayRouteTableAliveDuration = durationpb.New(-time.Second)
	deps.loadConfig = func(string) (*gateSnapshot, string, error) { return badTTLSnap, "", nil }
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)

	// Invalid security must also fail before control listen while keeping logs silent.
	snap := validTestSnapshot()
	deps.loadConfig = func(string) (*gateSnapshot, string, error) { return snap, "", nil }
	deps.initSecurity = func(*conf.Secret) error { return errors.New("bad secret key") }
	_, stage, err = startGate(nil, deps)
	require.Error(t, err)
	require.Equal(t, stageConfigRequired, stage)
	require.Zero(t, listenCalls)
}

//nolint:paralleltest // mutates process-wide env and default loggers
func TestStartGateLifecycleLogGateRegistrationFailurePanicAndRestore(t *testing.T) {
	clearGateStartupEnv(t)

	var slogBuf, stdBuf bytes.Buffer
	prevSlog := slog.Default()
	prevStd := log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	log.SetOutput(&stdBuf)
	t.Cleanup(func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevStd)
	})

	snap := validTestSnapshot()
	baseDeps := func() startupDeps {
		return startupDeps{
			loadConfig:   func(string) (*gateSnapshot, string, error) { return snap, "", nil },
			initSecurity: func(*conf.Secret) error { return nil },
			initTrace:    func(string, string, string, string) error { return nil },
			initXLog: func(string, string, string, string, string, string, string) *slog.Logger {
				l := slog.New(slog.NewTextHandler(&slogBuf, nil)).With("svc", "gate")
				slog.SetDefault(l)
				return l
			},
			runApp: runApp,
		}
	}

	// 1. dependency_init failure during buildApp silences wired logger, slog.Default, stdlog, and control.Close cleanup.
	ctrl1 := &fakeCloser{onCall: func() {
		slog.Error("cleanup-raw-secret-111")
		log.Print("cleanup-std-secret-111")
	}}
	deps1 := baseDeps()
	deps1.listen = func(*admission.Gate) (io.Closer, error) { return ctrl1, nil }
	deps1.buildApp = func(_ *conf.Server, _ *conf.Label, _ *conf.Registry, _ *conf.Data, logger *slog.Logger, _ *health.Server, _ *admission.Gate, _ *server.Deployment) (*kratos.App, func(), error) {
		logger.With("module", "gate/data").Error("redis://user:DEP_SECRET_222@127.0.0.1:6379")
		slog.Error("slog-DEP_SECRET_222")
		log.Print("stdlog-DEP_SECRET_222")
		return nil, nil, errors.New("dial redis://user:DEP_SECRET_222@127.0.0.1:6379 failed")
	}
	stage, err := runGate(nil, deps1)
	require.Error(t, err)
	require.Equal(t, stageDependencyInit, stage)
	require.Equal(t, int32(1), ctrl1.closed.Load())
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())

	// 2. startup_panic during buildApp recovers cleanly, closes control listener, and leaks nothing.
	ctrl2 := &fakeCloser{}
	deps2 := baseDeps()
	deps2.listen = func(*admission.Gate) (io.Closer, error) { return ctrl2, nil }
	deps2.buildApp = func(*conf.Server, *conf.Label, *conf.Registry, *conf.Data, *slog.Logger, *health.Server, *admission.Gate, *server.Deployment) (*kratos.App, func(), error) {
		panic("PANIC_SECRET_333")
	}
	stage, err = runGate(nil, deps2)
	require.ErrorIs(t, err, errStartupPanic)
	require.Equal(t, stageStartupPanic, stage)
	require.Equal(t, int32(1), ctrl2.closed.Load())
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())

	// 3. Simulated registration failure inside kratos.App.Run keeps listening/stopping/cleanup logs silent.
	var cleanup3 atomic.Int32
	ctrl3 := &fakeCloser{onCall: func() {
		slog.Error("reg-fail-ctrl-secret")
		log.Print("reg-fail-ctrl-std")
	}}
	deps3 := baseDeps()
	deps3.listen = func(*admission.Gate) (io.Closer, error) { return ctrl3, nil }
	deps3.buildApp = func(_ *conf.Server, _ *conf.Label, _ *conf.Registry, _ *conf.Data, logger *slog.Logger, _ *health.Server, g *admission.Gate, _ *server.Deployment) (*kratos.App, func(), error) {
		peer := &lifecycleTestServer{logger: logger, stopCh: make(chan struct{})}
		failingReg := &lifecycleTestServer{logger: logger, startErr: errors.New("etcd register failed")}
		app := kratos.New(
			kratos.Logger(logger),
			kratos.Server(peer, failingReg),
			kratos.BeforeStop(g.BeforeStop),
			kratos.AfterStop(g.AfterStop),
		)
		return app, func() {
			cleanup3.Add(1)
			slog.Error("reg-fail-cleanup-secret")
			log.Print("reg-fail-cleanup-std")
		}, nil
	}
	stage, err = runGate(nil, deps3)
	require.Error(t, err)
	require.Equal(t, stageDependencyInit, stage)
	require.Equal(t, int32(1), cleanup3.Load())
	require.Equal(t, int32(1), ctrl3.closed.Load())
	require.Empty(t, slogBuf.String(), "Kratos start/stop and cleanup logs must stay silent on registration failure")
	require.Empty(t, stdBuf.String())

	// 4. Panic during registration-callback logger install cleans up app + control silently and exits startup_panic.
	var cleanup4 atomic.Int32
	ctrl4 := &fakeCloser{onCall: func() {
		slog.Error("reg-panic-ctrl-secret")
		log.Print("reg-panic-ctrl-std")
	}}
	deps4 := baseDeps()
	deps4.listen = func(*admission.Gate) (io.Closer, error) { return ctrl4, nil }
	deps4.initXLog = func(string, string, string, string, string, string, string) *slog.Logger {
		panic("XLOG_ONREGISTERED_PANIC_444")
	}
	deps4.buildApp = func(_ *conf.Server, _ *conf.Label, _ *conf.Registry, _ *conf.Data, logger *slog.Logger, _ *health.Server, g *admission.Gate, _ *server.Deployment) (*kratos.App, func(), error) {
		srv := &lifecycleTestServer{logger: logger, stopCh: make(chan struct{})}
		regSrv := newCallbackTestServer(func(context.Context, <-chan struct{}) error {
			return activateRuntimeLogger(logger)
		})
		app := kratos.New(
			kratos.Logger(logger),
			kratos.Server(srv, regSrv),
			kratos.BeforeStop(g.BeforeStop),
			kratos.AfterStop(g.AfterStop),
		)
		return app, func() {
			cleanup4.Add(1)
			slog.Error("reg-panic-cleanup-secret")
			log.Print("reg-panic-cleanup-std")
		}, nil
	}
	stage, err = runGate(nil, deps4)
	require.ErrorIs(t, err, errStartupPanic)
	require.Equal(t, stageStartupPanic, stage)
	require.Equal(t, int32(1), cleanup4.Load())
	require.Equal(t, int32(1), ctrl4.closed.Load())
	require.Empty(t, slogBuf.String())
	require.Empty(t, stdBuf.String())

	// Failure paths must restore the prior slog and stdlib log writers.
	log.Print("after-failure-std-log")
	require.Contains(t, stdBuf.String(), "after-failure-std-log")
	stdBuf.Reset()

	// 5. Successful registration callback opens runtime logs for wired children, stdlog, and safeRedisLogger.
	ctrl5 := &fakeCloser{}
	deps5 := baseDeps()
	deps5.listen = func(*admission.Gate) (io.Closer, error) { return ctrl5, nil }
	var wiredChild *slog.Logger
	deps5.buildApp = func(_ *conf.Server, _ *conf.Label, _ *conf.Registry, _ *conf.Data, logger *slog.Logger, _ *health.Server, g *admission.Gate, _ *server.Deployment) (*kratos.App, func(), error) {
		wiredChild = logger.With("module", "gate/server").WithGroup("op")
		wiredChild.Info("MUST_NOT_APPEAR_DURING_INIT")
		srv := &lifecycleTestServer{logger: logger, stopCh: make(chan struct{})}
		var app *kratos.App
		regSrv := newCallbackTestServer(func(ctx context.Context, stop <-chan struct{}) error {
			if err := activateRuntimeLogger(logger); err != nil {
				return err
			}
			wiredChild.Info("runtime-child-log", "ok", true)
			log.Print("runtime-std-log")
			safeRedisLogger{}.Printf(ctx, "dial %s failed", "127.0.0.1:LARES_R57_SENTINEL:6379")
			go func() { _ = app.Stop() }()
			select {
			case <-stop:
				return nil
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
				return errors.New("timed out waiting for callback server stop")
			}
		})
		app = kratos.New(
			kratos.Logger(logger),
			kratos.Server(srv, regSrv),
			kratos.BeforeStop(g.BeforeStop),
			kratos.AfterStop(g.AfterStop),
		)
		return app, func() {}, nil
	}
	stage, err = runGate(nil, deps5)
	require.NoError(t, err)
	require.Empty(t, stage)
	require.Equal(t, int32(1), ctrl5.closed.Load())
	require.NotContains(t, slogBuf.String(), "MUST_NOT_APPEAR_DURING_INIT")
	require.NotContains(t, slogBuf.String(), "LARES_R57_SENTINEL")
	require.Contains(t, slogBuf.String(), "starting gateway")
	require.Contains(t, slogBuf.String(), "runtime-child-log")
	require.Contains(t, slogBuf.String(), "module=gate/server")
	require.Contains(t, slogBuf.String(), "op.ok=true")
	require.Contains(t, slogBuf.String(), "runtime-std-log")
	require.Contains(t, slogBuf.String(), "redis client event")
}

type callbackTestServer struct {
	onStart func(context.Context, <-chan struct{}) error
	stopCh  chan struct{}
	once    sync.Once
}

func newCallbackTestServer(onStart func(context.Context, <-chan struct{}) error) *callbackTestServer {
	return &callbackTestServer{onStart: onStart, stopCh: make(chan struct{})}
}

func (s *callbackTestServer) Start(ctx context.Context) error { return s.onStart(ctx, s.stopCh) }
func (s *callbackTestServer) Stop(context.Context) error {
	s.once.Do(func() { close(s.stopCh) })
	return nil
}

//nolint:paralleltest // verifies process-wide redis logger and etcd discovery logger silence
func TestSafeRedisAndEtcdLoggersNoRawLeak(t *testing.T) {
	installSafeRedisLogger()

	var slogBuf bytes.Buffer
	prevSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&slogBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevSlog) })

	const redisSentinel = "127.0.0.1:LARES_R57_SENTINEL:6379"
	rdb := redis.NewClient(&redis.Options{
		Addr:        redisSentinel,
		DialTimeout: 50 * time.Millisecond,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	require.Error(t, rdb.Ping(ctx).Err())
	require.NotContains(t, slogBuf.String(), "LARES_R57_SENTINEL")

	const etcdSentinel = "127.0.0.1:ETCD_R57_SENTINEL:2379"
	_, cleanup, err := client.NewDiscovery(&conf.Registry{
		Etcd: &conf.Etcd{Endpoints: []string{etcdSentinel}},
	}, admission.New())
	if cleanup != nil {
		cleanup()
	}
	_ = err
	require.NotContains(t, slogBuf.String(), "ETCD_R57_SENTINEL")
}

func TestGateBinaryStartupSubprocessContracts(t *testing.T) {
	t.Parallel()

	bin := filepath.Join(t.TempDir(), "gate-server")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".") //nolint:gosec // test builds current package into temp dir
	out, err := build.CombinedOutput()
	require.NoError(t, err, "build gate binary: %s", string(out))

	cleanEnv := func(extra ...string) []string {
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "PANTHEON_") {
				continue
			}
			env = append(env, kv)
		}
		return append(env, extra...)
	}

	runBin := func(args []string, extraEnv ...string) (int, string, string) {
		cmd := exec.CommandContext(t.Context(), bin, args...) //nolint:gosec // test runs locally built binary from temp dir
		cmd.Env = cleanEnv(extraEnv...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			code = exitErr.ExitCode()
		}
		return code, stdout.String(), stderr.String()
	}

	// 1. Corrupt YAML -> stage=config_load, no sentinel, no temp path.
	corruptDir := t.TempDir()
	const loadSecret = "LOAD_SENTINEL_DSN_12345"
	require.NoError(t, os.WriteFile(filepath.Join(corruptDir, "config.yaml"), []byte("label: [broken\npassword: "+loadSecret+"\n"), 0o600))
	code, stdout, stderr := runBin([]string{"-conf", corruptDir})
	require.NotZero(t, code)
	require.Empty(t, stdout)
	require.Equal(t, "gate startup failed stage=config_load\n", stderr)
	require.NotContains(t, stderr, loadSecret)
	require.NotContains(t, stderr, corruptDir)

	// 2. Valid YAML with string data field -> stage=config_scan, no sentinel, no temp path.
	scanYAMLDir := t.TempDir()
	const scanSecret = "SCAN_SENTINEL_DSN_67890"
	require.NoError(t, os.WriteFile(filepath.Join(scanYAMLDir, "config.yaml"), []byte("data: \""+scanSecret+"\"\n"), 0o600))
	code, stdout, stderr = runBin([]string{"-conf", scanYAMLDir})
	require.NotZero(t, code)
	require.Empty(t, stdout)
	require.Equal(t, "gate startup failed stage=config_scan\n", stderr)
	require.NotContains(t, stderr, scanSecret)
	require.NotContains(t, stderr, scanYAMLDir)

	// 3. Valid JSON with string data field -> stage=config_scan.
	scanJSONDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(scanJSONDir, "config.json"), []byte(`{"data":"`+scanSecret+`"}`), 0o600))
	code, stdout, stderr = runBin([]string{"-conf", scanJSONDir})
	require.NotZero(t, code)
	require.Empty(t, stdout)
	require.Equal(t, "gate startup failed stage=config_scan\n", stderr)

	// 4. Empty object {} -> stage=config_required (before control listener).
	emptyObjDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(emptyObjDir, "config.yaml"), []byte("{}\n"), 0o600))
	code, stdout, stderr = runBin([]string{"-conf", emptyObjDir})
	require.NotZero(t, code)
	require.Empty(t, stdout)
	require.Equal(t, "gate startup failed stage=config_required\n", stderr)

	// 5. Help flags (-h / --help) print fixed usage and exit 0; invalid CLI args exit non-zero with stage=arguments and no raw value.
	for _, flagArg := range []string{"-h", "--help"} {
		code, stdout, stderr = runBin([]string{flagArg})
		require.Zero(t, code, "flag=%s must exit 0", flagArg)
		require.Empty(t, stderr, "flag=%s must not emit startup failure", flagArg)
		require.Contains(t, stdout, "Usage of gate:")
		require.Contains(t, stdout, "-conf")
		require.NotContains(t, stdout, "gate startup failed")
	}

	const argSecret = "ARG_SENTINEL_99999"
	for _, badArgs := range [][]string{{"-unknown=" + argSecret}, {"-unknown=" + argSecret, "-h"}, {"-conf", emptyObjDir, argSecret}} {
		code, stdout, stderr = runBin(badArgs)
		require.NotZero(t, code)
		require.Empty(t, stdout)
		require.Equal(t, "gate startup failed stage=arguments\n", stderr)
		require.NotContains(t, stderr, argSecret)
	}

	// 6. Invalid feature env -> stage=config_required, no raw env value.
	const envSentinel = "GUILD_ENV_SENTINEL_55555"
	code, stdout, stderr = runBin([]string{"-conf", emptyObjDir}, service.GuildEnabledEnv+"="+envSentinel)
	require.NotZero(t, code)
	require.Empty(t, stdout)
	require.Equal(t, "gate startup failed stage=config_required\n", stderr)
	require.NotContains(t, stderr, envSentinel)

	const sidSentinel = "SID_ENV_SENTINEL_77777"
	for _, badSID := range []string{"", "0", "-1", "+1", "01", " 7", "7 ", "9223372036854775808", sidSentinel} {
		code, stdout, stderr = runBin([]string{"-conf", emptyObjDir}, service.ServerIDEnv+"="+badSID)
		require.NotZero(t, code, "badSID=%q", badSID)
		require.Empty(t, stdout)
		require.Equal(t, "gate startup failed stage=config_required\n", stderr)
		require.NotContains(t, stderr, sidSentinel)
	}

	const multiSentinel = "MULTI_SID_SENTINEL_88888"
	for _, badMulti := range []string{"", "0", "true", " 1", multiSentinel} {
		code, stdout, stderr = runBin([]string{"-conf", emptyObjDir}, service.MultiSIDEnv+"="+badMulti)
		require.NotZero(t, code, "badMulti=%q", badMulti)
		require.Empty(t, stdout)
		require.Equal(t, "gate startup failed stage=config_required\n", stderr)
		require.NotContains(t, stderr, multiSentinel)
	}

	const targetSentinel = "PROFILE_TARGET_SENTINEL_99999"
	code, stdout, stderr = runBin([]string{"-conf", emptyObjDir}, service.ProfileTargetsEnv+"=7")
	require.NotZero(t, code)
	require.Empty(t, stdout)
	require.Equal(t, "gate startup failed stage=config_required\n", stderr)
	for _, badTargets := range []string{"", "1", "7,7", "07", " 7", targetSentinel} {
		code, stdout, stderr = runBin([]string{"-conf", emptyObjDir}, service.MultiSIDEnv+"=1", service.ProfileTargetsEnv+"="+badTargets)
		require.NotZero(t, code, "badTargets=%q", badTargets)
		require.Empty(t, stdout)
		require.Equal(t, "gate startup failed stage=config_required\n", stderr)
		require.NotContains(t, stderr, targetSentinel)
	}

	// 7. Complete valid config with bad Redis/etcd sentinel addresses -> stage=dependency_init, zero DSN/password/xlog leak.
	depDir := t.TempDir()
	clientCert, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "gate-test-client"}, 1)
	require.NoError(t, err)
	serverCert, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "gate-test-server"}, 1)
	require.NoError(t, err)
	serverKeyPEM, err := certificate.ExportPriToPEM(serverCert.KeyPair.Pri)
	require.NoError(t, err)

	const depSentinel = "LARES_R57_SENTINEL"
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "config.yaml"), []byte(`
label:
  service: "janus.gate.interface"
  profile: "DEV"
  color: "local"
  node: "gate-secret-node"
  version: "v0.0.1"
  zone: 1
  encrypted: true
  language: "en"
trace:
  endpoint: ""
log:
  type: zap
  level: debug
compress:
  weak: 10240
  strong: 1024000
server:
  health: "127.0.0.1:0"
  tcp: { addr: "127.0.0.1:0" }
  ws: { addr: "127.0.0.1:0", path: "/ws" }
  kcp: { addr: "127.0.0.1:0" }
  http: { addr: "127.0.0.1:0", timeout: 0.5s }
  grpc: { addr: "127.0.0.1:0", timeout: 0.5s }
data:
  gateway_route_table_alive_duration: 600s
  redis:
    addr: "127.0.0.1:`+depSentinel+`:6379"
    password: "`+depSentinel+`"
    dial_timeout: 0.1s
    read_timeout: 0.1s
    write_timeout: 0.1s
`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "registry.yaml"), []byte("etcd:\n  endpoints:\n    - 127.0.0.1:"+depSentinel+":2379\n  password: "+depSentinel+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(depDir, "secret.yaml"), []byte(
		"account_aes_key: \"0123456789abcdef0123456789abcdef\"\n"+
			"server_cert_version: 1\n"+
			"server_cert_private_key: |\n"+indentYAML(string(serverKeyPEM))+
			"client_cert_version: 1\n"+
			"client_cert: |\n"+indentYAML(string(clientCert.CertPEM)),
	), 0o600))

	code, stdout, stderr = runBin([]string{"-conf", depDir})
	require.NotZero(t, code)
	require.Empty(t, stdout)
	require.Equal(t, "gate startup failed stage=dependency_init\n", stderr)
	require.NotContains(t, stderr, depSentinel)
	require.NotContains(t, stderr, "gate-secret-node")
	require.NotContains(t, stderr, depDir)
}

func indentYAML(s string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("  ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

//nolint:paralleltest // mutates process-wide env and profile globals via startGate
func TestStartGateWiredRouteTableNamespace(t *testing.T) {
	clearGateStartupEnv(t)

	for _, tc := range []struct {
		name    string
		multi   string
		sid     string
		wantKey string
	}{
		{name: "single-default", wantKey: "r_janus.gate.interface_{local}_{42}"},
		{name: "single-sid7-legacy", sid: "7", wantKey: "r_janus.gate.interface_{local}_{42}"},
		{name: "multi-sid-default1", multi: "1", wantKey: "r_janus.gate.interface.sid.1_{local}_{42}"},
		{name: "multi-sid7", multi: "1", sid: "7", wantKey: "r_janus.gate.interface.sid.7_{local}_{42}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearGateStartupEnv(t)
			if tc.multi != "" {
				t.Setenv(service.MultiSIDEnv, tc.multi)
			}
			if tc.sid != "" {
				t.Setenv(service.ServerIDEnv, tc.sid)
			}
			snap := validTestSnapshot()
			var builtKey string
			deps := startupDeps{
				loadConfig:   func(string) (*gateSnapshot, string, error) { return snap, "", nil },
				initSecurity: func(*conf.Secret) error { return nil },
				initTrace:    func(string, string, string, string) error { return nil },
				initXLog:     func(string, string, string, string, string, string, string) *slog.Logger { return slog.Default() },
				listen:       func(*admission.Gate) (io.Closer, error) { return &fakeCloser{}, nil },
				buildApp: func(_ *conf.Server, _ *conf.Label, _ *conf.Registry, _ *conf.Data, _ *slog.Logger, _ *health.Server, _ *admission.Gate, _ *server.Deployment) (*kratos.App, func(), error) {
					rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
					rt, err := router.NewRouteTable(&data.Data{Rdb: rdb, GatewayRouteTableAliveDuration: 2 * time.Second})
					_ = rdb.Close()
					if err != nil {
						return nil, nil, err
					}
					builtKey = rt.BuildKey("local", 42)
					return kratos.New(), func() {}, nil
				},
			}
			rt, stage, err := startGate(nil, deps)
			require.NoError(t, err)
			require.Empty(t, stage)
			require.Equal(t, tc.wantKey, builtKey)
			rt.logGate.RestoreIfClosed()
			_ = rt.control.Close()
		})
	}
}
