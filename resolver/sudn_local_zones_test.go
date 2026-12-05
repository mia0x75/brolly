package resolver

import (
	"strings"
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSUDNLocallyServedZones(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{"home.arpa.", "service.arpa."} {
		for _, tc := range []struct {
			name, prefix      string
			qtype             uint16
			rcode             int
			forward, disabled bool
		}{
			{name: "apex A", qtype: dns.TypeA},
			{name: "apex SOA", qtype: dns.TypeSOA},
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
				require.Empty(t, response.Res.Answer)
				require.Equal(t, query.Question, response.Res.Question)
			})
		}
	}
}
