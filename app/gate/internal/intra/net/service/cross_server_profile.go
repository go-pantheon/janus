package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xcontext"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/client/routing"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/slimetric"
	climsg "github.com/go-pantheon/janus/gen/api/client/message"
	climod "github.com/go-pantheon/janus/gen/api/client/module"
	clipkt "github.com/go-pantheon/janus/gen/api/client/packet"
	cliseq "github.com/go-pantheon/janus/gen/api/client/sequence"
	gatev1 "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	playerv1 "github.com/go-pantheon/janus/gen/api/server/player/intra/v1"
	"google.golang.org/grpc/codes"
	grpcmd "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	// MultiSIDEnv explicitly enables multi-logical-server mode when set to "1".
	// Unset keeps single-server mode; any other value (including "" or "0") is rejected.
	MultiSIDEnv = "PANTHEON_MULTI_SID"

	// ProfileTargetsEnv configures the comma-separated allowlist of canonical positive
	// target server IDs permitted for cross-server self-profile reads from this gateway.
	// Unset disables cross-server profile reads. Allowed only when PANTHEON_MULTI_SID=1.
	ProfileTargetsEnv = "PANTHEON_PROFILE_TARGETS"

	// CrossServerProfileTimeout bounds a single cross-server self-profile unary RPC
	// with no retry or fallback.
	CrossServerProfileTimeout = 2 * time.Second

	maxCrossServerProfileRequestBytes = 64
)

// CrossServerProfileConfig configures multi-SID cross-server self-profile routing
// on a Service instance without reading process environment variables.
type CrossServerProfileConfig struct {
	MultiSID bool
	Targets  []int64
	Client   playerv1.CrossServerProfileServiceClient
}

// ParseMultiSID parses PANTHEON_MULTI_SID strictly: unset -> false, "1" -> true,
// all other values (including "", "0", whitespace) -> error without echoing raw input.
func ParseMultiSID(raw string, present bool) (bool, error) {
	if !present {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s: must be unset or 1", MultiSIDEnv)
}

// MultiSIDEnabled resolves PANTHEON_MULTI_SID from the process environment.
func MultiSIDEnabled() (bool, error) {
	raw, present := os.LookupEnv(MultiSIDEnv)
	return ParseMultiSID(raw, present)
}

// ResolveProfileTargets parses PANTHEON_PROFILE_TARGETS strictly:
// unset -> disabled (nil); when multiSID is false, any present value is rejected;
// when multiSID is true, raw must be a non-empty comma-separated list of unique,
// canonical positive base-10 int64 server IDs without whitespace and excluding selfSID.
func ResolveProfileTargets(raw string, present bool, selfSID int64, multiSID bool) ([]int64, error) {
	if selfSID <= 0 {
		return nil, errors.New("self server id must be positive")
	}
	if !present {
		return nil, nil
	}
	if !multiSID {
		return nil, fmt.Errorf("%s requires %s=1", ProfileTargetsEnv, MultiSIDEnv)
	}
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("invalid %s: empty or padded value", ProfileTargetsEnv)
	}
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	seen := make(map[int64]struct{}, len(parts))
	for i, item := range parts {
		sid, err := ParseServerID(item)
		if err != nil {
			return nil, fmt.Errorf("invalid %s[%d]", ProfileTargetsEnv, i)
		}
		if sid == selfSID {
			return nil, fmt.Errorf("invalid %s[%d]: self server id is forbidden", ProfileTargetsEnv, i)
		}
		if _, dup := seen[sid]; dup {
			return nil, fmt.Errorf("duplicate %s[%d]", ProfileTargetsEnv, i)
		}
		seen[sid] = struct{}{}
		out = append(out, sid)
	}
	slices.Sort(out)
	return out, nil
}

// ResolveProfileTargetsFromEnv resolves PANTHEON_PROFILE_TARGETS from the process environment.
func ResolveProfileTargetsFromEnv(selfSID int64, multiSID bool) ([]int64, error) {
	raw, present := os.LookupEnv(ProfileTargetsEnv)
	return ResolveProfileTargets(raw, present, selfSID, multiSID)
}

// ValidateProfileTargets validates a programmatic target SID slice for a gateway
// bound to selfSID and multiSID, returning an immutable lookup map.
func ValidateProfileTargets(selfSID int64, multiSID bool, targets []int64) (map[int64]struct{}, error) {
	if selfSID <= 0 {
		return nil, errors.New("self server id must be positive")
	}
	if !multiSID {
		if len(targets) > 0 {
			return nil, fmt.Errorf("cross-server profile targets require %s=1", MultiSIDEnv)
		}
		return nil, nil
	}
	if len(targets) == 0 {
		return nil, nil
	}
	allowed := make(map[int64]struct{}, len(targets))
	for i, sid := range targets {
		if sid <= 0 {
			return nil, fmt.Errorf("invalid cross-server profile target[%d]", i)
		}
		if sid == selfSID {
			return nil, fmt.Errorf("invalid cross-server profile target[%d]: self server id is forbidden", i)
		}
		if _, dup := allowed[sid]; dup {
			return nil, fmt.Errorf("duplicate cross-server profile target[%d]", i)
		}
		allowed[sid] = struct{}{}
	}
	return allowed, nil
}

// ConfigureCrossServerProfile validates and installs multi-SID cross-server
// self-profile routing configuration on this Service instance.
func (s *Service) ConfigureCrossServerProfile(cfg CrossServerProfileConfig) error {
	if !s.domain.valid || s.domain.sid <= 0 {
		return errors.New("cross-server profile requires a valid gateway auth domain")
	}
	allowed, err := ValidateProfileTargets(s.domain.sid, cfg.MultiSID, cfg.Targets)
	if err != nil {
		return err
	}
	s.multiSID = cfg.MultiSID
	s.profileTargets = allowed
	s.crossProfileClient = cfg.Client
	return nil
}

// SetCrossServerProfileClient injects the unary CrossServerProfileServiceClient
// without altering configured multi-SID mode or allowed targets.
func (s *Service) SetCrossServerProfileClient(client playerv1.CrossServerProfileServiceClient) {
	s.crossProfileClient = client
}

// MultiSID reports whether multi-SID mode is enabled on this Service instance.
func (s *Service) MultiSID() bool {
	return s.multiSID
}

// ProfileTargets returns a sorted copy of the allowed cross-server profile target SIDs.
func (s *Service) ProfileTargets() []int64 {
	if !s.multiSID || len(s.profileTargets) == 0 {
		return nil
	}
	out := make([]int64, 0, len(s.profileTargets))
	for sid := range s.profileTargets {
		out = append(out, sid)
	}
	slices.Sort(out)
	return out
}

func (s *Service) allowsProfileTarget(targetSID int64) bool {
	if !s.multiSID || targetSID <= 0 || len(s.profileTargets) == 0 {
		return false
	}
	_, ok := s.profileTargets[targetSID]
	return ok
}

func (s *Service) crossProfileTimeoutDuration() time.Duration {
	if s.crossProfileTimeout > 0 {
		return s.crossProfileTimeout
	}
	return CrossServerProfileTimeout
}

func isCrossServerProfilePacket(p *clipkt.Packet) bool {
	return p.Mod == int32(climod.ModuleID_User) && p.Seq == int32(cliseq.UserSeq_CrossServerProfile)
}

func decodeCrossServerProfileRequest(data []byte) (*climsg.CSCrossServerProfile, error) {
	if len(data) > maxCrossServerProfileRequestBytes {
		return nil, errors.New("cross-server profile request exceeds size limit")
	}
	seenTarget := false
	for b := data; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, errors.New("invalid cross-server profile wire tag")
		}
		if num != 1 || typ != protowire.VarintType {
			return nil, errors.New("cross-server profile forbids unknown or forged fields")
		}
		if seenTarget {
			return nil, errors.New("cross-server profile forbids duplicate target_sid")
		}
		seenTarget = true
		b = b[n:]
		_, vn := protowire.ConsumeVarint(b)
		if vn < 0 {
			return nil, errors.New("invalid cross-server profile target_sid varint")
		}
		b = b[vn:]
	}
	req := new(climsg.CSCrossServerProfile)
	if err := proto.Unmarshal(data, req); err != nil {
		return nil, fmt.Errorf("decode cross-server profile request: %w", err)
	}
	if len(req.ProtoReflect().GetUnknown()) > 0 {
		return nil, errors.New("cross-server profile forbids unknown fields")
	}
	return req, nil
}

func (s *Service) crossProfileReferer(th xnet.TunnelManager) string {
	epFn := s.grpcEndpoint
	if epFn == nil {
		epFn = profile.GRPCEndpoint
	}
	ep := epFn()
	if ep == "" {
		return ""
	}
	if w, ok := th.(interface{ WID() uint64 }); ok {
		return fmt.Sprintf("%s#%d", ep, w.WID())
	}
	return ep
}

func mapCrossServerProfileError(err error) climsg.SCCrossServerProfile_Code {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return climsg.SCCrossServerProfile_ErrUnavailable
	}
	switch status.Code(err) {
	case codes.InvalidArgument:
		return climsg.SCCrossServerProfile_ErrInvalidTarget
	case codes.PermissionDenied:
		return climsg.SCCrossServerProfile_ErrForbidden
	case codes.NotFound:
		return climsg.SCCrossServerProfile_ErrNotFound
	default:
		return climsg.SCCrossServerProfile_ErrUnavailable
	}
}

func (s *Service) validateCrossProfileSession(ss xnet.Session) error {
	if ss == nil || ss.UID() <= 0 || ss.SID() <= 0 || !ValidBroadcastColor(ss.Color()) {
		return errors.New("cross-server profile requires valid authenticated session identity")
	}
	if ss.Status() != int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE) {
		return errors.New("cross-server profile requires gate session status")
	}
	if s.domain.valid && (ss.SID() != s.domain.sid || ss.Color() != s.domain.color) {
		return errors.New("cross-server profile session does not match gateway domain")
	}
	return nil
}

func (s *Service) queryCrossServerProfile(
	sessionCtx context.Context, ss xnet.Session, th xnet.TunnelManager, targetSID int64,
) (*climsg.SCCrossServerProfile, error) {
	reply := &climsg.SCCrossServerProfile{TargetSid: targetSID}
	switch {
	case targetSID <= 0 || targetSID == ss.SID():
		reply.Code = climsg.SCCrossServerProfile_ErrInvalidTarget
		return reply, nil
	case !s.allowsProfileTarget(targetSID):
		reply.Code = climsg.SCCrossServerProfile_ErrForbidden
		return reply, nil
	case s.crossProfileClient == nil:
		reply.Code = climsg.SCCrossServerProfile_ErrUnavailable
		return reply, nil
	}

	rpcCtx, cancelRPC := context.WithTimeout(sessionCtx, s.crossProfileTimeoutDuration())
	defer cancelRPC()

	md := grpcmd.New(map[string]string{
		xcontext.CtxStatus: strconv.FormatInt(int64(gatev1.OnlineStatus_ONLINE_STATUS_GATE), 10),
		xcontext.CtxUID:    strconv.FormatInt(ss.UID(), 10),
		xcontext.CtxOID:    strconv.FormatInt(ss.UID(), 10),
		xcontext.CtxSID:    strconv.FormatInt(ss.SID(), 10),
		xcontext.CtxColor:  ss.Color(),
	})
	if ip := ss.ClientIP(); ip != "" {
		md.Set(xcontext.CtxClientIP, ip)
	}
	if referer := s.crossProfileReferer(th); referer != "" {
		md.Set(xcontext.CtxReferer, referer)
		md.Set(xcontext.CtxGateReferer, referer)
	}
	attempt := &routing.UnaryAttempt{Gate: s.routes.Admission, TargetSID: targetSID}
	rpcCtx = grpcmd.NewOutgoingContext(attempt.Context(rpcCtx), md)

	resp, rpcErr := s.crossProfileClient.ReadCrossServerSelfProfile(rpcCtx, &playerv1.ReadCrossServerSelfProfileRequest{
		TargetSid: targetSID,
	})
	if err := s.checkSession(ss); err != nil {
		return nil, err
	}
	if err := sessionCtx.Err(); err != nil {
		return nil, err
	}

	switch {
	case rpcErr != nil:
		reply.Code = mapCrossServerProfileError(rpcErr)
	case resp == nil || len(resp.ProtoReflect().GetUnknown()) > 0 || resp.GetSid() != targetSID:
		reply.Code = climsg.SCCrossServerProfile_ErrUnavailable
	default:
		reply.Code = climsg.SCCrossServerProfile_Succeeded
		reply.Name = resp.GetName()
	}
	return reply, nil
}

func (s *Service) handleCrossServerProfile(
	ctx context.Context, ss xnet.Session, th xnet.TunnelManager, p *clipkt.Packet, start time.Time,
) error {
	rec := s.recorder()
	op := slimetric.OpPlayerForward

	if err := s.validateCrossProfileSession(ss); err != nil {
		recordReject(rec, false, op, start)
		return err
	}
	p.Obj = ss.UID()

	cs, err := decodeCrossServerProfileRequest(p.Data)
	if err != nil {
		recordReject(rec, false, op, start)
		return err
	}

	pusher, ok := th.(guardedPusher)
	if !ok {
		err := errors.New("worker cannot deliver cross-server profile reply")
		recordErr(rec, false, op, slimetric.ErrorInternal, start)
		return err
	}

	g := s.routes.Admission
	if g != nil && !g.Enter() {
		err := s.unavailable(ctx, ss, th, p)
		recordRefusal(rec, false, op, slimetric.ReasonAdmissionClosed, err, start)
		return err
	}

	var settleOnce sync.Once
	settle := func(writeErr error) {
		if g == nil {
			return
		}
		settleOnce.Do(func() {
			if writeErr != nil {
				g.Abandon(1)
			} else {
				g.Leave()
			}
		})
	}

	sessionCtx, releaseSession, err := s.routes.TunnelContext(ctx, ss)
	if err != nil {
		settle(err)
		recordErr(rec, false, op, slimetric.ClassifyError(err), start)
		return err
	}
	defer releaseSession()

	reply, err := s.queryCrossServerProfile(sessionCtx, ss, th, cs.GetTargetSid())
	if err != nil {
		settle(err)
		recordErr(rec, false, op, slimetric.ClassifyError(err), start)
		return err
	}
	if err := s.checkSession(ss); err != nil {
		settle(err)
		recordErr(rec, false, op, slimetric.ClassifyError(err), start)
		return err
	}

	out, err := marshalCrossServerProfileReply(ss.UID(), p.Index, p.ConnId, reply)
	if err != nil {
		settle(err)
		recordErr(rec, false, op, slimetric.ErrorInternal, start)
		return err
	}

	guard := xnet.WriteGuard{
		Retired:     s.routes.SessionDone(ss),
		BeforeWrite: func() bool { return s.checkSession(ss) == nil },
		AfterWrite:  settle,
	}
	if err := pusher.PushGuarded(sessionCtx, out, guard); err != nil {
		settle(err)
		recordErr(rec, false, op, slimetric.ClassifyError(err), start)
		return err
	}
	rec.RecordOK(op, time.Since(start))
	return nil
}

func marshalCrossServerProfileReply(uid int64, index, connID int32, reply *climsg.SCCrossServerProfile) ([]byte, error) {
	data, err := proto.Marshal(reply)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&clipkt.Packet{
		Mod:     int32(climod.ModuleID_User),
		Seq:     int32(cliseq.UserSeq_CrossServerProfile),
		Obj:     uid,
		RouteId: 0,
		Index:   index,
		ConnId:  connID,
		Data:    data,
	})
}
