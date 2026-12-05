package resolver

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/util"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func customDNSClientConfig() config.CustomDNS {
	a := func(ip string) dns.RR { return &dns.A{A: net.ParseIP(ip)} }
	aaaa := func(ip string) dns.RR { return &dns.AAAA{AAAA: net.ParseIP(ip)} }

	return config.CustomDNS{
		CustomTTL: config.Duration(time.Minute), FilterUnmappedTypes: true,
		Mapping: config.CustomDNSMapping{
			"printer.example": {a("203.0.113.3"), aaaa("2001:db8::3")},
			"ha.home.example": {a("203.0.113.10")}, "shared.example": {a("203.0.113.20")},
			"corp.example": {a("203.0.113.30")},
		},
		Zone: config.ZoneFileDNS{RRs: config.CustomDNSMapping{
			"alias.example.":      {&dns.CNAME{Target: "www.example", Hdr: dns.RR_Header{Ttl: 90}}},
			"home-alias.example.": {&dns.CNAME{Target: "x.home.example", Hdr: dns.RR_Header{Ttl: 90}}},
			"zone.example.":       {&dns.A{A: net.ParseIP("203.0.113.40"), Hdr: dns.RR_Header{Ttl: 90}}},
		}},
		ClientMapping: config.CustomDNSClientMapping{
			"192.0.2.0/24": {
				"www.example": {a("198.51.100.75")}, "home.example": {a("198.51.100.22")},
				"printer.example": {a("198.51.100.3")}, "vpn.corp.example": {a("198.51.100.30")},
			},
			"192.0.2.0/25":       {"www.example": {a("198.51.100.76")}},
			"192.0.2.5":          {"www.example": {a("198.51.100.77")}},
			"Laptop, tablet":     {"www.example": {a("198.51.100.1")}},
			"phone*":             {"www.example": {a("198.51.100.2")}},
			"sensor[0-9]?":       {"www.example": {a("198.51.100.4")}},
			"192.0.2.200":        {},
			"2001:db8:2::/64":    {"www.example": {aaaa("2001:db8::75")}},
			"2001:DB8:2:0::abcd": {"www.example": {aaaa("2001:db8::77")}},
		},
	}
}

func newCustomDNSClientResolver(t *testing.T, cfg config.CustomDNS) (*CustomDNSResolver, *mockResolver) {
	t.Helper()
	r := NewCustomDNSResolver(cfg)
	upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		return &model.Response{Res: new(dns.Msg).SetReply(request.Req), RType: model.ResponseTypeRESOLVED}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	r.Next(upstream)

	return r, upstream
}

func requireCustomDNSClientRecord(t *testing.T, response *model.Response, name string, qtype uint16, value string, ttl uint32) {
	t.Helper()
	require.Equal(t, model.ResponseTypeCUSTOMDNS, response.RType)
	require.Equal(t, "CUSTOM DNS", response.Reason)
	require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
	require.Len(t, response.Res.Answer, 1)
	want, err := dns.NewRR(fmt.Sprintf("%s %d IN %s %s", name, ttl, dns.TypeToString[qtype], value))
	require.NoError(t, err)
	require.Equal(t, want.String(), response.Res.Answer[0].String())
}

func TestCustomDNSClientMappingSelection(t *testing.T) {
	for _, tc := range []struct {
		name, ip, want string
		names          []string
		qtype          uint16
	}{
		{name: "CIDR", ip: "192.0.2.150", want: "198.51.100.75", qtype: dns.TypeA},
		{name: "longest CIDR", ip: "192.0.2.9", want: "198.51.100.76", qtype: dns.TypeA},
		{name: "exact IP", ip: "192.0.2.5", want: "198.51.100.77", qtype: dns.TypeA},
		{name: "name over IP", ip: "192.0.2.5", names: []string{"laptop"}, want: "198.51.100.1", qtype: dns.TypeA},
		{name: "case insensitive name", ip: "198.51.100.9", names: []string{"TABLET"}, want: "198.51.100.1", qtype: dns.TypeA},
		{name: "later name", ip: "198.51.100.9", names: []string{"unknown", "laptop"}, want: "198.51.100.1", qtype: dns.TypeA},
		{name: "IP over glob", ip: "192.0.2.5", names: []string{"phone-1"}, want: "198.51.100.77", qtype: dns.TypeA},
		{name: "glob over CIDR", ip: "192.0.2.150", names: []string{"phone-1"}, want: "198.51.100.2", qtype: dns.TypeA},
		{name: "bracket and question wildcard", ip: "198.51.100.9", names: []string{"sensor1a"}, want: "198.51.100.4", qtype: dns.TypeA},
		{name: "IPv6 CIDR", ip: "2001:db8:2::1", want: "2001:db8::75", qtype: dns.TypeAAAA},
		{name: "canonical IPv6 IP", ip: "2001:db8:2::abcd", want: "2001:db8::77", qtype: dns.TypeAAAA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, upstream := newCustomDNSClientResolver(t, customDNSClientConfig())
			response, err := r.Resolve(t.Context(), newRequestWithClient("www.example.", dns.Type(tc.qtype), tc.ip, tc.names...))
			require.NoError(t, err)
			requireCustomDNSClientRecord(t, response, "www.example.", tc.qtype, tc.want, 60)
			upstream.AssertNotCalled(t, "Resolve", mock.Anything)
		})
	}
}

func TestCustomDNSClientOnlyMapping(t *testing.T) {
	cfg := customDNSClientConfig()
	cfg.Mapping, cfg.Zone = nil, config.ZoneFileDNS{}
	r, _ := newCustomDNSClientResolver(t, cfg)
	require.True(t, r.IsEnabled())
	response, err := r.Resolve(t.Context(), newRequestWithClient("www.example.", dns.Type(dns.TypeA), "192.0.2.5"))
	require.NoError(t, err)
	requireCustomDNSClientRecord(t, response, "www.example.", dns.TypeA, "198.51.100.77", 60)
	response, err = r.Resolve(t.Context(), newRequestWithClient("www.example.", dns.Type(dns.TypeA), "198.51.100.9"))
	require.NoError(t, err)
	require.Equal(t, model.ResponseTypeRESOLVED, response.RType)
}

func TestCustomDNSClientMappingSubdomainWalk(t *testing.T) {
	for _, tc := range []struct {
		name, domain, ip, want string
		ttl                    uint32
	}{
		{name: "more specific global", domain: "ha.home.example.", ip: "192.0.2.150", want: "203.0.113.10", ttl: 60},
		{name: "global subdomain", domain: "sub.ha.home.example.", ip: "192.0.2.150", want: "203.0.113.10", ttl: 60},
		{name: "client override", domain: "printer.example.", ip: "192.0.2.150", want: "198.51.100.3", ttl: 60},
		{name: "client parent", domain: "x.home.example.", ip: "192.0.2.150", want: "198.51.100.22", ttl: 60},
		{name: "more specific client", domain: "x.vpn.corp.example.", ip: "192.0.2.150", want: "198.51.100.30", ttl: 60},
		{name: "global parent", domain: "mail.corp.example.", ip: "192.0.2.150", want: "203.0.113.30", ttl: 60},
		{name: "global fallback", domain: "shared.example.", ip: "192.0.2.150", want: "203.0.113.20", ttl: 60},
		{name: "zone TTL", domain: "zone.example.", ip: "192.0.2.150", want: "203.0.113.40", ttl: 90},
		{name: "other client", domain: "printer.example.", ip: "198.51.100.9", want: "203.0.113.3", ttl: 60},
		{name: "empty view global fallback", domain: "shared.example.", ip: "192.0.2.200", want: "203.0.113.20", ttl: 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newCustomDNSClientResolver(t, customDNSClientConfig())
			response, err := r.Resolve(t.Context(), newRequestWithClient(tc.domain, dns.Type(dns.TypeA), tc.ip))
			require.NoError(t, err)
			requireCustomDNSClientRecord(t, response, tc.domain, dns.TypeA, tc.want, tc.ttl)
		})
	}
	for _, ip := range []string{"192.0.2.9", "192.0.2.200", "198.51.100.9"} {
		t.Run("no lower view fallback "+ip, func(t *testing.T) {
			r, _ := newCustomDNSClientResolver(t, customDNSClientConfig())
			response, err := r.Resolve(t.Context(), newRequestWithClient("x.home.example.", dns.Type(dns.TypeA), ip))
			require.NoError(t, err)
			require.Equal(t, model.ResponseTypeRESOLVED, response.RType)
		})
	}
}

func TestCustomDNSClientMappingReplacesAllTypes(t *testing.T) {
	for _, filter := range []bool{true, false} {
		t.Run(fmt.Sprintf("filter=%t", filter), func(t *testing.T) {
			cfg := customDNSClientConfig()
			cfg.FilterUnmappedTypes = filter
			cfg.ClientMapping["192.0.2.0/24"]["zone.example"] = config.CustomDNSEntries{&dns.AAAA{AAAA: net.ParseIP("2001:db8::40")}}
			r, upstream := newCustomDNSClientResolver(t, cfg)
			for _, tc := range []struct {
				domain string
				qtype  uint16
			}{
				{domain: "printer.example.", qtype: dns.TypeAAAA},
				{domain: "www.example.", qtype: dns.TypeAAAA},
				{domain: "zone.example.", qtype: dns.TypeA},
			} {
				response, err := r.Resolve(t.Context(), newRequestWithClient(tc.domain, dns.Type(tc.qtype), "192.0.2.150"))
				require.NoError(t, err)
				require.Empty(t, response.Res.Answer)
				if filter {
					require.Equal(t, model.ResponseTypeCUSTOMDNS, response.RType)
					require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
					require.Len(t, response.Res.Ns, 1)
					soa, ok := response.Res.Ns[0].(*dns.SOA)
					require.True(t, ok)
					require.Equal(t, uint32(60), soa.Hdr.Ttl)
					require.Equal(t, uint32(60), soa.Minttl)
				} else {
					require.Equal(t, model.ResponseTypeRESOLVED, response.RType)
				}
			}
			if filter {
				upstream.AssertNotCalled(t, "Resolve", mock.Anything)
			} else {
				upstream.AssertNumberOfCalls(t, "Resolve", 3)
			}
		})
	}
}

func TestCustomDNSClientMappingReverseIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, ip, client, want string
	}{
		{name: "client address", ip: "198.51.100.75", client: "192.0.2.150", want: "www.example."},
		{name: "other client cannot see address", ip: "198.51.100.75", client: "198.51.100.9"},
		{name: "overridden global hidden", ip: "203.0.113.3", client: "192.0.2.150"},
		{name: "overridden global IPv6 hidden", ip: "2001:db8::3", client: "192.0.2.150"},
		{name: "overridden client address", ip: "198.51.100.3", client: "192.0.2.150", want: "printer.example."},
		{name: "global visible to others", ip: "203.0.113.3", client: "198.51.100.9", want: "printer.example."},
		{name: "global fallback", ip: "203.0.113.20", client: "192.0.2.150", want: "shared.example."},
		{name: "more specific global", ip: "203.0.113.10", client: "192.0.2.150", want: "ha.home.example."},
		{name: "zone fallback", ip: "203.0.113.40", client: "192.0.2.150", want: "zone.example."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newCustomDNSClientResolver(t, customDNSClientConfig())
			arpa, err := dns.ReverseAddr(tc.ip)
			require.NoError(t, err)
			response, err := r.Resolve(t.Context(), newRequestWithClient(arpa, dns.Type(dns.TypePTR), tc.client))
			require.NoError(t, err)
			if tc.want == "" {
				require.Equal(t, model.ResponseTypeRESOLVED, response.RType)
			} else {
				requireCustomDNSClientRecord(t, response, arpa, dns.TypePTR, tc.want, 60)
			}
		})
	}
	r, _ := newCustomDNSClientResolver(t, customDNSClientConfig())
	require.Nil(t, r.LookupReverse(net.ParseIP("198.51.100.75")))
	require.Equal(t, []string{"printer.example"}, r.LookupReverse(net.ParseIP("203.0.113.3")))
	names := r.LookupReverse(net.ParseIP("203.0.113.20"))
	names[0] = "changed.example"
	require.Equal(t, []string{"shared.example"}, r.LookupReverse(net.ParseIP("203.0.113.20")))
}

func TestCustomDNSClientMappingCNAMEView(t *testing.T) {
	for _, tc := range []struct{ name, target, address string }{
		{name: "alias.example.", target: "www.example.", address: "198.51.100.75"},
		{name: "home-alias.example.", target: "x.home.example.", address: "198.51.100.22"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, upstream := newCustomDNSClientResolver(t, customDNSClientConfig())
			response, err := r.Resolve(t.Context(), newRequestWithClient(tc.name, dns.Type(dns.TypeA), "192.0.2.150"))
			require.NoError(t, err)
			require.Len(t, response.Res.Answer, 2)
			require.Equal(t, tc.name+"\t90\tIN\tCNAME\t"+tc.target, response.Res.Answer[0].String())
			require.Equal(t, tc.target+"\t60\tIN\tA\t"+tc.address, response.Res.Answer[1].String())
			upstream.AssertNotCalled(t, "Resolve", mock.Anything)
		})
	}
	r, upstream := newCustomDNSClientResolver(t, customDNSClientConfig())
	response, err := r.Resolve(t.Context(), newRequestWithClient("alias.example.", dns.Type(dns.TypeAAAA), "192.0.2.150"))
	require.NoError(t, err)
	require.Len(t, response.Res.Answer, 1)
	require.Len(t, response.Res.Ns, 1, "client NODATA must retain its negative SOA through the alias")
	require.Equal(t, uint32(60), response.Res.Ns[0].Header().Ttl)
	upstream.AssertNotCalled(t, "Resolve", mock.Anything)
}

func TestCustomDNSClientMappingCNAMERequestMetadata(t *testing.T) {
	cfg := customDNSClientConfig()
	cfg.Zone.RRs["external.example."] = config.CustomDNSEntries{&dns.CNAME{Target: "outside.example", Hdr: dns.RR_Header{Ttl: 90}}}
	r, upstream := newCustomDNSClientResolver(t, cfg)
	request := newRequestWithClient("external.example.", dns.Type(dns.TypeA), "192.0.2.5", "tablet")
	request.RequestClientID = "tablet"
	request.Protocol, request.RequestTS, request.AskedAgain = model.RequestProtocolTCP, time.Now(), true
	request.Req.CheckingDisabled = true
	request.Req.SetEdns0(1232, true)
	addEcsOption(request.Req, net.ParseIP("192.0.2.0"), 24)
	original := request.Req.Copy()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream.ResolveFn = func(targetCtx context.Context, target *model.Request) (*model.Response, error) {
		require.Equal(t, ctx, targetCtx)
		require.Equal(t, request.ClientIP, target.ClientIP)
		require.Equal(t, request.ClientNames, target.ClientNames)
		require.Equal(t, request.RequestClientID, target.RequestClientID)
		require.Equal(t, request.Protocol, target.Protocol)
		require.Equal(t, request.RequestTS, target.RequestTS)
		require.True(t, target.AskedAgain)
		require.Equal(t, "outside.example.", target.Req.Question[0].Name)
		require.Equal(t, request.Req.Question[0].Qclass, target.Req.Question[0].Qclass)
		require.True(t, target.Req.CheckingDisabled)
		require.True(t, target.Req.IsEdns0().Do())
		require.Equal(t, uint16(1232), target.Req.IsEdns0().UDPSize())
		require.NotNil(t, util.GetEdns0Option[*dns.EDNS0_SUBNET](target.Req))
		target.Req.IsEdns0().SetDo(false)
		cancel()

		return nil, targetCtx.Err()
	}
	_, err := r.Resolve(ctx, request)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, original, request.Req.Copy())
}

func TestCustomDNSClientMappingRewriteAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		qtype    uint16
		fallback bool
	}{
		{name: "client rewrite", qtype: dns.TypeA},
		{name: "unmapped type fallback", qtype: dns.TypeAAAA, fallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := customDNSClientConfig()
			cfg.Rewrite, cfg.FallbackUpstream = map[string]string{"source.example": "home.example"}, tc.fallback
			r, upstream := newCustomDNSClientResolver(t, cfg)
			request := newRequestWithClient("x.source.example.", dns.Type(tc.qtype), "192.0.2.150")
			response, err := r.Resolve(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, "x.source.example.", request.Req.Question[0].Name)
			if tc.fallback {
				require.Equal(t, model.ResponseTypeRESOLVED, response.RType)
				upstream.AssertCalled(t, "Resolve", mock.MatchedBy(func(target *model.Request) bool {
					return target.Req.Question[0].Name == "x.source.example."
				}))
			} else {
				requireCustomDNSClientRecord(t, response, "x.source.example.", dns.TypeA, "198.51.100.22", 60)
			}
		})
	}
}
