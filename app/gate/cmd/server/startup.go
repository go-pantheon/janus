package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/trace"
	"github.com/go-pantheon/fabrica-kit/xlog"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/fabrica-util/compress"
	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	"github.com/go-pantheon/janus/app/gate/internal/server"
	pushv1 "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
)

const (
	startupServiceName = "gate"
	defaultConfPath    = "app/gate/configs"

	stageArguments      = "arguments"
	stageMode           = "mode"
	stageConfigLoad     = "config_load"
	stageConfigScan     = "config_scan"
	stageConfigRequired = "config_required"
	stageConfigClose    = "config_close"
	stageDependencyInit = "dependency_init"
	stageStartupPanic   = "startup_panic"
)

var errStartupPanic = errors.New("gateway startup panic")

func writeStartupFailure(w io.Writer, stage string) {
	if stage == "" {
		stage = stageDependencyInit
	}
	_, _ = fmt.Fprintf(w, "%s startup failed stage=%s\n", startupServiceName, stage)
}

// snapshotSource wraps a Kratos config.Source so Load runs once while Watch
// never starts an asynchronous file/env watcher or retains the underlying source.
type snapshotSource struct {
	load func() ([]*config.KeyValue, error)
}

func newSnapshotSource(src config.Source) config.Source {
	return snapshotSource{load: src.Load}
}

func (s snapshotSource) Load() ([]*config.KeyValue, error) {
	return s.load()
}

func (snapshotSource) Watch() (config.Watcher, error) {
	return noopWatcher{}, nil
}

type noopWatcher struct{}

func (noopWatcher) Next() ([]*config.KeyValue, error) {
	return nil, context.Canceled
}

func (noopWatcher) Stop() error {
	return nil
}

type configHandle interface {
	Load() error
	Scan(v any) error
	Close() error
}

type gateSnapshot struct {
	bootstrap conf.Bootstrap
	registry  conf.Registry
	secret    conf.Secret
}

func newGateConfigHandle(absPath string) configHandle {
	return config.New(
		config.WithSource(
			newSnapshotSource(env.NewSource(profile.OrgPrefix)),
			newSnapshotSource(file.NewSource(absPath)),
		),
	)
}

var startupLogMu sync.Mutex

// silenceProcessLogs temporarily discards both slog.Default and standard log
// output so config decode and dependency initialization cannot leak raw values.
func silenceProcessLogs() func() {
	startupLogMu.Lock()
	prevSlog := slog.Default()
	prevStdOut := log.Writer()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	var once sync.Once
	return func() {
		once.Do(func() {
			slog.SetDefault(prevSlog)
			log.SetOutput(prevStdOut)
			startupLogMu.Unlock()
		})
	}
}

// deferredHandler discards logs during dependency initialization and atomically
// switches itself and any pre-derived WithAttrs/WithGroup children to the real
// xlog handler once startup succeeds.
type deferredHandler struct {
	root   *atomic.Pointer[slog.Handler]
	parent *deferredHandler
	attrs  []slog.Attr
	group  string
	bound  atomic.Pointer[slog.Handler]
}

func newDeferredHandler() *deferredHandler {
	return &deferredHandler{root: new(atomic.Pointer[slog.Handler])}
}

func (h *deferredHandler) Activate(realHandler slog.Handler) {
	if realHandler == nil {
		realHandler = slog.DiscardHandler
	}
	h.root.Store(&realHandler)
}

func (h *deferredHandler) resolve() slog.Handler {
	if b := h.bound.Load(); b != nil {
		return *b
	}
	rp := h.root.Load()
	if rp == nil {
		return slog.DiscardHandler
	}
	var resolved slog.Handler
	if h.parent == nil {
		resolved = *rp
	} else {
		resolved = h.parent.resolve()
	}
	if len(h.attrs) > 0 {
		resolved = resolved.WithAttrs(h.attrs)
	}
	if h.group != "" {
		resolved = resolved.WithGroup(h.group)
	}
	h.bound.Store(&resolved)
	return resolved
}

func (h *deferredHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if h.root.Load() == nil {
		return false
	}
	return h.resolve().Enabled(ctx, level)
}

func (h *deferredHandler) Handle(ctx context.Context, r slog.Record) error {
	if h.root.Load() == nil {
		return nil
	}
	return h.resolve().Handle(ctx, r)
}

func (h *deferredHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h.root.Load() != nil {
		return h.resolve().WithAttrs(attrs)
	}
	return &deferredHandler{
		root:   h.root,
		parent: h,
		attrs:  slices.Clone(attrs),
	}
}

func (h *deferredHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	if h.root.Load() != nil {
		return h.resolve().WithGroup(name)
	}
	return &deferredHandler{
		root:   h.root,
		parent: h,
		group:  name,
	}
}

func loadGateConfig(confPath string) (*gateSnapshot, string, error) {
	absPath, err := filepath.Abs(confPath)
	if err != nil {
		return nil, stageConfigLoad, err
	}
	return loadGateConfigWith(func() configHandle {
		return newGateConfigHandle(absPath)
	})
}

func loadGateConfigWith(newHandle func() configHandle) (snap *gateSnapshot, stage string, err error) {
	restore := silenceProcessLogs()
	defer restore()

	c := newHandle()
	if err := c.Load(); err != nil {
		_ = c.Close()
		return nil, stageConfigLoad, err
	}
	snap = &gateSnapshot{}
	if err := c.Scan(&snap.bootstrap); err != nil {
		_ = c.Close()
		return nil, stageConfigScan, err
	}
	if err := c.Scan(&snap.registry); err != nil {
		_ = c.Close()
		return nil, stageConfigScan, err
	}
	if err := c.Scan(&snap.secret); err != nil {
		_ = c.Close()
		return nil, stageConfigScan, err
	}
	if err := c.Close(); err != nil {
		return nil, stageConfigClose, err
	}
	return snap, "", nil
}

func validateRequiredConfig(snap *gateSnapshot) error {
	bc := &snap.bootstrap
	if bc.Label == nil ||
		strings.TrimSpace(bc.Label.Service) == "" ||
		strings.TrimSpace(bc.Label.Profile) == "" ||
		strings.TrimSpace(bc.Label.Color) == "" {
		return errors.New("missing gateway label configuration")
	}
	if bc.Trace == nil || bc.Log == nil || bc.Compress == nil {
		return errors.New("missing gateway runtime configuration")
	}
	if bc.Server == nil ||
		bc.Server.Tcp == nil || strings.TrimSpace(bc.Server.Tcp.Addr) == "" ||
		bc.Server.Ws == nil || strings.TrimSpace(bc.Server.Ws.Addr) == "" ||
		bc.Server.Kcp == nil || strings.TrimSpace(bc.Server.Kcp.Addr) == "" ||
		bc.Server.Http == nil || strings.TrimSpace(bc.Server.Http.Addr) == "" ||
		bc.Server.Grpc == nil || strings.TrimSpace(bc.Server.Grpc.Addr) == "" {
		return errors.New("missing gateway server configuration")
	}
	if bc.Data == nil || bc.Data.Redis == nil || strings.TrimSpace(bc.Data.Redis.Addr) == "" {
		return errors.New("missing gateway data configuration")
	}
	if snap.registry.Etcd == nil || len(snap.registry.Etcd.Endpoints) == 0 {
		return errors.New("missing gateway registry configuration")
	}
	for _, ep := range snap.registry.Etcd.Endpoints {
		if strings.TrimSpace(ep) == "" {
			return errors.New("blank gateway registry endpoint")
		}
	}
	if strings.TrimSpace(snap.secret.AccountAesKey) == "" ||
		strings.TrimSpace(snap.secret.ServerCertPrivateKey) == "" ||
		strings.TrimSpace(snap.secret.ClientCert) == "" {
		return errors.New("missing gateway secret configuration")
	}
	return nil
}

type startupDeps struct {
	loadConfig   func(string) (*gateSnapshot, string, error)
	initTime     func(string) error
	initSecurity func(*conf.Secret) error
	initTrace    func(endpoint, svc, prof, color string) error
	initXLog     func(logType, logLevel, prof, color, svc, ver, node string) *slog.Logger
	listen       func(*admission.Gate) (io.Closer, error)
	buildApp     func(*conf.Server, *conf.Label, *conf.Registry, *conf.Data, *slog.Logger, *health.Server, *admission.Gate, *server.Deployment) (*kratos.App, func(), error)
	runApp       func(*kratos.App, *admission.Gate, func()) error
}

func defaultStartupDeps() startupDeps {
	return startupDeps{
		loadConfig:   loadGateConfig,
		initTime:     xtime.InitSimple,
		initSecurity: security.Init,
		initTrace:    trace.Init,
		initXLog:     xlog.Init,
		listen: func(g *admission.Gate) (io.Closer, error) {
			return g.Listen()
		},
		buildApp: initApp,
		runApp:   runApp,
	}
}

func parseGateArgs(args []string) (string, error) {
	flags := flag.NewFlagSet(startupServiceName, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	confPath := flags.String("conf", defaultConfPath, "config path, eg: -conf config.yaml")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return "", errors.New("invalid gateway arguments")
	}
	return *confPath, nil
}

func runGate(args []string, deps startupDeps) (stage string, err error) {
	started, app, g, control, cleanup, logger, stage, err := startGate(args, deps)
	if err != nil {
		return stage, err
	}
	if !started {
		return "", nil
	}
	defer func() {
		g.RecordExit(err)
		g.RecordExit(control.Close())
		err = g.Err()
	}()
	logger.Info("starting gateway")
	return "", deps.runApp(app, g, cleanup)
}

func startGate(args []string, deps startupDeps) (
	started bool, app *kratos.App, g *admission.Gate, control io.Closer, cleanup func(), logger *slog.Logger, stage string, err error,
) {
	var restoreLogs func()
	defer func() {
		if r := recover(); r != nil {
			if control != nil {
				_ = control.Close()
				control = nil
			}
			started = false
			app = nil
			g = nil
			cleanup = nil
			logger = nil
			stage = stageStartupPanic
			err = errStartupPanic
		}
		if restoreLogs != nil {
			restoreLogs()
		}
	}()

	confPath, err := parseGateArgs(args)
	if err != nil {
		return false, nil, nil, nil, nil, nil, stageArguments, err
	}

	mode := os.Getenv("PANTHEON_SCHEMA_MODE")
	if mode != "" && mode != "verify" {
		return false, nil, nil, nil, nil, nil, stageMode, errors.New("gateway does not initialize schemas")
	}
	if _, err := pushv1.BroadcastCallersFromEnv(); err != nil {
		return false, nil, nil, nil, nil, nil, stageConfigRequired, err
	}
	if _, err := service.GuildEnabled(); err != nil {
		return false, nil, nil, nil, nil, nil, stageConfigRequired, err
	}

	pod := os.Getenv("PANTHEON_POD_IP")
	cluster, configured := os.LookupEnv("PANTHEON_GATE_CLUSTER_ID")
	if configured && cluster == "" {
		return false, nil, nil, nil, nil, nil, stageConfigRequired, errors.New("empty gateway cluster ID")
	}

	snap, loadStage, err := deps.loadConfig(confPath)
	if err != nil {
		return false, nil, nil, nil, nil, nil, loadStage, err
	}

	// Silence process-wide loggers and the wired logger across config validation,
	// control listen, and dependency initialization (including failure cleanup).
	restoreLogs = silenceProcessLogs()

	if err := validateRequiredConfig(snap); err != nil {
		return false, nil, nil, nil, nil, nil, stageConfigRequired, err
	}

	bc := &snap.bootstrap
	rc := &snap.registry
	sc := &snap.secret

	plan, err := server.NewDeployment(bc.Label, bc.Server, rc, pod, cluster)
	if err != nil {
		return false, nil, nil, nil, nil, nil, stageConfigRequired, err
	}

	var h *health.Server
	if plan == nil {
		h, err = gatewayHealth(bc.Server.GetHealth(), bc.Server.GetHttp().GetAddr(), pod, mode == "verify")
		if err != nil {
			return false, nil, nil, nil, nil, nil, stageConfigRequired, err
		}
	} else {
		h = health.NewServer(bc.Server.GetHealth())
		http.Endpoint(&url.URL{Scheme: "http", Host: plan.HealthAddress()})(h.Server)
	}

	if err := deps.initTime(bc.Label.Language); err != nil {
		return false, nil, nil, nil, nil, nil, stageConfigRequired, err
	}
	if err := deps.initSecurity(sc); err != nil {
		return false, nil, nil, nil, nil, nil, stageConfigRequired, err
	}

	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)
	metrics.Init(bc.Label.Service)
	compress.Init(bc.Compress.Weak, bc.Compress.Strong)

	if err := deps.initTrace(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return false, nil, nil, nil, nil, nil, stageDependencyInit, err
	}

	g = admission.New()
	control, err = deps.listen(g)
	if err != nil {
		return false, nil, nil, nil, nil, nil, stageDependencyInit, err
	}

	dh := newDeferredHandler()
	startupLogger := slog.New(dh)

	app, cleanup, err = deps.buildApp(bc.Server, bc.Label, rc, bc.Data, startupLogger, h, g, plan)
	if err != nil {
		_ = control.Close()
		control = nil
		return false, nil, nil, nil, nil, nil, stageDependencyInit, err
	}

	// Startup succeeded: restore standard log and install the real service logger
	// so normal operational logs are never swallowed.
	restoreLogs()
	restoreLogs = nil

	logger = deps.initXLog(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)
	dh.Activate(logger.Handler())
	return true, app, g, control, cleanup, logger, "", nil
}
