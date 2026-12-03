package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"path/filepath"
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
		// Try parsing as IP address(es)
		var ips []net.IP

		for part := range strings.SplitSeq(cfgBlockType, ",") {
			if ip := net.ParseIP(strings.TrimSpace(part)); ip != nil {
				ips = append(ips, ip)
			}
		}

		if len(ips) > 0 {
			return ipBlockHandler{
				destinations: ips,
				BlockTimeSec: blockTime,
				fallbackHandler: zeroIPBlockHandler{
					BlockTimeSec: blockTime,
				},
			}, nil
		}

		return nil, fmt.Errorf(
			"unknown blockType '%s', please use one of: ZeroIP, NxDomain, Refused "+
				"or specify destination IP address(es)",
			cfgBlockType)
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
	lock       sync.RWMutex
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

// clientGroupsIndex pre-classifies the client→group mapping once at config load
// so per-query resolution avoids re-parsing CIDRs and re-lowercasing identifiers
// on every request. It is immutable after construction.
type clientGroupsIndex struct {
	// byID maps an exact, already-lowercased identifier (IP literal, FQDN, literal
	// client name or "default") to its groups. Used for exact ClientIP, "default"
	// and literal client-name lookups. Identifiers containing glob metacharacters
	// are not kept here; they live in names and are matched via filepath.Match.
	byID map[string][]scheduledGroup
	// cidrs holds identifiers that parse as a CIDR, with the network pre-parsed.
	cidrs []cidrGroups
	// fqdns holds identifiers classified as FQDN candidates (resolved via the
	// fqdnIPCache at query time).
	fqdns []fqdnGroups
	// names holds identifiers containing glob metacharacters, matched against
	// client names with filepath.Match. This is usually a tiny set, so literal
	// client names avoid scanning it via the byID exact lookup.
	names []nameGlob
}

type cidrGroups struct {
	ipNet  *net.IPNet
	groups []scheduledGroup
}

type fqdnGroups struct {
	identifier string
	groups     []scheduledGroup
}

type nameGlob struct {
	pattern string
	groups  []scheduledGroup
}

// isClientNameGlob reports whether an identifier contains filepath.Match
// metacharacters. Only such identifiers need a per-name filepath.Match; everything
// else matches a client name exactly and is resolved via the byID map.
func isClientNameGlob(identifier string) bool {
	return strings.ContainsAny(identifier, `*?[\`)
}

func newClientGroupsIndex(cfg config.Blocking) clientGroupsIndex {
	byID := clientGroupsBlock(cfg)

	idx := clientGroupsIndex{byID: byID}

	for id, groups := range byID {
		// Move glob identifiers out of byID into the names bucket: they are only
		// ever matched against client names via filepath.Match, never by exact
		// lookup, and a glob string is neither a valid CIDR nor a resolvable FQDN.
		// Removing them keeps the exact byID lookup faithful (a client whose name
		// literally equals a glob pattern must not match it as a literal).
		if isClientNameGlob(id) {
			idx.names = append(idx.names, nameGlob{pattern: id, groups: groups})
			delete(byID, id)

			continue
		}
		if net.ParseIP(id) != nil {
			continue
		}

		// Pre-parse CIDR identifiers so per-query matching is a cheap
		// ipNet.Contains instead of a net.ParseCIDR allocation per entry.
		if _, ipNet, err := net.ParseCIDR(id); err == nil {
			idx.cidrs = append(idx.cidrs, cidrGroups{ipNet: ipNet, groups: groups})

			continue
		}

		// Literal addresses and networks never need DNS refreshes.
		if isFQDN(id) {
			idx.fqdns = append(idx.fqdns, fqdnGroups{identifier: id, groups: groups})
		}
	}

	return idx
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

	downloader := lists.NewDownloader(cfg.Loading.Downloads, bootstrap.NewHTTPTransport())

	denylistMatcher, allowlistMatcher, err := newListCaches(ctx, cfg, downloader)
	if err != nil {
		return nil, err
	}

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

	if err := res.subscribeEvents(ctx); err != nil {
		return nil, err
	}

	return res, nil
}

// newListCaches loads the denylist and the allowlist caches.
func newListCaches(
	ctx context.Context, cfg config.Blocking, downloader lists.FileDownloader,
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

		denylistMatcher, blErr = lists.NewListCache(ctx, lists.ListCacheTypeDenylist,
			cfg.Loading, cfg.Denylists, downloader)
	}()

	go func() {
		defer wg.Done()

		allowlistMatcher, wlErr = lists.NewListCache(ctx, lists.ListCacheTypeAllowlist,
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
			r.enableBlockingIfCurrent(ctx, disableEnd)
		})
	}

	return nil
}

func (r *BlockingResolver) enableBlockingIfCurrent(ctx context.Context, disableEnd time.Time) {
	s := r.status
	s.lock.Lock()

	// Stop cannot cancel an expired callback that is already waiting for this lock.
	if !s.autoEnable || !s.disableEnd.Equal(disableEnd) {
		s.lock.Unlock()

		return
	}

	s.enabled = true
	s.disabledGroups = []string{}
	s.autoEnable = false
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
) (*model.Response, error) {
	modelResp := model.NewResponseWithReason(request, model.ResponseTypeBLOCKED, reason)
	modelResp.ReasonLabel = reasonLabel
	r.blockHandler.handleBlock(question, modelResp.Res)

	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.LogAttrs(ctx, slog.LevelDebug, fmt.Sprintf("blocking request '%s'", logReason(reason, reasonLabel)), field)
	}

	return modelResp, nil
}

// LogConfig implements `config.Configurable`.
func (r *BlockingResolver) LogConfig(logger *slog.Logger) {
	r.cfg.LogConfig(logger)

	logger.Info("denylist cache entries:")
	log.WithIndent(logger, "  ", r.denylistMatcher.LogConfig)

	logger.Info("allowlist cache entries:")
	log.WithIndent(logger, "  ", r.allowlistMatcher.LogConfig)
}

//nolint:funlen // multiline, guarded logging keeps allowlist and denylist decisions in their original order
func (r *BlockingResolver) handleDenylist(ctx context.Context, groupsToCheck []string, allowlistOnly bool,
	request *model.Request, logger *slog.Logger,
) (bool, *model.Response, error) {
	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.LogAttrs(
			ctx,
			slog.LevelDebug,
			"checking groups for request",
			slog.Any("groupsToCheck", strings.Join(groupsToCheck, "; ")),
		)
	}

	for _, question := range request.Req.Question {
		domain := util.ExtractDomain(question)

		if matches := r.matches(groupsToCheck, r.allowlistMatcher, domain); len(matches) > 0 {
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

			return true, resp, err
		}

		if allowlistOnly {
			resp, err := r.handleBlocked(
				ctx,
				logger,
				request,
				question,
				"BLOCKED (ALLOWLIST ONLY)", "",
				slog.Any(logFieldDomain, util.Obfuscated(domain)),
			)
			if err != nil {
				err = fmt.Errorf("failed to handle allowlist-only block for %s: %w", domain, err)
			}

			return true, resp, err
		}

		if matches := r.matches(groupsToCheck, r.denylistMatcher, domain); len(matches) > 0 {
			resp, err := r.handleBlocked(
				ctx,
				logger,
				request,
				question,
				formatBlockReason(matches, ""), formatBlockReasonLabel(matches, ""),
				slog.Any(logFieldDomain, util.Obfuscated(domain)),
			)

			return true, resp, err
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

	if err != nil || len(groupsToCheck) == 0 || respFromNext.Res == nil {
		return respFromNext, err
	}

	for _, section := range [][]dns.RR{respFromNext.Res.Answer, respFromNext.Res.Ns, respFromNext.Res.Extra} {
		for _, rr := range section {
			entries, tName := extractEntriesToCheckFromResponse(rr)
			for _, entryToCheck := range entries {
				if entryToCheck == "" {
					continue
				}

				if matches := r.matches(groupsToCheck, r.allowlistMatcher, entryToCheck); len(matches) > 0 {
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
				if matches := r.matches(groupsToCheck, r.denylistMatcher, entryToCheck); len(matches) > 0 {
					return r.handleBlocked(ctx, logger, request, request.Req.Question[0],
						formatBlockReason(matches, tName), formatBlockReasonLabel(matches, tName),
						slog.Any("response_entry", util.Obfuscated(entryToCheck)))
				}
			}
		}
	}

	return respFromNext, err
}

func extractEntriesToCheckFromResponse(rr dns.RR) (entries []string, tName string) {
	var values []dns.SVCBKeyValue
	switch v := rr.(type) {
	case *dns.A:
		return []string{v.A.String()}, "IP"
	case *dns.AAAA:
		// net.IP.String already emits lower-case hex, so no ToLower is needed.
		return []string{v.AAAA.String()}, "IP"
	case *dns.CNAME:
		return []string{util.ExtractDomainOnly(v.Target)}, "CNAME"
	case *dns.HTTPS:
		values = v.Value
	case *dns.SVCB:
		values = v.Value
	}
	for _, value := range values {
		var hints []net.IP
		switch hint := value.(type) {
		case *dns.SVCBIPv4Hint:
			hints = hint.Hint
		case *dns.SVCBIPv6Hint:
			hints = hint.Hint
		}
		for _, ip := range hints {
			entries = append(entries, ip.String())
		}
	}

	return entries, "IP"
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

	// try client names: identifiers are already lowercased at config load, so the
	// client name is lowered once here instead of both sides per map entry.
	for _, cName := range request.ClientNames {
		lowerName := strings.ToLower(cName)

		// Literal identifiers (the vast majority — IPs, FQDNs, plain names) match a
		// client name exactly, so resolve them with a single map lookup instead of
		// running filepath.Match against every entry.
		if groupsByName, found := cg.byID[lowerName]; found {
			groups = append(groups, groupsByName...)
		}

		// Only the (usually tiny) set of glob identifiers needs a pattern match.
		for _, ng := range cg.names {
			if matched, _ := filepath.Match(ng.pattern, lowerName); matched {
				groups = append(groups, ng.groups...)
			}
		}
	}

	// try IP
	if groupsByIP, found := cg.byID[request.ClientIP.String()]; found {
		groups = append(groups, groupsByIP...)
	}

	// try CIDR using the networks pre-parsed at config load
	for _, c := range cg.cidrs {
		if c.ipNet.Contains(request.ClientIP) {
			groups = append(groups, c.groups...)
		}
	}

	// try FQDN identifiers via their resolved IPs
	if r.fqdnIPCache != nil {
		for _, f := range cg.fqdns {
			ips := r.fqdnClientIPs(ctx, f.identifier)
			if ips == nil {
				continue
			}

			for _, ip := range *ips {
				if ip.Equal(request.ClientIP) {
					groups = append(groups, f.groups...)
				}
			}
		}
	}

	return groups
}

func (r *BlockingResolver) matches(groupsToCheck []string, m lists.Matcher,
	domain string,
) map[string]string {
	return m.Match(domain, groupsToCheck)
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
