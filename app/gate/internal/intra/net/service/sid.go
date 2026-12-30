package service

import (
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/go-pantheon/fabrica-util/errors"
	intrav1 "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
)

const (
	// ServerIDEnv fixes the gateway's authorized server ID at startup.
	// Unset defaults to 1 (allowing legacy zero-SID tickets only when CS=0/1);
	// any explicitly set value (including "1") must be a canonical positive int64
	// and enforces strict positive-SID ticket matching.
	ServerIDEnv = "PANTHEON_SID"

	// DefaultServerID is the implicit server ID used when PANTHEON_SID is unset.
	DefaultServerID int64 = 1
)

// ServerIDConfig captures the startup-resolved server ID and whether it was
// explicitly configured (strict mode) or defaulted from an unset PANTHEON_SID.
type ServerIDConfig struct {
	ID       int64
	Explicit bool
}

// ParseServerID parses a canonical positive base-10 int64 server ID
// without sign, whitespace, leading zeros, or overflow.
func ParseServerID(raw string) (int64, error) {
	if raw == "" || raw[0] < '1' || raw[0] > '9' {
		return 0, errors.New("invalid server id")
	}
	sid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sid <= 0 || strconv.FormatInt(sid, 10) != raw {
		return 0, errors.New("invalid server id")
	}
	return sid, nil
}

// ResolveServerID resolves a server ID from an environment value and presence flag.
// Unset defaults to 1 with Explicit=false; explicit values (including "1") must be
// canonical positive int64 with Explicit=true.
func ResolveServerID(raw string, present bool) (ServerIDConfig, error) {
	if !present {
		return ServerIDConfig{ID: DefaultServerID, Explicit: false}, nil
	}
	sid, err := ParseServerID(raw)
	if err != nil {
		return ServerIDConfig{}, fmt.Errorf("invalid %s: must be canonical positive int64", ServerIDEnv)
	}
	return ServerIDConfig{ID: sid, Explicit: true}, nil
}

// ResolveServerIDFromEnv resolves PANTHEON_SID from the process environment.
func ResolveServerIDFromEnv() (ServerIDConfig, error) {
	raw, present := os.LookupEnv(ServerIDEnv)
	return ResolveServerID(raw, present)
}

// ValidAuthZone checks that a configured gateway zone fits in AuthToken.Location (0..math.MaxInt32),
// preserving baseline configs that omit label.zone (default 0) as well as positive zones (e.g. 1).
func ValidAuthZone(zone uint32) bool {
	return zone <= math.MaxInt32
}

// ValidStrictAuthZone checks that an explicitly injected domain zone is strictly positive
// and fits in AuthToken.Location (1..math.MaxInt32).
func ValidStrictAuthZone(zone uint32) bool {
	return zone > 0 && zone <= math.MaxInt32
}

type authDomain struct {
	sid      int64
	explicit bool
	color    string
	zone     uint32
	valid    bool
}

func newAuthDomain(sid int64, explicit bool, color string, zone uint32, requirePositiveZone bool) (authDomain, error) {
	if sid <= 0 {
		return authDomain{}, errors.New("gateway auth domain requires positive sid")
	}
	if !ValidBroadcastColor(color) {
		return authDomain{}, errors.New("gateway auth domain requires valid color")
	}
	if requirePositiveZone {
		if !ValidStrictAuthZone(zone) {
			return authDomain{}, errors.New("gateway auth domain requires positive zone")
		}
	} else if !ValidAuthZone(zone) {
		return authDomain{}, errors.New("gateway auth domain zone out of range")
	}
	return authDomain{
		sid:      sid,
		explicit: explicit,
		color:    color,
		zone:     zone,
		valid:    true,
	}, nil
}

func (d authDomain) validateToken(token *intrav1.AuthToken, csSID int64) (int64, error) {
	if !d.valid {
		return 0, errors.New("[net.auth] gateway auth domain is not configured")
	}
	if token == nil {
		return 0, errors.New("[net.auth] token is nil")
	}
	if token.AccountId <= 0 {
		return 0, errors.New("[net.auth] account id must be positive")
	}
	if token.Status != intrav1.OnlineStatus_ONLINE_STATUS_GATE {
		return 0, errors.Errorf("[net.auth] invalid token status=%d", token.Status)
	}
	if token.Color != d.color {
		return 0, errors.New("[net.auth] token color does not match gateway domain")
	}
	if token.Location < 0 || token.Location != int32(d.zone) {
		return 0, errors.New("[net.auth] token location does not match gateway domain")
	}
	return d.resolveSessionSID(token.ServerId, csSID)
}

func (d authDomain) resolveSessionSID(tokenSID, csSID int64) (int64, error) {
	if !d.valid {
		return 0, errors.New("[net.auth] gateway auth domain is not configured")
	}
	if csSID < 0 || tokenSID < 0 {
		return 0, errors.New("[net.auth] server id must not be negative")
	}
	if tokenSID == 0 {
		if d.explicit || d.sid != DefaultServerID {
			return 0, errors.New("[net.auth] legacy zero server id ticket is forbidden")
		}
		if csSID != 0 && csSID != DefaultServerID {
			return 0, errors.New("[net.auth] client server id does not match legacy default server")
		}
		return DefaultServerID, nil
	}
	if tokenSID != d.sid {
		return 0, errors.New("[net.auth] token server id does not match gateway domain")
	}
	if csSID != 0 && csSID != tokenSID {
		return 0, errors.New("[net.auth] client server id does not match token server id")
	}
	return tokenSID, nil
}
