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

func TestCustomCNAMEKeepsBlockedTargetMetadata(t *testing.T) {
	for _, blockType := range []string{"zeroIP", "nxdomain", "refused"} {
		t.Run(blockType, func(t *testing.T) {
			cfg, err := config.WithDefaults[config.Blocking]()
			require.NoError(t, err)
			cfg.BlockType = blockType
			cfg.Loading.RefreshPeriod = -1
			cfg.Denylists = map[string][]config.BytesSource{"restricted": {config.TextBytesSource("target.example")}}
			cfg.ClientGroupsBlock = map[string][]string{"default": {"restricted"}}
			blocking, err := NewBlockingResolver(t.Context(), cfg, &Bootstrap{})
			require.NoError(t, err)
			blocking.Next(NewNoOpResolver())
			target, err := blocking.Resolve(t.Context(), newRequest("target.example.", dns.Type(dns.TypeA)))
			require.NoError(t, err)
			require.Equal(t, model.ResponseTypeBLOCKED, target.RType)
			alias, err := dns.NewRR("alias.example. 60 IN CNAME middle.example.")
			require.NoError(t, err)
			middle, err := dns.NewRR("middle.example. 60 IN CNAME target.example.")
			require.NoError(t, err)
			custom := NewCustomDNSResolver(config.CustomDNS{Mapping: config.CustomDNSMapping{
				"alias.example": {alias}, "middle.example": {middle},
			}})
			custom.Next(blocking)
			query := newRequest("alias.example.", dns.Type(dns.TypeA))
			response, err := custom.Resolve(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, model.ResponseTypeBLOCKED, response.RType)
			require.Equal(t, target.Reason, response.Reason)
			require.Equal(t, target.ReasonLabel, response.ReasonLabel)
			require.Equal(t, target.Res.Rcode, response.Res.Rcode)
			require.Equal(t, query.Req.Question, response.Res.Question)
			require.False(t, response.Res.AuthenticatedData)
			if blockType == "refused" {
				require.Empty(t, response.Res.Answer)
			} else {
				require.Len(t, response.Res.Answer, len(target.Res.Answer)+2)
				require.Equal(t, alias.String(), response.Res.Answer[0].String())
				require.Equal(t, middle.String(), response.Res.Answer[1].String())
			}
		})
	}
}

func TestCustomCNAMEKeepsTargetResult(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rcode      int
		noResponse bool
		answer     bool
		truncated  bool
	}{
		{name: "NXDOMAIN", rcode: dns.RcodeNameError},
		{name: "NODATA", rcode: dns.RcodeSuccess},
		{name: "REFUSED", rcode: dns.RcodeRefused},
		{name: "positive", rcode: dns.RcodeSuccess, answer: true},
		{name: "truncated positive", rcode: dns.RcodeSuccess, answer: true, truncated: true},
		{name: "truncated empty", rcode: dns.RcodeSuccess, truncated: true},
		{name: "no response", noResponse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alias, err := dns.NewRR("alias.example. 60 IN CNAME middle.example.")
			require.NoError(t, err)
			middle, err := dns.NewRR("middle.example. 60 IN CNAME target.example.")
			require.NoError(t, err)
			r := NewCustomDNSResolver(config.CustomDNS{Mapping: config.CustomDNSMapping{"alias.example": {alias}, "middle.example": {middle}}})
			soa, err := dns.NewRR("example. 60 IN SOA ns.example. hostmaster.example. 1 2 3 4 60")
			require.NoError(t, err)
			upstream := &mockResolver{ResolveFn: func(_ context.Context, req *model.Request) (*model.Response, error) {
				if tc.noResponse {
					return NoResponse, nil
				}
				msg := new(dns.Msg).SetRcode(req.Req, tc.rcode)
				msg.Truncated = tc.truncated
				msg.Ns = []dns.RR{soa}
				if tc.answer {
					rr, err := dns.NewRR("target.example. 60 IN A 192.0.2.1")
					require.NoError(t, err)
					msg.Answer = []dns.RR{rr}
				}

				return &model.Response{Res: msg}, nil
			}}
			upstream.On("Resolve", mock.Anything).Return(nil, nil)
			r.Next(upstream)
			query := newRequest("alias.example.", dns.Type(dns.TypeA))
			got, err := r.Resolve(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, "alias.example.", query.Req.Question[0].Name)
			require.Equal(t, tc.rcode, got.Res.Rcode)
			require.Equal(t, tc.truncated, got.Res.Truncated)
			if tc.rcode == dns.RcodeRefused {
				require.Empty(t, got.Res.Ns)
				require.Empty(t, got.Res.Answer)

				return
			}
			if tc.noResponse {
				require.Empty(t, got.Res.Ns)
			} else {
				require.Len(t, got.Res.Ns, 1)
				require.Equal(t, soa.String(), got.Res.Ns[0].String())
			}
			if tc.answer {
				require.Len(t, got.Res.Answer, 3)
			} else {
				require.Len(t, got.Res.Answer, 2)
			}
		})
	}
}
