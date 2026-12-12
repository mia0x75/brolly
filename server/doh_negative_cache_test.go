package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/mia0x75/brolly/resolver"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestDoHCacheControlBoundsNegativeAliasLifetime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rcode      int
		qtype      uint16
		aliasTTL   uint32
		soaTTL     uint32
		minimum    uint32
		noSOA      bool
		positive   bool
		wantMaxAge uint32
	}{
		{name: "NXDOMAIN minimum", rcode: dns.RcodeNameError, aliasTTL: 300, soaTTL: 60, minimum: 5, wantMaxAge: 5},
		{name: "NODATA minimum", aliasTTL: 300, soaTTL: 60, minimum: 5, wantMaxAge: 5},
		{name: "SOA TTL", aliasTTL: 300, soaTTL: 2, minimum: 60, wantMaxAge: 2},
		{name: "alias TTL", aliasTTL: 1, soaTTL: 60, minimum: 5, wantMaxAge: 1},
		{name: "zero minimum", aliasTTL: 300, soaTTL: 60},
		{name: "zero SOA TTL", aliasTTL: 300, minimum: 5},
		{name: "NXDOMAIN without SOA", rcode: dns.RcodeNameError, aliasTTL: 300, noSOA: true},
		{name: "positive answer", aliasTTL: 300, soaTTL: 2, minimum: 5, positive: true, wantMaxAge: 90},
		{name: "ANY answer", qtype: dns.TypeANY, aliasTTL: 300, soaTTL: 2, minimum: 5, wantMaxAge: 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			qtype := tc.qtype
			if qtype == 0 {
				qtype = dns.TypeA
			}
			message := new(dns.Msg).SetReply(new(dns.Msg).SetQuestion("source.example.", qtype))
			message.Rcode = tc.rcode
			alias, err := dns.NewRR(fmt.Sprintf("source.example. %d IN CNAME target.example.", tc.aliasTTL))
			require.NoError(t, err)
			message.Answer = []dns.RR{alias}
			if tc.positive {
				address, parseErr := dns.NewRR("target.example. 90 IN A 192.0.2.1")
				require.NoError(t, parseErr)
				message.Answer = append(message.Answer, address)
			}
			if !tc.noSOA {
				soa, parseErr := dns.NewRR(fmt.Sprintf("example. %d IN SOA ns.example. hostmaster.example. 1 1 1 1 %d", tc.soaTTL, tc.minimum))
				require.NoError(t, parseErr)
				message.Ns = []dns.RR{soa}
			}
			recorder := httptest.NewRecorder()
			require.NoError(t, (httpMsgWriter{rw: recorder}).WriteMsg(message))
			require.Equal(t, fmt.Sprintf("private, max-age=%d", tc.wantMaxAge), recorder.Header().Get(cacheControlHeader))
			decoded := new(dns.Msg)
			require.NoError(t, decoded.Unpack(recorder.Body.Bytes()))
			require.Equal(t, message.Rcode, decoded.Rcode)
			require.Equal(t, message.Answer[0].Header().Ttl, decoded.Answer[0].Header().Ttl)
		})
	}
}

type negativeAliasBackend struct {
	resolver.NoOpResolver

	response *dns.Msg
}

func (r negativeAliasBackend) Resolve(context.Context, *model.Request) (*model.Response, error) {
	return &model.Response{Res: r.response.Copy(), RType: model.ResponseTypeRESOLVED}, nil
}

func TestDoHNegativeCacheControlAgesCachedAliases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		question := new(dns.Msg).SetQuestion("source.example.", dns.TypeA)
		question.RecursionDesired = true
		message := new(dns.Msg).SetReply(question)
		message.Rcode = dns.RcodeNameError
		alias, err := dns.NewRR("source.example. 300 IN CNAME target.example.")
		require.NoError(t, err)
		soa, err := dns.NewRR("example. 60 IN SOA ns.example. hostmaster.example. 1 1 1 1 5")
		require.NoError(t, err)
		message.Answer, message.Ns = []dns.RR{alias}, []dns.RR{soa}
		cache, err := resolver.NewCachingResolver(t.Context(), config.Caching{
			CacheTimeNegative: config.Duration(time.Minute),
		}, config.DNSSEC{})
		require.NoError(t, err)
		cache.Next(negativeAliasBackend{response: message})
		for index, want := range []string{"private, max-age=5", "private, max-age=3"} {
			response, err := cache.Resolve(t.Context(), &model.Request{Req: question.Copy()})
			require.NoError(t, err)
			if index == 1 {
				require.Equal(t, model.ResponseTypeCACHED, response.RType)
			}
			recorder := httptest.NewRecorder()
			require.NoError(t, (httpMsgWriter{rw: recorder}).WriteMsg(response.Res))
			require.Equal(t, want, recorder.Header().Get(cacheControlHeader))
			time.Sleep(2 * time.Second)
		}
	})
}
