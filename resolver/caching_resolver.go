package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mia0x75/brolly/log"

	"github.com/mia0x75/brolly/cache"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/evt"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"golang.org/x/sync/singleflight"
)

const (
	defaultCachingCleanUpInterval = 5 * time.Second

	// cachedReason is the response reason used for cache hits.
	cachedReason = "CACHED"
)

// Keep provenance with the wire data so eviction and prefetch replace both together.
type cachedAnswer struct {
	wire     []byte
	upstream string
}

// CachingResolver caches answers from dns queries with their TTL time,
// to avoid external resolver calls for recurrent queries
type CachingResolver struct {
	configurable[*config.Caching]
	NextResolver
	typed

	// prefetchDO makes prefetch reloads request DNSSEC records (DO bit) so a
	// reload can't replace a signed entry with an unsigned one. Set from
	// dnssec.validate — unsigned caches shouldn't grow with RRSIGs.
	prefetchDO bool

	resultCache cache.ExpiringCache[cachedAnswer]

	compiledExclusions []*regexp.Regexp
	missesMu           sync.RWMutex
	misses             *singleflight.Group
}

// NewCachingResolver creates a new resolver instance
func NewCachingResolver(ctx context.Context, cfg config.Caching, dnssecCfg config.DNSSEC) (*CachingResolver, error) {
	return newCachingResolver(ctx, cfg, dnssecCfg)
}

func newCachingResolver(ctx context.Context,
	cfg config.Caching,
	dnssecCfg config.DNSSEC,
) (*CachingResolver, error) {
	c := &CachingResolver{
		configurable: withConfig(&cfg),
		typed:        withType("caching"),
		prefetchDO:   dnssecCfg.Validate,
		misses:       new(singleflight.Group),
	}

	configureCaches(ctx, c, &cfg)
	err := configureExclusions(c, &cfg)

	return c, err
}

// reloadCacheEntry reloads a prefetched entry by re-resolving it upstream.
func (r *CachingResolver) reloadCacheEntry(ctx context.Context, cacheKey string) (*cachedAnswer, time.Duration) {
	qType, domainName := util.ExtractCacheKey(cacheKey)
	ctx, logger := r.log(ctx)

	if logger.Enabled(ctx, slog.LevelDebug) {
		logger.DebugContext(ctx, fmt.Sprintf("prefetching '%s' (%s)", util.Obfuscate(domainName), qType))
	}

	req := newRequest(dns.Fqdn(domainName), qType)

	// Prefetch reloads bypass the resolvers above the cache, including the DNSSEC
	// resolver that sets DO on normal queries. When validation is enabled, request
	// DNSSEC records so a reload can't replace a signed entry with an unsigned one
	// (which would then fail re-validation as bogus on the next hit).
	if r.prefetchDO {
		req.Req.SetEdns0(ednsUDPSize, true)
	}

	if !r.isRequestCacheable(req) {
		return nil, 0
	}

	response, err := r.next.Resolve(ctx, req)
	if err != nil {
		logger.DebugContext(ctx, "can't prefetch",
			"domain", util.Obfuscated(domainName), "error", util.Obfuscated(err.Error()))

		return nil, 0
	}

	// only refresh entries the normal put path would cache: upstream-derived,
	// successful, not truncated and without the CD flag (mirrors putInCache).
	if !isCacheableResponseType(response.RType) ||
		util.IsNegativeResponse(response.Res) || !isResponseCacheable(response.Res) ||
		!responseMatchesRequest(req.Req, response.Res) {
		return nil, 0
	}

	// clamp the record TTLs before packing so the stored bytes carry the same
	// TTLs the normal put path produces.
	msg := response.Res.Copy()
	ttl := r.prepareCacheTTLs(msg)
	if ttl <= 0 {
		return nil, 0
	}

	packed, err := packForCache(ctx, logger, msg)
	if err != nil {
		return nil, 0
	}

	return &cachedAnswer{wire: packed, upstream: responseUpstream(response)}, ttl
}

func configureCaches(ctx context.Context, c *CachingResolver, cfg *config.Caching) {
	options := cache.Options{
		CleanupInterval: defaultCachingCleanUpInterval,
		MaxSize:         uint(max(cfg.MaxItemsCount, 0)),
		OnAfterPutFn: func(newSize int) {
			evt.Bus().Publish(evt.CachingResultCacheChanged, newSize)
		},
	}

	if !cfg.Prefetching {
		resultCache := cache.NewCache[cachedAnswer](options)
		resultCache.Start(ctx)
		c.resultCache = resultCache

		return
	}

	c.resultCache = cache.NewPrefetchingCache[cachedAnswer](ctx, options, cache.PrefetchingOptions[cachedAnswer]{
		CanRefresh: func(packed cachedAnswer) bool {
			var msg dns.Msg

			return msg.Unpack(packed.wire) == nil && !util.IsNegativeResponse(&msg)
		},
		ReloadFn:          c.reloadCacheEntry,
		PrefetchExpires:   time.Duration(cfg.PrefetchExpires),
		PrefetchThreshold: cfg.PrefetchThreshold,
		MaxItemsCount:     cfg.PrefetchMaxItemsCount,
		OnPrefetchEntryReloaded: func(key string) {
			evt.Bus().Publish(evt.CachingDomainPrefetched, key)
		},
		OnPrefetchCacheHit: func(key string) {
			evt.Bus().Publish(evt.CachingPrefetchCacheHit, key)
		},
	})
}

func configureExclusions(c *CachingResolver, cfg *config.Caching) error {
	compiled, err := cfg.CompileExclude()
	if err != nil {
		return err
	}
	c.compiledExclusions = compiled

	return nil
}

func (r *CachingResolver) LogConfig(logger *slog.Logger) {
	r.cfg.LogConfig(logger)

	logger.Info(fmt.Sprintf("cache entries = %d", r.resultCache.TotalCount()))
}

// Resolve checks if the current query should use the cache and if the result is already in
// the cache and returns it or delegates to the next resolver
func (r *CachingResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	ctx, logger := r.log(ctx)

	if len(request.Req.Question) != 1 {
		return &model.Response{Res: new(dns.Msg).SetRcode(request.Req, dns.RcodeFormatError)}, nil
	}

	if !r.IsEnabled() || !r.isRequestCacheable(request) {
		logger.DebugContext(ctx, "skip cache")

		return r.next.Resolve(ctx, request)
	}

	question := request.Req.Question[0]
	domain := util.ExtractDomain(question)
	cacheKey := util.GenerateCacheKey(dns.Type(question.Qtype), domain)

	var val *dns.Msg
	var upstream string
	var ttl time.Duration
	// The held response failed validation; a fresh upstream reply must replace it.
	if !request.AskedAgain {
		val, ttl, upstream = r.getFromCache(ctx, logger, cacheKey, domain)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if val != nil {
		if logger.Enabled(ctx, slog.LevelDebug) {
			logger.LogAttrs(
				ctx,
				slog.LevelDebug,
				"domain is cached",
				slog.Any(logFieldDomain, util.Obfuscated(domain)),
			)
		}

		val.SetRcode(request.Req, val.Rcode)

		r.setTTLInCachedResponse(val, ttl)

		reason := cachedReason
		if val.Rcode != dns.RcodeSuccess {
			reason = "CACHED NEGATIVE"
		}

		response := &model.Response{Res: val, RType: model.ResponseTypeCACHED, Reason: reason}
		if request.Diagnostics {
			response.SetUpstream(upstream)
		}
		markUpstreamZeroIP(response)

		return response, nil
	}

	response, err := r.resolveCacheMiss(ctx, logger, request, cacheKey, domain)
	if err != nil {
		return nil, err
	}

	return response, nil
}

type cacheMissResult struct {
	response    *model.Response
	owner       *model.Request
	interrupted bool
}

func copyResponse(response *model.Response) *model.Response {
	owned := *response
	owned.Res = response.Res.Copy()
	if response.Diagnostics != nil {
		diagnostics := *response.Diagnostics
		diagnostics.Matches = slices.Clone(diagnostics.Matches)
		owned.Diagnostics = &diagnostics
	}

	return &owned
}

func (r *CachingResolver) cacheMissGroup() *singleflight.Group {
	r.missesMu.Lock()
	defer r.missesMu.Unlock()
	if r.misses == nil {
		r.misses = new(singleflight.Group)
	}

	return r.misses
}

func (r *CachingResolver) resolveCacheMiss(
	ctx context.Context,
	logger *slog.Logger,
	request *model.Request,
	cacheKey, domain string,
) (*model.Response, error) {
	misses := r.cacheMissGroup()
	// Validation retries must obtain a fresh answer, even while a first ask is in flight.
	if request.AskedAgain || len(request.Req.Question) != 1 || request.Req.IsTsig() != nil {
		return r.resolveUncached(ctx, logger, request, cacheKey, domain, misses)
	}

	owned, key, err := prepareCacheMiss(request)
	if err != nil {
		return r.resolveUncached(ctx, logger, request, cacheKey, domain, misses)
	}
	id := owned.Req.Id

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		done := misses.DoChan(key, func() (value any, err error) {
			// The server's panic boundary cannot recover a panic on this worker goroutine.
			defer func() {
				if recovered := recover(); recovered != nil {
					value = cacheMissResult{owner: &owned}
					err = fmt.Errorf("cache miss resolution panicked: %v", recovered)
				}
			}()
			response, err := r.resolveUncached(ctx, logger, &owned, cacheKey, domain, misses)

			return cacheMissResult{response: response, owner: &owned, interrupted: err != nil && ctx.Err() != nil}, err
		})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-done:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			shared, ok := result.Val.(cacheMissResult)
			if !ok {
				return nil, fmt.Errorf("unexpected cache miss result %T", result.Val)
			}
			// A canceled leader must not fail live waiters or detach its network I/O.
			if shared.interrupted {
				continue
			}
			if result.Err != nil {
				// Upstream errors can contain DNS messages that the server normalizes in place.
				if shared.owner != &owned {
					return r.resolveUncached(ctx, logger, request, cacheKey, domain, misses)
				}

				return shared.response, result.Err
			}
			response := copyResponse(shared.response)
			response.Res.Id = id

			return response, nil
		}
	}
}

func prepareCacheMiss(request *model.Request) (model.Request, string, error) {
	owned := *request
	owned.Req = request.Req.Copy()
	owned.ClientIP = slices.Clone(request.ClientIP)
	owned.ClientNames = slices.Clone(request.ClientNames)
	id := owned.Req.Id
	owned.Req.Id = 0
	packed, err := owned.Req.Pack()
	owned.Req.Id = id
	if err != nil {
		return owned, "", err
	}
	// Preserve every wire option and client boundary; only the transaction ID may differ.
	key := fmt.Sprintf("%q %q %q %d %t %s", owned.ClientIP.String(), owned.ClientNames,
		owned.RequestClientID, owned.Protocol, owned.Diagnostics, packed)

	return owned, key, nil
}

// resolveUncached stores a private reply so packing cannot change another caller's TTLs.
func (r *CachingResolver) resolveUncached(
	ctx context.Context,
	logger *slog.Logger,
	request *model.Request,
	cacheKey, domain string,
	misses *singleflight.Group,
) (*model.Response, error) {
	if logger.Enabled(ctx, log.LevelTrace) {
		logger.LogAttrs(
			ctx,
			log.LevelTrace,
			"not in cache: go to next resolver",
			slog.Any(logFieldDomain, util.Obfuscated(domain)),
			slog.String("next_resolver", Name(r.next)),
		)
	}

	response, err := r.next.Resolve(ctx, request)
	if err != nil {
		return response, err
	}

	response = copyResponse(response)
	r.missesMu.RLock()
	defer r.missesMu.RUnlock()
	if r.misses == misses {
		r.putInCache(ctx, logger, cacheKey, request, response)
	}

	return response, nil
}

func (r *CachingResolver) getFromCache(
	ctx context.Context,
	logger *slog.Logger,
	key, domain string,
) (*dns.Msg, time.Duration, string) {
	val, ttl := r.resultCache.GetContext(ctx, key)
	if val == nil || ttl <= 0 {
		return nil, 0, ""
	}

	res := new(dns.Msg)

	err := res.Unpack(val.wire)
	if err != nil {
		logger.LogAttrs(
			ctx,
			slog.LevelError,
			"can't unpack cached entry. Cache malformed?"+err.Error(),
			slog.Any(logFieldDomain, util.Obfuscated(domain)),
		)

		return nil, 0, ""
	}

	return res, ttl, val.upstream
}

// setTTLInCachedResponse ages all records of a cached message by the time the entry has
// already spent in the cache, so that every section counts down instead of repeating the
// TTLs the upstream sent. `ttl` is the entry's remaining lifetime.
func (r *CachingResolver) setTTLInCachedResponse(resp *dns.Msg, ttl time.Duration) {
	lifetime := r.cacheLifetime(resp, hasCacheSignatures(resp))
	baseTTL := boundedTTL(int64(lifetime / time.Second))

	// A rounded TTL of zero can still be used before expiry, but expired data cannot.
	elapsedTime := max(lifetime-ttl, 0)
	expired := func(rr dns.RR) bool {
		return rr.Header().Rrtype != dns.TypeOPT && time.Duration(rr.Header().Ttl)*time.Second <= elapsedTime
	}
	resp.Ns = slices.DeleteFunc(resp.Ns, expired)
	resp.Extra = slices.DeleteFunc(resp.Extra, expired)

	var elapsed uint32
	if remaining := boundedTTL(int64(ttl / time.Second)); baseTTL > remaining {
		elapsed = baseTTL - remaining
	}

	for _, section := range [][]dns.RR{resp.Answer, resp.Ns, resp.Extra} {
		for _, rr := range section {
			// An OPT record's TTL field carries flags and the extended rcode, not a lifetime.
			if rr.Header().Rrtype == dns.TypeOPT {
				continue
			}

			rr.Header().Ttl = max(rr.Header().Ttl, elapsed) - elapsed
		}
	}
}

// isRequestCacheable returns true if the request should be cached
func (r *CachingResolver) isRequestCacheable(request *model.Request) bool {
	// Non-recursive replies may be referrals, not complete recursive answers.
	if request.Req.Opcode != dns.OpcodeQuery || !request.Req.RecursionDesired {
		return false
	}

	// The shared key represents IN answers; unsigned cache fills cannot serve DNSSEC records.
	for _, question := range request.Req.Question {
		if question.Qclass != dns.ClassINET {
			return false
		}
	}
	if opt := request.Req.IsEdns0(); opt != nil && opt.Do() && !r.prefetchDO {
		return false
	}

	// A query has an option without an RFC only where edns.forwardOptions names it, for an upstream
	// that may answer by its value, which no entry is kept by: such a query is passed on as well.
	withoutRFC := func(option dns.EDNS0) bool { return !util.HasEdns0OptionRFC(option.Option()) }
	if opt := request.Req.IsEdns0(); opt != nil && slices.ContainsFunc(opt.Option, withoutRFC) {
		return false
	}
	// don't cache response if name ends with any exclution
	if questionsMatchAnyExcludedElement(request.Req.Question, r.compiledExclusions) {
		return false
	}
	// shortcut: ECS-dependent answers bypass caching; add subnet indexing and view-aware prefetch before enabling them.
	if util.GetEdns0Option[*dns.EDNS0_SUBNET](request.Req) != nil {
		return false
	}
	cacheable := true
	ForEach(r.next, func(next Resolver) {
		if _, clientViews := next.(*UpstreamTreeResolver); clientViews {
			cacheable = false
		}
		if ecs, ok := next.(*ECSResolver); ok && (ecs.cfg.IPv4Mask > 0 || ecs.cfg.IPv6Mask > 0) {
			cacheable = false
		}
		// A cached fallback would hide recovery of the mapped upstream.
		if conditional, ok := next.(*ConditionalUpstreamResolver); ok && conditional.mayFallback(request) {
			cacheable = false
		}
	})

	return cacheable
}

func questionsMatchAnyExcludedElement(questions []dns.Question, exclutions []*regexp.Regexp) bool {
	for _, q := range questions {
		if matchAnyElementOfArray(q.Name[:len(q.Name)-1], exclutions) {
			return true
		}
	}

	return false
}

func matchAnyElementOfArray(givingText string, arr []*regexp.Regexp) bool {
	loweredGivingText := strings.ToLower(givingText)
	for _, s := range arr {
		if s.MatchString(loweredGivingText) {
			return true
		}
	}

	return false
}

// isResponseCacheable returns true if the response is not truncated and its CD flag isn't set.
func isResponseCacheable(msg *dns.Msg) bool {
	// we don't cache truncated responses and responses with CD flag
	return !msg.Truncated && !msg.CheckingDisabled
}

// packForCache copies the message, strips EDNS0 OPT records (which must never be
// cached) and returns the packed wire bytes.
func packForCache(ctx context.Context, logger *slog.Logger, msg *dns.Msg) ([]byte, error) {
	msgCopy := msg.Copy()
	util.RemoveEdns0Record(msgCopy)

	packed, err := msgCopy.Pack()
	if err != nil {
		logger.ErrorContext(ctx, "error on packing"+err.Error())
	}

	return packed, err
}

// Cached wire bytes cannot preserve trusted-local origins, which DNSSEC and
// rebinding checks above the cache need to distinguish on every hit. DNS64
// synthesis lives above the cache, so its result is never a cache input.
func isCacheableResponseType(rType model.ResponseType) bool {
	return rType == model.ResponseTypeRESOLVED
}

func (r *CachingResolver) putInCache(
	ctx context.Context,
	logger *slog.Logger,
	cacheKey string,
	request *model.Request,
	response *model.Response,
) {
	if request.Req.CheckingDisabled || !isCacheableResponseType(response.RType) ||
		!isResponseCacheable(response.Res) || !responseMatchesRequest(request.Req, response.Res) {
		return
	}

	ttl := r.prepareCacheTTLs(response.Res)
	if ttl <= 0 {
		return
	}

	packed, err := packForCache(ctx, logger, response.Res)
	if err != nil {
		return
	}

	if response.Res.Rcode == dns.RcodeSuccess ||
		(response.Res.Rcode == dns.RcodeNameError && r.cfg.CacheTimeNegative.IsAboveZero()) {
		r.resultCache.Put(cacheKey, &cachedAnswer{wire: packed, upstream: responseUpstream(response)}, ttl)
	}
}

// EntryCount returns the number of currently cached (valid, not expired) entries.
func (r *CachingResolver) EntryCount() int {
	return r.resultCache.TotalCount()
}

// boundedTTL clamps a lifetime in seconds to the range of a DNS TTL field.
func boundedTTL(seconds int64) uint32 {
	if seconds < 0 {
		return 0
	}
	if seconds > math.MaxUint32 {
		return math.MaxUint32
	}

	return uint32(seconds)
}

// hasCacheSignatures reports whether a packed cache entry still carries candidate proofs.
func hasCacheSignatures(msg *dns.Msg) bool {
	isSig := func(rr dns.RR) bool {
		_, ok := rr.(*dns.RRSIG)

		return ok
	}

	return slices.ContainsFunc(msg.Answer, isSig) || slices.ContainsFunc(msg.Ns, isSig)
}

// prepareCacheTTLs clamps record TTLs before an entry is packed and returns the entry's
// lifetime. Signed proofs keep their aging bounds so cached hits can be revalidated.
func (r *CachingResolver) prepareCacheTTLs(msg *dns.Msg) time.Duration {
	signed := hasCacheSignatures(msg)
	negative := util.IsNegativeResponse(msg)

	for _, rr := range msg.Answer {
		h := rr.Header()
		if !signed && !negative && r.cfg.MinCachingTime.IsAboveZero() {
			h.Ttl = max(h.Ttl, r.cfg.MinCachingTime.SecondsU32())
		}
		if r.cfg.MaxCachingTime.IsAboveZero() {
			h.Ttl = min(h.Ttl, r.cfg.MaxCachingTime.SecondsU32())
		}
	}
	if negative {
		for _, rr := range msg.Ns {
			if soa, ok := rr.(*dns.SOA); ok {
				// Downstream caches must age the denial from its effective authoritative TTL.
				soa.Hdr.Ttl = min(soa.Hdr.Ttl, soa.Minttl)
				if r.cfg.MaxCachingTime.IsAboveZero() {
					soa.Hdr.Ttl = min(soa.Hdr.Ttl, r.cfg.MaxCachingTime.SecondsU32())
				}
			}
		}
	}

	if signed {
		now := time.Now().Unix()
		for _, section := range [][]dns.RR{msg.Answer, msg.Ns} {
			for _, rr := range section {
				sig, ok := rr.(*dns.RRSIG)
				if !ok {
					continue
				}
				remaining := boundedTTL(int64(sig.Expiration) - now)
				sig.Hdr.Ttl = min(sig.Hdr.Ttl, sig.OrigTtl, remaining)
			}
		}
	}

	return r.cacheLifetime(msg, signed)
}

// cacheLifetime derives the insertion and aging baseline from the packed record TTLs.
func (r *CachingResolver) cacheLifetime(msg *dns.Msg, signed bool) time.Duration {
	ttl := time.Duration(math.MaxInt32) * time.Second

	if util.IsNegativeResponse(msg) {
		ttl = r.cfg.CacheTimeNegative.ToDuration()
		if r.cfg.MaxCachingTime.IsAboveZero() {
			ttl = min(ttl, r.cfg.MaxCachingTime.ToDuration())
		}
		for _, rr := range msg.Ns {
			if soa, ok := rr.(*dns.SOA); ok {
				// RFC 2308 bounds denial caching even when the configured limit is longer.
				ttl = min(ttl, time.Duration(min(soa.Hdr.Ttl, soa.Minttl))*time.Second)
			}
		}
	}

	for _, rr := range msg.Answer {
		ttl = min(ttl, time.Duration(rr.Header().Ttl)*time.Second)
	}
	if signed {
		for _, rr := range msg.Ns {
			ttl = min(ttl, time.Duration(rr.Header().Ttl)*time.Second)
		}
	}

	return ttl
}

func (r *CachingResolver) FlushCaches(ctx context.Context) {
	_, logger := r.log(ctx)

	logger.DebugContext(ctx, "flush caches")
	r.missesMu.Lock()
	defer r.missesMu.Unlock()
	r.resultCache.Clear()
	r.misses = new(singleflight.Group)
	evt.Bus().Publish(evt.CachingResultCacheChanged, r.resultCache.TotalCount())
}
