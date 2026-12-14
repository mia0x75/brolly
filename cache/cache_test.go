package cache

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/helpertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewCache_BasicOperations(t *testing.T) {
	c := NewCache[string](Options{CleanupInterval: time.Hour})
	c.Start(t.Context())
	defer c.Stop()

	val := "entry"
	c.Put("k", &val, time.Hour)

	retrieved, ttl := c.Get("k")
	require.NotNil(t, retrieved)
	assert.Equal(t, "entry", *retrieved)
	assert.Positive(t, ttl)

	assert.Equal(t, 1, c.TotalCount())

	c.Clear()
	assert.Equal(t, 0, c.TotalCount())
}

func TestCacheOverwriteKeepsValueAndExpiryTogether(t *testing.T) {
	c := NewCache[int](Options{})
	short, long := 1, 2
	c.Put("key", &short, time.Minute)
	done := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			c.Put("key", &short, time.Minute)
			c.Put("key", &long, time.Hour)
		}
	})
	defer func() { close(done); writer.Wait() }()
	for range 100_000 {
		value, ttl := c.Get("key")
		require.NotNil(t, value)
		if *value == short {
			require.LessOrEqual(t, ttl, time.Minute)
		} else {
			require.Greater(t, ttl, 30*time.Minute)
		}
	}
}

func TestNewCache_ZeroExpirationNotCached(t *testing.T) {
	c := NewCache[string](Options{})
	c.Start(t.Context())
	defer c.Stop()

	val := "entry"
	c.Put("k", &val, 0)

	got, _ := c.Get("k")
	assert.Nil(t, got)
	assert.Equal(t, 0, c.TotalCount())
}

func TestNewCache_Callbacks(t *testing.T) {
	var hits atomic.Int32
	var misses atomic.Int32
	var puts atomic.Int32

	c := NewCache[string](Options{
		CleanupInterval: time.Hour,
		OnCacheHitFn:    func(key string) { hits.Add(1) },
		OnCacheMissFn:   func(key string) { misses.Add(1) },
		OnAfterPutFn:    func(count int) { puts.Add(1) },
	})
	c.Start(t.Context())
	defer c.Stop()

	val := "entry"
	c.Put("k", &val, time.Hour)

	retrieved, _ := c.Get("k")
	require.NotNil(t, retrieved)

	c.Get("missing")

	assert.Equal(t, int32(1), hits.Load())
	assert.Equal(t, int32(1), misses.Load())
	assert.Equal(t, int32(1), puts.Load())
}

func TestNewCache_Expires(t *testing.T) {
	c := NewCache[string](Options{CleanupInterval: time.Millisecond})
	c.Start(t.Context())
	defer c.Stop()

	val := "entry"
	c.Put("k", &val, 5*time.Millisecond)

	require.Eventually(t, func() bool {
		return c.cache.Metrics().Evictions == 1
	}, time.Second, time.Millisecond)

	got, _ := c.Get("k")
	assert.Nil(t, got)
}

func TestCacheDoesNotServeAtExpiry(t *testing.T) {
	for _, prefetch := range []bool{false, true} {
		name := "plain"
		if prefetch {
			name = "prefetch"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var c ExpiringCache[string] = NewCache[string](Options{})
				if prefetch {
					pc := NewPrefetchingCache[string](t.Context(), Options{}, PrefetchingOptions[string]{PrefetchExpires: time.Minute})
					defer pc.Stop()
					c = pc
				}
				value := "expired"
				c.Put("key", &value, time.Second)
				time.Sleep(time.Second)
				got, ttl := c.Get("key")
				require.Nil(t, got, "an entry at its expiry boundary must not be served")
				require.Zero(t, ttl)
			})
		})
	}
}

func TestNewCache_CleanupStops(t *testing.T) {
	for _, alreadyCanceled := range []bool{false, true} {
		name := "immediate stop"
		if alreadyCanceled {
			name = "already canceled context"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if alreadyCanceled {
				cancel()
			}
			c := NewCache[string](Options{})
			c.Start(ctx)
			if !alreadyCanceled {
				c.Stop()
			}
			select {
			case <-c.cleanupDone:
			case <-time.After(time.Second):
				t.Fatal("cache cleanup did not stop")
			}
			c.Stop()
		})
	}
}

func TestNewCacheWithOnExpired_KeepAlive(t *testing.T) {
	var calls atomic.Int32

	c := NewCacheWithOnExpired[string](Options{CleanupInterval: time.Millisecond}, func(_ context.Context, key string) (*string, time.Duration) {
		calls.Add(1)

		fresh := "fresh-" + key

		return &fresh, 20 * time.Millisecond
	})
	c.Start(t.Context())
	defer c.Stop()

	val := "initial"
	c.Put("k", &val, 5*time.Millisecond)

	// The entry stays served from cache across refreshes.
	require.Eventually(t, func() bool {
		got, _ := c.Get("k")

		return got != nil && *got == "fresh-k"
	}, time.Second, time.Millisecond)

	assert.Positive(t, calls.Load(), "onExpired should have been invoked")
}

func TestNewCacheWithOnExpired_Remove(t *testing.T) {
	c := NewCacheWithOnExpired[string](Options{CleanupInterval: time.Millisecond}, func(_ context.Context, _ string) (*string, time.Duration) {
		return nil, 0
	})
	c.Start(t.Context())
	defer c.Stop()

	val := "initial"
	c.Put("k", &val, 5*time.Millisecond)

	require.Eventually(t, func() bool {
		retrieved, _ := c.Get("k")

		return retrieved == nil
	}, time.Second, time.Millisecond)
}

func TestPrefetchRefreshAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		c := NewPrefetchingCache[string](t.Context(), Options{}, PrefetchingOptions[string]{
			PrefetchExpires: time.Hour, PrefetchThreshold: 2,
			ReloadFn: func(ctx context.Context, _ string) (*string, time.Duration) {
				calls.Add(1)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, 0
				}
				fresh := "fresh"

				return &fresh, time.Minute
			},
		})
		defer c.Stop()
		for range 10 {
			got, _ := c.Get("missing")
			require.Nil(t, got)
		}
		old := "old"
		c.Put("hot", &old, time.Minute)
		for range 3 {
			_, _ = c.Get("hot")
		}
		time.Sleep(54*time.Second - time.Nanosecond)
		_, _ = c.Get("hot")
		synctest.Wait()
		require.Zero(t, calls.Load())
		time.Sleep(time.Nanosecond)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		got, ttl := c.GetContext(ctx, "hot")
		cancel()
		require.Equal(t, &old, got)
		require.Equal(t, 6*time.Second, ttl)
		var readers sync.WaitGroup
		for range 32 {
			readers.Go(func() { v, _ := c.Get("hot"); assert.Equal(t, &old, v) })
		}
		readers.Wait()
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load())
		close(release)
		synctest.Wait()
		time.Sleep(7 * time.Second)
		got, ttl = c.Get("hot")
		require.NotNil(t, got)
		require.Equal(t, "fresh", *got)
		require.Equal(t, 53*time.Second, ttl)
	})
}

func TestPrefetchFailureKeepsOriginalExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		c := NewPrefetchingCache[string](t.Context(), Options{}, PrefetchingOptions[string]{
			PrefetchExpires: time.Hour,
			ReloadFn: func(context.Context, string) (*string, time.Duration) {
				calls.Add(1)

				return nil, 0
			},
		})
		defer c.Stop()
		old := "old"
		c.Put("hot", &old, time.Minute)
		_, _ = c.Get("hot")
		time.Sleep(55 * time.Second)
		for range 5 {
			got, _ := c.Get("hot")
			require.Equal(t, &old, got)
			synctest.Wait()
			time.Sleep(time.Second)
		}
		got, _ := c.Get("hot")
		require.Nil(t, got)
		require.EqualValues(t, 1, calls.Load())
	})
}

func TestNewPrefetchingCache_LeavesColdKeysToCaller(t *testing.T) {
	var reloads atomic.Int32

	c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: time.Millisecond}, PrefetchingOptions[string]{
		PrefetchExpires:   time.Minute,
		PrefetchThreshold: 5,
		ReloadFn: func(_ context.Context, _ string) (*string, time.Duration) {
			reloads.Add(1)
			fresh := "reloaded"

			return &fresh, 10 * time.Millisecond
		},
	})
	defer c.Stop()

	// Never put and never queried enough: a miss must not reload.
	got, _ := c.Get("cold")
	assert.Nil(t, got)
	assert.Zero(t, reloads.Load())
}

func TestNewCache_NilValueNotStored(t *testing.T) {
	c := NewCache[string](Options{})
	c.Start(t.Context())
	defer c.Stop()

	c.Put("k", nil, time.Hour)

	assert.Equal(t, 0, c.TotalCount())
}

func TestNewCache_MaxSizeOption(t *testing.T) {
	c := NewCache[string](Options{CleanupInterval: time.Hour, MaxSize: 2})
	c.Start(t.Context())
	defer c.Stop()

	for _, key := range []string{"a", "b", "c"} {
		val := key
		c.Put(key, &val, time.Hour)
	}

	assert.LessOrEqual(t, c.TotalCount(), 2, "capacity-bounded cache must not grow past MaxSize")
}

func TestNewCache_StartIsIdempotent(t *testing.T) {
	c := NewCache[string](Options{})
	c.Start(t.Context())
	c.Start(t.Context())

	c.Stop()
	c.Stop() // stopping twice is safe
}

func TestNewCache_StopWithoutStart(t *testing.T) {
	c := NewCache[string](Options{})
	c.Stop()

	assert.Equal(t, 0, c.TotalCount())
}

func TestPrefetchingCache_ClearForgetsEntriesAndCounters(t *testing.T) {
	var reloads atomic.Int32

	c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: time.Hour}, PrefetchingOptions[string]{
		PrefetchExpires:   time.Minute,
		PrefetchThreshold: 0,
		ReloadFn: func(_ context.Context, _ string) (*string, time.Duration) {
			reloads.Add(1)
			fresh := "reloaded"

			return &fresh, time.Minute
		},
	})
	defer c.Stop()

	val := "initial"
	c.Put("k", &val, time.Hour)
	_, _ = c.Get("k") // make the key hot
	c.Clear()

	require.Zero(t, c.TotalCount())

	got, _ := c.Get("k")
	assert.Nil(t, got)
	assert.Zero(t, reloads.Load(), "a cleared query counter must not trigger a reload")
}

func TestPrefetchDiscardsObsoleteRefresh(t *testing.T) {
	for _, action := range []string{"clear", "replace", "delete", "expire", "clear and replace"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				var calls, stored atomic.Int32
				c := NewPrefetchingCache[string](t.Context(), Options{}, PrefetchingOptions[string]{
					PrefetchExpires:         time.Hour,
					OnPrefetchEntryReloaded: func(string) { stored.Add(1) },
					ReloadFn: func(ctx context.Context, _ string) (*string, time.Duration) {
						if calls.Add(1) == 1 {
							select {
							case <-release:
							case <-ctx.Done():
								return nil, 0
							}
						}
						fresh := "refreshed"

						return &fresh, time.Minute
					},
				})
				defer c.Stop()
				old, replacement := "old", "new"
				c.Put("k", &old, time.Minute)
				_, _ = c.Get("k")
				time.Sleep(55 * time.Second)
				_, _ = c.Get("k")
				synctest.Wait()
				require.EqualValues(t, 1, calls.Load())
				var want *string
				switch action {
				case "clear":
					c.Clear()
				case "delete":
					c.Del("k")
				case "expire":
					time.Sleep(5 * time.Second)
				case "replace":
					c.Put("k", &replacement, 5*time.Second)
					want = &replacement
				case "clear and replace":
					c.Clear()
					c.Put("k", &replacement, time.Second)
					_, _ = c.Get("k")
					time.Sleep(950 * time.Millisecond)
					_, _ = c.Get("k")
					synctest.Wait()
					require.EqualValues(t, 2, calls.Load())
					replacement = "refreshed"
					want = &replacement
				}
				close(release)
				synctest.Wait()
				got, _ := c.Get("k")
				require.Equal(t, want, got)
				if action == "clear and replace" {
					require.EqualValues(t, 1, stored.Load())
				} else {
					require.Zero(t, stored.Load())
				}
			})
		})
	}
}

func TestPrefetchingCache_PutGuards(t *testing.T) {
	c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: time.Hour}, PrefetchingOptions[string]{})
	defer c.Stop()

	c.Put("k", nil, time.Hour)
	assert.Equal(t, 0, c.TotalCount())

	val := "v"
	c.Put("k", &val, 0)
	assert.Equal(t, 0, c.TotalCount())
}

func TestPrefetchingCache_ThresholdKeepsColdKeysCold(t *testing.T) {
	var reloads atomic.Int32

	c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: time.Hour}, PrefetchingOptions[string]{
		PrefetchExpires:   time.Minute,
		PrefetchThreshold: 5,
		ReloadFn: func(_ context.Context, _ string) (*string, time.Duration) {
			reloads.Add(1)
			fresh := "reloaded"

			return &fresh, time.Minute
		},
	})
	defer c.Stop()

	val := "initial"
	c.Put("k", &val, time.Hour)
	for range 3 {
		_, _ = c.Get("k")
	}
	c.Del("k")

	// Four queries observed so far: below the threshold, so no reload happens.
	got, _ := c.Get("k")
	assert.Nil(t, got)
	assert.Zero(t, reloads.Load())
}

func TestPrefetchingCache_CacheHitCallback(t *testing.T) {
	var hits atomic.Int32

	c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: time.Hour}, PrefetchingOptions[string]{
		OnPrefetchCacheHit: func(string) { hits.Add(1) },
	})
	defer c.Stop()

	val := "v"
	c.Put("k", &val, time.Hour)
	_, _ = c.Get("k")

	assert.Positive(t, hits.Load())
}

func TestPrefetchingCache_MaxItemsCountOption(t *testing.T) {
	c := NewPrefetchingCache[string](t.Context(), Options{CleanupInterval: time.Hour}, PrefetchingOptions[string]{
		PrefetchExpires: time.Hour,
		MaxItemsCount:   1,
	})
	defer c.Stop()

	_, _ = c.Get("a")
	_, _ = c.Get("b")

	assert.LessOrEqual(t, c.counts.Len(), 1, "counter cache must honor MaxItemsCount")
}

func TestMockExpiringCacheCoversInterface(t *testing.T) {
	m := helpertest.NewMockExpiringCache[string](t)

	val := "v"
	m.EXPECT().Put("k", &val, time.Hour)
	m.Put("k", &val, time.Hour)
	m.EXPECT().Get("k").Return(&val, time.Minute)
	got, ttl := m.Get("k")
	require.NotNil(t, got)
	assert.Equal(t, time.Minute, ttl)
	m.EXPECT().Clear()
	m.Clear()
	m.EXPECT().TotalCount().Return(1)
	assert.Equal(t, 1, m.TotalCount())
}

func TestNewPrefetchingCache_CleanupStopsWithLifecycle(t *testing.T) {
	for _, stopExplicitly := range []bool{false, true} {
		name := "context cancellation"
		if stopExplicitly {
			name = "explicit stop"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			c := NewPrefetchingCache[string](ctx, Options{CleanupInterval: time.Millisecond}, PrefetchingOptions[string]{
				PrefetchExpires: time.Millisecond,
			})
			_, _ = c.Get("k")

			require.Eventually(t, func() bool { return c.counts.Metrics().Evictions == 1 }, time.Second, time.Millisecond)
			if stopExplicitly {
				c.Stop()
			} else {
				cancel()
			}

			for name, done := range map[string]<-chan struct{}{
				"answer cache cleanup": c.cleanupDone,
				"count cache cleanup":  c.countsCleanupDone,
			} {
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatalf("%s did not stop", name)
				}
			}

			c.Stop()
			cancel()
		})
	}
}
