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
	"github.com/go-pantheon/janus/app/gate/internal/router"
	"github.com/go-pantheon/janus/app/gate/internal/server"
	pushv1 "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
	"github.com/redis/go-redis/v9"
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

var (
	errStartupPanic        = errors.New("gateway startup panic")
	startupLogMu           sync.Mutex
	installRedisLoggerOnce sync.Once
)

// safeRedisLogger replaces go-redis's independent stderr logger once before any
// Redis client is constructed. It never formats raw addresses, DSNs, or errors.
type safeRedisLogger struct{}

func (safeRedisLogger) Printf(ctx context.Context, _ string, _ ...any) {
	slog.WarnContext(ctx, "redis client event")
}

func installSafeRedisLogger() {
	installRedisLoggerOnce.Do(func() {
		redis.SetLogger(safeRedisLogger{})
	})
}

func writeStartupFailure(w io.Writer, stage string) {
	if stage == "" {
		stage = stageDependencyInit
	}
	_, _ = fmt.Fprintf(w, "%s startup failed stage=%s\n", startupServiceName, stage)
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

type gateRuntime struct {
	app     *kratos.App
	gate    *admission.Gate
	control io.Closer
	cleanup func()
	logGate *startupLogGate
}

// startupLogGate keeps process-wide and wired loggers silent until registration
// and Kratos AfterStart succeed, then opens normal runtime logging atomically.
type startupLogGate struct {
	dh       *deferredHandler
	prevSlog *slog.Logger
	prevStd  io.Writer
	initLog  func() *slog.Logger

	openOnce sync.Once
	opened   atomic.Bool
	panicked atomic.Bool
	restored atomic.Bool
}

func newStartupLogGate(initLog func() *slog.Logger) *startupLogGate {
	g := &startupLogGate{initLog: initLog}
	g.dh = newDeferredHandler(g)
	g.silenceAndCapture()
	return g
}

func (g *startupLogGate) silenceAndCapture() {
	startupLogMu.Lock()
	g.prevSlog = slog.Default()
	g.prevStd = log.Writer()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	startupLogMu.Unlock()
}

func (g *startupLogGate) silenceAgain() {
	startupLogMu.Lock()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	startupLogMu.Unlock()
}

func (g *startupLogGate) RestoreIfClosed() {
	if g == nil || g.opened.Load() {
		return
	}
	if !g.restored.CompareAndSwap(false, true) {
		return
	}
	startupLogMu.Lock()
	slog.SetDefault(g.prevSlog)
	log.SetOutput(g.prevStd)
	startupLogMu.Unlock()
}

func (g *startupLogGate) Open() (err error) {
	if g == nil {
		return nil
	}
	g.openOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				g.silenceAgain()
				g.panicked.Store(true)
				err = errStartupPanic
			}
		}()
		startupLogMu.Lock()
		slog.SetDefault(g.prevSlog)
		log.SetOutput(g.prevStd)
		startupLogMu.Unlock()

		logger := g.initLog()
		g.dh.Activate(logger.Handler())
		g.opened.Store(true)
		logger.Info("starting gateway")
	})
	if g.panicked.Load() {
		return errStartupPanic
	}
	return err
}

func (g *startupLogGate) Opened() bool {
	return g != nil && g.opened.Load()
}

func (g *startupLogGate) Panicked() bool {
	return g != nil && g.panicked.Load()
}

func activateRuntimeLogger(logger *slog.Logger) error {
	if logger == nil {
		return nil
	}
	dh, ok := logger.Handler().(*deferredHandler)
	if !ok || dh.gate == nil {
		return nil
	}
	return dh.gate.Open()
}

// deferredHandler discards logs until startupLogGate opens and atomically
// switches itself and any pre-derived WithAttrs/WithGroup children to xlog.
type deferredHandler struct {
	root   *atomic.Pointer[slog.Handler]
	gate   *startupLogGate
	parent *deferredHandler
	attrs  []slog.Attr
	group  string
	bound  atomic.Pointer[slog.Handler]
}

func newDeferredHandler(gate *startupLogGate) *deferredHandler {
	return &deferredHandler{root: new(atomic.Pointer[slog.Handler]), gate: gate}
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
		gate:   h.gate,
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
		gate:   h.gate,
		parent: h,
		group:  name,
	}
}

func loadGateConfig(confPath string) (*gateSnapshot, string, error) {
	absPath, err := filepath.Abs(confPath)
	if err != nil {
		return nil, stageConfigLoad, err
	}
	c := newSnapshotConfig(
		env.NewSource(profile.OrgPrefix),
		file.NewSource(absPath),
	)
	return loadGateConfigHandle(c)
}

func loadGateConfigHandle(c configHandle) (*gateSnapshot, string, error) {
	startupLogMu.Lock()
	prevSlog := slog.Default()
	prevStd := log.Writer()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)
	defer func() {
		slog.SetDefault(prevSlog)
		log.SetOutput(prevStd)
		startupLogMu.Unlock()
	}()

	if err := c.Load(); err != nil {
		_ = c.Close()
		return nil, stageConfigLoad, err
	}
	snap := &gateSnapshot{}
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

// validateRequiredConfig guards only structural sections directly dereferenced
// by startup and wiring so baseline-compatible local configs keep working.
func validateRequiredConfig(snap *gateSnapshot) error {
	bc := &snap.bootstrap
	if bc.Label == nil || bc.Trace == nil || bc.Log == nil || bc.Compress == nil {
		return errors.New("missing gateway bootstrap configuration")
	}
	if err := router.ValidateServiceName(bc.Label.Service); err != nil {
		return errors.New("invalid gateway label service")
	}
	if !service.ValidBroadcastColor(bc.Label.Color) {
		return errors.New("invalid gateway label color")
	}
	if !service.ValidAuthZone(bc.Label.Zone) {
		return errors.New("invalid gateway label zone")
	}
	if bc.Server == nil || bc.Server.Tcp == nil || bc.Server.Ws == nil ||
		bc.Server.Kcp == nil || bc.Server.Http == nil || bc.Server.Grpc == nil {
		return errors.New("missing gateway server configuration")
	}
	if bc.Data == nil || bc.Data.Redis == nil || strings.TrimSpace(bc.Data.Redis.Addr) == "" {
		return errors.New("missing gateway data configuration")
	}
	if bc.Data.GatewayRouteTableAliveDuration != nil && bc.Data.GatewayRouteTableAliveDuration.AsDuration() < 0 {
		return errors.New("invalid gateway route table ttl")
	}
	if snap.registry.Etcd == nil || len(snap.registry.Etcd.Endpoints) == 0 {
		return errors.New("missing gateway registry configuration")
	}
	return nil
}

type startupDeps struct {
	loadConfig   func(string) (*gateSnapshot, string, error)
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
		initSecurity: security.Init,
		initTrace:    trace.Init,
		initXLog:     xlog.Init,
		listen: func(g *admission.Gate) (io.Closer, error) {
			c, err := g.Listen()
			if err != nil {
				return nil, err
			}
			return c, nil
		},
		buildApp: initApp,
		runApp:   runApp,
	}
}

func runGate(args []string, deps startupDeps) (stage string, err error) {
	installSafeRedisLogger()

	rt, stage, err := startGate(args, deps)
	if err != nil || rt == nil {
		return stage, err
	}
	defer func() {
		if r := recover(); r != nil {
			if !rt.logGate.Opened() {
				rt.logGate.silenceAgain()
				if rt.cleanup != nil {
					rt.cleanup()
				}
				_ = rt.control.Close()
				rt.logGate.RestoreIfClosed()
				stage = stageStartupPanic
				err = errStartupPanic
				return
			}
			panic(r)
		}
		rt.gate.RecordExit(err)
		rt.gate.RecordExit(rt.control.Close())
		err = rt.gate.Err()
		if !rt.logGate.Opened() {
			rt.logGate.RestoreIfClosed()
			if rt.logGate.Panicked() {
				stage = stageStartupPanic
				if err == nil {
					err = errStartupPanic
				}
			} else if err != nil {
				stage = stageDependencyInit
			}
		}
	}()
	err = deps.runApp(rt.app, rt.gate, rt.cleanup)
	return "", err
}

func parseStartupEnv() (mode, pod, cluster, stage string, err error) {
	mode = os.Getenv("PANTHEON_SCHEMA_MODE")
	if mode != "" && mode != "verify" {
		return "", "", "", stageMode, errors.New("gateway does not initialize schemas")
	}
	sidCfg, err := service.ResolveServerIDFromEnv()
	if err != nil {
		return "", "", "", stageConfigRequired, err
	}
	multiSID, err := service.MultiSIDEnabled()
	if err != nil {
		return "", "", "", stageConfigRequired, err
	}
	if _, err := service.ResolveProfileTargetsFromEnv(sidCfg.ID, multiSID); err != nil {
		return "", "", "", stageConfigRequired, err
	}
	if _, err := pushv1.BroadcastCallersFromEnv(); err != nil {
		return "", "", "", stageConfigRequired, err
	}
	if _, err := service.GuildEnabled(); err != nil {
		return "", "", "", stageConfigRequired, err
	}
	pod = os.Getenv("PANTHEON_POD_IP")
	cluster, configured := os.LookupEnv("PANTHEON_GATE_CLUSTER_ID")
	if configured && cluster == "" {
		return "", "", "", stageConfigRequired, errors.New("empty gateway cluster ID")
	}
	return mode, pod, cluster, "", nil
}

func resolveGatePlan(bc *conf.Bootstrap, rc *conf.Registry, mode, pod, cluster string) (*server.Deployment, *health.Server, error) {
	plan, err := server.NewDeployment(bc.Label, bc.Server, rc, pod, cluster)
	if err != nil {
		return nil, nil, err
	}
	if plan == nil {
		h, err := gatewayHealth(bc.Server.GetHealth(), bc.Server.GetHttp().GetAddr(), pod, mode == "verify")
		if err != nil {
			return nil, nil, err
		}
		return nil, h, nil
	}
	h := health.NewServer(bc.Server.GetHealth())
	http.Endpoint(&url.URL{Scheme: "http", Host: plan.HealthAddress()})(h.Server)
	return plan, h, nil
}

func startGate(args []string, deps startupDeps) (rt *gateRuntime, stage string, err error) {
	var (
		control io.Closer
		cleanup func()
		logGate *startupLogGate
		commit  bool
	)
	defer func() {
		if r := recover(); r != nil {
			if logGate != nil {
				logGate.silenceAgain()
			}
			rt = nil
			stage = stageStartupPanic
			err = errStartupPanic
		}
		if !commit {
			if cleanup != nil {
				cleanup()
			}
			if control != nil {
				_ = control.Close()
			}
			if logGate != nil {
				logGate.RestoreIfClosed()
			}
		}
	}()

	flags := flag.NewFlagSet(startupServiceName, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	confPath := flags.String("conf", defaultConfPath, "config path, eg: -conf config.yaml")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(os.Stdout)
			flags.Usage()
			return nil, "", nil
		}
		return nil, stageArguments, errors.New("invalid gateway arguments")
	}
	if flags.NArg() != 0 {
		return nil, stageArguments, errors.New("invalid gateway arguments")
	}

	mode, pod, cluster, envStage, err := parseStartupEnv()
	if err != nil {
		return nil, envStage, err
	}

	snap, loadStage, err := deps.loadConfig(*confPath)
	if err != nil {
		return nil, loadStage, err
	}

	bc := &snap.bootstrap
	rc := &snap.registry
	sc := &snap.secret

	// Keep process loggers silent across validation, security/time/trace init,
	// control listen, dependency wiring, and app.Run until registration + AfterStart succeed.
	logGate = newStartupLogGate(func() *slog.Logger {
		return deps.initXLog(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)
	})

	if err := validateRequiredConfig(snap); err != nil {
		return nil, stageConfigRequired, err
	}

	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)
	if err := xtime.InitSimple(bc.Label.Language); err != nil {
		return nil, stageConfigRequired, err
	}

	plan, h, err := resolveGatePlan(bc, rc, mode, pod, cluster)
	if err != nil {
		return nil, stageConfigRequired, err
	}

	if err := deps.initSecurity(sc); err != nil {
		return nil, stageConfigRequired, err
	}
	if err := deps.initTrace(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return nil, stageDependencyInit, err
	}

	metrics.Init(bc.Label.Service)
	compress.Init(bc.Compress.Weak, bc.Compress.Strong)

	g := admission.New()
	c, err := deps.listen(g)
	if err != nil {
		return nil, stageDependencyInit, err
	}
	control = c

	var app *kratos.App
	app, cleanup, err = deps.buildApp(bc.Server, bc.Label, rc, bc.Data, slog.New(logGate.dh), h, g, plan)
	if err != nil {
		return nil, stageDependencyInit, err
	}

	commit = true
	return &gateRuntime{app: app, gate: g, control: control, cleanup: cleanup, logGate: logGate}, "", nil
}
