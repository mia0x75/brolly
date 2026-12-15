package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mia0x75/brolly/api"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/evt"
	"github.com/mia0x75/brolly/lists"
	"github.com/mia0x75/brolly/model"
)

type blockingVersion struct {
	resolver   *BlockingResolver
	downloader lists.FileDownloader
	warmup     func()
	cancel     context.CancelFunc
}

// ReloadableBlockingResolver keeps one stable query/API entry point across configuration changes.
type ReloadableBlockingResolver struct {
	typed
	NextResolver

	current   atomic.Pointer[blockingVersion]
	controlMu sync.Mutex
	countsMu  sync.Mutex
	refresh   chan struct{}
	changed   chan struct{}
	started   chan struct{}
	done      chan struct{}
	cancel    context.CancelFunc
	load      func() (config.Blocking, error)
	reload    func(context.Context, bool) error
	transport *http.Transport
}

func NewReloadableBlockingResolver(ctx context.Context, cfg *config.Config,
	bootstrap *Bootstrap,
) (*ReloadableBlockingResolver, error) {
	ctx, cancel := context.WithCancel(ctx)
	r := &ReloadableBlockingResolver{
		typed: withType("blocking"), cancel: cancel, load: cfg.ReadBlocking,
		refresh: make(chan struct{}, 1), changed: make(chan struct{}, 1), started: make(chan struct{}, 1),
		done:      make(chan struct{}),
		transport: bootstrap.NewHTTPTransport(),
	}
	r.reload = func(requestCtx context.Context, readConfig bool) error {
		requestCtx, cancel := context.WithCancel(requestCtx)
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		defer cancel()

		return r.reloadBlocking(requestCtx, ctx, readConfig)
	}
	version, err := r.prepare(ctx, ctx, cfg.Blocking, true)
	if err != nil {
		cancel()
		r.transport.CloseIdleConnections()

		return nil, err
	}
	r.current.Store(version)
	started := func(_ ...string) {
		select {
		case r.started <- struct{}{}:
		default:
		}
	}
	if err := evt.Bus().SubscribeOnce(evt.ApplicationStarted, started); err != nil {
		cancel()
		version.stop()
		r.transport.CloseIdleConnections()

		return nil, err
	}
	go func() {
		defer close(r.done)
		defer r.transport.CloseIdleConnections()
		defer func() { _ = evt.Bus().Unsubscribe(evt.ApplicationStarted, started) }()
		r.run(ctx)
		r.refresh <- struct{}{}
		r.controlMu.Lock()
		status := r.current.Load().resolver.status
		status.lock.Lock()
		status.enableTimer.Stop()
		status.autoEnable = false
		status.lock.Unlock()
		r.controlMu.Unlock()
		r.current.Load().stop()
	}()

	return r, nil
}

func (r *ReloadableBlockingResolver) prepare(ctx, lifetime context.Context, cfg config.Blocking,
	startup bool,
) (*blockingVersion, error) {
	blockHandler, err := createBlockHandler(cfg)
	if err != nil {
		return nil, err
	}
	generationCtx, cancel := context.WithCancel(lifetime)
	version := &blockingVersion{cancel: cancel}
	previous := r.current.Load()
	if previous != nil && previous.resolver.cfg.Loading.Downloads == cfg.Loading.Downloads {
		version.downloader = previous.downloader
	} else {
		version.downloader = lists.NewDownloader(cfg.Loading.Downloads, r.transport, cfg.Loading.ProxyProfiles)
	}
	load := lists.PrepareListCache
	if startup {
		load = func(ctx context.Context, t lists.ListCacheType, loading config.SourceLoading,
			sources map[string][]config.BytesSource, downloader lists.FileDownloader,
		) (*lists.ListCache, error) {
			return lists.NewManagedListCache(ctx, t, loading, sources, downloader,
				func(t lists.ListCacheType, group string, count int) {
					r.countsMu.Lock()
					defer r.countsMu.Unlock()
					if r.current.Load() == version {
						evt.Bus().Publish(evt.BlockingCacheGroupChanged, t, group, count)
					}
				})
		}
		ctx = generationCtx
	}
	deny, allow, err := loadListCaches(ctx, cfg, version.downloader, load)
	if err != nil {
		cancel()

		return nil, err
	}
	version.resolver = newBlockingResolver(generationCtx, cfg, deny, allow, blockHandler)
	version.warmup = func() { version.resolver.initFQDNIPCache(generationCtx) }

	return version, nil
}

func (v *blockingVersion) stop() {
	v.cancel()
	v.resolver.denylistMatcher.Wait()
	v.resolver.allowlistMatcher.Wait()
	if cache, ok := v.resolver.fqdnIPCache.(interface{ Stop() }); ok {
		cache.Stop()
	}
}

func (r *ReloadableBlockingResolver) Next(next Resolver) {
	r.controlMu.Lock()
	defer r.controlMu.Unlock()
	r.NextResolver.Next(next)
	r.current.Load().resolver.Next(next)
}

func (r *ReloadableBlockingResolver) IsEnabled() bool {
	return r.current.Load().resolver.IsEnabled()
}

func (r *ReloadableBlockingResolver) LogConfig(logger *slog.Logger) {
	r.current.Load().resolver.LogConfig(logger)
}

func (r *ReloadableBlockingResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	return r.current.Load().resolver.Resolve(ctx, request)
}

func (r *ReloadableBlockingResolver) EnableBlocking(ctx context.Context) {
	r.controlMu.Lock()
	defer r.controlMu.Unlock()
	r.current.Load().resolver.EnableBlocking(ctx)
}

func (r *ReloadableBlockingResolver) DisableBlocking(ctx context.Context,
	duration time.Duration, groups []string,
) error {
	r.controlMu.Lock()
	defer r.controlMu.Unlock()

	return r.current.Load().resolver.DisableBlocking(ctx, duration, groups)
}

func (r *ReloadableBlockingResolver) BlockingStatus() api.BlockingStatus {
	return r.current.Load().resolver.BlockingStatus()
}

func (r *ReloadableBlockingResolver) ListCounts() (denylist, allowlist map[string]int) {
	return r.current.Load().resolver.ListCounts()
}

func (r *ReloadableBlockingResolver) RefreshLists(ctx context.Context) error {
	return r.reload(ctx, true)
}

func (r *ReloadableBlockingResolver) reloadBlocking(ctx, lifetime context.Context, readConfig bool) error {
	select {
	case r.refresh <- struct{}{}:
		defer func() { <-r.refresh }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg := *r.current.Load().resolver.cfg
	if readConfig {
		var err error
		cfg, err = r.load()
		if err != nil {
			return fmt.Errorf("reload blocking configuration: %w", err)
		}
	}
	version, err := r.prepare(ctx, lifetime, cfg, false)
	if err != nil {
		return fmt.Errorf("reload blocking configuration: %w", err)
	}
	r.controlMu.Lock()
	r.countsMu.Lock()
	if err := ctx.Err(); err != nil {
		r.countsMu.Unlock()
		r.controlMu.Unlock()
		version.stop()

		return err
	}
	previous := r.current.Load()
	version.resolver.Next(r.next)
	version.resolver.status.enableTimer.Stop()
	version.resolver.status = previous.resolver.status
	status := version.resolver.status
	status.lock.Lock()
	status.retainGroups(version.resolver.retrieveAllBlockingGroups())
	r.current.Store(version)
	status.lock.Unlock()
	r.controlMu.Unlock()
	r.publishCountsLocked()
	r.countsMu.Unlock()
	previous.stop()
	select {
	case r.changed <- struct{}{}:
	default:
	}
	_, logger := r.log(ctx)
	logger.InfoContext(ctx, "Blocking configuration reloaded")

	return nil
}

func (r *ReloadableBlockingResolver) publishCounts() {
	r.countsMu.Lock()
	defer r.countsMu.Unlock()
	r.publishCountsLocked()
}

func (r *ReloadableBlockingResolver) publishCountsLocked() {
	deny, allow := r.ListCounts()
	evt.Bus().Publish(evt.BlockingListsChanged, deny, allow)
}

func (r *ReloadableBlockingResolver) run(ctx context.Context) {
	for {
		period := r.current.Load().resolver.cfg.Loading.RefreshPeriod.ToDuration()
		var tick <-chan time.Time
		var timer *time.Timer
		if period > 0 {
			timer = time.NewTimer(period)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}

			return
		case <-r.changed:
		case <-r.started:
			r.publishCounts()
			version := r.current.Load()
			version.warmup()
		case <-tick:
			if err := r.reload(ctx, false); err != nil && ctx.Err() == nil {
				_, logger := r.log(ctx)
				logger.ErrorContext(ctx, "could not refresh blocking lists", "error", err)
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (r *ReloadableBlockingResolver) CloseContext(ctx context.Context) error {
	r.cancel()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
