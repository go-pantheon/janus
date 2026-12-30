package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	netconf "github.com/go-pantheon/fabrica-net/conf"
	"github.com/go-pantheon/fabrica-net/server"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/client/probe"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	msg "github.com/go-pantheon/janus/gen/api/client/message"
	mod "github.com/go-pantheon/janus/gen/api/client/module"
	pkt "github.com/go-pantheon/janus/gen/api/client/packet"
	seq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gatev1 "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	multiSIDEnvName           = service.MultiSIDEnv
	multiSIDPrimaryID   int64 = 1
	multiSIDPeerID      int64 = 7
	multiSIDNamePrimary       = "NovaOne"
	multiSIDNamePeer          = "NovaSeven"
	multiSIDOKLine            = "MULTI_SID_OK 1 7"

	multiSIDRouteServiceName = "janus.gate.interface"
	multiSIDGate1Endpoint    = "127.0.0.1:19101"
	multiSIDGate7Endpoint    = "127.0.0.1:19107"
	multiSIDRouteTTL         = 600 * time.Millisecond
	multiSIDTickInterval     = 40 * time.Millisecond
	multiSIDRenewWaitTimeout = 2 * time.Second
)

var (
	multiSIDCommandTimeout = 20 * time.Second

	errMultiSIDEnvRequired = errors.New("multi-sid 模式必须显式设置 PANTHEON_MULTI_SID=1")
	errMultiSIDRouteTTL    = errors.New("route TTL must be at least one millisecond")

	multiSIDProfileOnce sync.Once
)

func multiSIDEnsureProfileInit() {
	multiSIDProfileOnce.Do(func() {
		if profile.Profile() == "" {
			profile.Init("janus.gate.service", profile.ProfileDev, demoColor, 1, "demo", "janus-room")
		}
	})
}

func multiSIDExpectedRouteKey(sid int64, color string, uid int64) string {
	return routetable.Key(fmt.Sprintf("%s.sid.%d", multiSIDRouteServiceName, sid), color, uid)
}

func multiSIDLegacyRouteKey(color string, uid int64) string {
	return routetable.Key(multiSIDRouteServiceName, color, uid)
}

var _ routetable.Data = (*multiSIDRouteStore)(nil)

type multiSIDRouteEntry struct {
	value     string
	expiresAt time.Time
}

type multiSIDRouteWriteRecord struct {
	key   string
	value string
	ttl   time.Duration
	err   error
}

// multiSIDRouteStore is a shared in-memory routetable.Data used by both
// in-process multi-SID gateways to verify distinct SID-scoped keys,
// concurrent same-UID publication, and formal tick-driven RenewSelf.
type multiSIDRouteStore struct {
	mu      sync.Mutex
	entries map[string]multiSIDRouteEntry
	sets    []multiSIDRouteWriteRecord
	renews  []multiSIDRouteWriteRecord
	changed chan struct{}
	nowFunc func() time.Time
}

func newMultiSIDRouteStore() *multiSIDRouteStore {
	return &multiSIDRouteStore{
		entries: make(map[string]multiSIDRouteEntry),
		changed: make(chan struct{}),
		nowFunc: time.Now,
	}
}

func (s *multiSIDRouteStore) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *multiSIDRouteStore) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *multiSIDRouteStore) lookupLocked(key string, now time.Time) (multiSIDRouteEntry, bool) {
	entry, ok := s.entries[key]
	if !ok {
		return multiSIDRouteEntry{}, false
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		delete(s.entries, key)
		return multiSIDRouteEntry{}, false
	}
	return entry, true
}

func (s *multiSIDRouteStore) Get(ctx context.Context, key string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.lookupLocked(key, s.now())
	if !ok {
		return "", xerrors.ErrRouteTableNotFoundFunc(key)
	}
	return entry.value, nil
}

func (s *multiSIDRouteStore) GetEx(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if ttl.Milliseconds() <= 0 {
		return "", errMultiSIDRouteTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry, ok := s.lookupLocked(key, now)
	if !ok {
		return "", xerrors.ErrRouteTableNotFoundFunc(key)
	}
	entry.expiresAt = now.Add(ttl)
	s.entries[key] = entry
	return entry.value, nil
}

func (s *multiSIDRouteStore) BatchGet(ctx context.Context, keys []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]string, len(keys))
	for i, key := range keys {
		if entry, ok := s.lookupLocked(key, now); ok {
			out[i] = entry.value
		}
	}
	return out, nil
}

func (s *multiSIDRouteStore) Set(ctx context.Context, key, addr string, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ttl.Milliseconds() <= 0 {
		return errMultiSIDRouteTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = multiSIDRouteEntry{
		value:     addr,
		expiresAt: s.now().Add(ttl),
	}
	s.sets = append(s.sets, multiSIDRouteWriteRecord{key: key, value: addr, ttl: ttl})
	s.notifyLocked()
	return nil
}

func (s *multiSIDRouteStore) SetNxOrGet(ctx context.Context, key, addr string, ttl time.Duration) (bool, string, error) {
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	if ttl.Milliseconds() <= 0 {
		return false, "", errMultiSIDRouteTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if entry, ok := s.lookupLocked(key, now); ok {
		return false, entry.value, nil
	}
	s.entries[key] = multiSIDRouteEntry{
		value:     addr,
		expiresAt: now.Add(ttl),
	}
	s.sets = append(s.sets, multiSIDRouteWriteRecord{key: key, value: addr, ttl: ttl})
	s.notifyLocked()
	return true, addr, nil
}

func (s *multiSIDRouteStore) GetSet(ctx context.Context, key, addr string, ttl time.Duration) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if ttl.Milliseconds() <= 0 {
		return "", errMultiSIDRouteTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	old := ""
	if entry, ok := s.lookupLocked(key, now); ok {
		old = entry.value
	}
	s.entries[key] = multiSIDRouteEntry{
		value:     addr,
		expiresAt: now.Add(ttl),
	}
	s.sets = append(s.sets, multiSIDRouteWriteRecord{key: key, value: addr, ttl: ttl})
	s.notifyLocked()
	return old, nil
}

func (s *multiSIDRouteStore) Expire(ctx context.Context, key string, expiration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expiration.Milliseconds() <= 0 {
		return errMultiSIDRouteTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry, ok := s.lookupLocked(key, now)
	if !ok {
		return xerrors.ErrRouteTableNotFoundFunc(key)
	}
	entry.expiresAt = now.Add(expiration)
	s.entries[key] = entry
	s.notifyLocked()
	return nil
}

func (s *multiSIDRouteStore) ExpireIfSame(ctx context.Context, key, value string, expiration time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expiration.Milliseconds() <= 0 {
		return errMultiSIDRouteTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry, ok := s.lookupLocked(key, now)
	if !ok {
		err := xerrors.ErrRouteTableNotFoundFunc(key)
		s.renews = append(s.renews, multiSIDRouteWriteRecord{key: key, value: value, ttl: expiration, err: err})
		s.notifyLocked()
		return err
	}
	if entry.value != value {
		err := xerrors.ErrRouteTableValueNotSameFunc(key, value)
		s.renews = append(s.renews, multiSIDRouteWriteRecord{key: key, value: value, ttl: expiration, err: err})
		s.notifyLocked()
		return err
	}
	entry.expiresAt = now.Add(expiration)
	s.entries[key] = entry
	s.renews = append(s.renews, multiSIDRouteWriteRecord{key: key, value: value, ttl: expiration})
	s.notifyLocked()
	return nil
}

func (s *multiSIDRouteStore) Del(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, key)
	s.notifyLocked()
	return nil
}

func (s *multiSIDRouteStore) DelIfSame(ctx context.Context, key, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.lookupLocked(key, s.now())
	if !ok {
		return xerrors.ErrRouteTableNotFoundFunc(key)
	}
	if entry.value != value {
		return xerrors.ErrRouteTableValueNotSameFunc(key, value)
	}
	delete(s.entries, key)
	s.notifyLocked()
	return nil
}

func (s *multiSIDRouteStore) snapshotWrites() (sets, renews []multiSIDRouteWriteRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sets = make([]multiSIDRouteWriteRecord, len(s.sets))
	copy(sets, s.sets)
	renews = make([]multiSIDRouteWriteRecord, len(s.renews))
	copy(renews, s.renews)
	return sets, renews
}

func (s *multiSIDRouteStore) renewSuccessCount(key, value string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewSuccessCountLocked(key, value)
}

func (s *multiSIDRouteStore) renewSuccessCountLocked(key, value string) int {
	count := 0
	for _, rec := range s.renews {
		if rec.err == nil && rec.key == key && rec.value == value {
			count++
		}
	}
	return count
}

func (s *multiSIDRouteStore) waitRenewed(ctx context.Context, key, value string, minSuccess int) error {
	for {
		s.mu.Lock()
		if s.renewSuccessCountLocked(key, value) >= minSuccess {
			s.mu.Unlock()
			return nil
		}
		ch := s.changed
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("等待路由键 %s 续期至 %d 次失败: %w", key, minSuccess, ctx.Err())
		}
	}
}

type multiSIDPublicationCheck struct {
	store *multiSIDRouteStore
	rt1   *router.RouteTable
	rt7   *router.RouteTable
	ep1   string
	ep7   string
}

func (p *multiSIDPublicationCheck) verifyScopedKeys(color string, uid int64) (key1, key7, legacyKey string, err error) {
	if p == nil || p.store == nil || p.rt1 == nil || p.rt7 == nil {
		return "", "", "", errors.New("multi-sid 路由发布校验上下文不完整")
	}
	if p.ep1 == "" || p.ep7 == "" || p.ep1 == p.ep7 {
		return "", "", "", errors.New("multi-sid 两个网关必须配置不同的本机发布端点")
	}
	if p.rt1.PublicationEndpoint != p.ep1 || p.rt7.PublicationEndpoint != p.ep7 {
		return "", "", "", errors.New("multi-sid 网关路由表发布端点与预期不符")
	}
	key1 = multiSIDExpectedRouteKey(multiSIDPrimaryID, color, uid)
	key7 = multiSIDExpectedRouteKey(multiSIDPeerID, color, uid)
	legacyKey = multiSIDLegacyRouteKey(color, uid)
	if got := p.rt1.BuildKey(color, uid); got != key1 {
		return "", "", "", fmt.Errorf("1 服路由键应为 %s，实际为 %s", key1, got)
	}
	if got := p.rt7.BuildKey(color, uid); got != key7 {
		return "", "", "", fmt.Errorf("7 服路由键应为 %s，实际为 %s", key7, got)
	}
	if key1 == key7 || key1 == legacyKey || key7 == legacyKey {
		return "", "", "", errors.New("multi-sid 路由键未与旧键或对端键隔离")
	}
	return key1, key7, legacyKey, nil
}

func (p *multiSIDPublicationCheck) verifyConcurrentOnline(ctx context.Context, color string, uid int64, key1, key7, legacyKey, stage string) error {
	got1, err := p.rt1.Get(ctx, color, uid)
	if err != nil {
		return fmt.Errorf("%s 1 服路由查询失败: %w", stage, err)
	}
	if got1 != p.ep1 {
		return fmt.Errorf("%s 1 服路由端点应为 %q，实际为 %q", stage, p.ep1, got1)
	}
	got7, err := p.rt7.Get(ctx, color, uid)
	if err != nil {
		return fmt.Errorf("%s 7 服路由查询失败: %w", stage, err)
	}
	if got7 != p.ep7 {
		return fmt.Errorf("%s 7 服路由端点应为 %q，实际为 %q", stage, p.ep7, got7)
	}
	batch1, err := p.rt1.BatchGet(ctx, color, []int64{uid})
	if err != nil {
		return fmt.Errorf("%s 1 服 BatchGet 路由查询失败: %w", stage, err)
	}
	if len(batch1) != 1 || batch1[0] != p.ep1 {
		return fmt.Errorf("%s 1 服 BatchGet 路由端点应为 [%q]，实际为 %v", stage, p.ep1, batch1)
	}
	batch7, err := p.rt7.BatchGet(ctx, color, []int64{uid})
	if err != nil {
		return fmt.Errorf("%s 7 服 BatchGet 路由查询失败: %w", stage, err)
	}
	if len(batch7) != 1 || batch7[0] != p.ep7 {
		return fmt.Errorf("%s 7 服 BatchGet 路由端点应为 [%q]，实际为 %v", stage, p.ep7, batch7)
	}
	raw1, err := p.store.Get(ctx, key1)
	if err != nil {
		return fmt.Errorf("%s 共享存储键 %s 查询失败: %w", stage, key1, err)
	}
	if raw1 != p.ep1 {
		return fmt.Errorf("%s 共享存储键 %s 端点应为 %q，实际为 %q", stage, key1, p.ep1, raw1)
	}
	raw7, err := p.store.Get(ctx, key7)
	if err != nil {
		return fmt.Errorf("%s 共享存储键 %s 查询失败: %w", stage, key7, err)
	}
	if raw7 != p.ep7 {
		return fmt.Errorf("%s 共享存储键 %s 端点应为 %q，实际为 %q", stage, key7, p.ep7, raw7)
	}
	legacyVal, legacyErr := p.store.Get(ctx, legacyKey)
	if legacyErr == nil {
		return fmt.Errorf("%s 不应写入单服旧键 %s（val=%q）", stage, legacyKey, legacyVal)
	}
	if !errors.Is(legacyErr, xerrors.ErrRouteTableNotFound) {
		return fmt.Errorf("%s 检查单服旧键 %s 失败: %w", stage, legacyKey, legacyErr)
	}
	return nil
}

func multiSIDCheckRouteRecords(
	store *multiSIDRouteStore,
	key1, ep1, key7, ep7, legacyKey string,
	wantSetsPerServer int,
) error {
	sets, renews := store.snapshotWrites()
	var sets1, sets7 int
	for i, rec := range sets {
		if rec.err != nil {
			return fmt.Errorf("第 %d 次路由 Set 失败（key=%s）: %w", i+1, rec.key, rec.err)
		}
		if rec.key == legacyKey {
			return fmt.Errorf("多服模式不得写入旧键 %s", legacyKey)
		}
		switch rec.key {
		case key1:
			if rec.value != ep1 {
				return fmt.Errorf("1 服路由 Set 端点应为 %q，实际为 %q", ep1, rec.value)
			}
			sets1++
		case key7:
			if rec.value != ep7 {
				return fmt.Errorf("7 服路由 Set 端点应为 %q，实际为 %q", ep7, rec.value)
			}
			sets7++
		default:
			return fmt.Errorf("路由 Set 写入了预期外键 %s", rec.key)
		}
	}
	if sets1 != wantSetsPerServer || sets7 != wantSetsPerServer {
		return fmt.Errorf("两服路由发布次数不符: 1 服=%d 7 服=%d 预期各=%d", sets1, sets7, wantSetsPerServer)
	}

	var renews1, renews7 int
	for i, rec := range renews {
		if rec.err != nil {
			return fmt.Errorf("第 %d 次路由 RenewSelf 失败（key=%s）: %w", i+1, rec.key, rec.err)
		}
		if rec.key == legacyKey {
			return fmt.Errorf("多服模式不得续期旧键 %s", legacyKey)
		}
		switch rec.key {
		case key1:
			if rec.value != ep1 {
				return fmt.Errorf("1 服路由 RenewSelf 端点应为 %q，实际为 %q", ep1, rec.value)
			}
			renews1++
		case key7:
			if rec.value != ep7 {
				return fmt.Errorf("7 服路由 RenewSelf 端点应为 %q，实际为 %q", ep7, rec.value)
			}
			renews7++
		default:
			return fmt.Errorf("路由 RenewSelf 命中了预期外键 %s", rec.key)
		}
	}
	if renews1 == 0 || renews7 == 0 {
		return fmt.Errorf("两服均须至少完成一次正式续期: 1 服=%d 7 服=%d", renews1, renews7)
	}
	return nil
}

type multiSIDInput struct {
	aesKey string
	sid1   *sidInput
	sid7   *sidInput
}

type multiSIDNode struct {
	service string
	addr    string
	boot    string
	sid     int64
}

func (n multiSIDNode) validate() error {
	if n.service == "" {
		return errors.New("服务名不能为空")
	}
	if err := (staticService{name: n.service, addr: n.addr, boot: n.boot}).validate(); err != nil {
		return err
	}
	if n.sid <= 0 {
		return fmt.Errorf("节点 SID 必须为正整数: %d", n.sid)
	}
	return nil
}

type multiSIDDiscovery struct {
	service string
	nodes   []multiSIDNode
}

func newMultiSIDDiscovery(primary, peer staticService) (*multiSIDDiscovery, error) {
	nodes := []multiSIDNode{
		{service: playerService, addr: primary.addr, boot: primary.boot, sid: multiSIDPrimaryID},
		{service: playerService, addr: peer.addr, boot: peer.boot, sid: multiSIDPeerID},
	}
	return newMultiSIDPlayerDiscovery(nodes)
}

func newMultiSIDPlayerDiscovery(nodes []multiSIDNode) (*multiSIDDiscovery, error) {
	if len(nodes) == 0 {
		return nil, errors.New("多服静态发现至少需要一个有效节点")
	}
	seenAddr := make(map[string]struct{}, len(nodes))
	seenBoot := make(map[string]struct{}, len(nodes))
	seenSID := make(map[int64]struct{}, len(nodes))
	copied := make([]multiSIDNode, len(nodes))
	for i, n := range nodes {
		if n.service != playerService {
			return nil, fmt.Errorf("节点服务名不匹配: 期望 %q，实际 %q", playerService, n.service)
		}
		if err := n.validate(); err != nil {
			return nil, err
		}
		if _, dup := seenAddr[n.addr]; dup {
			return nil, errors.New("多服发现地址不能重复")
		}
		if _, dup := seenBoot[n.boot]; dup {
			return nil, errors.New("多服发现 boot ID 不能重复")
		}
		if _, dup := seenSID[n.sid]; dup {
			return nil, errors.New("多服发现 SID 不能重复")
		}
		seenAddr[n.addr] = struct{}{}
		seenBoot[n.boot] = struct{}{}
		seenSID[n.sid] = struct{}{}
		copied[i] = n
	}
	return &multiSIDDiscovery{service: playerService, nodes: copied}, nil
}

func (d *multiSIDDiscovery) GetService(ctx context.Context, name string) ([]*registry.ServiceInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if name != d.service {
		return nil, fmt.Errorf("未知服务 %q", name)
	}
	instances := make([]*registry.ServiceInstance, 0, len(d.nodes))
	for _, n := range d.nodes {
		instances = append(instances, &registry.ServiceInstance{
			ID:        n.boot,
			Name:      name,
			Endpoints: []string{"grpc://" + n.addr},
			Metadata: map[string]string{
				profile.ProfileKey:     profile.ProfileDev,
				profile.ColorKey:       demoColor,
				"pantheon.boot":        n.boot,
				routing.SIDMetadataKey: strconv.FormatInt(n.sid, 10),
				"pantheon.shard":       "0",
				"pantheon.shards":      "1",
			},
		})
	}
	return instances, nil
}

func (d *multiSIDDiscovery) Watch(ctx context.Context, name string) (registry.Watcher, error) {
	instances, err := d.GetService(ctx, name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &roomWatch{ctx: ctx, cancel: cancel, initial: instances}, nil
}

func multiSIDOptionalSingleMetadata(md grpcmd.MD, key string) (string, error) {
	vals := md.Get(key)
	switch len(vals) {
	case 0:
		return "", nil
	case 1:
		if strings.TrimSpace(vals[0]) == "" {
			return "", fmt.Errorf("元数据 %s 不能为空", key)
		}
		return vals[0], nil
	default:
		return "", fmt.Errorf("元数据 %s 不允许多值", key)
	}
}

type multiSIDProfileCallRecord struct {
	status         string
	uid            string
	oid            string
	sourceSID      string
	color          string
	referer        string
	gateReferer    string
	invalidReferer bool
	targetSID      int64
	respSID        int64
	respName       string
	errCode        codes.Code
	failed         bool
}

type multiSIDObservedProfileClient struct {
	playerv1.CrossServerProfileServiceClient
	mu      sync.Mutex
	records []multiSIDProfileCallRecord
}

func (c *multiSIDObservedProfileClient) ReadCrossServerSelfProfile(
	ctx context.Context,
	in *playerv1.ReadCrossServerSelfProfileRequest,
	opts ...grpc.CallOption,
) (*playerv1.ReadCrossServerSelfProfileResponse, error) {
	md, _ := grpcmd.FromOutgoingContext(ctx)
	ref, refErr := multiSIDOptionalSingleMetadata(md, xcontext.CtxReferer)
	gateRef, gateRefErr := multiSIDOptionalSingleMetadata(md, xcontext.CtxGateReferer)
	rec := multiSIDProfileCallRecord{
		status:         sidSingleMetadata(md, xcontext.CtxStatus),
		uid:            sidSingleMetadata(md, xcontext.CtxUID),
		oid:            sidSingleMetadata(md, xcontext.CtxOID),
		sourceSID:      sidSingleMetadata(md, xcontext.CtxSID),
		color:          sidSingleMetadata(md, xcontext.CtxColor),
		referer:        ref,
		gateReferer:    gateRef,
		invalidReferer: refErr != nil || gateRefErr != nil,
		targetSID:      in.GetTargetSid(),
	}
	resp, err := c.CrossServerProfileServiceClient.ReadCrossServerSelfProfile(ctx, in, opts...)
	if err != nil {
		rec.failed = true
		if st, ok := status.FromError(err); ok {
			rec.errCode = st.Code()
		}
	} else if resp != nil {
		rec.respSID = resp.GetSid()
		rec.respName = resp.GetName()
	}
	c.mu.Lock()
	c.records = append(c.records, rec)
	c.mu.Unlock()
	return resp, err
}

func (c *multiSIDObservedProfileClient) snapshots() []multiSIDProfileCallRecord {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]multiSIDProfileCallRecord, len(c.records))
	copy(out, c.records)
	return out
}

func multiSIDRunCommand(flags *flag.FlagSet, primary, peer staticService, in io.Reader, out io.Writer) error {
	if err := multiSIDValidateCommandFlags(flags, primary, peer); err != nil {
		return err
	}
	if err := multiSIDCheckEnv(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, multiSIDCommandTimeout)
	defer cancel()
	input, err := multiSIDParseInputContext(ctx, in)
	if err != nil {
		return err
	}
	return multiSIDRun(ctx, primary, peer, input, out)
}

func multiSIDValidateCommandFlags(flags *flag.FlagSet, primary, peer staticService) error {
	var mixErr error
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "multi-sid", "addr", "boot", "peer-addr", "peer-boot":
		default:
			if mixErr == nil {
				mixErr = fmt.Errorf("--multi-sid 不能与 --%s 同用", f.Name)
			}
		}
	})
	if mixErr != nil {
		return mixErr
	}
	if flags.NArg() != 0 {
		return errors.New("用法: janus-room --multi-sid --addr 127.0.0.1:端口 --boot ID --peer-addr 127.0.0.1:端口 --peer-boot ID")
	}
	if err := primary.validate(); err != nil {
		return fmt.Errorf("1 服 Player: %w", err)
	}
	if err := peer.validate(); err != nil {
		return fmt.Errorf("7 服 Player: %w", err)
	}
	if primary.addr == peer.addr {
		return errors.New("--addr 与 --peer-addr 不能相同")
	}
	if primary.boot == peer.boot {
		return errors.New("--boot 与 --peer-boot 不能相同")
	}
	return nil
}

func multiSIDCheckEnv() error {
	enabled, err := service.MultiSIDEnabled()
	if err != nil || !enabled {
		return errMultiSIDEnvRequired
	}
	return nil
}

func multiSIDParseInput(in io.Reader) (*multiSIDInput, error) {
	return multiSIDParseInputContext(context.Background(), in)
}

func multiSIDParseInputContext(ctx context.Context, in io.Reader) (*multiSIDInput, error) {
	expectedUID, err := xid.BuildUID(sidExpectedGameID, sidExpectedZone)
	if err != nil || expectedUID != sidExpectedUID {
		return nil, errSIDStdinDomainMismatch
	}
	if in == nil {
		return nil, errSIDStdinRead
	}
	raw, err := sidReadInputContext(ctx, in)
	if err != nil {
		return nil, err
	}
	return multiSIDParseInputBytes(raw)
}

func multiSIDParseInputBytes(raw []byte) (*multiSIDInput, error) {
	if len(raw) == 0 || len(raw) > sidMaxInputBytes {
		return nil, errSIDStdinInvalidFormat
	}
	if bytes.IndexByte(raw, '\r') >= 0 {
		return nil, errSIDStdinInvalidFormat
	}
	if raw[len(raw)-1] != '\n' {
		return nil, errSIDStdinInvalidFormat
	}
	body := raw[:len(raw)-1]
	firstSplit := bytes.IndexByte(body, '\n')
	if firstSplit < 0 {
		return nil, errSIDStdinInvalidFormat
	}
	rest := body[firstSplit+1:]
	secondSplit := bytes.IndexByte(rest, '\n')
	if secondSplit < 0 || bytes.IndexByte(rest[secondSplit+1:], '\n') >= 0 {
		return nil, errSIDStdinInvalidFormat
	}

	keyLine := string(body[:firstSplit])
	if !sidValidLowerHexKey(keyLine) {
		return nil, errSIDStdinInvalidFormat
	}

	sid1, err := multiSIDParseAccountLine(rest[:secondSplit], keyLine, multiSIDPrimaryID)
	if err != nil {
		return nil, err
	}
	sid7, err := multiSIDParseAccountLine(rest[secondSplit+1:], keyLine, multiSIDPeerID)
	if err != nil {
		return nil, err
	}

	seenTokens := map[string]struct{}{
		sid1.loginToken:    {},
		sid1.reissuedToken: {},
		sid7.loginToken:    {},
		sid7.reissuedToken: {},
	}
	if len(seenTokens) != 4 {
		return nil, errSIDStdinInvalidFormat
	}
	return &multiSIDInput{
		aesKey: keyLine,
		sid1:   sid1,
		sid7:   sid7,
	}, nil
}

func multiSIDParseAccountLine(line []byte, aesKey string, wantSID int64) (*sidInput, error) {
	parsed, err := sidParseJSONLine(line)
	if err != nil {
		return nil, err
	}
	parsed.aesKey = aesKey
	if parsed.uid != sidExpectedUID || parsed.color != sidExpectedColor || parsed.sid != wantSID {
		return nil, errSIDStdinDomainMismatch
	}
	if !sidValidTokenString(parsed.loginToken) || !sidValidTokenString(parsed.reissuedToken) || parsed.reissuedToken == parsed.loginToken {
		return nil, errSIDStdinInvalidFormat
	}
	return parsed, nil
}

func multiSIDDialPlayer(
	ctx context.Context,
	disc registry.Discovery,
	g *admission.Gate,
	label string,
) (*grpc.ClientConn, *sidObservedPlayer, *multiSIDObservedProfileClient, error) {
	conn, err := routing.Dial(disc, playerService, 0, g, grpc.WithNoProxy())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	cc, ok := conn.ClientConnInterface.(*grpc.ClientConn)
	if !ok {
		return nil, nil, nil, fmt.Errorf("%s: 无法管理下游 gRPC 连接", label)
	}
	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := waitService(ready, cc); err != nil {
		_ = cc.Close()
		return nil, nil, nil, fmt.Errorf("%s: %w", label, err)
	}
	tunnelObs := &sidObservedPlayer{TunnelServiceClient: playerv1.NewTunnelServiceClient(cc)}
	profileObs := &multiSIDObservedProfileClient{CrossServerProfileServiceClient: playerv1.NewCrossServerProfileServiceClient(cc)}
	return cc, tunnelObs, profileObs, nil
}

func multiSIDNewRouteTable(store routetable.Data, sid int64, endpoint string) (*router.RouteTable, error) {
	if store == nil {
		return nil, errors.New("multi-sid 共享路由存储不能为空")
	}
	if endpoint == "" {
		return nil, errors.New("multi-sid 网关发布端点不能为空")
	}
	rt, err := router.NewScopedRouteTable(store, multiSIDRouteServiceName, true, sid, multiSIDRouteTTL)
	if err != nil {
		return nil, err
	}
	rt.PublicationEndpoint = endpoint
	return rt, nil
}

func multiSIDStartGateway(
	ctx context.Context,
	sid int64,
	rt *router.RouteTable,
	players playerv1.TunnelServiceClient,
	g *admission.Gate,
	cfg service.CrossServerProfileConfig,
) (*tcp.Server, string, error) {
	if rt == nil {
		return nil, "", errors.New("multi-sid 网关缺少路由目录")
	}
	logger := slog.New(slog.DiscardHandler)
	label := &conf.Label{Color: sidExpectedColor, Zone: uint32(sidExpectedZone), Encrypted: true}
	svc, err := service.NewGatewayServiceForDomainWithCrossProfile(
		logger,
		label,
		rt,
		players,
		nil,
		g,
		sid,
		sidExpectedColor,
		uint32(sidExpectedZone),
		cfg,
	)
	if err != nil {
		return nil, "", err
	}
	svc.SetGuildEnabled(false)
	ops := gatewayBindOps{
		probeAddr: probeLoopbackAddr,
		newServer: func(addr string) (*tcp.Server, error) {
			netCfg := netconf.Default()
			netCfg.Worker.WorkerSize = 1
			netCfg.Worker.TickInterval = multiSIDTickInterval
			return tcp.NewServer(
				addr,
				demoGateway{Service: svc, player: true},
				server.WithConf(netCfg),
				server.WithLogger(logger),
				server.WithAfterConnect(func(_ server.InspectorFunc) server.InspectorFunc {
					return func(ctx context.Context, w xnet.Worker) error {
						return svc.RegisterPublication(ctx, w.Session())
					}
				}),
			)
		},
		start: func(ctx context.Context, srv *tcp.Server) error {
			return srv.Start(ctx)
		},
		stop: stopGateway,
	}
	return startGatewayWithOps(ctx, ops)
}

func multiSIDRun(ctx context.Context, primary, peer staticService, input *multiSIDInput, out io.Writer) error {
	if input == nil || input.sid1 == nil || input.sid7 == nil || out == nil {
		return errSIDStdinInvalidFormat
	}
	creds, err := sidInitCredentials(input.aesKey)
	if err != nil {
		return err
	}
	return multiSIDRunWithCredentials(ctx, primary, peer, input, creds, out)
}

func multiSIDRunWithCredentials(
	ctx context.Context,
	primary, peer staticService,
	input *multiSIDInput,
	creds *sidCredentials,
	out io.Writer,
) (err error) {
	if input == nil || input.sid1 == nil || input.sid7 == nil || creds == nil || out == nil {
		return errSIDStdinInvalidFormat
	}
	multiSIDEnsureProfileInit()

	until, ok := ctx.Deadline()
	if !ok {
		return errors.New("multi-sid 演示需要运行期限")
	}
	if maxUntil := time.Now().Add(19 * time.Second); until.After(maxUntil) {
		until = maxUntil
	}

	disc, err := newMultiSIDDiscovery(primary, peer)
	if err != nil {
		return err
	}
	boots := []string{primary.boot, peer.boot}
	gate1, withdraw1 := probe.NewLoopbackGateWithBoots(boots, nil, until)
	defer withdraw1()
	gate7, withdraw7 := probe.NewLoopbackGateWithBoots(boots, nil, until)
	defer withdraw7()

	cc1, obs1, profObs1To7, err := multiSIDDialPlayer(ctx, disc, gate1, "1 服网关下游")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cc1.Close()) }()

	cc7, obs7, profObs7To1, err := multiSIDDialPlayer(ctx, disc, gate7, "7 服网关下游")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, cc7.Close()) }()

	sharedStore := newMultiSIDRouteStore()
	rt1, err := multiSIDNewRouteTable(sharedStore, multiSIDPrimaryID, multiSIDGate1Endpoint)
	if err != nil {
		return err
	}
	rt7, err := multiSIDNewRouteTable(sharedStore, multiSIDPeerID, multiSIDGate7Endpoint)
	if err != nil {
		return err
	}
	pub := &multiSIDPublicationCheck{
		store: sharedStore,
		rt1:   rt1,
		rt7:   rt7,
		ep1:   multiSIDGate1Endpoint,
		ep7:   multiSIDGate7Endpoint,
	}

	gw1Srv, gw1Addr, err := multiSIDStartGateway(ctx, multiSIDPrimaryID, rt1, obs1, gate1, service.CrossServerProfileConfig{
		MultiSID: true,
		Targets:  []int64{multiSIDPeerID},
		Client:   profObs1To7,
	})
	if err != nil {
		return err
	}
	gw1Stopped := false
	defer func() {
		if !gw1Stopped {
			err = errors.Join(err, sidStopGateway(gw1Srv))
		}
	}()

	gw7Srv, gw7Addr, err := multiSIDStartGateway(ctx, multiSIDPeerID, rt7, obs7, gate7, service.CrossServerProfileConfig{
		MultiSID: true,
		Targets:  nil,
		Client:   profObs7To1,
	})
	if err != nil {
		return err
	}
	gw7Stopped := false
	defer func() {
		if !gw7Stopped {
			err = errors.Join(err, sidStopGateway(gw7Srv))
		}
	}()

	if err := multiSIDVerifyScenario(ctx, gw1Addr, gw7Addr, obs1, obs7, profObs7To1, profObs1To7, pub, input, creds); err != nil {
		return err
	}

	gw1Stopped = true
	gw7Stopped = true
	if stopErr := errors.Join(sidStopGateway(gw1Srv), sidStopGateway(gw7Srv)); stopErr != nil {
		return stopErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, multiSIDOKLine)
	return err
}

func multiSIDRunInitialPhase(
	ctx context.Context,
	gw1Addr, gw7Addr string,
	obs1, obs7 *sidObservedPlayer,
	pub *multiSIDPublicationCheck,
	key1, key7, legacyKey string,
	input *multiSIDInput,
	creds *sidCredentials,
) error {
	c1First, close1First, err := dialRoomClientWithSID(ctx, gw1Addr, input.sid1.uid, 0, 0, input.sid1.loginToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("1 服首次加密 TCP 握手失败: %w", err)
	}
	defer close1First()

	c7First, close7First, err := dialRoomClientWithSID(ctx, gw7Addr, input.sid7.uid, 0, 0, input.sid7.loginToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("7 服首次加密 TCP 握手失败: %w", err)
	}
	defer close7First()

	if _, err := sidLogin(ctx, c1First, false); err != nil {
		return fmt.Errorf("1 服首次登录失败: %w", err)
	}
	if _, err := sidLogin(ctx, c7First, false); err != nil {
		return fmt.Errorf("7 服首次登录失败: %w", err)
	}
	if err := pub.verifyConcurrentOnline(ctx, input.sid1.color, input.sid1.uid, key1, key7, legacyKey, "首连双在线"); err != nil {
		return err
	}
	if err := multiSIDRename(ctx, c1First, multiSIDNamePrimary); err != nil {
		return fmt.Errorf("1 服改名 %s 失败: %w", multiSIDNamePrimary, err)
	}
	if err := multiSIDRename(ctx, c7First, multiSIDNamePeer); err != nil {
		return fmt.Errorf("7 服改名 %s 失败: %w", multiSIDNamePeer, err)
	}
	if err := c1First.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("1 服首次心跳失败: %w", err)
	}
	if err := c7First.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("7 服首次心跳失败: %w", err)
	}

	close1First()
	close7First()
	if err := obs1.waitClosed(ctx, 0); err != nil {
		return fmt.Errorf("1 服首连关闭失败: %w", err)
	}
	if err := obs7.waitClosed(ctx, 0); err != nil {
		return fmt.Errorf("7 服首连关闭失败: %w", err)
	}
	return nil
}

func multiSIDVerifyScenario(
	ctx context.Context,
	gw1Addr, gw7Addr string,
	obs1, obs7 *sidObservedPlayer,
	profObs7To1, profObs1To7 *multiSIDObservedProfileClient,
	pub *multiSIDPublicationCheck,
	input *multiSIDInput,
	creds *sidCredentials,
) error {
	if obs1 == nil || obs7 == nil || pub == nil || input == nil || input.sid1 == nil || input.sid7 == nil || creds == nil {
		return errors.New("multi-sid 联调参数不完整")
	}
	key1, key7, legacyKey, err := pub.verifyScopedKeys(input.sid1.color, input.sid1.uid)
	if err != nil {
		return err
	}
	if err := multiSIDRunInitialPhase(ctx, gw1Addr, gw7Addr, obs1, obs7, pub, key1, key7, legacyKey, input, creds); err != nil {
		return err
	}

	renewsBefore1 := pub.store.renewSuccessCount(key1, pub.ep1)
	renewsBefore7 := pub.store.renewSuccessCount(key7, pub.ep7)

	c1Second, close1Second, err := dialRoomClientWithSID(ctx, gw1Addr, input.sid1.uid, multiSIDPrimaryID, 0, input.sid1.reissuedToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("1 服重取票 CS=%d 重连握手失败: %w", multiSIDPrimaryID, err)
	}
	defer close1Second()

	c7Second, close7Second, err := dialRoomClientWithSID(ctx, gw7Addr, input.sid7.uid, multiSIDPeerID, 0, input.sid7.reissuedToken, creds.clientKey, creds.serverKey)
	if err != nil {
		return fmt.Errorf("7 服重取票 CS=%d 重连握手失败: %w", multiSIDPeerID, err)
	}
	defer close7Second()

	if err := multiSIDVerifyReconnectAndRenewal(ctx, c1Second, c7Second, pub, key1, key7, legacyKey, renewsBefore1, renewsBefore7, input); err != nil {
		return err
	}
	if err := multiSIDVerifyCrossReadAllowed(ctx, c1Second, obs7, profObs1To7, input.sid1); err != nil {
		return err
	}
	if err := multiSIDVerifyCrossReadForbidden(ctx, c7Second, obs1, profObs7To1); err != nil {
		return err
	}
	if err := c1Second.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("跨服读后 1 服心跳失败: %w", err)
	}
	if err := c7Second.heartbeat(ctx, 0, msg.SCHeartbeat_Succeeded); err != nil {
		return fmt.Errorf("逆向拒绝后 7 服心跳失败: %w", err)
	}
	if err := pub.verifyConcurrentOnline(ctx, input.sid1.color, input.sid1.uid, key1, key7, legacyKey, "跨服校验后双在线"); err != nil {
		return err
	}

	close1Second()
	close7Second()
	if err := obs1.waitClosed(ctx, 1); err != nil {
		return fmt.Errorf("1 服重连关闭失败: %w", err)
	}
	if err := obs7.waitClosed(ctx, 1); err != nil {
		return fmt.Errorf("7 服重连关闭失败: %w", err)
	}
	if err := multiSIDCheckRouteRecords(pub.store, key1, pub.ep1, key7, pub.ep7, legacyKey, 2); err != nil {
		return err
	}
	if err := sidCheckGoodObserver(obs1, multiSIDPrimaryID, input.sid1); err != nil {
		return fmt.Errorf("1 服流核对失败: %w", err)
	}
	if err := sidCheckGoodObserver(obs7, multiSIDPeerID, input.sid7); err != nil {
		return fmt.Errorf("7 服流核对失败: %w", err)
	}
	return nil
}

func multiSIDVerifyReconnectAndRenewal(
	ctx context.Context,
	c1Second, c7Second *roomClient,
	pub *multiSIDPublicationCheck,
	key1, key7, legacyKey string,
	renewsBefore1, renewsBefore7 int,
	input *multiSIDInput,
) error {
	reloaded1, err := sidLogin(ctx, c1Second, true)
	if err != nil {
		return fmt.Errorf("1 服重连冷读登录失败: %w", err)
	}
	if got := reloaded1.GetBasic().GetName(); got != multiSIDNamePrimary {
		return fmt.Errorf("1 服冷读昵称应为 %s，实际为 %q", multiSIDNamePrimary, got)
	}

	reloaded7, err := sidLogin(ctx, c7Second, true)
	if err != nil {
		return fmt.Errorf("7 服重连冷读登录失败: %w", err)
	}
	if got := reloaded7.GetBasic().GetName(); got != multiSIDNamePeer {
		return fmt.Errorf("7 服冷读昵称应为 %s，实际为 %q", multiSIDNamePeer, got)
	}

	if err := pub.verifyConcurrentOnline(ctx, input.sid1.color, input.sid1.uid, key1, key7, legacyKey, "重连双在线"); err != nil {
		return err
	}
	renewCtx, cancelRenew := context.WithTimeout(ctx, multiSIDRenewWaitTimeout)
	defer cancelRenew()
	if err := pub.store.waitRenewed(renewCtx, key1, pub.ep1, renewsBefore1+1); err != nil {
		return fmt.Errorf("1 服正式续期未触发: %w", err)
	}
	if err := pub.store.waitRenewed(renewCtx, key7, pub.ep7, renewsBefore7+1); err != nil {
		return fmt.Errorf("7 服正式续期未触发: %w", err)
	}
	return pub.verifyConcurrentOnline(ctx, input.sid1.color, input.sid1.uid, key1, key7, legacyKey, "续期后双在线")
}

func multiSIDVerifyCrossReadAllowed(
	ctx context.Context,
	c1 *roomClient,
	obs7 *sidObservedPlayer,
	profObs1To7 *multiSIDObservedProfileClient,
	src *sidInput,
) error {
	beforeTunnel7 := obs7.snapshots()
	beforeProf7 := len(profObs1To7.snapshots())

	reply, err := multiSIDReadCrossServerProfile(ctx, c1, multiSIDPeerID)
	if err != nil {
		return fmt.Errorf("1→7 跨服只读本人昵称请求失败: %w", err)
	}
	if reply.GetCode() != msg.SCCrossServerProfile_Succeeded {
		return fmt.Errorf("1→7 跨服只读预期 Succeeded，实际返回 %s", reply.GetCode())
	}
	if reply.GetTargetSid() != multiSIDPeerID {
		return fmt.Errorf("1→7 跨服只读回包 target_sid 应为 %d，实际为 %d", multiSIDPeerID, reply.GetTargetSid())
	}
	if reply.GetName() != multiSIDNamePeer {
		return fmt.Errorf("1→7 跨服只读回包昵称应为 %s，实际为 %q", multiSIDNamePeer, reply.GetName())
	}

	if err := multiSIDAssertNoTunnelSideEffects(beforeTunnel7, obs7.snapshots(), "7 服"); err != nil {
		return err
	}
	if profObs1To7 != nil {
		records := profObs1To7.snapshots()
		if len(records) != beforeProf7+1 {
			return fmt.Errorf("1→7 跨服只读预期 7 服收到 1 次 Unary 请求，实际新增 %d 次", len(records)-beforeProf7)
		}
		rec := records[len(records)-1]
		wantStatus := strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10)
		wantUID := strconv.FormatInt(src.uid, 10)
		wantSrcSID := strconv.FormatInt(multiSIDPrimaryID, 10)
		if rec.failed || rec.targetSID != multiSIDPeerID || rec.respSID != multiSIDPeerID || rec.respName != multiSIDNamePeer {
			return fmt.Errorf("1→7 跨服只读 7 服 Unary 响应异常: failed=%t target=%d resp_sid=%d", rec.failed, rec.targetSID, rec.respSID)
		}
		if rec.status != wantStatus || rec.uid != wantUID || rec.oid != wantUID || rec.sourceSID != wantSrcSID || rec.color != src.color {
			return fmt.Errorf("1→7 跨服只读 7 服 Unary 五元数据不符: status=%q uid=%q oid=%q sid=%q color=%q",
				rec.status, rec.uid, rec.oid, rec.sourceSID, rec.color)
		}
		if rec.invalidReferer {
			return errors.New("1→7 跨服只读 7 服 Unary 可选 Referer 元数据格式无效")
		}
	}
	return nil
}

func multiSIDVerifyCrossReadForbidden(
	ctx context.Context,
	c7 *roomClient,
	obs1 *sidObservedPlayer,
	profObs7To1 *multiSIDObservedProfileClient,
) error {
	beforeTunnel1 := obs1.snapshots()
	beforeProf1 := len(profObs7To1.snapshots())

	reply, err := multiSIDReadCrossServerProfile(ctx, c7, multiSIDPrimaryID)
	if err != nil {
		return fmt.Errorf("7→1 逆向跨服只读应原连接返回拒绝而非断连: %w", err)
	}
	if reply.GetCode() != msg.SCCrossServerProfile_ErrForbidden {
		return fmt.Errorf("7→1 逆向跨服只读预期 ErrForbidden，实际返回 %s", reply.GetCode())
	}
	if reply.GetTargetSid() != multiSIDPrimaryID {
		return fmt.Errorf("7→1 逆向拒绝回包 target_sid 应为 %d，实际为 %d", multiSIDPrimaryID, reply.GetTargetSid())
	}
	if reply.GetName() != "" {
		return errors.New("7→1 逆向拒绝回包不得返回昵称")
	}

	if err := multiSIDAssertNoTunnelSideEffects(beforeTunnel1, obs1.snapshots(), "1 服"); err != nil {
		return err
	}
	if profObs7To1 != nil && len(profObs7To1.snapshots()) != beforeProf1 {
		return fmt.Errorf("7→1 逆向跨服只读不应触达 1 服 Unary 服务，实际新增 %d 次", len(profObs7To1.snapshots())-beforeProf1)
	}
	return nil
}

func multiSIDAssertNoTunnelSideEffects(before, after []sidStreamSnapshot, label string) error {
	if len(after) != len(before) {
		return fmt.Errorf("%s 跨服读期间发生额外激活流: 原 %d 条，现 %d 条", label, len(before), len(after))
	}
	for i := range before {
		if after[i].businessSent != before[i].businessSent {
			return fmt.Errorf("%s 跨服读期间第 %d 条流发生额外业务写入: 原 %d 次，现 %d 次", label, i+1, before[i].businessSent, after[i].businessSent)
		}
	}
	return nil
}

func multiSIDRename(ctx context.Context, c *roomClient, name string) error {
	var reply msg.SCUpdateName
	if err := c.playerCall(ctx, mod.ModuleID_User, int32(seq.UserSeq_UpdateName), &msg.CSUpdateName{Name: name}, &reply); err != nil {
		return err
	}
	if reply.Code != msg.SCUpdateName_Succeeded || reply.IsIllegal {
		return fmt.Errorf("玩家 UpdateName(%s) 失败，返回 %s，非法昵称 %t", name, reply.Code, reply.IsIllegal)
	}
	return nil
}

func multiSIDReadCrossServerProfile(ctx context.Context, c *roomClient, targetSID int64) (*msg.SCCrossServerProfile, error) {
	q := &pkt.Packet{
		Mod:   int32(mod.ModuleID_User),
		Seq:   int32(seq.UserSeq_CrossServerProfile),
		Index: c.index,
	}
	if err := c.sendPacket(ctx, q, &msg.CSCrossServerProfile{TargetSid: targetSID}); err != nil {
		return nil, fmt.Errorf("玩家 %d 跨服只读 target=%d 发送失败: %w", c.uid, targetSID, err)
	}
	remaining := c.playerPushLimit
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var reply pkt.Packet
		if err := c.readPacket(&reply); err != nil {
			return nil, fmt.Errorf("玩家 %d 跨服只读 target=%d 序号 %d 读取回包失败，停止且不重试：%w", c.uid, targetSID, q.Index, err)
		}
		if remaining > 0 && reply.Index == 0 {
			if err := checkPlayerPush(&reply, c.uid); err != nil {
				return nil, err
			}
			remaining--
			continue
		}
		if reply.Mod != q.Mod || reply.Seq != q.Seq || reply.Index != q.Index || reply.ConnId != q.ConnId ||
			reply.Obj != c.uid || reply.RouteId != 0 || reply.DataVersion != 0 || reply.Compress ||
			reply.FragId != 0 || reply.FragCount != 0 || reply.FragIndex != 0 {
			return nil, fmt.Errorf("跨服只读回包不匹配，mod=%d seq=%d index=%d conn=%d route_id=%d obj=%d dv=%d compress=%t frag=%d/%d/%d",
				reply.Mod, reply.Seq, reply.Index, reply.ConnId, reply.RouteId, reply.Obj, reply.DataVersion, reply.Compress,
				reply.FragId, reply.FragIndex, reply.FragCount)
		}
		var out msg.SCCrossServerProfile
		if err := proto.Unmarshal(reply.Data, &out); err != nil {
			return nil, fmt.Errorf("跨服只读回包解码失败: %w", err)
		}
		if len(out.ProtoReflect().GetUnknown()) > 0 {
			return nil, errors.New("跨服只读回包包含未知字段")
		}
		c.index++
		return &out, nil
	}
}
