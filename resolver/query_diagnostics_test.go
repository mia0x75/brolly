package resolver

import (
	"context"
	"net"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestQueryDiagnostics(t *testing.T) {
	r, _ := newReloadTestResolver(t, `  denylists:
    ads:
      - |
        /edge4k.com/
        0.0.0.0
        ::
      - |
        192.0.2.1
  allowlists:
    ads:
      - |
        allowed.example
  clientGroupsBlock:
    default: [ads]
  loading:
    refreshPeriod: 0
  `)
	r.Next(newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
		resp := cacheMissAnswer(req)
		answer := resp.Res.Answer[0].(*dns.A)
		zero := *answer
		zero.A = net.IPv4zero
		resp.Res.Answer = []dns.RR{&zero}
		if req.Req.Question[0].Name == "mixed.example." {
			resp.Res.Answer = append(resp.Res.Answer, answer)
		}
		if req.Req.Question[0].Qtype == dns.TypeAAAA {
			zero.Hdr.Rrtype = dns.TypeAAAA
			resp.Res.Answer = []dns.RR{&dns.AAAA{Hdr: zero.Hdr, AAAA: net.IPv6zero}}
		}

		return newUpstreamResponse(req, resp.Res, "dns.example"), nil
	}}))
	for _, qtype := range []uint16{dns.TypeA, dns.TypeAAAA} {
		for _, want := range []model.ResponseType{model.ResponseTypeRESOLVED, model.ResponseTypeCACHED} {
			request := newRequest("upstream.example", dns.Type(qtype))
			request.Diagnostics = true
			resp, err := r.Resolve(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, want, resp.RType)
			require.NotNil(t, resp.Diagnostics)
			require.Equal(t, "dns.example", resp.Diagnostics.Upstream)
			require.Contains(t, resp.Reason, "UPSTREAM ZERO IP")
		}
	}
	resp, err := r.Resolve(t.Context(), newRequest("mixed.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, "BLOCKED IP (ads: 192.0.2.1)", resp.Reason)
	for _, tc := range []struct{ domain, list, kind, rule string }{
		{"www.edge4k.com", "denylist", "regex", "/edge4k.com/"},
		{"allowed.example", "allowlist", "exact", "allowed.example"},
	} {
		req := newRequest(tc.domain, dns.Type(dns.TypeA))
		req.Diagnostics = true
		resp, err := r.Resolve(t.Context(), req)
		require.NoError(t, err)
		require.NotNil(t, resp.Diagnostics)
		require.Equal(t, []model.RuleMatch{{ListType: tc.list, Group: "ads", RuleType: tc.kind, Rule: tc.rule, Source: "inline"}},
			resp.Diagnostics.Matches)
		if tc.list == "denylist" {
			require.Equal(t, model.ResponseTypeBLOCKED, resp.RType)
			require.Empty(t, resp.Diagnostics.Upstream)
		} else {
			require.Contains(t, resp.Reason, "UPSTREAM ZERO IP")
		}
	}
	for _, rtype := range []model.ResponseType{
		model.ResponseTypeRESOLVED, model.ResponseTypeCACHED, model.ResponseTypeCONDITIONAL,
	} {
		response := &model.Response{Res: cacheMissAnswer(newRequest("example", dns.Type(dns.TypeA))).Res, RType: rtype}
		response.Res.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Rrtype: dns.TypeA}, A: net.IPv4zero}}
		require.True(t, markUpstreamZeroIP(response))
		require.Equal(t, model.ReasonUpstreamZeroIP, response.Reason)
	}
	for _, rtype := range []model.ResponseType{model.ResponseTypeBLOCKED, model.ResponseTypeCUSTOMDNS} {
		response := &model.Response{
			Res:   cacheMissAnswer(newRequest("example", dns.Type(dns.TypeA))).Res,
			RType: rtype, Reason: "local response",
		}
		response.Res.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Rrtype: dns.TypeA}, A: net.IPv4zero}}
		require.False(t, markUpstreamZeroIP(response))
		require.Equal(t, "local response", response.Reason)
	}
}

func TestCachingResolverPreservesUpstreamForManagementCacheHits(t *testing.T) {
	cache := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
		response := cacheMissAnswer(req)

		return newUpstreamResponse(req, response.Res, "tcp+udp:192.0.2.53"), nil
	}})

	first, err := cache.Resolve(t.Context(), newRequest("cache.example", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Nil(t, first.Diagnostics)

	request := newRequest("cache.example", dns.Type(dns.TypeA))
	request.Diagnostics = true
	second, err := cache.Resolve(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeCACHED, second.RType)
	require.NotNil(t, second.Diagnostics)
	require.Equal(t, "tcp+udp:192.0.2.53", second.Diagnostics.Upstream)
}

func TestConditionalResolverPreservesUpstreamDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ip     net.IP
		reason string
	}{
		{name: "normal answer", ip: net.IPv4(192, 0, 2, 1), reason: "CONDITIONAL"},
		{name: "zero address", ip: net.IPv4zero, reason: "UPSTREAM ZERO IP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newCacheMissResolver(t, cacheMissBackend{resolve: func(_ context.Context, req *model.Request) (*model.Response, error) {
				response := cacheMissAnswer(req)
				response.Res.Answer[0].(*dns.A).A = tc.ip

				return newUpstreamResponse(req, response.Res, "dns.example"), nil
			}})
			resolver := &ConditionalUpstreamResolver{
				configurable: withConfig(&config.ConditionalUpstream{}),
				typed:        withType("conditional_upstream"), mapping: map[string]Resolver{"example": cache},
			}
			for _, diagnostics := range []bool{false, true} {
				request := newRequest("conditional.example", dns.Type(dns.TypeA))
				request.Diagnostics = diagnostics
				response, err := resolver.Resolve(t.Context(), request)
				require.NoError(t, err)
				require.Equal(t, model.ResponseTypeCONDITIONAL, response.RType)
				require.Equal(t, tc.reason, response.Reason)
				require.NotNil(t, response.Diagnostics)
				require.Equal(t, "dns.example", response.Diagnostics.Upstream)
			}
		})
	}
}
