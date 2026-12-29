package server

import (
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/stretchr/testify/require"
)

const deploymentPod = "10.0.0.7"

func deploymentConfig(pod string) (*conf.Label, *conf.Server, *conf.Registry) {
	l := &conf.Label{
		Service: "janus.gate.interface", Profile: "stage-west", Color: "blue",
		Node: "gate-east-7", Version: "v1.2.3",
	}
	s := &conf.Server{
		Health: net.JoinHostPort(pod, "18000"),
		Http:   &conf.Server_HTTP{Addr: net.JoinHostPort(pod, "18100")},
		Grpc:   &conf.Server_GRPC{Addr: net.JoinHostPort(pod, "19100")},
		Tcp:    &conf.Server_TCP{Addr: net.JoinHostPort(pod, "17001")},
		Ws:     &conf.Server_WebSocket{Addr: net.JoinHostPort(pod, "17002"), Path: "/ws"},
		Kcp:    &conf.Server_KCP{Addr: net.JoinHostPort(pod, "17003")},
	}
	rc := &conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{
		"etcd-1.svc.cluster.local:2379", "10.0.0.8:2379", "[fd00::9]:2379",
	}}}
	return l, s, rc
}

func deploymentInstance(host string) *registry.ServiceInstance {
	id := strings.Repeat("A", 26)
	return &registry.ServiceInstance{
		ID: id, Name: "janus.gate.interface", Version: "v1.2.3",
		Metadata: map[string]string{
			"svc": "janus.gate.interface", "profile": "stage-west", "ver": "v1.2.3",
			"color": "blue", "node": "gate-east-7", "pantheon.boot": id,
		},
		Endpoints: []string{
			"tcp://" + host + ":17001", "http://" + host + ":18100", "ws://" + host + ":17002/ws",
			"grpc://" + host + ":19100", "kcp://" + host + ":17003", "http://" + host + ":18000",
		},
	}
}

func TestDeploymentLocal(t *testing.T) {
	t.Parallel()
	d, err := NewDeployment(nil, nil, nil, "", "")
	require.NoError(t, err)
	require.Nil(t, d)
	require.True(t, d.matches(gateInstance(strings.Repeat("A", 26), "gate-a")))
	require.False(t, d.matches(deploymentInstance(deploymentPod)))
	require.False(t, d.matches(nil))
}

func TestDeploymentSnapshot(t *testing.T) {
	t.Parallel()
	l, s, rc := deploymentConfig(deploymentPod)
	s.Health = "0.0.0.0:18000"
	d, err := NewDeployment(l, s, rc, deploymentPod, "18446744073709551615")
	require.NoError(t, err)
	l.Service, l.Profile, l.Color, l.Node, l.Version = "", "", "", "", ""
	s.Health, s.Http.Addr, s.Grpc.Addr, s.Tcp.Addr, s.Ws.Addr, s.Ws.Path, s.Kcp.Addr = "", "", "", "", "", "", ""
	rc.Etcd.Endpoints[0] = "other:2379"
	require.Equal(t, uint64(math.MaxUint64), d.cluster)
	require.Equal(t, []string{"etcd-1.svc.cluster.local:2379", "10.0.0.8:2379", "[fd00::9]:2379"}, d.endpoints)
	require.Equal(t, "10.0.0.7:18000", d.HealthAddress())
	si := deploymentInstance(deploymentPod)
	require.True(t, d.matches(si))
	slices.Reverse(si.Endpoints)
	require.True(t, d.matches(si))
	si.Endpoints[0] = "http://0.0.0.0:18000"
	require.False(t, d.matches(si))
}

func TestDeploymentIPv6(t *testing.T) {
	t.Parallel()
	const pod = "fd00::7"
	l, s, rc := deploymentConfig(pod)
	d, err := NewDeployment(l, s, rc, pod, "1")
	require.NoError(t, err)
	require.Equal(t, "[fd00::7]:18000", d.HealthAddress())
	require.True(t, d.matches(deploymentInstance("[fd00::7]")))
	require.False(t, d.matches(deploymentInstance("fd00::7")))
	for _, bind := range []string{"[::]:18000", "0.0.0.0:18000", "[fd00:0::7]:18000", "[fd00::7%en0]:18000"} {
		s.Health = bind
		_, err := NewDeployment(l, s, rc, pod, "1")
		require.Error(t, err, bind)
	}
}

func TestDeploymentIdentity(t *testing.T) {
	t.Parallel()
	l, s, rc := deploymentConfig(deploymentPod)
	for _, id := range []string{"0", "01", "+1", "-1", "1 ", " 1", "0x1", "1_0", "18446744073709551616"} {
		d, err := NewDeployment(l, s, rc, deploymentPod, id)
		require.Error(t, err, id)
		require.Nil(t, d)
	}
	for _, label := range []*string{&l.Profile, &l.Color, &l.Node, &l.Version} {
		original := *label
		for _, bad := range []string{"", ".", "..", "gate/7", "bad\x00id", "a b", "id\n", "颜色", strings.Repeat("a", 65)} {
			*label = bad
			_, err := NewDeployment(l, s, rc, deploymentPod, "1")
			require.Error(t, err, bad)
		}
		*label = original
	}
	l.Service = "janus.gate.service"
	_, err := NewDeployment(l, s, rc, deploymentPod, "1")
	require.Error(t, err)
}

func TestDeploymentListeners(t *testing.T) {
	t.Parallel()
	for _, pod := range []string{
		"", "gate.local", "10.0.00.7", "127.0.0.1", "0.0.0.0", "169.254.0.1", "224.0.0.1",
		"::", "::1", "fe80::1", "::ffff:10.0.0.7", "fd00::7%en0", "fd00:0::7", "FD00::7",
	} {
		l, s, rc := deploymentConfig(pod)
		_, err := NewDeployment(l, s, rc, pod, "1")
		require.Error(t, err, pod)
	}
	l, s, rc := deploymentConfig(deploymentPod)
	for _, network := range []string{"unix", "tcp6"} {
		s.Grpc.Network = network
		_, err := NewDeployment(l, s, rc, deploymentPod, "1")
		require.Error(t, err)
	}
	s.Grpc.Network = "tcp4"
	addrs := []*string{&s.Health, &s.Http.Addr, &s.Grpc.Addr, &s.Tcp.Addr, &s.Ws.Addr, &s.Kcp.Addr}
	for i, addr := range addrs {
		original := *addr
		for _, bad := range []string{
			"", "10.0.0.8:80", "10.0.0.7:0", "10.0.0.7:080", "10.0.0.7:+80", "10.0.0.7:65536",
			"[10.0.0.7]:80", "10.0.0.7:80/", *addrs[(i+1)%len(addrs)],
		} {
			*addr = bad
			_, err := NewDeployment(l, s, rc, deploymentPod, "1")
			require.Errorf(t, err, "listener %d accepted %q", i, bad)
		}
		if i != 0 {
			*addr = "0.0.0.0:80"
			_, err := NewDeployment(l, s, rc, deploymentPod, "1")
			require.Error(t, err)
		}
		*addr = original
	}
	for _, path := range []string{"", "/", "/ws/", "/ws?debug"} {
		s.Ws.Path = path
		_, err := NewDeployment(l, s, rc, deploymentPod, "1")
		require.Error(t, err, path)
	}
}

func TestDeploymentEtcd(t *testing.T) {
	t.Parallel()
	l, s, rc := deploymentConfig(deploymentPod)
	rc.Etcd.Endpoints = nil
	for i := range 18 {
		_, err := NewDeployment(l, s, rc, deploymentPod, "1")
		if i == 0 || i > 16 {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		rc.Etcd.Endpoints = append(rc.Etcd.Endpoints, "etcd-"+strconv.Itoa(i)+":2379")
	}
	for _, ep := range []string{
		"etcd:2379", "", ":2379", "etcd", "etcd:0", "etcd:65536", "etcd:02379", "etcd:+1",
		"http://etcd:2379", "user@etcd:2379", "etcd:2379/", "ETCD:2379", "etcd.:2379",
		"etcd..svc:2379", "bad_host:2379", "-bad:2379", "bad-:2379", "[etcd]:2379",
		strings.Repeat("a", 64) + ":2379", strings.Repeat(strings.Repeat("a", 63)+".", 4) + "net:2379",
		"127.0.0.1:2379", "0.0.0.0:2379", "10.0.0.01:2379", "999.0.0.1:2379", "[10.0.0.8]:2379",
		"[::1]:2379", "[::ffff:10.0.0.8]:2379", "[fd00::8%en0]:2379", "[fd00:0::8]:2379",
	} {
		rc.Etcd.Endpoints = []string{"etcd:2379", "etcd2:2379", ep}
		_, err := NewDeployment(l, s, rc, deploymentPod, "1")
		require.Errorf(t, err, "accepted %q", ep)
	}
}

func TestDeploymentMatches(t *testing.T) {
	t.Parallel()
	l, s, rc := deploymentConfig(deploymentPod)
	d, err := NewDeployment(l, s, rc, deploymentPod, "1")
	require.NoError(t, err)
	require.False(t, d.matches(nil))
	require.False(t, d.matches(gateInstance(strings.Repeat("A", 26), "gate-a")))
	for key := range deploymentInstance(deploymentPod).Metadata {
		si := deploymentInstance(deploymentPod)
		si.Metadata[key] = strings.Repeat("B", 26)
		require.False(t, d.matches(si), key)
		delete(si.Metadata, key)
		require.False(t, d.matches(si), key)
	}
	for i := range deploymentInstance(deploymentPod).Endpoints {
		si := deploymentInstance(deploymentPod)
		si.Endpoints[i] = si.Endpoints[(i+1)%6]
		require.False(t, d.matches(si))
	}
	for i, mutate := range []func(*registry.ServiceInstance){
		func(si *registry.ServiceInstance) { si.ID, si.Metadata["pantheon.boot"] = "invalid", "invalid" },
		func(si *registry.ServiceInstance) { si.Name = "janus.gate.service" },
		func(si *registry.ServiceInstance) { si.Version = "v0.0.1" },
		func(si *registry.ServiceInstance) { si.Metadata["extra"] = "" },
		func(si *registry.ServiceInstance) { si.Endpoints = si.Endpoints[1:] },
		func(si *registry.ServiceInstance) { si.Endpoints = append(si.Endpoints, si.Endpoints[0]) },
		func(si *registry.ServiceInstance) { si.Endpoints[2] = "ws://10.0.0.7:17002" },
		func(si *registry.ServiceInstance) { si.Endpoints[3] += "?debug" },
	} {
		si := deploymentInstance(deploymentPod)
		mutate(si)
		require.False(t, d.matches(si), i)
	}
	require.True(t, d.matches(deploymentInstance(deploymentPod)))
}
