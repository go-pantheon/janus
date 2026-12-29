package server

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
)

const deploymentService = "janus.gate.interface"

var (
	deploymentID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	etcdDNSLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Deployment freezes the registry targets and the Gate record expected at startup.
type Deployment struct {
	cluster   uint64
	endpoints []string
	profile   string
	color     string
	node      string
	version   string
	health    string
	published map[string]bool
}

// NewDeployment leaves the local registration contract in force when cluster is empty.
func NewDeployment(l *conf.Label, s *conf.Server, rc *conf.Registry, pod, cluster string) (*Deployment, error) {
	if cluster == "" {
		return nil, nil
	}
	id, err := strconv.ParseUint(cluster, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != cluster {
		return nil, errors.New("invalid gateway etcd cluster ID")
	}
	if l.GetService() != deploymentService || !deploymentID.MatchString(l.Profile) ||
		!deploymentID.MatchString(l.Color) || !deploymentID.MatchString(l.Node) || !deploymentID.MatchString(l.Version) {
		return nil, errors.New("invalid gateway deployment labels")
	}
	ip, ok := deploymentIP(pod)
	if !ok {
		return nil, errors.New("invalid gateway pod IP")
	}
	if !tcpNetwork(s.GetHttp().GetNetwork(), ip) || !tcpNetwork(s.GetGrpc().GetNetwork(), ip) {
		return nil, errors.New("gateway network does not match pod IP")
	}
	if s.GetWs().GetPath() != "/ws" {
		return nil, errors.New("invalid gateway WebSocket path")
	}
	eps := rc.GetEtcd().GetEndpoints()
	if len(eps) == 0 || len(eps) > 16 {
		return nil, errors.New("expected 1 to 16 gateway etcd endpoints")
	}
	for i, ep := range eps {
		if !validEtcdEndpoint(ep) || slices.Contains(eps[:i], ep) {
			return nil, fmt.Errorf("invalid or duplicate gateway etcd endpoint %d", i+1)
		}
	}

	d := &Deployment{
		cluster: id, endpoints: slices.Clone(eps),
		profile: l.Profile, color: l.Color, node: l.Node, version: l.Version,
		published: make(map[string]bool, 6),
	}
	ports := make(map[uint16]bool, 6)
	for _, listener := range []struct{ name, scheme, bind, path string }{
		{"health", "http", s.GetHealth(), ""},
		{"http", "http", s.GetHttp().GetAddr(), ""},
		{"grpc", "grpc", s.GetGrpc().GetAddr(), ""},
		{"tcp", "tcp", s.GetTcp().GetAddr(), ""},
		{"ws", "ws", s.GetWs().GetAddr(), "/ws"},
		{"kcp", "kcp", s.GetKcp().GetAddr(), ""},
	} {
		addr, err := netip.ParseAddrPort(listener.bind)
		if err != nil || addr.String() != listener.bind || addr.Port() == 0 || ports[addr.Port()] {
			return nil, fmt.Errorf("invalid address or duplicate port for gateway %s", listener.name)
		}
		ports[addr.Port()] = true
		if listener.name == "health" {
			if ip.Is4() && addr.Addr() == netip.IPv4Unspecified() {
				addr = netip.AddrPortFrom(ip, addr.Port())
			}
			d.health = addr.String()
		}
		if addr.Addr() != ip {
			return nil, fmt.Errorf("gateway %s must bind to the pod IP", listener.name)
		}
		d.published[listener.scheme+"://"+addr.String()+listener.path] = true
	}
	return d, nil
}

func deploymentIP(host string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(host)
	return ip, err == nil && ip.IsGlobalUnicast() && !ip.Is4In6() && ip.Zone() == "" && ip.String() == host
}

func validEtcdEndpoint(ep string) bool {
	host, port, err := net.SplitHostPort(ep)
	if err != nil || net.JoinHostPort(host, port) != ep {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return false
	}
	if _, ok := deploymentIP(host); ok {
		return true
	}
	// Never reinterpret an invalid or disallowed IPv4 literal as a DNS name.
	if len(host) > 253 || strings.Trim(host, "0123456789.") == "" || host == "localhost" {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !etcdDNSLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// HealthAddress returns the published health address, even for a wildcard bind.
func (d *Deployment) HealthAddress() string {
	return d.health
}

func (d *Deployment) matches(si *registry.ServiceInstance) bool {
	if d == nil {
		return validGateInstance(si)
	}
	if si == nil || !gateBoot.MatchString(si.ID) || si.Name != deploymentService || si.Version != d.version ||
		!maps.Equal(si.Metadata, map[string]string{
			"svc": deploymentService, "ver": d.version, "profile": d.profile,
			"color": d.color, "node": d.node, "pantheon.boot": si.ID,
		}) || len(si.Endpoints) != 6 {
		return false
	}
	remaining := maps.Clone(d.published)
	for _, ep := range si.Endpoints {
		if !remaining[ep] {
			return false
		}
		delete(remaining, ep)
	}
	return true
}

func tcpNetwork(network string, ip netip.Addr) bool {
	return network == "" || network == "tcp" || network == "tcp4" && ip.Is4() || network == "tcp6" && ip.Is6()
}
