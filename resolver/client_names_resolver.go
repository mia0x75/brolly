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
	"golang.org/x/sync/singleflight"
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
	configuredNames  map[string][]string
	misses           singleflight.Group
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
	configuredNames := make(map[string][]string)
	for name, ips := range cfg.ClientnameIPMapping {
		for _, ip := range ips {
			key := ip.String()
			configuredNames[key] = append(configuredNames[key], name)
		}
	}
	for _, names := range configuredNames {
		slices.Sort(names)
	}

	cr = &ClientNamesResolver{
		configurable: withConfig(&cfg),
		typed:        withType("client_names"),

		cache:            clientCache,
		externalResolver: r,
		reverseLookupers: localReverseLookupers,
		configuredNames:  configuredNames,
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
	key := ip.String()
	if names := r.configuredNames[key]; len(names) > 0 {
		return slices.Clone(names)
	}
	if names := r.lookupLocalReverse(ip); len(names) > 0 {
		return slices.Clone(applySingleNameOrder(names, r.cfg.SingleNameOrder))
	}

	return r.getExternalNames(ctx, ip, key)
}

func (r *ClientNamesResolver) getExternalNames(ctx context.Context, ip net.IP, key string) []string {
	if names, _ := r.cache.Get(key); names != nil {
		return slices.Clone(*names)
	}
	ip = slices.Clone(ip)
	for ctx.Err() == nil {
		done := r.misses.DoChan(key, func() (value any, err error) {
			// singleflight runs outside the server's request-goroutine panic boundary.
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("client name lookup panicked: %v", recovered)
				}
			}()
			if names, _ := r.cache.Get(key); names != nil {
				return clientNamesResult{names: *names}, nil
			}
			names, ttl := r.resolveClientNames(ctx, ip)
			if ctx.Err() != nil {
				return clientNamesResult{interrupted: true}, nil
			}
			if ttl > 0 {
				r.cache.Put(key, &names, ttl)
			}

			return clientNamesResult{names: names}, nil
		})
		select {
		case <-ctx.Done():
			return []string{key}
		case result := <-done:
			if result.Err != nil {
				_, logger := r.log(ctx)
				logger.ErrorContext(ctx, result.Err.Error())

				return []string{key}
			}
			shared, ok := result.Val.(clientNamesResult)
			if !ok {
				return []string{key}
			}
			// Live waiters retry when the caller owning the network lookup was canceled.
			if shared.interrupted {
				continue
			}

			return slices.Clone(shared.names)
		}
	}

	return []string{key}
}

type clientNamesResult struct {
	names       []string
	interrupted bool
}

func extractClientNamesFromAnswer(answer []dns.RR) (clientNames []string, ttl time.Duration) {
	ttl = time.Hour
	for _, answer := range answer {
		ttl = min(ttl, time.Duration(answer.Header().Ttl)*time.Second)
		if t, ok := answer.(*dns.PTR); ok {
			hostName := strings.TrimSuffix(t.Ptr, ".")
			clientNames = append(clientNames, hostName)
		}
	}

	return clientNames, ttl
}

// Resolve external names only; local sources must be read before the cache on every request.
func (r *ClientNamesResolver) resolveClientNames(ctx context.Context, ip net.IP) (result []string, ttl time.Duration) {
	ctx, logger := r.log(ctx)

	if r.externalResolver == nil {
		return []string{ip.String()}, time.Hour
	}

	reverse, _ := dns.ReverseAddr(ip.String())

	resp, err := r.externalResolver.Resolve(ctx, &model.Request{
		Req: util.NewMsgWithQuestion(reverse, dns.Type(dns.TypePTR)),
	})
	if err == nil && isFailure(resp) {
		err = failureError(resp.Res.Rcode)
	}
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

	clientNames, ttl := extractClientNamesFromAnswer(resp.Res.Answer)
	if len(clientNames) == 0 {
		return []string{ip.String()}, clientNamesNegativeTTL(resp.Res)
	}
	result = applySingleNameOrder(clientNames, r.cfg.SingleNameOrder)

	logger.LogAttrs(
		ctx,
		slog.LevelDebug,
		"resolved client name(s) from external resolver",
		slog.Any("client_names", strings.Join(result, "; ")),
	)

	return result, ttl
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

// FlushCache reset client name cache
func (r *ClientNamesResolver) FlushCache() {
	r.cache.Clear()
}
