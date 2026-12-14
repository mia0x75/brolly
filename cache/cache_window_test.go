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
		old := "old"
		for range 6 {
			c.Put("sparse", &old, time.Minute)
			time.Sleep(55 * time.Second)
			got, _ := c.Get("sparse")
			require.Equal(t, &old, got)
			synctest.Wait()
			time.Sleep(time.Hour - 55*time.Second)
		}
		assert.Zero(t, reloads.Load())
	})
}

func TestPrefetchingCacheCountsConcurrentQueries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
		old := "old"
		c.Put("hot", &old, time.Minute)
		time.Sleep(55 * time.Second)
		var wg sync.WaitGroup
		for range queries {
			wg.Go(func() { _, _ = c.Get("hot") })
		}
		wg.Wait()
		synctest.Wait()
		require.Zero(t, reloads.Load())
		_, _ = c.Get("hot")
		synctest.Wait()
		got, _ := c.Get("hot")
		require.NotNil(t, got)
		assert.Equal(t, "prefetched", *got)
		assert.EqualValues(t, 1, reloads.Load())
	})
}
