package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mia0x75/brolly/log"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"

	"github.com/miekg/dns"
)

// ConditionalUpstreamResolver delegates DNS question to other DNS resolver dependent on domain name in question
type ConditionalUpstreamResolver struct {
	configurable[*config.ConditionalUpstream]
	NextResolver
	typed

	mapping    map[string]Resolver
	localNames map[string]struct{}
}

// NewConditionalUpstreamResolver returns new resolver instance
func NewConditionalUpstreamResolver(
	ctx context.Context, cfg config.ConditionalUpstream, upstreamsCfg config.Upstreams, bootstrap *Bootstrap,
) (*ConditionalUpstreamResolver, error) {
	m := make(map[string]Resolver, len(cfg.Mapping.Upstreams))

	for domain, upstreams := range cfg.Mapping.Upstreams {
		name := fmt.Sprintf("<conditional in %s>", domain)
		groupCfg := upstreamsCfg

		// Override init strategy for conditional upstreams to always use blocking initialization.
		// This ensures conditional upstreams are always ready to resolve their domains,
		// even if the default upstream is unreachable during async initialization.
		groupCfg.Init.Strategy = config.InitStrategyBlocking

		r, err := newUpstreamGroupResolver(ctx, groupCfg, name, upstreams, bootstrap)
		if err != nil {
			return nil, fmt.Errorf("failed to create conditional upstream resolver for domain %s: %w", domain, err)
		}

		m[strings.ToLower(domain)] = r
	}

	r := ConditionalUpstreamResolver{
		configurable: withConfig(&cfg),
		typed:        withType("conditional_upstream"),

		mapping:    m,
		localNames: conditionalLocalNames(m, cfg.Rewrite),
	}

	return &r, nil
}

func conditionalLocalNames(mapping map[string]Resolver, rewrites map[string]string) map[string]struct{} {
	names := make(map[string]struct{}, len(mapping))
	for domain := range mapping {
		addArpaAncestors(names, domain)
	}
	for key, target := range rewrites {
		key, target = util.ExtractDomainOnly(key), util.ExtractDomainOnly(target)
		for configuredDomain := range mapping {
			domain := util.ExtractDomainOnly(configuredDomain)
			if domain == target {
				addArpaAncestors(names, key)

				continue
			}
			prefix, ok := strings.CutSuffix(domain, "."+target)
			if target == "" {
				prefix, ok = domain, domain != "."
			}
			if ok && prefix != "" {
				addArpaAncestors(names, prefix+"."+key)
			}
		}
	}

	return names
}

// Close releases conditional upstreams; the main chain closes the next resolver.
func (r *ConditionalUpstreamResolver) Close() error {
	var errs []error
	for _, upstream := range r.mapping {
		if err := closeResolver(upstream); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (r *ConditionalUpstreamResolver) processRequest(
	ctx context.Context, request *model.Request,
) (bool, *model.Response, error) {
	domainFromQuestion := util.ExtractDomain(request.Req.Question[0])

	if domain, resolver, found := r.matchingUpstream(domainFromQuestion); found {
		resp, err := r.internalResolve(ctx, resolver, domain, request)

		return true, resp, err
	}

	return false, nil, nil
}

func (r *ConditionalUpstreamResolver) matchingUpstream(domain string) (string, Resolver, bool) {
	if strings.Contains(domain, ".") {
		return searchDomainOrParent(r.mapping, domain)
	}

	resolver, found := r.mapping["."]

	return domain, resolver, found
}

func (r *ConditionalUpstreamResolver) mayFallback(request *model.Request) bool {
	if !r.cfg.FallbackUpstream || len(r.cfg.Rewrite) == 0 || len(request.Req.Question) == 0 {
		return false
	}

	domain, _ := rewriteDomain(util.ExtractDomain(request.Req.Question[0]), r.cfg.Rewrite)
	_, _, found := r.matchingUpstream(util.ExtractDomainOnly(dns.Fqdn(domain)))

	return found
}

// Resolve uses the conditional resolver to resolve the query
func (r *ConditionalUpstreamResolver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	ctx, logger := r.log(ctx)
	if _, found := r.localNames[util.ExtractDomain(request.Req.Question[0])]; found {
		request.HasLocalRecords = true
	}

	// Apply domain rewrites if configured
	original := request.Req
	rewritten, originalNames := rewriteRequest(ctx, logger, original, r.cfg.Rewrite)
	if rewritten != nil {
		request.Req = rewritten
	}

	var response *model.Response
	var err error

	resolved := false
	if len(r.mapping) > 0 {
		resolved, response, err = r.processRequest(ctx, request)
	}

	// Revert the request before it leaves this resolver: the rewritten name is
	// meant for the mapped upstream, not for the rest of the chain.
	request.Req = original

	// processRequest only reports `resolved` for a query it sent to a mapped
	// upstream, so anything else continues down the chain under its original name.
	if !resolved {
		logger.LogAttrs(ctx, log.LevelTrace, "go to next resolver", slog.Any("next_resolver", Name(r.next)))

		return r.next.Resolve(ctx, request)
	}

	if err == nil && response != nil && response.Res != nil &&
		response.Res.Rcode == dns.RcodeSuccess && len(response.Res.Answer) == 0 {
		request.HasLocalRecords = true
	}
	// The mapped resolver failed or had nothing: ask the rest of the chain,
	// using the original name (`fallbackUpstream`).
	if shouldFallbackUpstream(ctx, &r.cfg.RewriterConfig, response, err) {
		logger.LogAttrs(ctx, log.LevelTrace, "fallback to next resolver", slog.Any("next_resolver", Name(r.next)))

		return r.next.Resolve(ctx, request)
	}
	if err != nil {
		return nil, err
	}

	// Revert rewrites in the response
	if rewritten != nil && response != NoResponse && response != nil && response.Res != nil {
		revertRewritesInResponse(response.Res, originalNames)
	}

	return response, nil
}

func (r *ConditionalUpstreamResolver) internalResolve(ctx context.Context, reso Resolver, domain string,
	req *model.Request,
) (*model.Response, error) {
	// internal request resolution
	ctx, logger := r.log(ctx)

	response, err := reso.Resolve(ctx, req)

	if err == nil {
		upstream := responseUpstream(response)
		response.Reason = "CONDITIONAL"
		response.RType = model.ResponseTypeCONDITIONAL
		response.SetUpstream(upstream)
		markUpstreamZeroIP(response)

		if len(response.Res.Question) > 0 {
			response.Res.Question[0].Name = req.Req.Question[0].Name
		}
	} else {
		return nil, fmt.Errorf("conditional upstream resolution failed for domain '%s': %w", domain, err)
	}

	if logger.Enabled(ctx, slog.LevelDebug) {
		answer := slog.String(logFieldAnswer, "")
		if response != nil {
			answer = slog.Any(logFieldAnswer, util.LogAnswer(response.Res.Answer))
		}
		logger.LogAttrs(
			ctx,
			slog.LevelDebug,
			"received response from conditional upstream",
			answer,
			slog.Any(logFieldDomain, util.Obfuscated(domain)),
			slog.Any(logFieldUpstream, reso),
		)
	}

	return response, nil
}
