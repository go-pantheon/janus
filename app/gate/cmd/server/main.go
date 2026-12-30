package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/http/health"
	kcp "github.com/go-pantheon/fabrica-net/kcp/server"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	ws "github.com/go-pantheon/fabrica-net/websocket/server"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/server"
)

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
	rr.OnRegistered(func() error {
		return activateRuntimeLogger(logger)
	})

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
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "-drain-status" || args[0] == "-drain") {
		if err := admission.Command(args); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "gate command failed")
			os.Exit(1)
		}
		return
	}
	stage, err := runGate(args, defaultStartupDeps())
	if err != nil {
		if stage != "" {
			writeStartupFailure(os.Stderr, stage)
		} else {
			_, _ = fmt.Fprintln(os.Stderr, "gate command failed")
		}
		os.Exit(1)
	}
}

func runApp(app *kratos.App, g *admission.Gate, cleanup func()) error {
	g.RecordExit(app.Run())
	cleanup()
	return g.Err()
}
