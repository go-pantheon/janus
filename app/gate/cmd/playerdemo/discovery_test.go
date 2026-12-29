package main

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
)

func TestEverySnapshotWaitsForNext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := make(discovery)
		w, err := d.Watch(t.Context(), playerService)
		require.NoError(t, err)
		node := &registry.ServiceInstance{ID: "same"}
		finished := make(chan error, 3)
		go func() {
			finished <- d.publish(t.Context(), node)
			finished <- d.publish(t.Context())
			finished <- d.publish(t.Context(), node)
		}()
		for i, count := range []int{1, 0, 1} {
			nodes, err := w.Next()
			require.NoError(t, err)
			require.Len(t, nodes, count)
			synctest.Wait()
			require.Len(t, finished, i)
		}
		stopped := make(chan error, 1)
		go func() {
			_, err := w.Next()
			stopped <- err
		}()
		for range 3 {
			require.NoError(t, <-finished)
		}
		require.NoError(t, w.Stop())
		require.ErrorIs(t, <-stopped, context.Canceled)
	})
}
