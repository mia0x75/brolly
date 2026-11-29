package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mia0x75/denyzer/config"
	"github.com/mia0x75/denyzer/model"
	"github.com/mia0x75/denyzer/util"

	"github.com/miekg/dns"
)

// rewriteRequest applies domain rewrites to the DNS request
func rewriteRequest(
	ctx context.Context,
	logger *slog.Logger,
	request *dns.Msg,
	rewriteMap map[string]string,
) (rewritten *dns.Msg, originalNames map[string]string) {
	if len(rewriteMap) == 0 {
		return nil, nil
	}

	originalNames = make(map[string]string, len(request.Question))

	for i := range request.Question {
		nameOriginal := request.Question[i].Name

		domainOriginal := util.ExtractDomainOnly(nameOriginal)
		domainRewritten, rewriteKey := rewriteDomain(domainOriginal, rewriteMap)

		if domainRewritten != domainOriginal {
			rewrittenFQDN := dns.Fqdn(domainRewritten)

			originalNames[dns.CanonicalName(rewrittenFQDN)] = nameOriginal

			if rewritten == nil {
				rewritten = request.Copy()
			}

			rewritten.Question[i].Name = rewrittenFQDN

			if logger.Enabled(ctx, slog.LevelDebug) {
				logger.LogAttrs(
					ctx,
					slog.LevelDebug,
					fmt.Sprintf("rewriting %q to %q", util.Obfuscate(domainOriginal), util.Obfuscate(domainRewritten)),
					slog.String("rewrite", util.Obfuscate(rewriteKey)+":"+util.Obfuscate(rewriteMap[rewriteKey])),
				)
			}
		}
	}

	return rewritten, originalNames
}

// rewriteDomain applies rewrite rules to a domain name
func rewriteDomain(domain string, rewriteMap map[string]string) (string, string) {
	if len(rewriteMap) == 0 {
		return domain, ""
	}

	domain = strings.ToLower(domain)

	var key string
	for k := range rewriteMap {
		if len(k) > len(key) && strings.HasSuffix(domain, "."+k) {
			key = k
		}
	}
	if key != "" {
		return strings.TrimSuffix(domain, key) + rewriteMap[key], key
	}

	return domain, ""
}

// shouldFallbackUpstream reports whether a query the resolver answered itself,
// with an error or without an answer, should be retried with its original name
// on the rest of the chain. See `fallbackUpstream` in the documentation.
//
// Callers must delegate queries they did not answer themselves before reaching
// this: a response passed through from the next resolver must not go there again.
func shouldFallbackUpstream(cfg *config.RewriterConfig, response *model.Response, err error) bool {
	if !cfg.FallbackUpstream || len(cfg.Rewrite) == 0 {
		return false
	}

	if err != nil {
		// a dead context fails on the next resolver too, and its error is the useful one
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}

	return response != nil && response != NoResponse && response.Res != nil && len(response.Res.Answer) == 0
}

// revertRewritesInResponse reverts domain rewrites in the DNS response
func revertRewritesInResponse(response *dns.Msg, originalNames map[string]string) {
	if len(originalNames) == 0 {
		return
	}

	n := max(len(response.Question), len(response.Answer))
	for i := range n {
		if i < len(response.Question) {
			original, ok := originalNames[dns.CanonicalName(response.Question[i].Name)]
			if ok {
				response.Question[i].Name = original
			}
		}

		if i < len(response.Answer) {
			original, ok := originalNames[dns.CanonicalName(response.Answer[i].Header().Name)]
			if ok {
				response.Answer[i].Header().Name = original
			}
		}
	}
}
