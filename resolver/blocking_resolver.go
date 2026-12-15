package resolver

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"math"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-multierror"
	"golang.org/x/sync/singleflight"

	"github.com/mia0x75/brolly/api"
	"github.com/mia0x75/brolly/cache"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/evt"
	"github.com/mia0x75/brolly/lists"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
)

const defaultBlockingCleanUpInterval = 5 * time.Second

// defaultCacheSize caps the in-memory resolver caches.
const defaultCacheSize = 10000

func createBlockHandler(cfg config.Blocking) (blockHandler, error) {
	cfgBlockType := cfg.BlockType
	blockTime := cfg.BlockTTL.SecondsU32()

	switch strings.ToLower(cfgBlockType) {
	case "nxdomain":
		return nxDomainBlockHandler{
			BlockTimeSec: blockTime,
		}, nil
	case "zeroip":
		return zeroIPBlockHandler{
			BlockTimeSec: blockTime,
		}, nil
	case "refused":
		return refusedBlockHandler{}, nil
	default:
		ips, err := cfg.BlockIPs()
		if err != nil {
			return nil, err
		}

		return ipBlockHandler{
			destinations: ips,
			BlockTimeSec: blockTime,
			fallbackHandler: zeroIPBlockHandler{
				BlockTimeSec: blockTime,
			},
		}, nil
	}
}

type status struct {
	// true: blocking of all groups is enabled
	// false: blocking is disabled, either for all groups or only for the
	// particular groups listed in disabledGroups
	enabled bool
	// disabledGroups must only ever be reassigned wholesale, never mutated in
	// place (no in-place append, no element writes): groupsToCheckForClient
	// snapshots the slice header under a brief read lock and then reads the
	// backing array after releasing the lock, so any in-place mutation would be
	// an unsynchronized write racing that lock-free read.
	disabledGroups []string
	enableTimer    *time.Timer
	disableEnd     time.Time
	// autoEnable is true while an automatic re-enable is scheduled. The timer
	// fires a moment after disableEnd, so disableEnd alone cannot tell
	// "disabled indefinitely" apart from "the auto-enable is due right now".
	autoEnable bool
	allGroups  bool
	lock       sync.RWMutex
}

// retainGroups reconciles a pause with the accepted groups while lock is held.
func (s *status) retainGroups(groups []string) {
	if s.allGroups {
		s.disabledGroups = groups

		return
	}
	retained := make([]string, 0, len(s.disabledGroups))
	for _, group := range s.disabledGroups {
		if slices.Contains(groups, group) {
			retained = append(retained, group)
		}
	}
	s.disabledGroups = retained
	if len(retained) == 0 {
		s.enableTimer.Stop()
		s.enabled = true
		s.autoEnable = false
	}
}

// BlockingResolver checks request's question (domain name) against allow/denylists
type BlockingResolver struct {
	configurable[*config.Blocking]
	NextResolver
	typed

	denylistMatcher     *lists.ListCache
	allowlistMatcher    *lists.ListCache
	blockHandler        blockHandler
	allowlistOnlyGroups map[string]bool
	status              *status
	clientGroups        clientGroupsIndex
	fqdnIPCache         cache.ExpiringCache[[]net.IP]
	fqdnRefresh         singleflight.Group
}

// scheduledGroup pairs a list group name with optional schedules.
// If schedules has entries, at least one must be active (OR logic).
// If hasScheduleMapping is true but schedules is empty (unresolved names),
// the group is treated as inactive to avoid silent always-active fallback.
type scheduledGroup struct {
	group              string
	schedules          []*config.Schedule
	hasScheduleMapping bool
}

func clientGroupsBlock(cfg config.Blocking) map[string][]scheduledGroup {
	// Pre-resolve list schedules
	listScheds := make(map[string][]*config.Schedule, len(cfg.ListSchedules))

	for listName, schedNames := range cfg.ListSchedules {
		for _, schedName := range schedNames {
			if sched, ok := cfg.Schedules[schedName]; ok {
				sched.Compile()
				listScheds[listName] = append(listScheds[listName], &sched)
			} else {
				log.Log().Warn(fmt.Sprintf("listSchedules '%s' references unknown schedule '%s', skipping", listName, schedName))
			}
		}
	}

	cgb := make(map[string][]scheduledGroup, len(cfg.ClientGroupsBlock))

	for _, identifier := range slices.Sorted(maps.Keys(cfg.ClientGroupsBlock)) {
		cfgGroups := cfg.ClientGroupsBlock[identifier]
		for ipart := range strings.SplitSeq(strings.ToLower(identifier), ",") {
			ipart = strings.TrimSpace(ipart)
			if ip := net.ParseIP(ipart); ip != nil {
				ipart = ip.String()
			}

			for _, g := range cfgGroups {
				_, hasMapped := cfg.ListSchedules[g]
				sg := scheduledGroup{group: g, schedules: listScheds[g], hasScheduleMapping: hasMapped}
				cgb[ipart] = append(cgb[ipart], sg)
			}
		}
	}

	return cgb
}

// clientGroupsIndex shares client classification with custom DNS; blocking also
// resolves its FQDN identifiers through fqdnIPCache.
type clientGroupsIndex = clientIndex[[]scheduledGroup]

func newClientGroupsIndex(cfg config.Blocking) clientGroupsIndex {
	return newClientIndex(clientGroupsBlock(cfg))
}

// NewBlockingResolver returns a new configured instance of the resolver
func NewBlockingResolver(ctx context.Context,
	cfg config.Blocking,
	bootstrap *Bootstrap,
) (r *BlockingResolver, err error) {
	blockHandler, err := createBlockHandler(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create block handler: %w", err)
	}
	downloader := lists.NewDownloader(cfg.Loading.Downloads, bootstrap.NewHTTPTransport(), cfg.Loading.ProxyProfiles)
	denylistMatcher, allowlistMatcher, err := newListCaches(ctx, cfg, downloader)
	if err != nil {
		return nil, err
	}
	r = newBlockingResolver(ctx, cfg, denylistMatcher, allowlistMatcher, blockHandler)
	if err := r.subscribeEvents(ctx); err != nil {
		return nil, err
	}

	return r, nil
}

func newBlockingResolver(ctx context.Context, cfg config.Blocking,
	denylistMatcher, allowlistMatcher *lists.ListCache, blockHandler blockHandler,
) *BlockingResolver {
	allowlistOnlyGroups := determineAllowlistOnlyGroups(&cfg)

	res := &BlockingResolver{
		configurable: withConfig(&cfg),
		typed:        withType("blocking"),

		blockHandler:        blockHandler,
		denylistMatcher:     denylistMatcher,
		allowlistMatcher:    allowlistMatcher,
		allowlistOnlyGroups: allowlistOnlyGroups,
		status: &status{
			enabled:     true,
			enableTimer: time.NewTimer(0),
		},
		clientGroups: newClientGroupsIndex(cfg),
	}

	fqdnIPCache := cache.NewCacheWithOnExpired[[]net.IP](cache.Options{
		CleanupInterval: defaultBlockingCleanUpInterval,
		MaxSize:         defaultCacheSize,
	}, func(_ context.Context, key string) (val *[]net.IP, ttl time.Duration) {
		res.fqdnClientIPs(ctx, key)

		return nil, 0
	})
	fqdnIPCache.Start(ctx)
	res.fqdnIPCache = fqdnIPCache

	return res
}

// newListCaches loads the denylist and the allowlist caches.
func newListCaches(
	ctx context.Context, cfg config.Blocking, downloader lists.FileDownloader,
) (denylistMatcher, allowlistMatcher *lists.ListCache, err error) {
	return loadListCaches(ctx, cfg, downloader, lists.NewListCache)
}

type listCacheLoader func(context.Context, lists.ListCacheType, config.SourceLoading,
	map[string][]config.BytesSource, lists.FileDownloader) (*lists.ListCache, error)

func loadListCaches(ctx context.Context, cfg config.Blocking, downloader lists.FileDownloader,
	load listCacheLoader,
) (denylistMatcher, allowlistMatcher *lists.ListCache, err error) {
	// The denylist and the allowlist are independent of each other: each one
	// downloads and parses its own sources. Loading them one after the other
	// would make the startup time the sum of both load times, so they are
	// loaded concurrently instead.
	var (
		blErr error
		wlErr error
	)

	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		denylistMatcher, blErr = load(ctx, lists.ListCacheTypeDenylist,
			cfg.Loading, cfg.Denylists, downloader)
	}()

	go func() {
		defer wg.Done()

		allowlistMatcher, wlErr = load(ctx, lists.ListCacheTypeAllowlist,
			cfg.Loading, cfg.Allowlists, downloader)
	}()

	wg.Wait()

	if err := multierror.Append(blErr, wlErr).ErrorOrNil(); err != nil {
		return nil, nil, fmt.Errorf("failed to create denylist/allowlist cache: %w", err)
	}

	return denylistMatcher, allowlistMatcher, nil
}

func (r *BlockingResolver) subscribeEvents(ctx context.Context) error {
	err := evt.Bus().SubscribeOnce(evt.ApplicationStarted, func(_ ...string) {
		// Run off the publish path: the event bus holds a global lock while
		// invoking handlers, so publishing from within a handler would deadlock.
		go func() {
			// Re-emit the current list counts now that the whole resolver chain is
			// wired: the counts published while lists loaded during construction were
			// missed by subscribers built after this resolver (e.g. the stats resolver).
			r.denylistMatcher.PublishGroupCounts()
			r.allowlistMatcher.PublishGroupCounts()

			r.initFQDNIPCache(ctx)
		}()
	})
	if err != nil {
		return fmt.Errorf("failed to subscribe to ApplicationStarted event: %w", err)
	}

	return nil
}

// RefreshLists triggers the refresh of all allow/denylists in the cache
func (r *BlockingResolver) RefreshLists(ctx context.Context) error {
	var err *multierror.Error

	err = multierror.Append(err, r.denylistMatcher.Refresh(ctx))
	err = multierror.Append(err, r.allowlistMatcher.Refresh(ctx))

	if multiErr := err.ErrorOrNil(); multiErr != nil {
		return fmt.Errorf("failed to refresh blocking lists: %w", multiErr)
	}

	return nil
}

func (r *BlockingResolver) retrieveAllBlockingGroups() []string {
	result := slices.Collect(maps.Keys(r.cfg.Denylists))

	result = append(result, slices.Collect(maps.Keys(r.cfg.Allowlists))...)
	result = append(result, "default")
	slices.Sort(result)

	return slices.Compact(result)
}

// EnableBlocking enables the blocking against the denylists
func (r *BlockingResolver) EnableBlocking(_ context.Context) {
	s := r.status
	s.lock.Lock()
	defer s.lock.Unlock()
	s.enableTimer.Stop()
	s.enabled = true
	s.disabledGroups = []string{}
	s.autoEnable = false
	s.allGroups = false
}

// DisableBlocking deactivates the blocking for a particular duration (or forever if 0).
func (r *BlockingResolver) DisableBlocking(ctx context.Context, duration time.Duration,
	disableGroups []string,
) error {
	if duration < 0 {
		return errors.New("blocking duration must not be negative")
	}

	s := r.status
	s.lock.Lock()
	defer s.lock.Unlock()

	allBlockingGroups := r.retrieveAllBlockingGroups()

	for _, g := range disableGroups {
		i := sort.SearchStrings(allBlockingGroups, g)
		if i >= len(allBlockingGroups) || allBlockingGroups[i] != g {
			return fmt.Errorf("group '%s' is unknown", g)
		}
	}

	s.enableTimer.Stop()
	s.allGroups = len(disableGroups) == 0
	if len(disableGroups) == 0 {
		s.disabledGroups = allBlockingGroups
	} else {
		// Clone so status owns the backing array: the caller keeps a reference to
		// disableGroups, and groupsToCheckForClient reads s.disabledGroups
		// lock-free, so an external in-place mutation must not be able to race it.
		s.disabledGroups = slices.Clone(disableGroups)
	}

	s.enabled = false

	if duration == 0 {
		s.autoEnable = false
		s.disableEnd = time.Time{}

		log.Log().InfoContext(ctx, fmt.Sprintf(
			"disable blocking for group(s) '%s'",
			log.EscapeInput(strings.Join(s.disabledGroups, "; ")),
		))
	} else {
		s.autoEnable = true
		disableEnd := time.Now().Add(duration)
		s.disableEnd = disableEnd

		log.Log().InfoContext(ctx, fmt.Sprintf(
			"disable blocking for %s for group(s) '%s'",
			duration,
			log.EscapeInput(strings.Join(s.disabledGroups, "; ")),
		))

		s.enableTimer = time.AfterFunc(duration, func() {
			s.enableBlockingIfCurrent(ctx, disableEnd)
		})
	}

	return nil
}

func (s *status) enableBlockingIfCurrent(ctx context.Context, disableEnd time.Time) {
	s.lock.Lock()

	// Stop cannot cancel an expired callback that is already waiting for this lock.
	if !s.autoEnable || !s.disableEnd.Equal(disableEnd) {
		s.lock.Unlock()

		return
	}

	s.enabled = true
	s.disabledGroups = []string{}
	s.autoEnable = false
	s.allGroups = false
	s.lock.Unlock()

	log.Log().InfoContext(ctx, "blocking enabled again")
}

// BlockingStatus returns the current blocking status
func (r *BlockingResolver) BlockingStatus() api.BlockingStatus {
	var autoEnableDuration time.Duration

	r.status.lock.RLock()
	defer r.status.lock.RUnlock()

	if !r.status.enabled && r.status.autoEnable {
		// Round up, so a scheduled auto-enable is never reported as 0 seconds:
		// the timer fires a moment after the deadline, and "0 seconds left" has
		// to mean "disabled indefinitely" instead of "re-enabling right now".
		remaining := max(time.Until(r.status.disableEnd), 0)

		autoEnableDuration = max(time.Duration(math.Ceil(remaining.Seconds()))*time.Second, time.Second)
	}

	return api.BlockingStatus{
		Enabled: r.status.enabled,
		// Clone so callers cannot mutate status.disabledGroups in place: it is
		// read lock-free in groupsToCheckForClient, so handing out the live slice
		// would let an external write race that read.
		DisabledGroups:  slices.Clone(r.status.disabledGroups),
		AutoEnableInSec: int(autoEnableDuration.Seconds()),
	}
}

// ListCounts returns the current per-group entry counts of the denylist and
// allowlist caches.
func (r *BlockingResolver) ListCounts() (denylist, allowlist map[string]int) {
	if r.denylistMatcher != nil {
		denylist = r.denylistMatcher.Counts()
	}

	if r.allowlistMatcher != nil {
		allowlist = r.allowlistMatcher.Counts()
	}

	return denylist, allowlist
}

// returns groups, which have only allowlist entries
func determineAllowlistOnlyGroups(cfg *config.Blocking) (result map[string]bool) {
	result = make(map[string]bool, len(cfg.Allowlists))

	for g, links := range cfg.Allowlists {
		if len(links) > 0 {
			if _, found := cfg.Denylists[g]; !found {
				result[g] = true
			}
		}
	}

	return result
}

// sets answer and/or return code for DNS response, if request should be blocked
func (r *BlockingResolver) handleBlocked(
	ctx context.Context,
	logger *slog.Logger,
	request *model.Request,
	question dns.Question,
	reason, reasonLabel string,
	field slog.Attr,
) *model.Response {
	modelResp := model.NewResponseWithReason(request, model.ResponseTypeBLOCKED, reason)
	modelResp.ReasonLabel = reasonLabel
	r.blockHandler.handleBlock(question, modelResp.Res)

	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.LogAttrs(ctx, slog.LevelDebug, fmt.Sprintf("blocking request '%s'", logReason(reason, reasonLabel)), field)
	}

	return modelResp
}

// LogConfig implements `config.Configurable`.
func (r *BlockingResolver) LogConfig(logger *slog.Logger) {
	r.cfg.LogConfig(logger)

	logger.Info("denylist cache entries:")
	log.WithIndent(logger, "  ", r.denylistMatcher.LogConfig)

	logger.Info("allowlist cache entries:")
	log.WithIndent(logger, "  ", r.allowlistMatcher.LogConfig)
}

func (r *BlockingResolver) handleDenylist(ctx context.Context, groupsToCheck []string, allowlistOnly bool,
	request *model.Request, logger *slog.Logger,
) (bool, *model.Response, error) {
	logCheckingGroups(ctx, logger, groupsToCheck)

	for _, question := range request.Req.Question {
		domain := util.ExtractDomain(question)

		if matches, details := matchRules(request, r.allowlistMatcher, domain, groupsToCheck); len(matches) > 0 {
			if logger.Enabled(ctx, slog.LevelDebug) {
				logger.LogAttrs(
					ctx,
					slog.LevelDebug,
					"domain is allowlisted",
					slog.Any(logFieldDomain, util.Obfuscated(domain)),
					slog.Any("matches", obfuscateMatches(matches)),
				)
			}

			resp, err := r.next.Resolve(ctx, request)
			if err != nil {
				err = fmt.Errorf("failed to resolve allowlisted domain %s: %w", domain, err)
			}
			markUpstreamZeroIP(resp)
			if resp != nil {
				resp.AddRuleMatches(details)
			}

			return true, resp, err
		}

		if allowlistOnly {
			return true, r.handleBlocked(
				ctx,
				logger,
				request,
				question,
				"BLOCKED (ALLOWLIST ONLY)", "",
				slog.Any(logFieldDomain, util.Obfuscated(domain)),
			), nil
		}

		if matches, details := matchRules(request, r.denylistMatcher, domain, groupsToCheck); len(matches) > 0 {
			response := r.handleBlocked(
				ctx,
				logger,
				request,
				question,
				formatBlockReason(matches, ""), formatBlockReasonLabel(matches, ""),
				slog.Any(logFieldDomain, util.Obfuscated(domain)),
			)
			response.AddRuleMatches(details)

			return true, response, nil
		}
	}

	return false, nil, nil
}

// Resolve checks the query against the denylist and delegates to next resolver if domain is not blocked
func (r *BlockingResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	// When no client groups are configured there is nothing to block, so skip the
	// logging and group resolution entirely (matches the
	// disabled-path early-return in hosts_file/rebinding resolvers).
	if !r.IsEnabled() {
		return r.next.Resolve(ctx, request)
	}

	ctx, logger := r.log(ctx)
	groupsToCheck, allowlistOnly := r.groupsToCheckForClient(ctx, request)

	if len(groupsToCheck) > 0 {
		handled, resp, err := r.handleDenylist(ctx, groupsToCheck, allowlistOnly, request, logger)
		if handled {
			return resp, err
		}
	}

	respFromNext, err := r.next.Resolve(ctx, request)

	if err != nil || respFromNext == nil {
		return respFromNext, err
	}
	upstreamZeroIP := markUpstreamZeroIP(respFromNext)

	return r.checkResponse(ctx, logger, request, respFromNext, groupsToCheck, upstreamZeroIP), nil
}

func (r *BlockingResolver) checkResponse(ctx context.Context, logger *slog.Logger, request *model.Request,
	response *model.Response, groups []string, upstreamZeroIP bool,
) *model.Response {
	if response.Res == nil || len(groups) == 0 {
		return response
	}
	for _, section := range [][]dns.RR{response.Res.Answer, response.Res.Ns, response.Res.Extra} {
		for _, rr := range section {
			if upstreamZeroIP && isUnspecifiedIPAnswer(rr) {
				continue
			}
			for entryToCheck, tName := range extractEntriesToCheckFromResponse(rr) {
				if entryToCheck == "" {
					continue
				}

				if matches, details := matchRules(request, r.allowlistMatcher, entryToCheck, groups); len(matches) > 0 {
					response.AddRuleMatches(details)
					if logger.Enabled(ctx, slog.LevelDebug) {
						logger.LogAttrs(
							ctx,
							slog.LevelDebug,
							tName+" is allowlisted",
							slog.Any("response_entry", util.Obfuscated(entryToCheck)),
							slog.Any("matches", obfuscateMatches(matches)),
						)
					}

					continue
				}
				if matches, details := matchRules(request, r.denylistMatcher, entryToCheck, groups); len(matches) > 0 {
					response := r.handleBlocked(ctx, logger, request, request.Req.Question[0],
						formatBlockReason(matches, tName), formatBlockReasonLabel(matches, tName),
						slog.Any("response_entry", util.Obfuscated(entryToCheck)))
					response.AddRuleMatches(details)

					return response
				}
			}
		}
	}

	return response
}

func extractEntriesToCheckFromResponse(rr dns.RR) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		var binding *dns.SVCB
		var typeName string
		switch v := rr.(type) {
		case *dns.A:
			yield(v.A.String(), "IP")

			return
		case *dns.AAAA:
			yield(v.AAAA.String(), "IP")

			return
		case *dns.CNAME:
			yield(util.ExtractDomainOnly(v.Target), "CNAME")

			return
		case *dns.HTTPS:
			binding, typeName = &v.SVCB, "HTTPS"
		case *dns.SVCB:
			binding, typeName = v, "SVCB"
		default:
			return
		}
		if target := util.ExtractDomainOnly(binding.Target); target != "" && !yield(target, typeName) {
			return
		}
		for _, value := range binding.Value {
			var hints []net.IP
			switch hint := value.(type) {
			case *dns.SVCBIPv4Hint:
				hints = hint.Hint
			case *dns.SVCBIPv6Hint:
				hints = hint.Hint
			}
			for _, ip := range hints {
				if !yield(ip.String(), "IP") {
					return
				}
			}
		}
	}
}

// groupsToCheckForClient returns the groups which should be checked for the client's
// request, and whether those groups form an exclusive allowlist (block everything not
// allowlisted).
func (r *BlockingResolver) groupsToCheckForClient(ctx context.Context, request *model.Request) ([]string, bool) {
	// Snapshot disabledGroups under a brief read lock, then release it before the
	// (lock-free) group collection and filtering below. The field's invariant
	// (reassigned wholesale, never mutated in place) is what keeps the captured
	// slice a stable view without holding the lock across the loop. Do not
	// re-acquire status.lock inside the loop: that recursive RLock deadlocks
	// against a pending writer, which Go's RWMutex forbids.
	r.status.lock.RLock()
	disabledGroups := r.status.disabledGroups
	r.status.lock.RUnlock()

	groups := r.collectGroupsForClient(ctx, request)

	if len(groups) == 0 {
		// return default
		groups = r.clientGroups.byID["default"]
	}

	// Exclusive mode is derived from the client's configured groups, not from the
	// active ones filtered below: a client that also has a denylist group uses its
	// allowlists as exceptions to that denylist, so deactivating the denylist group
	// -- via a schedule or the disable API -- must not promote those exceptions into
	// a whitelist that blocks everything else.
	allowlistOnly := len(groups) > 0

	for _, sg := range groups {
		if !r.allowlistOnlyGroups[sg.group] {
			allowlistOnly = false

			break
		}
	}

	now := time.Now()

	var result []string

	for _, sg := range groups {
		if slices.Contains(disabledGroups, sg.group) {
			continue
		}

		// Skip groups whose schedule is not currently active.
		// If hasScheduleMapping is set but no schedules resolved, treat as inactive
		// to avoid a typo silently making a group always-active.
		if sg.hasScheduleMapping && (len(sg.schedules) == 0 || !isAnyScheduleActive(sg.schedules, now)) {
			continue
		}

		result = append(result, sg.group)
	}

	// formatBlockReason renders groups in a stable order; a 0/1-element result is
	// already sorted, so only sort when there is something to order.
	if len(result) > 1 {
		sort.Strings(result)
	}

	return result, allowlistOnly
}

func isAnyScheduleActive(schedules []*config.Schedule, now time.Time) bool {
	for _, s := range schedules {
		if s.IsActive(now) {
			return true
		}
	}

	return false
}

func (r *BlockingResolver) collectGroupsForClient(ctx context.Context, request *model.Request) []scheduledGroup {
	var groups []scheduledGroup

	cg := r.clientGroups

	cg.forEachMatch(request.ClientNames, request.ClientIP, func(groupsForID []scheduledGroup) {
		groups = append(groups, groupsForID...)
	})

	// try FQDN identifiers via their resolved IPs
	if r.fqdnIPCache != nil {
		for _, f := range cg.fqdns {
			ips := r.fqdnClientIPs(ctx, f.identifier)
			if ips == nil {
				continue
			}

			for _, ip := range *ips {
				if ip.Equal(request.ClientIP) {
					groups = append(groups, f.value...)
				}
			}
		}
	}

	return groups
}

func matchRules(request *model.Request, matcher *lists.ListCache, value string, groups []string,
) (map[string]string, []model.RuleMatch) {
	if request.Diagnostics {
		return matcher.Explain(value, groups)
	}

	return matcher.Match(value, groups), nil
}

func logCheckingGroups(ctx context.Context, logger *slog.Logger, groups []string) {
	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.LogAttrs(ctx, slog.LevelDebug, "checking groups for request",
			slog.Any("groupsToCheck", strings.Join(groups, "; ")))
	}
}

// formatBlockReason renders a block reason of the form
// "BLOCKED[ TYPE] (group: rule[, group: rule...])". Matched groups are sorted
// so the rendered reason is deterministic when more than one group matches.
func formatBlockReason(matches map[string]string, typeName string) string {
	reason := "BLOCKED"
	if typeName != "" {
		reason += " " + typeName
	}

	if len(matches) == 0 {
		return reason
	}

	entries := make([]string, 0, len(matches))
	for _, group := range slices.Sorted(maps.Keys(matches)) {
		entries = append(entries, fmt.Sprintf("%s: %s", group, matches[group]))
	}

	return fmt.Sprintf("%s (%s)", reason, strings.Join(entries, ", "))
}

// formatBlockReasonLabel renders the low-cardinality form of the block reason,
// "BLOCKED[ TYPE] (group[, group...])" with group names only and no rule: it
// is what logs emit when log privacy is enabled (see logReason), so a blocked
// domain is not written next to the rule that matched it.
func formatBlockReasonLabel(matches map[string]string, typeName string) string {
	label := "BLOCKED"
	if typeName != "" {
		label += " " + typeName
	}

	if len(matches) == 0 {
		return label
	}

	return fmt.Sprintf("%s (%s)", label, strings.Join(slices.Sorted(maps.Keys(matches)), ", "))
}

// obfuscateMatches returns matches with each rule obfuscated when log privacy
// is enabled, for logging. Group names are configuration, so they are kept.
func obfuscateMatches(matches map[string]string) map[string]string {
	if !util.LogPrivacy.Load() {
		return matches
	}

	res := make(map[string]string, len(matches))
	for group, rule := range matches {
		res[group] = util.Obfuscate(rule)
	}

	return res
}

type blockHandler interface {
	handleBlock(question dns.Question, response *dns.Msg)
}

type zeroIPBlockHandler struct {
	BlockTimeSec uint32
}

type nxDomainBlockHandler struct {
	BlockTimeSec uint32
}

type refusedBlockHandler struct{}

type ipBlockHandler struct {
	destinations    []net.IP
	fallbackHandler blockHandler
	BlockTimeSec    uint32
}

func (b zeroIPBlockHandler) handleBlock(question dns.Question, response *dns.Msg) {
	var zeroIP net.IP

	switch question.Qtype {
	case dns.TypeAAAA:
		zeroIP = net.IPv6zero
	case dns.TypeA:
		zeroIP = net.IPv4zero
	default:
		response.Rcode = dns.RcodeNameError

		return
	}

	rr, _ := util.CreateAnswerFromQuestion(question, zeroIP, b.BlockTimeSec)

	response.Answer = append(response.Answer, rr)
}

func (b nxDomainBlockHandler) handleBlock(question dns.Question, response *dns.Msg) {
	response.Rcode = dns.RcodeNameError

	// Add SOA to authority section per RFC 2308
	soa := util.CreateSOAForNegativeResponse(question, b.BlockTimeSec)
	response.Ns = []dns.RR{soa}
}

func (b refusedBlockHandler) handleBlock(_ dns.Question, response *dns.Msg) {
	response.Rcode = dns.RcodeRefused
}

func (b ipBlockHandler) handleBlock(question dns.Question, response *dns.Msg) {
	for _, ip := range b.destinations {
		answer, _ := util.CreateAnswerFromQuestion(question, ip, b.BlockTimeSec)

		if (question.Qtype == dns.TypeAAAA && ip.To4() == nil) || (question.Qtype == dns.TypeA && ip.To4() != nil) {
			response.Answer = append(response.Answer, answer)
		}
	}

	if len(response.Answer) == 0 {
		// use fallback
		b.fallbackHandler.handleBlock(question, response)
	}
}

func (r *BlockingResolver) fqdnClientIPs(ctx context.Context, identifier string) *[]net.IP {
	if ctx.Err() != nil {
		return nil
	}
	if ips, _ := r.fqdnIPCache.Get(identifier); ips != nil {
		return ips
	}

	refreshed := r.fqdnRefresh.DoChan(identifier, func() (any, error) {
		if ips, _ := r.fqdnIPCache.Get(identifier); ips != nil {
			return struct{}{}, nil
		}

		// A canceled waiter must not cancel another client's shared refresh.
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultBlockingCleanUpInterval)
		defer cancel()
		ips, ttl := r.queryForFQIdentifierIPs(lookupCtx, identifier)
		if ttl <= 0 {
			return ips, nil
		}
		r.fqdnIPCache.Put(identifier, ips, ttl)

		return struct{}{}, nil
	})
	select {
	case <-ctx.Done():
		return nil
	case result := <-refreshed:
		if ips, ok := result.Val.(*[]net.IP); ok {
			return ips
		}
		// Positive-TTL results may expire before a waiter resumes.
		ips, _ := r.fqdnIPCache.Get(identifier)

		return ips
	}
}

func (r *BlockingResolver) queryForFQIdentifierIPs(ctx context.Context, identifier string) (*[]net.IP, time.Duration) {
	ctx, logger := r.logWith(ctx, func(logger *slog.Logger) *slog.Logger {
		return log.WithPrefix(logger, "client_id_cache")
	})

	var result []net.IP
	qTypes := [...]uint16{dns.TypeA, dns.TypeAAAA}
	var answers [len(qTypes)]fqdnClientAnswer

	expiresAt := time.Now().Add(time.Duration(math.MaxInt64))

	for i, qType := range qTypes {
		resp, err := r.next.Resolve(ctx, &model.Request{
			Req: util.NewMsgWithQuestion(identifier, dns.Type(qType)),
		})
		if err != nil || resp == nil || resp.Res == nil || resp.Res.Rcode != dns.RcodeSuccess {
			expiry := time.Now().Add(defaultBlockingCleanUpInterval)
			if expiry.Before(expiresAt) {
				expiresAt = expiry
			}

			continue
		}
		answers[i] = parseFQDNClientAnswer(resp.Res)
	}

	now := time.Now()
	uncacheable := false
	for _, answer := range answers {
		if len(answer.ips) == 0 || !answer.expiresAt.After(now) {
			continue
		}
		result = append(result, answer.ips...)
		uncacheable = uncacheable || answer.uncacheable
		if answer.expiresAt.Before(expiresAt) {
			expiresAt = answer.expiresAt
		}
	}
	ttl := expiresAt.Sub(now)
	if uncacheable {
		// Zero-TTL data belongs to this refresh only, including its shared waiters.
		ttl = 0
	}

	if len(result) != 0 {
		logger.LogAttrs(
			ctx,
			slog.LevelDebug,
			"resolved client IPs",
			slog.Any("ips", result),
			slog.Any("client_id", identifier),
		)
	}

	if len(result) == 0 {
		// Keep failed and empty lookups scheduled for refresh after upstream recovery.
		ttl = defaultBlockingCleanUpInterval
	}

	return &result, ttl
}

type fqdnClientAnswer struct {
	ips         []net.IP
	expiresAt   time.Time
	uncacheable bool
}

func parseFQDNClientAnswer(msg *dns.Msg) fqdnClientAnswer {
	receivedAt := time.Now()
	answer := fqdnClientAnswer{expiresAt: receivedAt.Add(time.Duration(math.MaxInt64))}
	for _, rr := range msg.Answer {
		switch v := rr.(type) {
		case *dns.A:
			answer.ips = append(answer.ips, v.A)
		case *dns.AAAA:
			answer.ips = append(answer.ips, v.AAAA)
		case *dns.CNAME:
		default:
			continue
		}
		ttl := atomic.LoadUint32(&rr.Header().Ttl)
		if ttl == 0 {
			answer.uncacheable = true

			continue
		}
		expiry := receivedAt.Add(time.Duration(ttl) * time.Second)
		if expiry.Before(answer.expiresAt) {
			answer.expiresAt = expiry
		}
	}

	return answer
}

func (r *BlockingResolver) initFQDNIPCache(ctx context.Context) {
	for _, f := range r.clientGroups.fqdns {
		r.fqdnClientIPs(ctx, f.identifier)
	}
}

func isFQDN(in string) bool {
	s := strings.Trim(in, ".")

	return strings.Contains(s, ".")
}
