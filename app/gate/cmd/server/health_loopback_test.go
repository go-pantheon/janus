//go:build janus_loopback

package main

import (
	"net"
	"testing"

	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/stretchr/testify/require"
)

func TestHealthBindsBeforeAdvertising(t *testing.T) {
	t.Parallel()
	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, occupied.Close()) }()
	for _, addr := range []string{occupied.Addr().String(), "127.0.0.1:0"} {
		h, err := gatewayHealth("0.0.0.0:8000", "192.0.2.10:8100", "192.0.2.10", true)
		require.NoError(t, err)
		// Exercise Kratos binding on isolated loopback ports only.
		http.Address(addr)(h.Server)
		ep, err := h.Endpoint()
		if addr == occupied.Addr().String() {
			require.Error(t, err)
			require.Nil(t, ep)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, "http://192.0.2.10:8000", ep.String())
		done := make(chan error, 1)
		go func() { done <- h.Start(t.Context()) }()
		require.NoError(t, h.Stop(t.Context()))
		require.NoError(t, <-done)
	}
}
