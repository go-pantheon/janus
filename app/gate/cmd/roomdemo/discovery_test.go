package main

import (
	"context"
	"testing"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/stretchr/testify/require"
)

func TestStaticRoom(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"localhost:5", "127.0.0.1:0", "127.0.0.1:65536", "0.0.0.0:5", "[::1]:5", "192.0.2.1:9", "127.0.0.1:5/path"} {
		_, err := (staticService{roomService, addr, "boot"}).Watch(t.Context(), roomService)
		require.Error(t, err, addr)
	}
	d := staticService{roomService, "127.0.0.1:65535", "boot-17"}
	_, err := d.Watch(t.Context(), "roma.player.service")
	require.Error(t, err)
	w, err := d.Watch(t.Context(), roomService)
	require.NoError(t, err)
	nodes, err := w.Next()
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.Equal(t, []string{"grpc://127.0.0.1:65535"}, nodes[0].Endpoints)
	require.Equal(t, map[string]string{profile.ProfileKey: "dev", profile.ColorKey: "blue", "pantheon.boot": "boot-17", "pantheon.shards": "1", "pantheon.shard": "0"}, nodes[0].Metadata)
	require.NoError(t, w.Stop())
	_, err = w.Next()
	require.ErrorIs(t, err, context.Canceled)
}
