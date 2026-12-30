package router

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/router/routetable"
	"github.com/go-pantheon/fabrica-kit/router/routetable/redis"
	"github.com/go-pantheon/janus/app/gate/internal/data"
)

const (
	serverIDEnv     = "PANTHEON_SID"
	multiSIDEnv     = "PANTHEON_MULTI_SID"
	defaultServerID = int64(1)
)

type RouteTable struct {
	routetable.RouteTable
	PublicationEndpoint string
}

// Endpoint returns the gateway publication endpoint configured on this instance,
// falling back dynamically to profile.GRPCEndpoint() when unset.
func (rt *RouteTable) Endpoint() string {
	if rt != nil && rt.PublicationEndpoint != "" {
		return rt.PublicationEndpoint
	}
	return profile.GRPCEndpoint()
}

// ValidateServiceName checks that serviceName is a valid base gateway service
// namespace suitable for route table keys without embedded SID scopes.
func ValidateServiceName(serviceName string) error {
	if serviceName == "" || strings.TrimSpace(serviceName) != serviceName {
		return errors.New("route table service name is required")
	}
	if strings.ContainsAny(serviceName, "_ \t\r\n{}/\x00") {
		return errors.New("invalid route table service name")
	}
	if strings.HasPrefix(serviceName, ".") || strings.HasSuffix(serviceName, ".") || strings.Contains(serviceName, "..") {
		return errors.New("invalid route table service name")
	}
	if strings.Contains(serviceName, ".sid.") || strings.HasSuffix(serviceName, ".sid") {
		return errors.New("route table service name must not include sid scope")
	}
	return nil
}

// ScopedNamespace returns the route table namespace for serviceName.
// Only explicit multi-SID mode uses "<serviceName>.sid.<sid>"; single-server
// mode (including non-1 SIDs such as 7) preserves the legacy "<serviceName>".
func ScopedNamespace(serviceName string, multi bool, sid int64) (string, error) {
	if err := ValidateServiceName(serviceName); err != nil {
		return "", err
	}
	if multi {
		if sid <= 0 {
			return "", errors.New("multi-sid route table requires positive sid")
		}
		return serviceName + ".sid." + strconv.FormatInt(sid, 10), nil
	}
	if sid < 0 {
		return "", errors.New("route table sid must not be negative")
	}
	return serviceName, nil
}

// NewScopedRouteTable constructs a gateway RouteTable backed by the real
// routetable.NewMasterRouteTable using the shared single-/multi-SID namespace.
func NewScopedRouteTable(store routetable.Data, serviceName string, multi bool, sid int64, ttl time.Duration) (*RouteTable, error) {
	if store == nil {
		return nil, errors.New("route table store is required")
	}
	if ttl < 0 {
		return nil, errRouteTTL
	}
	ns, err := ScopedNamespace(serviceName, multi, sid)
	if err != nil {
		return nil, err
	}
	return &RouteTable{
		RouteTable: routetable.NewMasterRouteTable(store, ns, routetable.WithTTL(ttl)),
	}, nil
}

// NewRouteTableFromEnv constructs a formal Redis-backed gateway RouteTable
// using PANTHEON_MULTI_SID and PANTHEON_SID.
func NewRouteTableFromEnv(d *data.Data, serviceName string) (*RouteTable, error) {
	if d == nil || d.Rdb == nil {
		return nil, errors.New("route table redis client is required")
	}
	multi, sid, err := resolveRouteScopeFromEnv()
	if err != nil {
		return nil, err
	}
	store := &routeStore{
		Data:   redis.New(d.Rdb),
		client: d.Rdb,
	}
	return NewScopedRouteTable(store, serviceName, multi, sid, d.GatewayRouteTableAliveDuration)
}

// NewRouteTable constructs the wired production gateway route table from the
// initialized profile service name and startup SID environment variables.
func NewRouteTable(d *data.Data) (*RouteTable, error) {
	return NewRouteTableFromEnv(d, profile.ServiceName())
}

func AddRouteTable(ctx context.Context, rt *RouteTable, color string, uid int64) error {
	if rt == nil || rt.RouteTable == nil {
		return errors.New("route table is nil")
	}
	return rt.Set(ctx, color, uid, rt.Endpoint())
}

func RenewRouteTable(ctx context.Context, rt *RouteTable, color string, uid int64) error {
	if rt == nil || rt.RouteTable == nil {
		return errors.New("route table is nil")
	}
	return rt.RenewSelf(ctx, color, uid, rt.Endpoint())
}

func resolveRouteScopeFromEnv() (multi bool, sid int64, err error) {
	multiRaw, multiPresent := os.LookupEnv(multiSIDEnv)
	multi, err = parseMultiSID(multiRaw, multiPresent)
	if err != nil {
		return false, 0, err
	}
	sidRaw, sidPresent := os.LookupEnv(serverIDEnv)
	if !sidPresent {
		return multi, defaultServerID, nil
	}
	sid, err = parseCanonicalSID(sidRaw)
	if err != nil {
		return false, 0, err
	}
	return multi, sid, nil
}

func parseMultiSID(raw string, present bool) (bool, error) {
	if !present {
		return false, nil
	}
	if raw == "1" {
		return true, nil
	}
	return false, fmt.Errorf("invalid %s: must be unset or 1", multiSIDEnv)
}

func parseCanonicalSID(raw string) (int64, error) {
	if raw == "" || raw[0] < '1' || raw[0] > '9' {
		return 0, fmt.Errorf("invalid %s: must be canonical positive int64", serverIDEnv)
	}
	sid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sid <= 0 || strconv.FormatInt(sid, 10) != raw {
		return 0, fmt.Errorf("invalid %s: must be canonical positive int64", serverIDEnv)
	}
	return sid, nil
}
