package cache

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPrefetchLimitsWorkAndStopsWithCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started, stopped atomic.Int32
		c := NewPrefetchingCache[string](t.Context(), Options{}, PrefetchingOptions[string]{
			PrefetchExpires: time.Hour,
			ReloadFn: func(ctx context.Context, _ string) (*string, time.Duration) {
				started.Add(1)
				if _, ok := ctx.Deadline(); !ok {
					t.Error("missing refresh deadline")
				}
				<-ctx.Done()
				stopped.Add(1)

				return nil, 0
			},
		})
		defer c.Stop()
		value := "old"
		for i := range 64 {
			key := strconv.Itoa(i)
			c.Put(key, &value, time.Minute)
			_, _ = c.Get(key)
		}
		time.Sleep(55 * time.Second)
		for i := range 64 {
			got, _ := c.Get(strconv.Itoa(i))
			require.Equal(t, &value, got)
		}
		synctest.Wait()
		require.EqualValues(t, maxConcurrentRefreshes, started.Load())
		c.Stop()
		require.Equal(t, started.Load(), stopped.Load())
		got, _ := c.GetContext(t.Context(), "0")
		require.Nil(t, got)
	})
}
