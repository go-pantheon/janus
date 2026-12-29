package main

import (
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/trace"
	"github.com/go-pantheon/fabrica-kit/xlog"
	"github.com/go-pantheon/fabrica-net/http/health"
	kcp "github.com/go-pantheon/fabrica-net/kcp/server"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	ws "github.com/go-pantheon/fabrica-net/websocket/server"
	"github.com/go-pantheon/fabrica-util/compress"
	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	"github.com/go-pantheon/janus/app/gate/internal/server"
	pushv1 "github.com/go-pantheon/janus/app/gate/internal/service/push/v1"
)

var (
	flagConf string
)

func init() {
	flag.StringVar(&flagConf, "conf", "app/gate/configs", "config path, eg: -conf config.yaml")
}

func newApp(logger *slog.Logger,
	ts *tcp.Server, ws *ws.Server, ks *kcp.Server, hs *http.Server, gs *grpc.Server, health *health.Server,
	label *conf.Label, rr *server.Registration, g *admission.Gate,
) (*kratos.App, error) {
	md := map[string]string{
		profile.ServiceKey: label.Service,
		profile.ProfileKey: label.Profile,
		profile.VersionKey: label.Version,
		profile.ColorKey:   label.Color,
		profile.NodeKey:    label.Node,
		"pantheon.boot":    g.ID(),
	}

	url, err := gs.Endpoint()
	if err != nil {
		return nil, err
	}

	profile.SetGRPCEndpoint(url)
	health.HandleFunc("/readyz", g.Readyz)

	return kratos.New(
		kratos.Name(label.Service),
		kratos.ID(g.ID()),
		kratos.Version(label.Version),
		kratos.Metadata(md),
		kratos.Logger(logger),
		kratos.Server(rr.Peer(health), rr.Listener(ts), rr.Listener(ws), rr.Listener(ks), rr.Peer(hs), rr.Peer(gs), rr),
		kratos.BeforeStop(g.BeforeStop),
		kratos.AfterStop(g.AfterStop),
		kratos.StopTimeout(30*time.Second),
	), nil
}

func gatewayHealth(bind, business, pod string, formal bool) (*health.Server, error) {
	if !formal && pod == "" && bind != "0.0.0.0:8000" {
		return health.NewServer(bind), nil
	}
	ip, err := netip.ParseAddr(pod)
	if err != nil || !ip.IsGlobalUnicast() || ip.Zone() != "" || ip.Is4In6() || ip.String() != pod {
		return nil, errors.New("invalid gateway pod IP")
	}
	host := net.JoinHostPort(pod, "8000")
	wildcard := ip.Is4() && bind == "0.0.0.0:8000"
	if business != net.JoinHostPort(pod, "8100") || bind != host && !wildcard {
		return nil, errors.New("invalid gateway health or business address")
	}
	h := health.NewServer(bind)
	// Kratos Endpoint still binds the listener first. Only skip its NIC lookup.
	http.Endpoint(&url.URL{Scheme: "http", Host: host})(h.Server)
	return h, nil
}

func main() {
	if err := run(); err != nil {
		slog.Error("gateway command failed")
		os.Exit(1)
	}
}

func run() (err error) {
	if len(os.Args) > 1 && (os.Args[1] == "-drain-status" || os.Args[1] == "-drain") {
		return admission.Command(os.Args[1:])
	}
	flag.Parse()
	if flag.NArg() != 0 {
		return errors.New("unexpected gateway arguments")
	}
	if mode := os.Getenv("PANTHEON_SCHEMA_MODE"); mode != "" && mode != "verify" {
		return errors.New("gateway does not initialize schemas")
	}
	if _, err := pushv1.BroadcastCallersFromEnv(); err != nil {
		return err
	}
	if _, err := service.GuildEnabled(); err != nil {
		return err
	}
	g := admission.New()
	control, err := g.Listen()
	if err != nil {
		return err
	}
	defer func() {
		g.RecordExit(err)
		g.RecordExit(control.Close())
		err = g.Err()
	}()

	flagConf, err = filepath.Abs(flagConf)
	if err != nil {
		return err
	}

	c := config.New(
		config.WithSource(
			env.NewSource(profile.OrgPrefix),
			file.NewSource(flagConf),
		),
	)
	defer func() { g.RecordExit(c.Close()) }()

	if err := c.Load(); err != nil {
		return err
	}

	var bc conf.Bootstrap

	if err := c.Scan(&bc); err != nil {
		return err
	}

	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)

	if err := xtime.InitSimple(bc.Label.Language); err != nil {
		return err
	}

	var rc conf.Registry

	if err := c.Scan(&rc); err != nil {
		return err
	}

	pod := os.Getenv("PANTHEON_POD_IP")
	cluster, configured := os.LookupEnv("PANTHEON_GATE_CLUSTER_ID")
	if configured && cluster == "" {
		return errors.New("empty gateway cluster ID")
	}
	plan, err := server.NewDeployment(bc.Label, bc.Server, &rc, pod, cluster)
	if err != nil {
		slog.Error("invalid gateway deployment", "reason", err)
		return err
	}

	var sc conf.Secret

	if err := c.Scan(&sc); err != nil {
		return err
	}

	if err := security.Init(&sc); err != nil {
		return err
	}

	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return err
	}

	metrics.Init(bc.Label.Service)
	compress.Init(bc.Compress.Weak, bc.Compress.Strong)

	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)

	var h *health.Server
	if plan == nil {
		h, err = gatewayHealth(bc.Server.GetHealth(), bc.Server.GetHttp().GetAddr(), pod, os.Getenv("PANTHEON_SCHEMA_MODE") == "verify")
		if err != nil {
			return err
		}
	} else {
		h = health.NewServer(bc.Server.GetHealth())
		http.Endpoint(&url.URL{Scheme: "http", Host: plan.HealthAddress()})(h.Server)
	}
	app, cleanup, err := initApp(bc.Server, bc.Label, &rc, bc.Data, logger, h, g, plan)
	if err != nil {
		return err
	}
	logger.Info("starting gateway")
	return runApp(app, g, cleanup)
}

func runApp(app *kratos.App, g *admission.Gate, cleanup func()) error {
	g.RecordExit(app.Run())
	cleanup()
	return g.Err()
}
