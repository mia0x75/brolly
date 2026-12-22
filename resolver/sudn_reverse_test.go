package resolver

import (
	"context"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSUDNLocallyServedReverseZones(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rcode int
	}{
		{name: "1.0.0.0.in-addr.arpa.", rcode: dns.RcodeNameError},
		{name: "1.2.0.192.in-addr.arpa.", rcode: dns.RcodeNameError},
		{name: "1.100.51.198.in-addr.arpa.", rcode: dns.RcodeNameError},
		{name: "1.113.0.203.in-addr.arpa.", rcode: dns.RcodeNameError},
		{name: "255.255.255.255.in-addr.arpa.", rcode: dns.RcodeSuccess},
		{name: "0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.", rcode: dns.RcodeSuccess},
		{name: "1.d.f.ip6.arpa.", rcode: dns.RcodeNameError},
		{name: "D.F.IP6.ARPA.", rcode: dns.RcodeSuccess},
		{name: "1.8.b.d.0.1.0.0.2.ip6.arpa.", rcode: dns.RcodeNameError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true})
			upstream := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
				t.Fatal("locally served reverse query reached the upstream")

				return nil, context.Canceled
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			resolver.Next(upstream)
			query := newRequest(tc.name, dns.Type(dns.TypePTR))
			response, err := resolver.Resolve(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, tc.rcode, response.Res.Rcode)
			require.Equal(t, model.ResponseTypeSPECIAL, response.RType)
			require.Equal(t, query.Req.Question, response.Res.Question)
			require.Empty(t, response.Res.Answer)
			require.Len(t, response.Res.Ns, 1)
			require.IsType(t, &dns.SOA{}, response.Res.Ns[0])
			require.Equal(t, uint32(300), response.Res.Ns[0].(*dns.SOA).Hdr.Ttl)
			require.Equal(t, uint32(300), response.Res.Ns[0].(*dns.SOA).Minttl)
		})
	}
}

func TestLocallyServedReverseZoneRanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "1.16.172.in-addr.arpa.", want: "16.172.in-addr.arpa."},
		{name: "1.31.172.in-addr.arpa.", want: "31.172.in-addr.arpa."},
		{name: "1.15.172.in-addr.arpa."},
		{name: "1.016.172.in-addr.arpa."},
		{name: "1.+16.172.in-addr.arpa."},
		{name: "1.64.100.in-addr.arpa.", want: "64.100.in-addr.arpa."},
		{name: "1.127.100.in-addr.arpa.", want: "127.100.in-addr.arpa."},
		{name: "1.128.100.in-addr.arpa."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zone, found := locallyServedReverseZone(tc.name)
			if tc.want == "" {
				require.False(t, found)

				return
			}
			require.True(t, found)
			require.Equal(t, tc.want, zone)
		})
	}
}

func TestSUDNReverseZonesRespectForwarding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
	}{
		{name: "1.0.0.1.in-addr.arpa.", enabled: true},
		{name: "1.3.0.192.in-addr.arpa.", enabled: true},
		{name: "1.101.51.198.in-addr.arpa.", enabled: true},
		{name: "1.114.0.203.in-addr.arpa.", enabled: true},
		{name: "1.c.f.ip6.arpa.", enabled: true},
		{name: "1.9.b.d.0.1.0.0.2.ip6.arpa.", enabled: true},
		{name: "1.d.f.ip6.arpa."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: tc.enabled})
			upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
				calls++

				return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			resolver.Next(upstream)
			response, err := resolver.Resolve(t.Context(), newRequest(tc.name, dns.Type(dns.TypePTR)))
			require.NoError(t, err)
			require.Equal(t, dns.RcodeSuccess, response.Res.Rcode)
			require.Equal(t, 1, calls)
		})
	}
}

func TestSUDNLoopbackReverseNames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		qtype  dns.Type
		rcode  int
		answer string
	}{
		{name: "1.0.0.127.in-addr.arpa.", qtype: dns.Type(dns.TypePTR), rcode: dns.RcodeSuccess, answer: "localhost."},
		{name: "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.", qtype: dns.Type(dns.TypePTR), rcode: dns.RcodeSuccess, answer: "localhost."},
		{name: "1.0.0.127.IN-ADDR.ARPA.", qtype: dns.Type(dns.TypePTR), rcode: dns.RcodeSuccess, answer: "localhost."},
		{name: "1.0.0.127.in-addr.arpa.", qtype: dns.Type(dns.TypeAAAA), rcode: dns.RcodeSuccess},
		{name: "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.ip6.arpa.", qtype: dns.Type(dns.TypeA), rcode: dns.RcodeSuccess},
		{name: "127.in-addr.arpa.", qtype: dns.Type(dns.TypePTR), rcode: dns.RcodeSuccess},
		{name: "0.0.127.in-addr.arpa.", qtype: dns.Type(dns.TypePTR), rcode: dns.RcodeSuccess},
		{name: "2.0.0.127.in-addr.arpa.", qtype: dns.Type(dns.TypePTR), rcode: dns.RcodeNameError},
	} {
		t.Run(tc.name+"/"+dns.TypeToString[uint16(tc.qtype)], func(t *testing.T) {
			resolver := NewSpecialUseDomainNamesResolver(config.SUDN{Enable: true})
			upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
				return &model.Response{Res: new(dns.Msg).SetReply(request.Req)}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			resolver.Next(upstream)
			response, err := resolver.Resolve(t.Context(), newRequest(tc.name, tc.qtype))
			require.NoError(t, err)
			require.Equal(t, tc.rcode, response.Res.Rcode)
			if tc.answer == "" {
				require.Empty(t, response.Res.Answer)

				return
			}
			require.Len(t, response.Res.Answer, 1)
			require.Equal(t, tc.answer, response.Res.Answer[0].(*dns.PTR).Ptr)
		})
	}
}
