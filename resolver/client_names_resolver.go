package resolver

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/mia0x75/brolly/cache"
	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/log"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
)

// reverseLookuper resolves host names for an IP from local, in-memory data only
// (e.g. hosts files or custom DNS). It performs no network I/O.
type reverseLookuper interface {
	LookupReverse(ip net.IP) []string
}

// ClientNamesResolver tries to determine client name by asking responsible DNS server via rDNS (reverse lookup)
type ClientNamesResolver struct {
	configurable[*config.ClientLookup]
	NextResolver
	typed

	cache            cache.ExpiringCache[[]string]
	externalResolver Resolver
	reverseLookupers []reverseLookuper
}

// NewClientNamesResolver creates new resolver instance.
//
// localReverseLookupers are consulted, in order, for in-memory reverse (IP -> name)
// resolution before falling back to the configured rDNS upstream.
func NewClientNamesResolver(ctx context.Context,
	cfg config.ClientLookup, upstreamsCfg config.Upstreams, bootstrap *Bootstrap,
	localReverseLookupers ...reverseLookuper,
) (cr *ClientNamesResolver, err error) {
	var r Resolver
	if !cfg.Upstream.IsDefault() {
		r, err = NewUpstreamResolver(ctx, newUpstreamConfig(cfg.Upstream, upstreamsCfg), bootstrap)
		if err != nil {
			return nil, fmt.Errorf("failed to create upstream resolver for client names lookup: %w", err)
		}
	}

	clientCache := cache.NewCache[[]string](cache.Options{
		CleanupInterval: time.Hour,
		MaxSize:         defaultCacheSize,
	})
	clientCache.Start(ctx)

	cr = &ClientNamesResolver{
		configurable: withConfig(&cfg),
		typed:        withType("client_names"),

		cache:            clientCache,
		externalResolver: r,
		reverseLookupers: localReverseLookupers,
	}

	return cr, err
}

// Close releases the separately owned reverse-lookup upstream.
func (r *ClientNamesResolver) Close() error {
	return closeResolver(r.externalResolver)
}

// LogConfig implements `config.Configurable`.
func (r *ClientNamesResolver) LogConfig(logger *slog.Logger) {
	r.cfg.LogConfig(logger)

	logger.Info(fmt.Sprintf("cache entries = %d", r.cache.TotalCount()))
}

// Resolve tries to resolve the client name from the ip address
func (r *ClientNamesResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	clientNames := r.getClientNames(ctx, request)

	request.ClientNames = clientNames
	ctx = log.CtxWithAttrs(ctx, slog.String("client_names", strings.Join(clientNames, "; ")))

	return r.next.Resolve(ctx, request)
}

// returns names of client
func (r *ClientNamesResolver) getClientNames(ctx context.Context, request *model.Request) []string {
	if request.RequestClientID != "" {
		return []string{request.RequestClientID}
	}

	ip := request.ClientIP
	if ip == nil {
		return []string{}
	}

	c, _ := r.cache.Get(ip.String())
	if c != nil {
		// return copy here, since we can't control all usages here
		cpy := make([]string, len(*c))
		copy(cpy, *c)

		return cpy
	}

	names, ttl := r.resolveClientNames(ctx, ip)

	if ttl > 0 {
		r.cache.Put(ip.String(), &names, ttl)
	}

	return slices.Clone(names)
}

func extractClientNamesFromAnswer(answer []dns.RR, fallbackIP net.IP) (clientNames []string) {
	for _, answer := range answer {
		if t, ok := answer.(*dns.PTR); ok {
			hostName := strings.TrimSuffix(t.Ptr, ".")
			clientNames = append(clientNames, hostName)
		}
	}

	if len(clientNames) == 0 {
		clientNames = []string{fallbackIP.String()}
	}

	return clientNames
}

// tries to resolve client name from mapping, then from local in-memory sources,
// and performs a reverse DNS lookup against the configured upstream otherwise
func (r *ClientNamesResolver) resolveClientNames(ctx context.Context, ip net.IP) (result []string, ttl time.Duration) {
	ctx, logger := r.log(ctx)

	// try client mapping first
	result = r.getNameFromIPMapping(ip, result)
	if len(result) > 0 {
		return result, time.Hour
	}

	// try local, in-memory reverse sources (hosts file, custom DNS) before any network lookup
	if names := r.lookupLocalReverse(ip); len(names) > 0 {
		result = applySingleNameOrder(names, r.cfg.SingleNameOrder)

		logger.LogAttrs(
			ctx,
			slog.LevelDebug,
			"resolved client name(s) from local reverse lookup",
			slog.Any("client_names", strings.Join(result, "; ")),
		)

		return result, time.Hour
	}

	if r.externalResolver == nil {
		return []string{ip.String()}, time.Hour
	}

	reverse, _ := dns.ReverseAddr(ip.String())

	resp, err := r.externalResolver.Resolve(ctx, &model.Request{
		Req: util.NewMsgWithQuestion(reverse, dns.Type(dns.TypePTR)),
	})
	if err != nil {
		logger.ErrorContext(ctx, fmt.Sprint("can't resolve client name: ", err))

		return []string{ip.String()}, 0
	}
	if resp == nil || resp.Res == nil || resp.Res.Truncated {
		return []string{ip.String()}, 0
	}
	if resp.Res.Rcode == dns.RcodeNameError {
		return []string{ip.String()}, clientNamesNegativeTTL(resp.Res)
	}
	if resp.Res.Rcode != dns.RcodeSuccess {
		return []string{ip.String()}, 0
	}

	clientNames := extractClientNamesFromAnswer(resp.Res.Answer, ip)
	result = applySingleNameOrder(clientNames, r.cfg.SingleNameOrder)

	logger.LogAttrs(
		ctx,
		slog.LevelDebug,
		"resolved client name(s) from external resolver",
		slog.Any("client_names", strings.Join(result, "; ")),
	)

	return result, time.Hour
}

func clientNamesNegativeTTL(message *dns.Msg) time.Duration {
	ttl, hasSOA := time.Hour, false
	for _, rr := range message.Ns {
		if soa, ok := rr.(*dns.SOA); ok {
			hasSOA = true
			ttl = min(ttl, time.Duration(min(soa.Hdr.Ttl, soa.Minttl))*time.Second)
		}
	}
	if !hasSOA {
		return 0
	}
	for _, rr := range message.Answer {
		ttl = min(ttl, time.Duration(rr.Header().Ttl)*time.Second)
	}

	return ttl
}

// lookupLocalReverse returns the first non-empty result from the configured local
// reverse lookupers (hosts file, custom DNS), or nil if none has a name for the IP.
func (r *ClientNamesResolver) lookupLocalReverse(ip net.IP) []string {
	for _, l := range r.reverseLookupers {
		if names := l.LookupReverse(ip); len(names) > 0 {
			return names
		}
	}

	return nil
}

// applySingleNameOrder reduces the resolved names to a single one following the
// configured 1-based order. If order is empty, all names are returned unchanged.
// If order is set but no configured index is in range, no name is returned.
func applySingleNameOrder(names []string, order []uint) []string {
	if len(order) == 0 {
		return names
	}

	for _, i := range order {
		if i > 0 && int(i) <= len(names) {
			return []string{names[i-1]}
		}
	}

	return nil
}

func (r *ClientNamesResolver) getNameFromIPMapping(ip net.IP, result []string) []string {
	for name, ips := range r.cfg.ClientnameIPMapping {
		for _, i := range ips {
			if ip.String() == i.String() {
				result = append(result, name)
			}
		}
	}
	slices.Sort(result)

	return result
}

// FlushCache reset client name cache
func (r *ClientNamesResolver) FlushCache() {
	r.cache.Clear()
}
