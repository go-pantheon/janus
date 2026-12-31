package v1

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v3/transport"
	tcp "github.com/go-pantheon/fabrica-net/tcp/server"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/admission"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	servicev1 "github.com/go-pantheon/janus/gen/api/server/gate/service/push/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const (
	// BroadcastCallersEnv configures the comma-separated allowlist of direct IPv4
	// callers permitted to invoke gRPC PushService.Push for public announcements.
	BroadcastCallersEnv = "PANTHEON_GATE_BROADCAST_CALLERS"

	MetadataColor = "x-pantheon-color"
	MetadataSID   = "x-pantheon-sid"

	TrailerQueued   = "x-pantheon-queued"
	TrailerFailed   = "x-pantheon-failed"
	TrailerRejected = "x-pantheon-rejected"
)

var _ servicev1.PushServiceServer = (*PushService)(nil)

type publicBroadcaster interface {
	BroadcastPublicNotice(ctx context.Context, color string, sid int64, pack xnet.Pack) (queued, failed int, err error)
}

// PushService serves gRPC public announcement pushes when explicitly enabled
// via PANTHEON_GATE_BROADCAST_CALLERS. HTTP Push remains permanently 501, and
// player pushes continue to use the bound tunnel.
type PushService struct {
	servicev1.UnimplementedPushServiceServer
	logger  *slog.Logger
	svc     publicBroadcaster
	gate    *admission.Gate
	callers map[netip.Addr]struct{}
}

// NewPushService preserves the legacy constructor for existing standalone tests
// where PushService stays disabled and returns Unimplemented / HTTP 501.
func NewPushService(logger *slog.Logger, _ *tcp.Server) servicev1.PushServiceServer {
	return &PushService{logger: logger}
}

// NewBroadcastPushService constructs the production PushService wired into the
// gateway servers, reading and strictly validating PANTHEON_GATE_BROADCAST_CALLERS.
func NewBroadcastPushService(logger *slog.Logger, svc *service.Service, g *admission.Gate) (servicev1.PushServiceServer, error) {
	callers, err := BroadcastCallersFromEnv()
	if err != nil {
		return nil, err
	}
	return NewPushServiceWithCallers(logger, svc, g, callers)
}

// NewPushServiceWithCallers constructs PushService with an explicit IPv4 caller allowlist.
// An empty allowlist leaves PushService disabled (returning Unimplemented / HTTP 501).
func NewPushServiceWithCallers(logger *slog.Logger, svc *service.Service, g *admission.Gate, callers []netip.Addr) (servicev1.PushServiceServer, error) {
	if len(callers) == 0 {
		return &PushService{logger: logger, gate: g}, nil
	}
	if svc == nil {
		return nil, errors.New("broadcast push service requires gateway service")
	}
	return newPushServiceWithBroadcaster(logger, svc, g, callers)
}

func newPushServiceWithBroadcaster(logger *slog.Logger, svc publicBroadcaster, g *admission.Gate, callers []netip.Addr) (*PushService, error) {
	if len(callers) == 0 {
		return &PushService{logger: logger, svc: svc, gate: g}, nil
	}
	if svc == nil {
		return nil, errors.New("broadcast push service requires gateway service")
	}
	allowed := make(map[netip.Addr]struct{}, len(callers))
	for i, addr := range callers {
		if !addr.IsValid() || !addr.Is4() || addr.Is4In6() || addr.Zone() != "" {
			return nil, fmt.Errorf("invalid broadcast caller[%d]", i)
		}
		if _, dup := allowed[addr]; dup {
			return nil, fmt.Errorf("duplicate broadcast caller[%d]", i)
		}
		allowed[addr] = struct{}{}
	}
	return &PushService{
		logger:  logger,
		svc:     svc,
		gate:    g,
		callers: allowed,
	}, nil
}

// BroadcastCallersFromEnv reads PANTHEON_GATE_BROADCAST_CALLERS.
// Unset disables broadcast Push; empty, blank, duplicate, or non-IPv4 values fail startup.
func BroadcastCallersFromEnv() ([]netip.Addr, error) {
	raw, ok := os.LookupEnv(BroadcastCallersEnv)
	if !ok {
		return nil, nil
	}
	return ParseBroadcastCallers(raw)
}

// ParseBroadcastCallers parses a comma-separated list of unique canonical IPv4 addresses.
func ParseBroadcastCallers(raw string) ([]netip.Addr, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("invalid %s: empty or padded value", BroadcastCallersEnv)
	}
	parts := strings.Split(raw, ",")
	out := make([]netip.Addr, 0, len(parts))
	seen := make(map[netip.Addr]struct{}, len(parts))
	for i, item := range parts {
		if item == "" || strings.TrimSpace(item) != item {
			return nil, fmt.Errorf("invalid %s[%d]", BroadcastCallersEnv, i)
		}
		addr, err := netip.ParseAddr(item)
		if err != nil || !addr.Is4() || addr.Is4In6() || addr.Zone() != "" || addr.String() != item {
			return nil, fmt.Errorf("invalid %s[%d]", BroadcastCallersEnv, i)
		}
		if _, dup := seen[addr]; dup {
			return nil, fmt.Errorf("duplicate %s[%d]", BroadcastCallersEnv, i)
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out, nil
}

func checkPushUpstreamContext(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !now.Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// CheckCaller verifies transport, allowlist enablement, and direct IPv4 caller
// authorization before entering the Push handler.
func (s *PushService) CheckCaller(ctx context.Context) error {
	// HTTP Push is permanently disabled (501 Not Implemented).
	if tr, ok := transport.FromServerContext(ctx); ok && tr.Kind() != transport.KindGRPC {
		_, err := s.UnimplementedPushServiceServer.Push(ctx, nil)
		return err
	}
	if len(s.callers) == 0 {
		_, err := s.UnimplementedPushServiceServer.Push(ctx, nil)
		return err
	}
	if !s.callerAllowed(ctx) {
		_ = grpc.SetTrailer(ctx, metadata.Pairs(TrailerRejected, "1"))
		return status.Error(codes.PermissionDenied, "broadcast caller rejected")
	}
	return nil
}

func (s *PushService) Push(ctx context.Context, req *servicev1.PushRequest) (*servicev1.PushResponse, error) {
	if err := s.CheckCaller(ctx); err != nil {
		return nil, err
	}

	color, sid, ok := parseBroadcastScope(ctx)
	if !ok {
		_ = grpc.SetTrailer(ctx, metadata.Pairs(TrailerRejected, "1"))
		return nil, status.Error(codes.InvalidArgument, "invalid broadcast metadata")
	}

	if req == nil || req.Body == nil {
		_ = grpc.SetTrailer(ctx, metadata.Pairs(TrailerRejected, "1"))
		return nil, status.Error(codes.InvalidArgument, "missing broadcast body")
	}
	body := req.Body
	raw, err := service.EncodePublicNoticePacket(body.Mod, body.Seq, body.Obj, body.DataVersion, body.Data)
	if err != nil {
		_ = grpc.SetTrailer(ctx, metadata.Pairs(TrailerRejected, "1"))
		return nil, status.Error(codes.InvalidArgument, "invalid broadcast packet")
	}

	if err := checkPushUpstreamContext(ctx, time.Now()); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if s.gate != nil && !s.gate.Ready() {
		if err := checkPushUpstreamContext(ctx, time.Now()); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		return nil, status.Error(codes.Unavailable, "gateway unavailable")
	}
	if err := checkPushUpstreamContext(ctx, time.Now()); err != nil {
		return nil, status.FromContextError(err).Err()
	}

	queued, failed, err := s.svc.BroadcastPublicNotice(ctx, color, sid, raw)
	if err != nil {
		if ctxErr := checkPushUpstreamContext(ctx, time.Now()); ctxErr != nil {
			return nil, status.FromContextError(ctxErr).Err()
		}
		if errors.Is(err, admission.ErrClosed) {
			return nil, status.Error(codes.Unavailable, "gateway unavailable")
		}
		if errors.Is(err, service.ErrBroadcastBusy) {
			return nil, status.Error(codes.Unavailable, "broadcast busy")
		}
		if errors.Is(err, service.ErrInvalidBroadcast) {
			_ = grpc.SetTrailer(ctx, metadata.Pairs(TrailerRejected, "1"))
			return nil, status.Error(codes.InvalidArgument, "invalid broadcast packet")
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		return nil, status.Error(codes.Internal, "broadcast failed")
	}
	if err := checkPushUpstreamContext(ctx, time.Now()); err != nil {
		return nil, status.FromContextError(err).Err()
	}

	if err := grpc.SetTrailer(ctx, metadata.Pairs(
		TrailerQueued, strconv.Itoa(queued),
		TrailerFailed, strconv.Itoa(failed),
	)); err != nil {
		return nil, status.Error(codes.Internal, "failed to record broadcast receipt")
	}

	return &servicev1.PushResponse{
		Pushed: queued > 0 && failed == 0,
	}, nil
}

func (s *PushService) callerAllowed(ctx context.Context) bool {
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil || p.Addr == nil {
		return false
	}
	tcpAddr, ok := p.Addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	addr := tcpAddr.AddrPort().Addr().Unmap()
	if !addr.IsValid() || !addr.Is4() || addr.Zone() != "" {
		return false
	}
	_, allowed := s.callers[addr]
	return allowed
}

func parseBroadcastScope(ctx context.Context) (string, int64, bool) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", 0, false
	}
	colors := md.Get(MetadataColor)
	if len(colors) != 1 || !service.ValidBroadcastColor(colors[0]) {
		return "", 0, false
	}
	sids := md.Get(MetadataSID)
	if len(sids) != 1 {
		return "", 0, false
	}
	sid, ok := service.ParseBroadcastSID(sids[0])
	if !ok {
		return "", 0, false
	}
	return colors[0], sid, true
}
