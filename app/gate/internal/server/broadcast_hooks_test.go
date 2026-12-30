package server

import (
	"context"
	"crypto/rand"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	netserver "github.com/go-pantheon/fabrica-net/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	climsg "github.com/go-pantheon/janus/gen/api/client/message"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gatev1 "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var (
	hookSecurityOnce sync.Once
	hookTokenCipher  *aes.Cipher
	hookSecurityErr  error
)

func initHookTestSecurity(t *testing.T) {
	t.Helper()
	hookSecurityOnce.Do(func() {
		var rawKey [16]byte
		if _, err := rand.Read(rawKey[:]); err != nil {
			hookSecurityErr = err
			return
		}
		runtimeKey := hex.EncodeToString(rawKey[:])
		tokenCipher, err := aes.NewAESCipher([]byte(runtimeKey))
		if err != nil {
			hookSecurityErr = err
			return
		}
		clientCert, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "server-hook-client"}, 1)
		if err != nil {
			hookSecurityErr = err
			return
		}
		serverCert, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "server-hook-server"}, 1)
		if err != nil {
			hookSecurityErr = err
			return
		}
		serverKeyPEM, err := certificate.ExportPriToPEM(serverCert.KeyPair.Pri)
		if err != nil {
			hookSecurityErr = err
			return
		}
		if err := security.Init(&conf.Secret{
			AccountAesKey:        runtimeKey,
			ServerCertPrivateKey: string(serverKeyPEM),
			ClientCert:           string(clientCert.CertPEM),
		}); err != nil {
			hookSecurityErr = err
			return
		}
		hookTokenCipher = tokenCipher
	})
	require.NoError(t, hookSecurityErr)
	require.NotNil(t, hookTokenCipher)
}

type hookRouteStore struct {
	mu      sync.Mutex
	entries map[string]string
	setErr  error
	onSet   func(key, addr string)
}

func newHookRouteStore() *hookRouteStore {
	return &hookRouteStore{entries: make(map[string]string)}
}

var _ routetable.Data = (*hookRouteStore)(nil)

func (s *hookRouteStore) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.entries[key]
	if !ok {
		return "", xerrors.ErrRouteTableNotFound
	}
	return v, nil
}

func (s *hookRouteStore) GetEx(ctx context.Context, key string, _ time.Duration) (string, error) {
	return s.Get(ctx, key)
}

func (s *hookRouteStore) BatchGet(_ context.Context, keys []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = s.entries[k]
	}
	return out, nil
}

func (s *hookRouteStore) Set(_ context.Context, key, addr string, _ time.Duration) error {
	s.mu.Lock()
	onSet := s.onSet
	err := s.setErr
	if err == nil {
		s.entries[key] = addr
	}
	s.mu.Unlock()
	if onSet != nil {
		onSet(key, addr)
	}
	return err
}

func (s *hookRouteStore) SetNxOrGet(_ context.Context, key, addr string, _ time.Duration) (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.entries[key]; ok {
		return false, v, nil
	}
	s.entries[key] = addr
	return true, addr, nil
}

func (s *hookRouteStore) GetSet(_ context.Context, key, addr string, _ time.Duration) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.entries[key]
	s.entries[key] = addr
	return old, nil
}

func (s *hookRouteStore) Expire(_ context.Context, key string, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[key]; !ok {
		return xerrors.ErrRouteTableNotFound
	}
	return nil
}

func (s *hookRouteStore) ExpireIfSame(_ context.Context, key, value string, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.entries[key]
	if !ok {
		return xerrors.ErrRouteTableNotFound
	}
	if v != value {
		return xerrors.ErrRouteTableValueNotSame
	}
	return nil
}

func (s *hookRouteStore) Del(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
	return nil
}

func (s *hookRouteStore) DelIfSame(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[key] == value {
		delete(s.entries, key)
	}
	return nil
}

type hookBroadcastWorker struct {
	xnet.Worker
	wid     uint64
	session xnet.Session
	mu      sync.Mutex
	pushed  []xnet.Pack
	pushErr error
}

func (w *hookBroadcastWorker) WID() uint64           { return w.wid }
func (w *hookBroadcastWorker) Session() xnet.Session { return w.session }
func (w *hookBroadcastWorker) Push(ctx context.Context, pack xnet.Pack) error {
	return w.PushGuarded(ctx, pack, xnet.WriteGuard{})
}

func (w *hookBroadcastWorker) PushGuarded(_ context.Context, pack xnet.Pack, guard xnet.WriteGuard) error {
	if guard.BeforeWrite != nil && !guard.BeforeWrite() {
		return errors.New("session retired before write")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pushErr != nil {
		return w.pushErr
	}
	w.pushed = append(w.pushed, append(xnet.Pack(nil), pack...))
	return nil
}

func (w *hookBroadcastWorker) received() []xnet.Pack {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]xnet.Pack, len(w.pushed))
	copy(out, w.pushed)
	return out
}

type plainHookWorker struct {
	xnet.Worker
	wid     uint64
	session xnet.Session
}

func (w *plainHookWorker) WID() uint64           { return w.wid }
func (w *plainHookWorker) Session() xnet.Session { return w.session }

func newReadyHookService(t *testing.T, store *hookRouteStore) (*service.Service, *router.RouteTable) {
	t.Helper()
	initHookTestSecurity(t)

	g := admission.New()
	until := time.Now().Add(10 * time.Second)
	for _, check := range []admission.Check{
		admission.Registration, admission.Player, admission.Room, admission.Publication,
	} {
		g.ReportUntil(check, until, nil)
	}
	require.True(t, g.Ready())

	rt, err := router.NewScopedRouteTable(store, "janus.gate.interface", false, 1, time.Minute)
	require.NoError(t, err)
	rt.PublicationEndpoint = "127.0.0.1:19101"

	svc, err := service.NewGatewayServiceForDomain(
		slog.New(slog.DiscardHandler),
		&conf.Label{Color: "blue", Zone: 1, Encrypted: false},
		rt, nil, nil, g,
		1, "blue", 1,
	)
	require.NoError(t, err)
	return svc, rt
}

func authenticateHookSession(t *testing.T, svc *service.Service, uid int64) xnet.Session {
	t.Helper()
	initHookTestSecurity(t)
	tokBytes, err := proto.Marshal(&gatev1.AuthToken{
		AccountId: uid,
		ServerId:  1,
		Color:     "blue",
		Location:  1,
		Status:    gatev1.OnlineStatus_ONLINE_STATUS_GATE,
		Timeout:   time.Now().Add(time.Minute).Unix(),
	})
	require.NoError(t, err)

	enc, err := hookTokenCipher.Encrypt(tokBytes)
	require.NoError(t, err)

	csBytes, err := proto.Marshal(&climsg.CSHandshake{
		Token:     base64.URLEncoding.EncodeToString(enc),
		Timestamp: time.Now().Unix(),
		ServerId:  1,
	})
	require.NoError(t, err)

	inBytes, err := proto.Marshal(&clipkt.Packet{
		Mod:  int32(climod.ModuleID_System),
		Seq:  int32(cliseq.SystemSeq_Handshake),
		Data: csBytes,
	})
	require.NoError(t, err)

	_, ss, err := svc.Auth(t.Context(), inBytes)
	require.NoError(t, err)
	require.NoError(t, svc.OnConnected(t.Context(), ss))
	return ss
}

func TestAfterBroadcastConnectOrderAndFailureCleanup(t *testing.T) {
	t.Parallel()

	t.Run("publishes before registering worker and cleans up on downstream failure", func(t *testing.T) {
		t.Parallel()

		store := newHookRouteStore()
		svc, _ := newReadyHookService(t, store)

		var events []string
		store.onSet = func(string, string) {
			events = append(events, "publish")
			require.Zero(t, svc.ActiveBroadcastSessions("blue", 1), "worker must not be registered before publication completes")
		}

		ss := authenticateHookSession(t, svc, 201)
		w := &hookBroadcastWorker{wid: 1, session: ss}
		nextErr := errors.New("downstream inspector failed")

		err := afterBroadcastConnect(svc)(func(_ context.Context, got xnet.Worker) error {
			events = append(events, "next")
			require.Equal(t, w, got)
			require.Equal(t, 1, svc.ActiveBroadcastSessions("blue", 1))
			return nextErr
		})(t.Context(), w)
		require.ErrorIs(t, err, nextErr)
		require.Equal(t, []string{"publish", "next"}, events)
		require.Zero(t, svc.ActiveBroadcastSessions("blue", 1), "failed downstream connect must not leave residual worker")
	})

	t.Run("publication failure leaves no broadcast registration", func(t *testing.T) {
		t.Parallel()

		store := newHookRouteStore()
		store.setErr = errors.New("fatal route acl denied")
		svc, _ := newReadyHookService(t, store)

		ss := authenticateHookSession(t, svc, 202)
		w := &hookBroadcastWorker{wid: 2, session: ss}
		nextCalled := false

		err := afterBroadcastConnect(svc)(func(context.Context, xnet.Worker) error {
			nextCalled = true
			return nil
		})(t.Context(), w)
		require.ErrorIs(t, err, store.setErr)
		require.False(t, nextCalled)
		require.Zero(t, svc.ActiveBroadcastSessions("blue", 1))

		// Disconnect after failed connect is a safe no-op.
		require.NoError(t, afterBroadcastDisconnect(svc)(netserver.EmptyInspectorFunc)(t.Context(), w))
		require.Zero(t, svc.ActiveBroadcastSessions("blue", 1))
	})

	t.Run("register failure and nil worker leave no residue", func(t *testing.T) {
		t.Parallel()

		store := newHookRouteStore()
		svc, _ := newReadyHookService(t, store)

		require.Error(t, afterBroadcastConnect(svc)(netserver.EmptyInspectorFunc)(t.Context(), nil))
		require.NoError(t, afterBroadcastDisconnect(svc)(netserver.EmptyInspectorFunc)(t.Context(), nil))

		// Worker missing PushGuarded fails registration after publication without invoking next.
		ss := authenticateHookSession(t, svc, 203)
		plain := &plainHookWorker{wid: 3, session: ss}
		nextCalled := false
		err := afterBroadcastConnect(svc)(func(context.Context, xnet.Worker) error {
			nextCalled = true
			return nil
		})(t.Context(), plain)
		require.Error(t, err)
		require.False(t, nextCalled)
		require.Zero(t, svc.ActiveBroadcastSessions("blue", 1))
	})
}

func TestServerTransportHooksUnifiedAndCrossTransportCutover(t *testing.T) {
	t.Parallel()

	store := newHookRouteStore()
	svc, rt := newReadyHookService(t, store)

	cfg := &conf.Server{
		Tcp: &conf.Server_TCP{Addr: "127.0.0.1:7001"},
		Ws:  &conf.Server_WebSocket{Addr: "127.0.0.1:7002", Path: "/ws", AllowOrigins: []string{"http://localhost:7002"}},
		Kcp: &conf.Server_KCP{Addr: "127.0.0.1:7003"},
	}

	tcpSrv, err := NewTCPServer(cfg, slog.New(slog.DiscardHandler), rt, svc)
	require.NoError(t, err)
	wsSrv, err := NewWebSocketServer(cfg, slog.New(slog.DiscardHandler), rt, svc)
	require.NoError(t, err)

	// Nil-dependency guards remain fail-closed for all three constructors (without binding KCP UDP).
	_, err = NewKCPServer(cfg, slog.New(slog.DiscardHandler), nil, svc)
	require.Error(t, err)
	_, err = NewKCPServer(cfg, slog.New(slog.DiscardHandler), rt, nil)
	require.Error(t, err)

	// Connect three distinct UIDs via TCP hook, WS hook, and shared KCP hook on one Service.
	wTCP := &hookBroadcastWorker{wid: 11, session: authenticateHookSession(t, svc, 101)}
	wWS := &hookBroadcastWorker{wid: 12, session: authenticateHookSession(t, svc, 102)}
	wKCP := &hookBroadcastWorker{wid: 13, session: authenticateHookSession(t, svc, 103)}

	require.NoError(t, tcpSrv.AfterConnect()(netserver.EmptyInspectorFunc)(t.Context(), wTCP))
	require.NoError(t, wsSrv.AfterConnect()(netserver.EmptyInspectorFunc)(t.Context(), wWS))
	require.NoError(t, afterBroadcastConnect(svc)(netserver.EmptyInspectorFunc)(t.Context(), wKCP))
	require.Equal(t, 3, svc.ActiveBroadcastSessions("blue", 1))

	for _, uid := range []int64{101, 102, 103} {
		ep, getErr := rt.Get(t.Context(), "blue", uid)
		require.NoError(t, getErr)
		require.Equal(t, "127.0.0.1:19101", ep)
	}

	// Notice 1 reaches all three transports exactly once.
	pack1, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("notice-1"))
	require.NoError(t, err)
	q, f, err := svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack1)
	require.NoError(t, err)
	require.Equal(t, 3, q)
	require.Zero(t, f)
	require.Len(t, wTCP.received(), 1)
	require.Len(t, wWS.received(), 1)
	require.Len(t, wKCP.received(), 1)

	// Wrong scope delivers zero packets across all transports.
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "red", 1, pack1)
	require.NoError(t, err)
	require.Zero(t, q)
	require.Zero(t, f)
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 7, pack1)
	require.NoError(t, err)
	require.Zero(t, q)
	require.Zero(t, f)

	// Disconnect WS (UID 102) via WS server hook -> exact unregister; TCP + KCP remain healthy.
	require.NoError(t, wsSrv.AfterDisconnect()(netserver.EmptyInspectorFunc)(t.Context(), wWS))
	require.Equal(t, 2, svc.ActiveBroadcastSessions("blue", 1))

	pack2, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("notice-2"))
	require.NoError(t, err)
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack2)
	require.NoError(t, err)
	require.Equal(t, 2, q)
	require.Zero(t, f)
	require.Len(t, wTCP.received(), 2)
	require.Len(t, wWS.received(), 1)
	require.Len(t, wKCP.received(), 2)

	// Cross-transport same-UID cutover: UID 101 reconnects over WS before old TCP worker disconnects.
	w101WS := &hookBroadcastWorker{wid: 14, session: authenticateHookSession(t, svc, 101)}
	require.NoError(t, wsSrv.AfterConnect()(netserver.EmptyInspectorFunc)(t.Context(), w101WS))
	require.Equal(t, 2, svc.ActiveBroadcastSessions("blue", 1))

	pack3, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("notice-3"))
	require.NoError(t, err)
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack3)
	require.NoError(t, err)
	require.Equal(t, 2, q)
	require.Zero(t, f)
	require.Len(t, wTCP.received(), 2, "retired TCP worker must not receive post-cutover broadcast")
	require.Len(t, w101WS.received(), 1, "replacement WS worker must receive broadcast")
	require.Len(t, wKCP.received(), 3)

	// Late TCP disconnect for old UID 101 worker removes only wTCP, never w101WS.
	require.NoError(t, tcpSrv.AfterDisconnect()(netserver.EmptyInspectorFunc)(t.Context(), wTCP))
	require.Equal(t, 2, svc.ActiveBroadcastSessions("blue", 1))

	// Failing push on KCP does not affect healthy WS delivery.
	wKCP.mu.Lock()
	wKCP.pushErr = errors.New("kcp send queue full")
	wKCP.mu.Unlock()

	pack4, err := service.EncodePublicNoticePacket(service.PublicNoticeMod, service.PublicNoticeSeq, 0, 0, []byte("notice-4"))
	require.NoError(t, err)
	q, f, err = svc.BroadcastPublicNotice(t.Context(), "blue", 1, pack4)
	require.NoError(t, err)
	require.Equal(t, 1, q)
	require.Equal(t, 1, f)
	require.Len(t, w101WS.received(), 2)
}
