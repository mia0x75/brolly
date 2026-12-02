package resolver

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
)

func TestCachingResolverBypassesNonRecursiveRequests(t *testing.T) {
	t.Parallel()
	t.Run("referral before recursive fill", func(t *testing.T) {
		testCachingResolverRecursionSequence(t, false)
	})
	t.Run("recursive fill before referral", func(t *testing.T) {
		testCachingResolverRecursionSequence(t, true)
	})
}

func testCachingResolverRecursionSequence(t *testing.T, recursiveFirst bool) {
	t.Helper()

	caching, err := NewCachingResolver(t.Context(), config.Caching{
		CacheTimeNegative: config.Duration(time.Minute),
	}, config.DNSSEC{})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	upstream := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
		calls++
		msg := new(dns.Msg).SetReply(req.Req)
		msg.RecursionAvailable = true
		if req.Req.RecursionDesired {
			msg.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: "service.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.IPv4(192, 0, 2, 1),
			}}
		} else {
			msg.Ns = []dns.RR{&dns.NS{
				Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 60},
				Ns:  "ns.example.",
			}}
		}

		return &model.Response{Res: msg, RType: model.ResponseTypeRESOLVED}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	chain := Chain(caching, upstream)

	for i, rd := range []bool{recursiveFirst, !recursiveFirst, true} {
		request := newRequest("service.example.", dns.Type(dns.TypeA))
		request.Req.RecursionDesired = rd
		response, err := chain.Resolve(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := response.RType == model.ResponseTypeCACHED, i == 2; got != want {
			t.Errorf("step %d: cached = %v, want %v", i, got, want)
		}
		if got := len(response.Res.Answer) == 1; got != rd {
			t.Errorf("step %d: has answer = %v, want %v", i, got, rd)
		}
		if response.Res.RecursionDesired != rd {
			t.Errorf("step %d: response RD = %v, want %v", i, response.Res.RecursionDesired, rd)
		}
		wantEntries := 0
		if recursiveFirst || i > 0 {
			wantEntries = 1
		}
		if got := caching.EntryCount(); got != wantEntries {
			t.Errorf("step %d: cache entries = %d, want %d", i, got, wantEntries)
		}
	}
	if calls != 2 {
		t.Errorf("upstream calls = %d, want 2", calls)
	}
}
