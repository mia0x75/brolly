package resolver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestCachingResolverAuthorityRecordsExpireIndependently(t *testing.T) {
	for _, tc := range []struct {
		name          string
		authorityTTL  uint32
		age           time.Duration
		wantRecords   int
		wantAnswerTTL uint32
	}{
		{name: "zero TTL", wantAnswerTTL: 60},
		{name: "subsecond lifetime remains", authorityTTL: 1, age: 500 * time.Millisecond, wantRecords: 1, wantAnswerTTL: 59},
		{name: "exact expiry", authorityTTL: 1, age: time.Second, wantAnswerTTL: 59},
		{name: "past expiry", authorityTTL: 5, age: 6 * time.Second, wantAnswerTTL: 54},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				caching, err := NewCachingResolver(t.Context(), config.Caching{}, config.DNSSEC{})
				require.NoError(t, err)
				request := newRequest("service.example.", dns.Type(dns.TypeMX))
				original := additionalExpiryResponse(request.Req, false, false)
				original.Ns = []dns.RR{&dns.NS{
					Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: tc.authorityTTL},
					Ns:  "ns.example.",
				}}
				calls := 0
				upstream := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
					calls++

					return &model.Response{Res: original, RType: model.ResponseTypeRESOLVED}, nil
				}}
				upstream.On("Resolve", mock.Anything).Return(nil, nil)
				caching.Next(upstream)
				first, err := caching.Resolve(t.Context(), request)
				require.NoError(t, err)
				time.Sleep(tc.age)
				hit, err := caching.Resolve(t.Context(), request)
				require.NoError(t, err)
				if hit.RType != model.ResponseTypeCACHED || calls != 1 {
					t.Fatalf("expected cache hit: response type = %v, upstream calls = %d", hit.RType, calls)
				}
				if got := len(hit.Res.Ns); got != tc.wantRecords {
					t.Fatalf("authority records = %d, want %d", got, tc.wantRecords)
				}
				if tc.wantRecords > 0 && hit.Res.Ns[0].Header().Ttl != 0 {
					t.Errorf("subsecond authority TTL = %d, want 0", hit.Res.Ns[0].Header().Ttl)
				}
				if got := hit.Res.Answer[0].Header().Ttl; got != tc.wantAnswerTTL {
					t.Errorf("answer TTL = %d, want %d", got, tc.wantAnswerTTL)
				}
				if len(first.Res.Ns) != 1 || first.Res.Ns[0].Header().Ttl != tc.authorityTTL ||
					original.Ns[0].Header().Ttl != tc.authorityTTL {
					t.Error("cache hit changed the original or previously returned authority")
				}
			})
		})
	}
}

func TestCachingResolverRequiredAuthorityExpiryRefreshesWholeEntry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		negative bool
		signed   bool
		limit    func(*dns.Msg)
	}{
		{name: "main answer", limit: func(msg *dns.Msg) { msg.Answer[0].Header().Ttl = 1 }},
		{name: "NXDOMAIN SOA TTL", negative: true, limit: func(msg *dns.Msg) { msg.Ns[0].Header().Ttl = 1 }},
		{name: "NXDOMAIN SOA MINIMUM", negative: true, limit: func(msg *dns.Msg) { msg.Ns[0].(*dns.SOA).Minttl = 1 }},
		{name: "NODATA SOA", negative: true, limit: func(msg *dns.Msg) {
			msg.Rcode = dns.RcodeSuccess
			msg.Ns[0].Header().Ttl = 1
		}},
		{name: "signed positive authority", signed: true, limit: func(msg *dns.Msg) { msg.Ns[0].Header().Ttl = 1 }},
		{name: "signed denial proof", negative: true, signed: true, limit: func(msg *dns.Msg) {
			msg.Ns = append(msg.Ns, &dns.NSEC{
				Hdr:        dns.RR_Header{Name: "example.", Rrtype: dns.TypeNSEC, Class: dns.ClassINET, Ttl: 1},
				NextDomain: "z.example.",
			})
		}},
		{name: "authority signature TTL", negative: true, signed: true, limit: func(msg *dns.Msg) {
			msg.Ns[1].Header().Ttl = 1
		}},
		{name: "authority signature expiration", negative: true, signed: true, limit: func(msg *dns.Msg) {
			msg.Ns[1].(*dns.RRSIG).Expiration = uint32(time.Now().Add(time.Second).Unix())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				caching, err := NewCachingResolver(t.Context(), config.Caching{
					CacheTimeNegative: config.Duration(time.Minute),
				}, config.DNSSEC{Validate: tc.signed})
				require.NoError(t, err)
				request := newRequest("service.example.", dns.Type(dns.TypeMX))
				original := additionalExpiryResponse(request.Req, tc.negative, tc.signed)
				if !tc.negative {
					original.Ns = []dns.RR{&dns.NS{
						Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 60},
						Ns:  "ns.example.",
					}}
				}
				tc.limit(original)
				calls := 0
				upstream := &mockResolver{ResolveFn: func(context.Context, *model.Request) (*model.Response, error) {
					calls++

					return &model.Response{Res: original, RType: model.ResponseTypeRESOLVED}, nil
				}}
				upstream.On("Resolve", mock.Anything).Return(nil, nil)
				caching.Next(upstream)
				for i, wantType := range []model.ResponseType{
					model.ResponseTypeRESOLVED, model.ResponseTypeCACHED, model.ResponseTypeRESOLVED,
				} {
					if i > 0 {
						time.Sleep(500 * time.Millisecond)
					}
					response, err := caching.Resolve(t.Context(), request)
					require.NoError(t, err)
					if response.RType != wantType || len(response.Res.Ns) != len(original.Ns) ||
						len(response.Res.Answer) != len(original.Answer) {
						t.Fatalf("step %d: response type = %v, want %v; answer/authority = %d/%d, want %d/%d",
							i, response.RType, wantType, len(response.Res.Answer), len(response.Res.Ns),
							len(original.Answer), len(original.Ns))
					}
				}
				if calls != 2 {
					t.Errorf("upstream calls = %d, want 2 after required data expired", calls)
				}
			})
		})
	}
}
