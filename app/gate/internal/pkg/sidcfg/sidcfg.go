// Package sidcfg centralizes strict parsing of PANTHEON_SID and PANTHEON_MULTI_SID.
package sidcfg

import (
	"errors"
	"fmt"
	"os"
	"strconv"
)

const (
	// ServerIDEnv fixes the gateway's authorized server ID at startup.
	ServerIDEnv = "PANTHEON_SID"

	// MultiSIDEnv explicitly enables multi-logical-server mode when set to "1".
	MultiSIDEnv = "PANTHEON_MULTI_SID"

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
