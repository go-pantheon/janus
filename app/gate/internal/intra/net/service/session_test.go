package service

import (
	"context"
	"crypto/rand"
	"crypto/x509/pkix"
	"encoding/base64"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/tunnels/base"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	binding "github.com/go-pantheon/janus/gen/api/server/binding/v1"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	player "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
)

var tokenCipher = sync.OnceValues(func() (*aes.Cipher, error) {
	cert, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "session-test"}, 1)
	if err != nil {
		return nil, err
	}
	pem, err := certificate.ExportPriToPEM(cert.KeyPair.Pri)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	rand.Read(key)
	if err := security.Init(&conf.Secret{AccountAesKey: string(key), ServerCertPrivateKey: string(pem), ClientCert: string(cert.CertPEM)}); err != nil {
		return nil, err
	}
	return aes.NewAESCipher(key)
})

func authenticate(t *testing.T, s *Service, ctx context.Context, uid int64, color string) xnet.Session {
	t.Helper()
	c, err := tokenCipher()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c.Encrypt(encode(t, &gate.AuthToken{AccountId: uid, Color: color, ServerId: 5, Location: 1, Status: 1, Timeout: time.Now().Add(time.Minute).Unix()}))
	if err != nil {
		t.Fatal(err)
	}
	body := encode(t, &msg.CSHandshake{Token: base64.URLEncoding.EncodeToString(raw), Timestamp: time.Now().Unix()})
	_, ss, err := s.Auth(ctx, encode(t, &pkt.Packet{Seq: int32(seq.SystemSeq_Handshake), Data: body, ConnId: 7}))
	if err != nil {
		t.Fatal(err)
	}
	return ss
}

type sessionClient struct {
	opens            atomic.Int32
	entered, release chan struct{}
}

func (c *sessionClient) Tunnel(_ context.Context, _ ...grpc.CallOption) (player.TunnelService_TunnelClient, error) {
	return &sessionStream{client: c, first: c.opens.Add(1) == 1}, nil
}

type sessionStream struct {
	player.TunnelService_TunnelClient
	client *sessionClient
	first  bool
	hello  *player.TunnelRequest
}

func (s *sessionStream) SendMsg(v any) error {
	if s.hello == nil {
		s.hello = v.(*player.TunnelRequest)
	}
	return nil
}
func (s *sessionStream) RecvMsg(v any) error {
	if s.first && s.client.entered != nil {
		close(s.client.entered)
		<-s.client.release
	}
	e := s.hello.Envelope
	out := v.(*player.TunnelResponse)
	out.Obj = e.Uid
	out.Envelope = &binding.Envelope{Bind: true, Uid: e.Uid, Session: e.Session, Epoch: 1, BootId: "A", ActivationId: "activation"}
	return nil
}

func sessionService(client *sessionClient) *Service {
	s, err := NewGatewayServiceForDomain(slog.New(slog.DiscardHandler), &conf.Label{}, nil, client, new(captureClient), nil, 5, "blue", 1)
	if err != nil {
		panic(err)
	}
	return s
}

func openSession(t *testing.T, s *Service, ss xnet.Session) xnet.AppTunnel {
	t.Helper()
	link, err := s.CreateAppTunnel(t.Context(), ss, int32(tunnels.PlayerTunnelType), ss.UID(), routeWorker{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := link.(xnet.GuardedAppTunnel); !ok {
		t.Fatal("session wrapper hid the write guard")
	}
	return link
}

func issue(link xnet.AppTunnel) error {
	cmd := link.PacketToTunnelMsg(&pkt.Packet{Obj: link.OID(), Mod: 1, Seq: 1})
	if fail, ok := cmd.(*base.Rejected); ok {
		return fail.Err
	}
	return link.CSHandle(cmd)
}

func TestOldWorkerCannotRebuild(t *testing.T) {
	t.Parallel()
	client := new(sessionClient)
	s := sessionService(client)
	old := authenticate(t, s, t.Context(), 17, "blue")
	if err := s.OnConnected(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	a := openSession(t, s, old)
	current := authenticate(t, s, t.Context(), 17, "blue")
	if err := s.OnConnected(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	b := openSession(t, s, current)
	if err := s.Tick(t.Context(), old); err == nil {
		t.Fatal("retired session renewed its route")
	}
	if err := s.Handle(t.Context(), old, captureManager{c: new(captureTunnel)}, encode(t, &pkt.Packet{Mod: int32(mod.ModuleID_User)})); err == nil {
		t.Fatal("retired session bypassed the entry check")
	}
	if issue(a) == nil {
		t.Fatal("old binding still issued commands")
	}
	if err := a.OnStop(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	// Fabrica retries CreateAppTunnel on the same session after a tunnel stops.
	if _, err := s.CreateAppTunnel(t.Context(), old, int32(tunnels.PlayerTunnelType), 17, routeWorker{}); err == nil {
		t.Error("old worker reopened a player stream")
	}
	if client.opens.Load() != 2 || issue(b) != nil {
		t.Fatal("late reconstruction displaced the new session")
	}
}

func TestLateOnConnected(t *testing.T) {
	t.Parallel()
	s := sessionService(new(sessionClient))
	a := authenticate(t, s, t.Context(), 17, "blue")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	b := authenticate(t, s, ctx, 17, "blue")
	if err := s.OnConnected(ctx, b); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := s.OnConnected(t.Context(), a); err == nil {
		t.Fatal("older handshake became current after the winner disconnected")
	}
}

func TestConnectionIsolationAndReconnect(t *testing.T) {
	t.Parallel()
	s := sessionService(new(sessionClient))
	other := sessionService(new(sessionClient))
	bare := xnet.NewSession(17, "blue", 1)
	if _, err := s.CreateAppTunnel(t.Context(), bare, int32(tunnels.RoomTunnelType), 72, routeWorker{}); err == nil {
		t.Fatal("gateway accepted an unauthenticated session")
	}
	connect := func(s *Service, uid int64, color string) xnet.Session {
		t.Helper()
		ss := authenticate(t, s, t.Context(), uid, color)
		if err := s.OnConnected(t.Context(), ss); err != nil {
			t.Fatal(err)
		}
		return ss
	}
	old := connect(s, 17, "blue")
	link := openSession(t, s, old)
	green := s.routes.Authenticated(t.Context(), xnet.NewSession(17, "green", 1, xnet.WithSID(5)))
	if err := s.OnConnected(t.Context(), green); err != nil {
		t.Fatal(err)
	}
	neighbors := []xnet.AppTunnel{
		openSession(t, s, connect(s, 82, "blue")),
		openSession(t, s, green),
		openSession(t, other, connect(other, 17, "blue")),
	}
	lazy, err := s.CreateAppTunnel(t.Context(), old, int32(tunnels.RoomTunnelType), 1, routeWorker{})
	if err != nil {
		t.Fatal(err)
	}
	pendingCtx, fail := context.WithCancel(t.Context())
	pending := authenticate(t, s, pendingCtx, 17, "blue")
	if _, err := s.CreateAppTunnel(pendingCtx, pending, int32(tunnels.RoomTunnelType), 72, routeWorker{}); err == nil {
		t.Fatal("unconfirmed handshake opened stream")
	}
	fail()
	if err := issue(link); err != nil {
		t.Fatal("failed handshake retired active connection", err)
	}
	current := connect(s, 17, "blue")
	if issue(link) == nil || s.checkSession(old) == nil {
		t.Fatal("old connection still active")
	}
	list := lazy.PacketToTunnelMsg(&pkt.Packet{Obj: 1, Seq: int32(seq.RoomSeq_RoomList)})
	if _, rejected := list.(*base.Rejected); !rejected || s.roomClient.(*captureClient).md != nil {
		t.Fatal("retired connection opened a lazy Room list")
	}
	if _, err := s.CreateAppTunnel(t.Context(), old, int32(tunnels.RoomTunnelType), 72, routeWorker{}); err == nil {
		t.Fatal("retired worker switched to a new Room")
	}
	if _, err := other.CreateAppTunnel(t.Context(), current, int32(tunnels.PlayerTunnelType), 17, routeWorker{}); err == nil {
		t.Fatal("foreign connection accepted")
	}
	opened := openSession(t, s, current)
	if err := opened.OnStop(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	reopened := openSession(t, s, current)
	if err := issue(reopened); err != nil {
		t.Fatal("legitimate reconnect rejected", err)
	}
	for _, peer := range neighbors {
		if err := issue(peer); err != nil {
			t.Fatal("unrelated session retired", err)
		}
	}
}

func TestReconnectDuringPlayerBind(t *testing.T) {
	t.Parallel()
	client := &sessionClient{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(client.release) })
	defer release()
	s := sessionService(client)
	old := authenticate(t, s, t.Context(), 17, "blue")
	if err := s.OnConnected(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.CreateAppTunnel(t.Context(), old, int32(tunnels.PlayerTunnelType), 17, routeWorker{})
		done <- err
	}()
	select {
	case <-client.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("missing first handshake")
	}
	now := authenticate(t, s, t.Context(), 17, "blue")
	if err := s.OnConnected(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err == nil {
		t.Fatal("retired in-flight bind succeeded")
	}
	if err := issue(openSession(t, s, now)); err != nil {
		t.Fatal(err)
	}
}
