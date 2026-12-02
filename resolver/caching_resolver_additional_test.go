package resolver

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
)

func TestCachingResolverAdditionalRecordsExpireIndependently(t *testing.T) {
	for _, tc := range []struct {
		name     string
		negative bool
		signed   bool
	}{
		{name: "positive"},
		{name: "signed positive", signed: true},
		{name: "negative", negative: true},
		{name: "signed negative", negative: true, signed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testCachingAdditionalExpiry(t, tc.negative, tc.signed)
			})
		})
	}
}

func testCachingAdditionalExpiry(t *testing.T, negative, signed bool) {
	t.Helper()
	caching, err := NewCachingResolver(t.Context(), config.Caching{
		CacheTimeNegative: config.Duration(time.Minute),
	}, config.DNSSEC{Validate: signed})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	var original *dns.Msg
	upstream := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
		calls++
		original = additionalExpiryResponse(req.Req, negative, signed)

		return &model.Response{Res: original, RType: model.ResponseTypeRESOLVED}, nil
	}}
	upstream.On("Resolve", mock.Anything).Return(nil, nil)
	chain := Chain(caching, upstream)
	request := newRequest("service.example.", dns.Type(dns.TypeMX))

	first, err := chain.Resolve(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(first.Res.Extra); got != 3 {
		t.Fatalf("fresh additional count = %d, want 3 including TTL zero", got)
	}
	time.Sleep(500 * time.Millisecond)
	hit, err := chain.Resolve(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(hit.Res.Extra); got != 2 {
		t.Errorf("unexpired additional count = %d, want 2", got)
	} else {
		if got := hit.Res.Extra[0].Header().Name; got != "mail.example." {
			t.Errorf("unexpired additional name = %s, want mail.example.", got)
		}
		if got := hit.Res.Extra[0].Header().Ttl; got != 0 {
			t.Errorf("remaining subsecond TTL = %d, want 0 for this transaction", got)
		}
	}
	time.Sleep(500 * time.Millisecond)
	hit, err = chain.Resolve(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(hit.Res.Extra); got != 1 {
		t.Fatalf("additional count at expiry = %d, want 1", got)
	}
	if got := hit.Res.Extra[0].Header().Ttl; got != 9 {
		t.Errorf("surviving additional TTL = %d, want 9", got)
	}
	if hit.RType != model.ResponseTypeCACHED || calls != 1 {
		t.Errorf("answer was refreshed: response type = %v, calls = %d", hit.RType, calls)
	}
	section := hit.Res.Answer
	if negative {
		section = hit.Res.Ns
		if hit.Res.Rcode != dns.RcodeNameError {
			t.Errorf("negative rcode = %d, want NXDOMAIN", hit.Res.Rcode)
		}
	}
	wantProofs := 1
	if signed {
		wantProofs = 2
	}
	if len(section) != wantProofs {
		t.Errorf("answer or denial proof count = %d, want %d", len(section), wantProofs)
	}
	for _, rr := range section {
		if got := rr.Header().Ttl; got != 59 {
			t.Errorf("answer or denial proof TTL = %d, want 59", got)
		}
	}
	if len(original.Extra) != 3 || original.Extra[1].Header().Ttl != 1 || len(first.Res.Extra) != 3 {
		t.Error("cache hit mutated the upstream or previous response")
	}
}

func additionalExpiryResponse(request *dns.Msg, negative, signed bool) *dns.Msg {
	msg := new(dns.Msg).SetReply(request)
	msg.Answer = []dns.RR{&dns.MX{
		Hdr: dns.RR_Header{Name: "service.example.", Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 60},
		Mx:  "mail.example.",
	}}
	if negative {
		msg.Rcode = dns.RcodeNameError
		msg.Answer = nil
		msg.Ns = []dns.RR{&dns.SOA{
			Hdr:    dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60},
			Ns:     "ns.example.",
			Mbox:   "hostmaster.example.",
			Minttl: 60,
		}}
	}
	if signed {
		signature := &dns.RRSIG{
			Hdr:         dns.RR_Header{Name: "service.example.", Rrtype: dns.TypeRRSIG, Class: dns.ClassINET, Ttl: 60},
			TypeCovered: dns.TypeMX,
			OrigTtl:     60,
			SignerName:  "example.",
			Expiration:  uint32(time.Now().Add(time.Minute).Unix()),
		}
		if negative {
			signature.Hdr.Name = "example."
			signature.TypeCovered = dns.TypeSOA
			msg.Ns = append(msg.Ns, signature)
		} else {
			msg.Answer = append(msg.Answer, signature)
		}
	}
	for i, ttl := range []uint32{0, 1, 10} {
		msg.Extra = append(msg.Extra, &dns.A{
			Hdr: dns.RR_Header{Name: []string{"zero.example.", "mail.example.", "other.example."}[i], Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl},
			A:   net.IPv4(192, 0, 2, byte(i+1)),
		})
	}

	return msg
}
