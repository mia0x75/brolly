package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrefetchingCacheSparseQueriesDoNotExtendWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reloads atomic.Int32
		c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: 24 * time.Hour}, PrefetchingOptions[string]{
			PrefetchExpires: 2 * time.Hour, PrefetchThreshold: 5,
			ReloadFn: func(_ context.Context, _ string) (*string, time.Duration) {
				reloads.Add(1)
				value := "prefetched"

				return &value, time.Minute
			},
		})
		defer c.Stop()
		for range 6 {
			got, _ := c.Get("sparse")
			assert.Nil(t, got, "hourly queries must not become hot in a two-hour window with threshold five")
			time.Sleep(time.Hour)
		}
		assert.Zero(t, reloads.Load())
	})
}

func TestPrefetchingCacheCountsConcurrentQueries(t *testing.T) {
	const queries = 128
	var reloads atomic.Int32
	c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: time.Hour}, PrefetchingOptions[string]{
		PrefetchExpires: time.Minute, PrefetchThreshold: queries,
		ReloadFn: func(_ context.Context, _ string) (*string, time.Duration) {
			reloads.Add(1)
			value := "prefetched"

			return &value, time.Minute
		},
	})
	defer c.Stop()
	var wg sync.WaitGroup
	for range queries {
		wg.Go(func() { _, _ = c.Get("hot") })
	}
	wg.Wait()
	require.Zero(t, reloads.Load())
	got, _ := c.Get("hot")
	require.NotNil(t, got)
	assert.Equal(t, "prefetched", *got)
	assert.EqualValues(t, 1, reloads.Load())
}
