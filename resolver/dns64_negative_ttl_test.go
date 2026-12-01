package resolver

import (
	"context"
	"net"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDNS64BoundsSynthesisByNegativeAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		soaTTLs []uint32
		aTTL    uint32
		want    uint32
	}{
		{"negative SOA", []uint32{30}, 86400, 30},
		{"missing SOA", nil, 86400, 600},
		{"zero SOA TTL", []uint32{0}, 86400, 0},
		{"short A TTL", []uint32{300}, 20, 20},
		{"long SOA TTL", []uint32{86400}, 86400, 86400},
		{"multiple SOAs", []uint32{300, 30}, 86400, 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var negative *dns.Msg
			upstream := NewMockChainedResolver(t)
			upstream.EXPECT().Resolve(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, req *model.Request) (*model.Response, error) {
				message := new(dns.Msg).SetReply(req.Req)
				if req.Req.Question[0].Qtype == dns.TypeAAAA {
					for _, ttl := range tc.soaTTLs {
						message.Ns = append(message.Ns, &dns.SOA{Hdr: dns.RR_Header{Name: "example.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: ttl}, Minttl: ttl})
					}
					negative = message
				} else {
					message.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: tc.aTTL}, A: net.IPv4(192, 0, 2, 1)}}
				}

				return &model.Response{Res: message}, nil
			}).Twice()
			chain := Chain(NewDNS64Resolver(config.DNS64{Enable: true}), upstream)
			response, err := chain.Resolve(t.Context(), &model.Request{Req: new(dns.Msg).SetQuestion("host.example.", dns.TypeAAAA)})
			require.NoError(t, err)
			require.Len(t, response.Res.Answer, 1)
			require.Equal(t, tc.want, response.Res.Answer[0].Header().Ttl)
			for i, ttl := range tc.soaTTLs {
				require.Equal(t, ttl, negative.Ns[i].Header().Ttl)
			}
		})
	}
}
