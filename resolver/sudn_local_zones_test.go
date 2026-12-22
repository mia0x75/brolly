package resolver

import (
	"context"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type localRecordMarkerObserver struct {
	configurable[*config.SUDN]
	NextResolver
	typed

	seen bool
}

func (r *localRecordMarkerObserver) Resolve(ctx context.Context, request *model.Request) (*model.Response, error) {
	r.seen = request.HasLocalRecords

	return r.next.Resolve(ctx, request)
}

func TestSUDNLocallyServedZones(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{"home.arpa.", "service.arpa."} {
		for _, tc := range []struct {
			name, prefix      string
			qtype             uint16
			rcode             int
			forward, disabled bool
			soaInAnswer       bool
		}{
			{name: "apex A", qtype: dns.TypeA},
			{name: "apex SOA", qtype: dns.TypeSOA, soaInAnswer: true},
			{name: "apex DS", qtype: dns.TypeDS, forward: true},
			{name: "descendant A", prefix: "host.", qtype: dns.TypeA, rcode: dns.RcodeNameError},
			{name: "descendant DS", prefix: "host.", qtype: dns.TypeDS, rcode: dns.RcodeNameError},
			{name: "DNS-SD", prefix: "_ldap._tcp.default.", qtype: dns.TypeSRV, rcode: dns.RcodeNameError},
			{name: "disabled", prefix: "host.", qtype: dns.TypeA, forward: true, disabled: true},
		} {
			t.Run(zone+tc.name, func(t *testing.T) {
				t.Parallel()
				query := new(dns.Msg).SetQuestion(tc.prefix+zone, tc.qtype)
				query.Question[0].Name = strings.ToUpper(query.Question[0].Name)
				want := &model.Response{Res: new(dns.Msg).SetReply(query), RType: model.ResponseTypeRESOLVED}
				upstream := NewMockChainedResolver(t)
				if tc.forward {
					upstream.EXPECT().Resolve(mock.Anything, mock.Anything).Return(want, nil).Once()
				}
				response, err := Chain(NewSpecialUseDomainNamesResolver(config.SUDN{Enable: !tc.disabled}), upstream).Resolve(t.Context(), &model.Request{Req: query})
				require.NoError(t, err)
				if tc.forward {
					require.Same(t, want, response)

					return
				}
				require.Equal(t, model.ResponseTypeSPECIAL, response.RType)
				require.Equal(t, tc.rcode, response.Res.Rcode)
				if tc.soaInAnswer {
					require.Len(t, response.Res.Answer, 1)
					require.IsType(t, &dns.SOA{}, response.Res.Answer[0])
				} else {
					require.Empty(t, response.Res.Answer)
				}
				if tc.prefix != "" || tc.qtype == dns.TypeA {
					require.NotEmpty(t, response.Res.Ns)
				}
				require.Equal(t, query.Question, response.Res.Question)
			})
		}
	}
}

func TestSUDNReverseZoneNegativeAnswersCarrySOA(t *testing.T) {
	if zone, ok := locallyServedReverseZone("10.in-addr.arpa."); !ok || zone != "10.in-addr.arpa." {
		t.Fatalf("reverse zone lookup = %q, %v", zone, ok)
	}
	for _, tc := range []struct {
		name  string
		qtype uint16
		zone  string
		rcode int
	}{
		{name: "apex A", qtype: dns.TypeA, zone: "10.in-addr.arpa.", rcode: dns.RcodeSuccess},
		{name: "apex SOA", qtype: dns.TypeSOA, zone: "10.in-addr.arpa.", rcode: dns.RcodeSuccess},
		{name: "descendant", qtype: dns.TypePTR, zone: "10.in-addr.arpa.", rcode: dns.RcodeNameError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := newRequest(tc.zone, dns.Type(tc.qtype))
			if tc.name == "descendant" {
				request = newRequest("1.0.0.10.in-addr.arpa.", dns.Type(tc.qtype))
			}
			resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true})
			resolver.Next(&mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
				t.Fatal("local reverse-zone query reached the upstream")

				return nil, context.Canceled
			}})

			response, err := resolver.Resolve(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, tc.rcode, response.Res.Rcode)
			if tc.qtype == dns.TypeSOA {
				require.Len(t, response.Res.Answer, 1)
				require.IsType(t, &dns.SOA{}, response.Res.Answer[0])
				soa := response.Res.Answer[0].(*dns.SOA)
				require.Equal(t, uint32(300), soa.Hdr.Ttl)
				require.Equal(t, uint32(300), soa.Minttl)
			} else {
				require.Len(t, response.Res.Ns, 1)
				require.IsType(t, &dns.SOA{}, response.Res.Ns[0])
				soa := response.Res.Ns[0].(*dns.SOA)
				require.Equal(t, tc.zone, soa.Hdr.Name)
				require.Equal(t, uint32(300), soa.Hdr.Ttl)
				require.Equal(t, uint32(300), soa.Minttl)
			}
		})
	}
}

func TestSUDNReverseZoneApexDSIsLocalNodata(t *testing.T) {
	calls := 0
	resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true})
	resolver.Next(&mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
		calls++

		return NoResponse, nil
	}})

	response, err := resolver.Resolve(t.Context(), newRequest("10.in-addr.arpa.", dns.Type(dns.TypeDS)))
	require.NoError(t, err)
	require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
	require.Empty(t, response.Res.Answer)
	require.Empty(t, response.Res.Ns)
	require.Zero(t, calls)
}

func TestSUDNLoopbackReverseZones(t *testing.T) {
	for _, tc := range []struct {
		name       string
		qname      string
		qtype      uint16
		rcode      int
		wantAnswer bool
		wantSOA    bool
	}{
		{name: "IPv4 PTR", qname: loopbackV4ReverseName, qtype: dns.TypePTR, rcode: dns.RcodeSuccess, wantAnswer: true},
		{name: "IPv4 ANY", qname: loopbackV4ReverseName, qtype: dns.TypeANY, rcode: dns.RcodeSuccess, wantAnswer: true},
		{name: "IPv4 missing type", qname: loopbackV4ReverseName, qtype: dns.TypeAAAA, rcode: dns.RcodeSuccess, wantSOA: true},
		{name: "IPv4 ancestor", qname: "0.127.in-addr.arpa.", qtype: dns.TypePTR, rcode: dns.RcodeSuccess, wantSOA: true},
		{name: "IPv4 other name", qname: "2.0.0.127.in-addr.arpa.", qtype: dns.TypePTR, rcode: dns.RcodeNameError, wantSOA: true},
		{name: "IPv6 PTR", qname: loopbackV6ReverseName, qtype: dns.TypePTR, rcode: dns.RcodeSuccess, wantAnswer: true},
		{name: "IPv6 missing type", qname: loopbackV6ReverseName, qtype: dns.TypeA, rcode: dns.RcodeSuccess, wantSOA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true}).Resolve(
				t.Context(), newRequest(tc.qname, dns.Type(tc.qtype)),
			)
			require.NoError(t, err)
			require.Equal(t, tc.rcode, response.Res.Rcode)
			if tc.wantAnswer {
				require.Len(t, response.Res.Answer, 1)
				require.IsType(t, &dns.PTR{}, response.Res.Answer[0])
				require.Equal(t, "localhost.", response.Res.Answer[0].(*dns.PTR).Ptr)
			}
			if tc.wantSOA {
				require.Len(t, response.Res.Ns, 1)
				require.IsType(t, &dns.SOA{}, response.Res.Ns[0])
				require.Equal(t, uint32(300), response.Res.Ns[0].(*dns.SOA).Hdr.Ttl)
				require.Equal(t, uint32(300), response.Res.Ns[0].(*dns.SOA).Minttl)
			}
		})
	}
}

func TestSUDNReturnsNodataForKnownNamesInLocallyServedZones(t *testing.T) {
	for _, name := range []string{"1.0.0.10.in-addr.arpa.", "nas.home.arpa."} {
		t.Run(name, func(t *testing.T) {
			request := newRequest(name, dns.Type(dns.TypeAAAA))
			request.HasLocalRecords = true
			resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true})

			response, err := resolver.Resolve(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
			require.Len(t, response.Res.Ns, 1)
			soa := response.Res.Ns[0].(*dns.SOA)
			require.Equal(t, uint32(300), soa.Hdr.Ttl)
			require.Equal(t, uint32(300), soa.Minttl)
		})
	}
}

func TestHomeAndServiceZonesReturnSOAForNegativeAnswers(t *testing.T) {
	for _, zone := range []string{"home.arpa.", "service.arpa."} {
		for _, tc := range []struct {
			name  string
			qtype uint16
			rcode int
		}{
			{name: zone, qtype: dns.TypeA, rcode: dns.RcodeSuccess},
			{name: zone, qtype: dns.TypeSOA, rcode: dns.RcodeSuccess},
			{name: "host." + zone, qtype: dns.TypeA, rcode: dns.RcodeNameError},
		} {
			t.Run(tc.name+"/"+dns.TypeToString[tc.qtype], func(t *testing.T) {
				resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true})
				response, err := resolver.Resolve(t.Context(), newRequest(tc.name, dns.Type(tc.qtype)))
				require.NoError(t, err)
				require.Equal(t, tc.rcode, response.Res.Rcode)
				if tc.qtype == dns.TypeSOA {
					require.Len(t, response.Res.Answer, 1)
					soa := response.Res.Answer[0].(*dns.SOA)
					require.Equal(t, zone, soa.Hdr.Name)
					require.Equal(t, uint32(300), soa.Hdr.Ttl)
					require.Equal(t, uint32(300), soa.Minttl)
				} else {
					require.Len(t, response.Res.Ns, 1)
					soa := response.Res.Ns[0].(*dns.SOA)
					require.Equal(t, zone, soa.Hdr.Name)
					require.Equal(t, uint32(300), soa.Hdr.Ttl)
					require.Equal(t, uint32(300), soa.Minttl)
				}
			})
		}
	}
}

func TestHomeAndServiceZoneApexDSAreForwarded(t *testing.T) {
	for _, zone := range []string{"home.arpa.", "service.arpa."} {
		t.Run(zone, func(t *testing.T) {
			calls := 0
			resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true})
			upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
				calls++

				return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			resolver.Next(upstream)

			_, err := resolver.Resolve(t.Context(), newRequest(zone, dns.Type(dns.TypeDS)))
			require.NoError(t, err)
			require.Equal(t, 1, calls)
		})
	}
}

func TestCustomDNSKnownNameReachesSUDNAsNodata(t *testing.T) {
	cfg := config.CustomDNS{
		FilterUnmappedTypes: false,
		Mapping: config.CustomDNSMapping{
			"nas.home.arpa.": {&dns.A{Hdr: dns.RR_Header{Name: "nas.home.arpa.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: []byte{192, 0, 2, 10}}},
		},
	}
	custom := NewCustomDNSResolver(cfg)
	observer := &localRecordMarkerObserver{configurable: withConfig(&config.SUDN{}), typed: withType("marker_observer")}
	custom.Next(observer)
	observer.Next(NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true}))

	response, err := custom.Resolve(t.Context(), newRequest("nas.home.arpa.", dns.Type(dns.TypeAAAA)))
	require.NoError(t, err)
	require.True(t, observer.seen, "local existence evidence must be set before SUDN")
	require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
	require.Empty(t, response.Res.Answer)
	require.Len(t, response.Res.Ns, 1)
	soa := response.Res.Ns[0].(*dns.SOA)
	require.Equal(t, "home.arpa.", soa.Hdr.Name)
	require.Equal(t, uint32(300), soa.Hdr.Ttl)
	require.Equal(t, uint32(300), soa.Minttl)
}

func TestCustomDNSMarksArpaAncestorsAndBackedRewriteTargets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mapping config.CustomDNSMapping
		rewrite map[string]string
		query   string
	}{
		{
			name:    "ancestor of mapped name",
			mapping: config.CustomDNSMapping{"nas.home.arpa.": {&dns.A{A: []byte{192, 0, 2, 11}}}},
			query:   "home.arpa.",
		},
		{
			name:    "backed rewrite target",
			mapping: config.CustomDNSMapping{"nas.internal.example.": {&dns.A{A: []byte{192, 0, 2, 12}}}},
			rewrite: map[string]string{"home.arpa": "internal.example"},
			query:   "home.arpa.",
		},
		{
			name:    "rewrite target apex record",
			mapping: config.CustomDNSMapping{"internal.example.": {&dns.A{A: []byte{192, 0, 2, 15}}}},
			rewrite: map[string]string{"home.arpa": "internal.example"},
			query:   "home.arpa.",
		},
		{
			name:    "unbacked rewrite target",
			mapping: config.CustomDNSMapping{"other.internal.example.": {&dns.A{A: []byte{192, 0, 2, 13}}}},
			rewrite: map[string]string{"home.arpa": "empty.example"},
			query:   "empty.example.",
		},
		{
			name:    "unbacked reverse-zone rewrite key",
			mapping: config.CustomDNSMapping{"other.internal.example.": {&dns.A{A: []byte{192, 0, 2, 14}}}},
			rewrite: map[string]string{"1.0.0.10.in-addr.arpa": "empty.example"},
			query:   "1.0.0.10.in-addr.arpa.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rewriterConfig := config.RewriterConfig{Rewrite: tc.rewrite}
			custom := NewCustomDNSResolver(config.CustomDNS{
				FilterUnmappedTypes: false,
				Mapping:             tc.mapping,
				RewriterConfig:      rewriterConfig,
			})
			seen := false
			next := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
				seen = request.HasLocalRecords

				return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
			}}
			next.On("Resolve", mock.Anything).Return(nil, nil)
			custom.Next(next)

			_, _ = custom.Resolve(t.Context(), newRequest(tc.query, dns.Type(dns.TypeAAAA)))
			wantSeen := tc.name != "unbacked rewrite target" && tc.name != "unbacked reverse-zone rewrite key"
			require.Equal(t, wantSeen, seen)
		})
	}
}

func TestLocalNameIndexTracksOnlyArpaNamesAndAncestors(t *testing.T) {
	names := make(map[string]struct{})
	addNameAndAncestors(names, "nas.home.arpa.")
	addNameAndAncestors(names, `escaped\.floor.home.arpa.`)
	addNameAndAncestors(names, "outside.example.")

	require.Equal(t, map[string]struct{}{
		"nas.home.arpa":            {},
		"home.arpa":                {},
		`escaped\.floor.home.arpa`: {},
	}, names)
}

func TestCustomDNSDoesNotCarryAliasExistenceToCNAMETarget(t *testing.T) {
	cfg := config.CustomDNS{Mapping: config.CustomDNSMapping{
		"alias.example.": {&dns.CNAME{Hdr: dns.RR_Header{Name: "alias.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET}, Target: "missing.home.arpa."}},
	}}
	custom := NewCustomDNSResolver(cfg)
	seen := false
	next := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		seen = request.HasLocalRecords

		return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
	}}
	next.On("Resolve", mock.Anything).Return(nil, nil)
	custom.Next(next)

	_, err := custom.Resolve(t.Context(), newRequest("alias.example.", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.False(t, seen, "the alias does not prove its CNAME target exists")
}

func TestCustomDNSMarksKnownCNAMEAncestorBeforeSUDN(t *testing.T) {
	cfg := config.CustomDNS{Mapping: config.CustomDNSMapping{
		"nas.floor.home.arpa.": {&dns.A{Hdr: dns.RR_Header{Name: "nas.floor.home.arpa.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: []byte{192, 0, 2, 17}}},
		"alias.example.":       {&dns.CNAME{Hdr: dns.RR_Header{Name: "alias.example.", Rrtype: dns.TypeCNAME, Class: dns.ClassINET}, Target: "floor.home.arpa."}},
	}}
	custom := NewCustomDNSResolver(cfg)
	custom.Next(NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true}))

	response, err := custom.Resolve(t.Context(), newRequest("alias.example.", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
	require.Len(t, response.Res.Answer, 1)
	require.IsType(t, &dns.CNAME{}, response.Res.Answer[0])
	require.Len(t, response.Res.Ns, 1)
}

func TestConditionalMarksMappedZoneAncestorsBeforeNextResolver(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mapping    map[string]Resolver
		rewrite    map[string]string
		query      string
		wantMarker bool
		rcode      int
	}{
		{
			name: "ancestor of mapped zone", mapping: map[string]Resolver{"nas.floor.home.arpa": new(mockResolver)},
			query: "floor.home.arpa.", wantMarker: true, rcode: dns.RcodeSuccess,
		},
		{
			name: "backed rewrite target", mapping: map[string]Resolver{"nas.floor.internal.example": new(mockResolver)},
			rewrite: map[string]string{"lab.home.arpa": "internal.example"},
			query:   "floor.lab.home.arpa.", wantMarker: true, rcode: dns.RcodeSuccess,
		},
		{
			name: "unbacked rewrite key", mapping: map[string]Resolver{"other.internal.example": new(mockResolver)},
			rewrite: map[string]string{"home.arpa": "empty.example"},
			query:   "nas.home.arpa.", rcode: dns.RcodeNameError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rewriterConfig := config.RewriterConfig{Rewrite: tc.rewrite}
			cfg := config.ConditionalUpstream{RewriterConfig: rewriterConfig}
			conditional := &ConditionalUpstreamResolver{
				configurable: withConfig(&cfg),
				typed:        withType("conditional_upstream"),
				mapping:      tc.mapping,
				localNames:   conditionalLocalNames(tc.mapping, tc.rewrite),
			}
			observer := &localRecordMarkerObserver{
				configurable: withConfig(&config.SUDN{}), typed: withType("marker_observer"),
			}
			conditional.Next(observer)
			observer.Next(NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true}))

			response, err := conditional.Resolve(t.Context(), newRequest(tc.query, dns.Type(dns.TypePTR)))
			require.NoError(t, err)
			require.Equal(t, tc.wantMarker, observer.seen)
			require.Equal(t, tc.rcode, response.Res.Rcode)
		})
	}
}

func TestConditionalNoDataMarksTheMappedNameAsExisting(t *testing.T) {
	upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	cfg := config.ConditionalUpstream{}
	conditional := &ConditionalUpstreamResolver{
		configurable: withConfig(&cfg),
		typed:        withType("conditional_upstream"),
		mapping:      map[string]Resolver{"home.arpa": upstream},
		localNames:   conditionalLocalNames(map[string]Resolver{"home.arpa": upstream}, nil),
	}
	conditional.Next(&mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
	}})
	request := newRequest("nas.home.arpa.", dns.Type(dns.TypeA))

	_, err := conditional.Resolve(t.Context(), request)
	require.NoError(t, err)
	require.True(t, request.HasLocalRecords, "a successful mapped NODATA response proves the name exists")
}

func TestConditionalFallbackPreservesMappedNXDomain(t *testing.T) {
	upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		return &model.Response{Res: new(dns.Msg).SetRcode(request.Req, dns.RcodeNameError)}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	rewrite := map[string]string{"home.arpa": "internal.example"}
	mapping := map[string]Resolver{"nas.internal.example": upstream}
	rewriterConfig := config.RewriterConfig{Rewrite: rewrite, FallbackUpstream: true}
	cfg := config.ConditionalUpstream{RewriterConfig: rewriterConfig}
	conditional := &ConditionalUpstreamResolver{
		configurable: withConfig(&cfg),
		typed:        withType("conditional_upstream"),
		mapping:      mapping,
		localNames:   conditionalLocalNames(mapping, rewrite),
	}
	conditional.Next(NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true}))

	response, err := conditional.Resolve(t.Context(), newRequest("nas.home.arpa.", dns.Type(dns.TypeA)))
	require.NoError(t, err)
	require.Equal(t, dns.RcodeNameError, response.Res.Rcode)
	require.Len(t, response.Res.Ns, 1)
}

func TestConditionalFallbackMarksMappedNodata(t *testing.T) {
	upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
		return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	rewrite := map[string]string{"home.arpa": "internal.example"}
	mapping := map[string]Resolver{"nas.internal.example": upstream}
	rewriterConfig := config.RewriterConfig{Rewrite: rewrite, FallbackUpstream: true}
	cfg := config.ConditionalUpstream{RewriterConfig: rewriterConfig}
	conditional := &ConditionalUpstreamResolver{
		configurable: withConfig(&cfg),
		typed:        withType("conditional_upstream"),
		mapping:      mapping,
		localNames:   conditionalLocalNames(mapping, rewrite),
	}
	conditional.Next(NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true}))

	request := newRequest("nas.home.arpa.", dns.Type(dns.TypeAAAA))
	response, err := conditional.Resolve(t.Context(), request)
	require.NoError(t, err)
	require.True(t, request.HasLocalRecords)
	require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
	require.Len(t, response.Res.Ns, 1)
}
