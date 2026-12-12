package lists

//go:generate go tool go-enum -f=$GOFILE --marshal --names
import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"

	"github.com/ThinkChaos/parcour"
	"github.com/ThinkChaos/parcour/jobgroup"
	"github.com/mia0x75/brolly/cache/stringcache"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/evt"
	"github.com/mia0x75/brolly/lists/parsers"
	"github.com/mia0x75/brolly/log"
)

const (
	groupProducersBufferCap = 1000
	regexWarningThreshold   = 500

	logFieldGroup      = "group"
	logFieldTotalCount = "total_count"
)

// ListCacheType represents the type of cached list ENUM(
// denylist // is a list with blocked domains
// allowlist // is a list with allowlisted domains / IPs
// )
type ListCacheType int

// Matcher checks if a domain is in a list
type Matcher interface {
	// Match matches passed domain name against cached list entries.
	// Returns a map of matching group -> the rule that matched, or nil/empty
	// when the domain is not in any of the groups.
	Match(domain string, groupsToCheck []string) (matches map[string]string)
}

// ListCache generic cache of strings divided in groups
type ListCache struct {
	groupedCache stringcache.GroupedStringCache
	regexCache   stringcache.GroupedStringCache

	cfg          config.SourceLoading
	listType     ListCacheType
	groupSources map[string][]config.BytesSource
	downloader   FileDownloader

	// refreshSem admits one refresh at a time. A caller waiting for its turn
	// returns as soon as its context ends.
	refreshSem   chan struct{}
	loadedGroups sync.Map
	prepared     bool
	onChange     func(ListCacheType, string, int)
	workers      sync.WaitGroup
}

// LogConfig implements `config.Configurable`.
func (b *ListCache) LogConfig(logger *slog.Logger) {
	total := 0
	regexes := 0

	for group := range b.groupSources {
		count := b.groupedCache.ElementCount(group)
		logger.Info(fmt.Sprintf("%s: %d entries", group, count))
		total += count
		regexes += b.regexCache.ElementCount(group)
	}

	if regexes > regexWarningThreshold {
		logger.Warn(fmt.Sprintf(
			"REGEXES: %d !! High use of regexes is not recommended: "+
				"they use a lot of memory and are very slow to search",
			regexes,
		))
	}

	logger.Info(fmt.Sprintf("TOTAL: %d entries", total))
}

// NewListCache creates new list instance
func NewListCache(ctx context.Context,
	t ListCacheType, cfg config.SourceLoading,
	groupSources map[string][]config.BytesSource, downloader FileDownloader,
) (*ListCache, error) {
	c := newListCache(t, cfg, groupSources, downloader)
	c.onChange = func(t ListCacheType, group string, count int) {
		evt.Bus().Publish(evt.BlockingCacheGroupChanged, t, group, count)
	}
	if cfg.Strategy == config.InitStrategyFast {
		c.seedFromDisk(ctx)
	}
	err := cfg.StartPeriodicRefresh(ctx, c.refresh, c.logInitError(ctx))
	if err != nil {
		return nil, fmt.Errorf("failed to start periodic refresh for %s: %w", t, err)
	}

	return c, nil
}

func newListCache(t ListCacheType, cfg config.SourceLoading,
	groupSources map[string][]config.BytesSource, downloader FileDownloader,
) *ListCache {
	regexCache := stringcache.NewInMemoryGroupedRegexCache()

	return &ListCache{
		groupedCache: stringcache.NewChainedGroupedCache(
			regexCache,
			stringcache.NewInMemoryGroupedWildcardCache(), // must be after regex which can contain '*'
			stringcache.NewInMemoryGroupedStringCache(),   // accepts all values, must be last
		),
		regexCache: regexCache,

		cfg:          cfg,
		listType:     t,
		groupSources: groupSources,
		downloader:   downloader,
		refreshSem:   make(chan struct{}, 1),
	}
}

// NewManagedListCache keeps startup semantics but leaves periodic refresh to its owner.
func NewManagedListCache(ctx context.Context, t ListCacheType, cfg config.SourceLoading,
	groupSources map[string][]config.BytesSource, downloader FileDownloader,
	onChange func(ListCacheType, string, int),
) (*ListCache, error) {
	c := newListCache(t, cfg, groupSources, downloader)
	c.onChange = onChange
	if cfg.Strategy == config.InitStrategyFast {
		c.seedFromDisk(ctx)
		c.workers.Go(func() {
			if err := c.refresh(ctx); err != nil {
				c.logInitError(ctx)(err)
			}
		})

		return c, nil
	}
	if err := cfg.Strategy.Do(ctx, c.refresh, c.logInitError(ctx)); err != nil {
		return nil, err
	}

	return c, nil
}

// PrepareListCache loads a complete replacement without starting workers or publishing counts.
func PrepareListCache(ctx context.Context, t ListCacheType, cfg config.SourceLoading,
	groupSources map[string][]config.BytesSource, downloader FileDownloader,
) (*ListCache, error) {
	c := newListCache(t, cfg, groupSources, downloader)
	c.prepared = true
	if err := c.refresh(ctx); err != nil {
		return nil, err
	}

	return c, nil
}

// Wait joins the managed startup load after its owner cancels the loading context.
func (b *ListCache) Wait() {
	b.workers.Wait()
}

func (b *ListCache) logInitError(ctx context.Context) func(error) {
	return func(err error) {
		logger().LogAttrs(ctx, slog.LevelError, fmt.Sprintf("could not init %s", b.listType), slog.Any("error", err))
	}
}

func logger() *slog.Logger {
	return log.PrefixedLog("list_cache")
}

// Match matches passed domain name against cached list entries.
// Returns a map of matching group -> the rule that matched, or nil/empty when
// the domain is not in any of the groups.
func (b *ListCache) Match(domain string, groupsToCheck []string) (matches map[string]string) {
	// Without lists nothing matches. That is the usual state of the allowlist cache,
	// which is asked about every query and every address of its answer.
	if len(b.groupSources) == 0 {
		return nil
	}

	return b.groupedCache.Contains(domain, groupsToCheck)
}

// Counts returns the number of cached entries per group.
func (b *ListCache) Counts() map[string]int {
	counts := make(map[string]int, len(b.groupSources))

	for group := range b.groupSources {
		counts[group] = b.groupedCache.ElementCount(group)
	}

	return counts
}

// Refresh triggers the refresh of a list
func (b *ListCache) Refresh(ctx context.Context) error {
	return b.refresh(ctx)
}

// PublishGroupCounts re-emits a BlockingCacheGroupChanged event with the current
// element count for every configured group. The initial counts are emitted while
// the lists load during construction, before later-constructed subscribers (such
// as the stats resolver) attach to the bus; re-publishing lets those subscribers
// pick up the point-in-time counts without waiting for the next list refresh.
func (b *ListCache) PublishGroupCounts() {
	for group := range b.groupSources {
		evt.Bus().Publish(evt.BlockingCacheGroupChanged, b.listType, group, b.groupedCache.ElementCount(group))
	}
}

func (b *ListCache) refresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case b.refreshSem <- struct{}{}:
		defer func() { <-b.refreshSem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	unlimitedGrp, _ := jobgroup.WithContext(ctx)
	defer unlimitedGrp.Close()

	producersGrp := jobgroup.WithMaxConcurrency(unlimitedGrp, b.cfg.Concurrency)
	defer producersGrp.Close()

	// Groups are loaded concurrently, up to the configured group concurrency.
	// Producers and consumers remain outside this limit to avoid stalls.
	groupsGrp := jobgroup.WithMaxConcurrency(unlimitedGrp, b.groupConcurrency(len(b.groupSources)))
	defer groupsGrp.Close()

	for group, sources := range b.groupSources {
		groupsGrp.Go(func(ctx context.Context) error {
			err := b.createCacheForGroup(producersGrp, unlimitedGrp, group, sources)
			if err != nil {
				count := b.groupedCache.ElementCount(group)

				logger := logger().With(slog.Any(logFieldGroup, group), slog.Any(logFieldTotalCount, count))

				if count == 0 {
					logger.WarnContext(ctx, "Populating of group cache failed, cache will be empty until refresh succeeds")
				} else {
					logger.WarnContext(ctx, "Populating of group cache failed, using existing cache, if any")
				}

				return fmt.Errorf("failed to create cache for group %s: %w", group, err)
			}

			count := b.groupedCache.ElementCount(group)

			if b.onChange != nil {
				b.onChange(b.listType, group, count)
			}

			logger().LogAttrs(
				ctx,
				slog.LevelInfo,
				"group import finished",
				slog.Any(logFieldGroup, group),
				slog.Any(logFieldTotalCount, count),
			)

			return nil
		})
	}

	if err := groupsGrp.Wait(); err != nil {
		return fmt.Errorf("failed to refresh %s list cache: %w", b.listType, err)
	}

	return nil
}

// groupConcurrency returns the maximum number of list groups that may be loaded
// concurrently.
//
// A configured value is used as-is. The default (0) selects a value
// automatically: one group per source-concurrency slot, capped by the number of
// groups. The result is never 0, which the job group would interpret as "no
// limit".
func (b *ListCache) groupConcurrency(groupCount int) uint {
	if b.cfg.GroupConcurrency > 0 {
		return b.cfg.GroupConcurrency
	}

	concurrency := max(1, b.cfg.Concurrency)

	if groupCount > 0 && uint(groupCount) < concurrency {
		concurrency = uint(groupCount)
	}

	return max(1, concurrency)
}

func (b *ListCache) createCacheForGroup(
	producersGrp, consumersGrp jobgroup.JobGroup, group string, sources []config.BytesSource,
) error {
	groupFactory := b.groupedCache.Refresh(group)

	producers := parcour.NewProducersWithBuffer[string](producersGrp, consumersGrp, groupProducersBufferCap)
	defer producers.Close()

	for i, source := range sources {
		producers.GoProduce(func(ctx context.Context, hostsChan chan<- string) error {
			locInfo := fmt.Sprintf("item #%d of group %s", i, group)

			opener, err := NewSourceOpener(locInfo, source, b.downloader)
			if err != nil {
				return fmt.Errorf("failed to create source opener for %s: %w", locInfo, err)
			}

			return b.parseFile(ctx, opener, hostsChan)
		})
	}

	var hasEntries atomic.Bool

	producers.GoConsume(func(ctx context.Context, ch <-chan string) error {
		for host := range ch {
			if groupFactory.AddEntry(host) {
				hasEntries.Store(true)
			} else {
				logger().LogAttrs(ctx, slog.LevelWarn, "no list cache was able to use host", slog.Any("host", host))
			}
		}

		return nil
	})

	err := producers.Wait()
	_, loaded := b.loadedGroups.Load(group)
	if err != nil && (errors.Is(err, errSourceRead) || b.prepared || loaded || !hasEntries.Load()) {
		// A partial initial load is better than no cache; refreshes must retain every old source.
		return fmt.Errorf("failed to load sources for group %s: %w", group, err)
	}

	groupFactory.Finish()
	b.loadedGroups.Store(group, struct{}{})

	return nil
}

// seedFromDisk pre-populates each group's cache from locally-available sources, so
// brolly can answer queries before the first network refresh completes. HTTP sources
// are seeded from their on-disk download copy (when present); inline and file sources
// are already local and seeded directly. It reuses the same parallel import path as a
// normal refresh and is best-effort: groups or sources without local data are skipped
// and a seed failure never aborts startup.
func (b *ListCache) seedFromDisk(ctx context.Context) {
	dir := b.cfg.Downloads.CachePath
	if dir == "" {
		return
	}

	localSources := b.localSeedSources(dir)
	if len(localSources) == 0 {
		return
	}

	unlimitedGrp, _ := jobgroup.WithContext(ctx)
	defer unlimitedGrp.Close()

	producersGrp := jobgroup.WithMaxConcurrency(unlimitedGrp, b.cfg.Concurrency)
	defer producersGrp.Close()

	groupsGrp := jobgroup.WithMaxConcurrency(unlimitedGrp, b.groupConcurrency(len(localSources)))
	defer groupsGrp.Close()

	for group, sources := range localSources {
		groupsGrp.Go(func(ctx context.Context) error {
			if err := b.createCacheForGroup(producersGrp, unlimitedGrp, group, sources); err != nil {
				logger().LogAttrs(
					ctx,
					slog.LevelDebug,
					"disk seed: skipping group with no usable local data",
					slog.Any("error", err),
					slog.Any(logFieldGroup, group),
				)

				return nil // best-effort: never fail startup on a seed error
			}

			logger().LogAttrs(
				ctx,
				slog.LevelDebug,
				"seeded group cache from disk",
				slog.Any(logFieldGroup, group),
				slog.Any(logFieldTotalCount, b.groupedCache.ElementCount(group)),
			)

			return nil
		})
	}

	_ = groupsGrp.Wait()
}

// localSeedSources maps each group's configured sources to the ones loadable without
// the network at startup: an HTTP source is replaced by its on-disk cache copy when one
// exists, while inline and file sources are kept as-is. Groups with no locally-available
// source are omitted.
func (b *ListCache) localSeedSources(dir string) map[string][]config.BytesSource {
	out := make(map[string][]config.BytesSource, len(b.groupSources))

	for group, sources := range b.groupSources {
		local := make([]config.BytesSource, 0, len(sources))

		for _, source := range sources {
			if source.Type != config.BytesSourceTypeHttp {
				local = append(local, source) // inline/file sources are already local

				continue
			}

			path := cacheFilePath(dir, source.From)
			if _, err := os.Stat(path); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					logger().Debug("disk seed: cannot stat cache file", slog.Any("error", err), slog.Any("path", path))
				}

				continue // no cached copy yet
			}

			local = append(local, config.BytesSource{Type: config.BytesSourceTypeFile, From: path})
		}

		if len(local) > 0 {
			out[group] = local
		}
	}

	return out
}

// downloads file (or reads local file) and writes each line in the file to the result channel
func (b *ListCache) parseFile(ctx context.Context, opener SourceOpener, resultCh chan<- string) error {
	count := 0

	logger := func() *slog.Logger {
		return logger().With(slog.Any("source", opener.String()), slog.Any("count", count))
	}

	logger().DebugContext(ctx, "starting processing of source")

	r, err := opener.Open(ctx)
	if err != nil {
		logger().ErrorContext(ctx, fmt.Sprint("cannot open source: ", err))

		return fmt.Errorf("failed to open list source %s: %w", opener, err)
	}
	defer r.Close()

	source := &sourceReader{r: r}
	parseErrors := 0
	p := parsers.AllowErrors(parsers.Hosts(source), b.cfg.MaxErrorsPerSource)
	p.OnErr(func(err error) {
		parseErrors++
		logger().WarnContext(ctx, fmt.Sprintf("parse error: %s, trying to continue", err))
	})

	err = parsers.ForEach[*parsers.HostsIterator](ctx, p, func(hosts *parsers.HostsIterator) error {
		return hosts.ForEach(func(host string) error {
			count++

			// For IPs, we want to ensure the string is the Go representation so that when
			// we compare responses, a same IP matches, even if it was written differently
			// in the list. The cheap MightBeIP pre-check avoids calling net.ParseIP on
			// the vast majority of entries, which are domain names.
			if parsers.MightBeIP(host) {
				if ip := net.ParseIP(host); ip != nil {
					host = ip.String()
				}
			}

			select {
			case resultCh <- host:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	})
	if err := sourceReadError(ctx, source, opener); err != nil {
		return err
	}
	if err != nil {
		// Don't log cancelation: it was caused by another goroutine failing
		if !errors.Is(err, context.Canceled) {
			logger().ErrorContext(ctx, fmt.Sprint("parse error: ", err))
		}

		return fmt.Errorf("failed to parse list source %s: %w", opener, err)
	}

	if parseErrors > 0 && count == 0 {
		return fmt.Errorf("list source %s has %d parse errors and no valid entries", opener, parseErrors)
	}

	logger().InfoContext(ctx, "import succeeded")

	return CommitSource(r)
}

var errSourceRead = errors.New("list source read failed")

type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}

	return n, err
}

func sourceReadError(ctx context.Context, source *sourceReader, opener SourceOpener) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if source.err != nil {
		return fmt.Errorf("%w for %s: %w", errSourceRead, opener, source.err)
	}

	return nil
}
