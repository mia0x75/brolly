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

func TestClientNamesNegativeCacheLifetime(t *testing.T) {
	for _, tc := range []struct {
		name      string
		soaTTL    uint32
		minimum   uint32
		aliasTTL  uint32
		noSOA     bool
		truncated bool
		serverErr bool
		wantTTL   time.Duration
	}{
		{name: "negative minimum", soaTTL: 60, minimum: 5, wantTTL: 5 * time.Second},
		{name: "SOA TTL", soaTTL: 2, minimum: 60, wantTTL: 2 * time.Second},
		{name: "alias TTL", soaTTL: 60, minimum: 60, aliasTTL: 3, wantTTL: 3 * time.Second},
		{name: "bounded lifetime", soaTTL: 7200, minimum: 7200, wantTTL: time.Hour},
		{name: "zero minimum", soaTTL: 60},
		{name: "zero SOA TTL", minimum: 60},
		{name: "missing SOA", noSOA: true},
		{name: "truncated denial", soaTTL: 60, minimum: 60, truncated: true},
		{name: "server failure", soaTTL: 60, minimum: 60, serverErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil)
				require.NoError(t, err)
				calls := 0
				upstream := &mockResolver{ResolveFn: func(_ context.Context, request *model.Request) (*model.Response, error) {
					calls++
					message := new(dns.Msg).SetReply(request.Req)
					if calls > 1 {
						message.Answer = []dns.RR{&dns.PTR{Ptr: "recovered-client."}}

						return &model.Response{Res: message}, nil
					}
					message.Rcode = dns.RcodeNameError
					message.Truncated = tc.truncated
					if tc.serverErr {
						message.Rcode = dns.RcodeServerFailure
					}
					if !tc.noSOA {
						message.Ns = []dns.RR{&dns.SOA{
							Hdr: dns.RR_Header{Name: "in-addr.arpa.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: tc.soaTTL},
							Ns:  "ns.example.", Mbox: "hostmaster.example.", Minttl: tc.minimum,
						}}
					}
					if tc.aliasTTL > 0 {
						message.Answer = []dns.RR{&dns.CNAME{
							Hdr:    dns.RR_Header{Name: request.Req.Question[0].Name, Rrtype: dns.TypeCNAME, Class: dns.ClassINET, Ttl: tc.aliasTTL},
							Target: "missing.example.",
						}}
					}

					return &model.Response{Res: message}, nil
				}}
				upstream.On("Resolve", mock.Anything).Return(nil, nil)
				client.externalResolver = upstream
				request := newRequestWithClient("host.example.", dns.Type(dns.TypeA), "192.0.2.10")
				require.Equal(t, []string{"192.0.2.10"}, client.getClientNames(t.Context(), request))
				if tc.wantTTL > 0 {
					for range 100 {
						require.Equal(t, []string{"192.0.2.10"}, client.getClientNames(t.Context(), request))
					}
					require.Equal(t, 1, calls)
					time.Sleep(tc.wantTTL + time.Millisecond)
				}
				require.Equal(t, []string{"recovered-client"}, client.getClientNames(t.Context(), request))
				require.Equal(t, 2, calls)
			})
		})
	}
}
