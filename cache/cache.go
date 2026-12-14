package cache

import (
	"context"
	"sync"
	"time"

	"github.com/jellydator/ttlcache/v3"
)

const (
	prefetchReloadTimeout  = 30 * time.Second
	refreshWindowDivisor   = 10
	maxConcurrentRefreshes = 16
)

// Options configures an in-memory expiring cache.
type Options struct {
	// CleanupInterval controls expiration sweeps (default: one second).
	CleanupInterval time.Duration
	// MaxSize bounds the number of entries (0 means unlimited).
	MaxSize uint
	// OnCacheHitFn is called on a successful Get.
	OnCacheHitFn func(key string)
	// OnCacheMissFn is called when a Get finds no live entry.
	OnCacheMissFn func(key string)
	// OnAfterPutFn is called after an entry is stored, with the current count.
	OnAfterPutFn func(count int)
}

// OnExpirationCallback is invoked shortly before an entry expires. It may
// return a fresh value together with a positive TTL to keep the entry alive,
// or nil to let the entry be removed.
type OnExpirationCallback[T any] func(ctx context.Context, key string) (*T, time.Duration)

// ReloadEntryFn fetches a fresh value for a live cache entry.
type ReloadEntryFn[T any] func(ctx context.Context, key string) (*T, time.Duration)

// PrefetchingOptions configures the prefetching behaviour of a cache.
type PrefetchingOptions[T any] struct {
	// CanRefresh excludes values such as negative DNS answers.
	CanRefresh func(T) bool
	ReloadFn   ReloadEntryFn[T]
	// PrefetchExpires bounds each query-count window, starting at its first lookup.
	PrefetchExpires time.Duration
	// PrefetchThreshold is the minimum query count within PrefetchExpires for an
	// entry to be eligible for prefetching. 0 prefetches every known entry.
	PrefetchThreshold int
	// MaxItemsCount bounds the number of tracked query counters (0 means
	// unlimited).
	MaxItemsCount int
	// OnPrefetchEntryReloaded is called after an entry was reloaded by prefetch.
	OnPrefetchEntryReloaded func(key string)
	// OnPrefetchCacheHit is called when a prefetched entry is served.
	OnPrefetchCacheHit func(key string)
}

// ttlCache is a ttlcache-backed ExpiringCache with context-bound expiration sweeps.
type ttlCache[T any] struct {
	cache           *ttlcache.Cache[string, cacheEntry[T]]
	onExpired       OnExpirationCallback[T]
	onHit           func(key string)
	onMiss          func(key string)
	onPut           func(count int)
	cleanupInterval time.Duration
	cleanupMu       sync.Mutex
	cleanupCancel   context.CancelFunc
	cleanupDone     chan struct{}
}

type cacheEntry[T any] struct {
	value     T
	expiresAt time.Time
}

// NewCache creates an in-memory TTL cache with optional capacity and callbacks.
func NewCache[T any](opts Options) *ttlCache[T] {
	return NewCacheWithOnExpired[T](opts, nil)
}

// NewCacheWithOnExpired creates a TTL cache backed by ttlcache. Entries are
// removed on the next sweep after their TTL elapses; onExpired, when set, is consulted
// at eviction time and may return a fresh value with a positive TTL to keep the
// entry alive. The caller is responsible for starting the cache's janitor via
// Start.
func NewCacheWithOnExpired[T any](opts Options, onExpired OnExpirationCallback[T]) *ttlCache[T] {
	c := &ttlCache[T]{
		onExpired: onExpired,
		onHit:     opts.OnCacheHitFn,
		onMiss:    opts.OnCacheMissFn,
		onPut:     opts.OnAfterPutFn,
	}

	cacheOpts := []ttlcache.Option[string, cacheEntry[T]]{ttlcache.WithDisableTouchOnHit[string, cacheEntry[T]]()}
	if opts.MaxSize > 0 {
		cacheOpts = append(cacheOpts, ttlcache.WithCapacity[string, cacheEntry[T]](uint64(opts.MaxSize)))
	}

	c.cache = ttlcache.New(cacheOpts...)
	c.cache.OnEviction(c.handleEviction)
	c.cleanupInterval = opts.CleanupInterval
	if c.cleanupInterval <= 0 {
		c.cleanupInterval = time.Second
	}

	return c
}

// handleEviction re-inserts keep-alive entries whose callback returns a fresh
// value, and otherwise lets ttlcache drop them.
func (c *ttlCache[T]) handleEviction(
	ctx context.Context, reason ttlcache.EvictionReason, item *ttlcache.Item[string, cacheEntry[T]],
) {
	if c.onExpired == nil || reason != ttlcache.EvictionReasonExpired {
		return
	}

	val, ttl := c.onExpired(ctx, item.Key())
	if val != nil && ttl > 0 {
		c.cache.Set(item.Key(), cacheEntry[T]{value: *val, expiresAt: time.Now().Add(ttl)}, ttl)
	}
}

// Start launches the background janitor that sweeps expired entries. It stops
// automatically when ctx is cancelled.
func (c *ttlCache[T]) Start(ctx context.Context) {
	c.cleanupMu.Lock()
	defer c.cleanupMu.Unlock()
	if c.cleanupDone != nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	c.cleanupCancel = cancel
	c.cleanupDone = make(chan struct{})
	go func() {
		defer close(c.cleanupDone)
		defer cancel()
		ticker := time.NewTicker(c.cleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.cache.DeleteExpired()
			}
		}
	}()
}

// Stop terminates the background janitor.
func (c *ttlCache[T]) Stop() {
	c.cleanupMu.Lock()
	defer c.cleanupMu.Unlock()
	if c.cleanupCancel != nil {
		c.cleanupCancel()
		<-c.cleanupDone
	}
}

func (c *ttlCache[T]) GetContext(ctx context.Context, key string) (*T, time.Duration) {
	if ctx.Err() != nil {
		return nil, 0
	}

	return c.Get(key)
}

func (c *ttlCache[T]) Put(key string, val *T, expiration time.Duration) {
	if expiration <= 0 || val == nil {
		return
	}

	c.cache.Set(key, cacheEntry[T]{value: *val, expiresAt: time.Now().Add(expiration)}, expiration)

	if c.onPut != nil {
		c.onPut(c.TotalCount())
	}
}

func (c *ttlCache[T]) Get(key string) (*T, time.Duration) {
	item := c.cache.Get(key)
	var entry cacheEntry[T]
	if item != nil {
		entry = item.Value()
	}
	remaining := time.Until(entry.expiresAt)
	if item == nil || remaining <= 0 {
		if c.onMiss != nil {
			c.onMiss(key)
		}

		return nil, 0
	}

	if c.onHit != nil {
		c.onHit(key)
	}

	return &entry.value, remaining
}

func (c *ttlCache[T]) TotalCount() int {
	return c.cache.Len()
}

func (c *ttlCache[T]) Del(key string) {
	c.cache.Delete(key)
}

func (c *ttlCache[T]) Clear() {
	c.cache.DeleteAll()
}

// A distinct pointer for each write prevents late refreshes from replacing newer answers.
type prefetchValue[T any] struct {
	value     T
	attempted bool
}

type prefetchingCache[T any] struct {
	*ttlCache[*prefetchValue[T]]

	counts                  *ttlcache.Cache[string, *uint32]
	entryMu                 sync.Mutex
	countsCleanupCancel     context.CancelFunc
	countsCleanupDone       chan struct{}
	refreshEntry            func(string, *prefetchValue[T], time.Time)
	done                    <-chan struct{}
	canRefresh              func(T) bool
	workers                 sync.WaitGroup
	slots                   chan struct{}
	prefetchExpires         time.Duration
	prefetchThreshold       int
	onPrefetchEntryReloaded func(key string)
	onPrefetchCacheHit      func(key string)
}

// NewPrefetchingCache refreshes popular entries in the last tenth of their lifetime.
func NewPrefetchingCache[T any](
	ctx context.Context, opts Options, popts PrefetchingOptions[T],
) *prefetchingCache[T] {
	base := NewCache[*prefetchValue[T]](opts)

	pc := &prefetchingCache[T]{
		ttlCache:                base,
		prefetchExpires:         popts.PrefetchExpires,
		prefetchThreshold:       popts.PrefetchThreshold,
		onPrefetchEntryReloaded: popts.OnPrefetchEntryReloaded,
		onPrefetchCacheHit:      popts.OnPrefetchCacheHit,
		canRefresh:              popts.CanRefresh,
		slots:                   make(chan struct{}, maxConcurrentRefreshes),
	}

	countOpts := []ttlcache.Option[string, *uint32]{
		ttlcache.WithDisableTouchOnHit[string, *uint32](),
	}
	if popts.MaxItemsCount > 0 {
		countOpts = append(countOpts, ttlcache.WithCapacity[string, *uint32](uint64(popts.MaxItemsCount)))
	}

	pc.counts = ttlcache.New(countOpts...)
	cacheCtx, cancel := context.WithCancel(ctx)
	pc.done = cacheCtx.Done()
	if reload := popts.ReloadFn; reload != nil {
		// Refresh work belongs to the cache and survives cancellation of a single lookup.
		pc.refreshEntry = func(key string, original *prefetchValue[T], expiresAt time.Time) {
			pc.refresh(cacheCtx, reload, key, original, expiresAt)
		}
	}
	pc.countsCleanupCancel = cancel
	pc.countsCleanupDone = make(chan struct{})
	go func() {
		defer cancel()
		defer close(pc.countsCleanupDone)
		ticker := time.NewTicker(base.cleanupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-cacheCtx.Done():
				return
			case <-ticker.C:
				pc.counts.DeleteExpired()
			}
		}
	}()

	base.Start(ctx)

	return pc
}

// Get returns a live value without waiting for a refresh.
func (c *prefetchingCache[T]) Get(key string) (*T, time.Duration) {
	value, ttl := c.lookup(key)
	if value == nil {
		if c.onMiss != nil {
			c.onMiss(key)
		}

		return nil, 0
	}
	if c.onPrefetchCacheHit != nil {
		c.onPrefetchCacheHit(key)
	}

	return value, ttl
}

func (c *prefetchingCache[T]) GetContext(ctx context.Context, key string) (*T, time.Duration) {
	if ctx.Err() != nil {
		return nil, 0
	}

	return c.Get(key)
}

func (c *prefetchingCache[T]) lookup(key string) (*T, time.Duration) {
	c.entryMu.Lock()
	defer c.entryMu.Unlock()
	select {
	case <-c.done:
		return nil, 0
	default:
	}
	previous := c.trackQuery(key)
	item := c.cache.Get(key)
	if item == nil {
		return nil, 0
	}
	entry := item.Value()
	remaining := time.Until(entry.expiresAt)
	if remaining <= 0 {
		return nil, 0
	}
	current := entry.value
	hot := previous > 0 && int64(previous) >= int64(c.prefetchThreshold)
	if hot && !current.attempted && c.refreshEntry != nil &&
		remaining <= item.TTL()/refreshWindowDivisor {
		select {
		case c.slots <- struct{}{}:
			current.attempted = true
			c.workers.Go(func() { c.refreshEntry(key, current, entry.expiresAt) })
		default:
			// A later hit can retry admission without queueing work behind slow upstreams.
		}
	}
	value := current.value

	return &value, remaining
}

func (c *prefetchingCache[T]) refresh(
	parent context.Context, reload ReloadEntryFn[T], key string, original *prefetchValue[T], expiresAt time.Time,
) {
	defer func() { <-c.slots }()
	if c.canRefresh != nil && !c.canRefresh(original.value) {
		return
	}
	ctx, cancel := context.WithTimeout(parent, min(time.Until(expiresAt), prefetchReloadTimeout))
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	val, ttl := reload(ctx, key)
	if val == nil || ttl <= 0 {
		return
	}
	c.entryMu.Lock()
	item := c.cache.Get(key)
	if item == nil || item.Value().value != original || ctx.Err() != nil || !time.Now().Before(expiresAt) {
		c.entryMu.Unlock()

		return
	}
	c.store(key, *val, ttl)
	c.entryMu.Unlock()
	if c.onPrefetchEntryReloaded != nil {
		c.onPrefetchEntryReloaded(key)
	}
	if c.onPut != nil {
		c.onPut(c.TotalCount())
	}
}

func (c *prefetchingCache[T]) Stop() {
	c.entryMu.Lock()
	c.countsCleanupCancel()
	c.entryMu.Unlock()
	c.workers.Wait()
	c.ttlCache.Stop()
	<-c.countsCleanupDone
}

func (c *prefetchingCache[T]) Del(key string) {
	c.entryMu.Lock()
	defer c.entryMu.Unlock()
	c.ttlCache.Del(key)
}

func (c *prefetchingCache[T]) store(key string, value T, ttl time.Duration) {
	entry := cacheEntry[*prefetchValue[T]]{value: &prefetchValue[T]{value: value}, expiresAt: time.Now().Add(ttl)}
	c.cache.Set(key, entry, ttl)
}

// Put stores a value without counting it as a query.
func (c *prefetchingCache[T]) Put(key string, val *T, expiration time.Duration) {
	if expiration <= 0 || val == nil {
		return
	}

	c.entryMu.Lock()
	c.store(key, *val, expiration)
	c.entryMu.Unlock()

	if c.onPut != nil {
		c.onPut(c.TotalCount())
	}
}

// trackQuery increments the fixed-window query counter for a key and returns
// the previous count. The caller holds entryMu.
func (c *prefetchingCache[T]) trackQuery(key string) uint32 {
	item := c.counts.Get(key)
	if item != nil {
		counter := item.Value()
		*counter++

		return *counter - 1
	}

	counter := new(uint32(1))
	c.counts.Set(key, counter, c.prefetchExpires)

	return 0
}

// Clear removes cached answers and the query counters.
func (c *prefetchingCache[T]) Clear() {
	c.entryMu.Lock()
	defer c.entryMu.Unlock()
	c.ttlCache.Clear()
	c.counts.DeleteAll()
}
