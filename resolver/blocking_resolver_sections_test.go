package resolver

import (
	"testing"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBlockingResponseSections(t *testing.T) {
	for _, section := range []string{"answer", "authority", "additional"} {
		for _, tc := range []struct {
			name  string
			rr    string
			allow string
			want  model.ResponseType
		}{
			{name: "IPv4", rr: "edge.example. 60 IN A 192.0.2.123", want: model.ResponseTypeBLOCKED},
			{name: "IPv6", rr: "edge.example. 60 IN AAAA 2001:db8::123", want: model.ResponseTypeBLOCKED},
			{name: "HTTPS", rr: "edge.example. 60 IN HTTPS 1 . ipv4hint=192.0.2.123", want: model.ResponseTypeBLOCKED},
			{name: "SVCB", rr: "edge.example. 60 IN SVCB 1 . ipv6hint=2001:db8::123", want: model.ResponseTypeBLOCKED},
			{name: "CNAME", rr: "edge.example. 60 IN CNAME blocked.example.", want: model.ResponseTypeBLOCKED},
			{name: "unlisted", rr: "edge.example. 60 IN A 192.0.2.125", want: model.ResponseTypeRESOLVED},
			{name: "allow overrides deny", rr: "edge.example. 60 IN A 192.0.2.123", allow: "192.0.2.123", want: model.ResponseTypeRESOLVED},
			{name: "allow is per entry", rr: "edge.example. 60 IN HTTPS 1 . ipv4hint=192.0.2.123,192.0.2.124", allow: "192.0.2.123", want: model.ResponseTypeBLOCKED},
		} {
			t.Run(section+"/"+tc.name, func(t *testing.T) {
				cfg := config.Blocking{
					Denylists:         map[string][]config.BytesSource{"default": {config.TextBytesSource("192.0.2.123\n192.0.2.124\n2001:db8::123\nblocked.example")}},
					Allowlists:        map[string][]config.BytesSource{"default": {config.TextBytesSource(tc.allow)}},
					ClientGroupsBlock: map[string][]string{"default": {"default"}},
					Loading:           config.SourceLoading{Init: config.Init{Strategy: config.InitStrategyFailOnError}, Concurrency: 1},
					BlockType:         "nxdomain",
				}
				deny, allow, err := newListCaches(t.Context(), cfg, nil)
				require.NoError(t, err)
				blocking := &BlockingResolver{
					configurable: withConfig(&cfg), typed: withType("blocking"),
					denylistMatcher: deny, allowlistMatcher: allow, status: &status{},
					clientGroups: newClientGroupsIndex(cfg), blockHandler: nxDomainBlockHandler{BlockTimeSec: 60},
				}
				request := newRequestWithClient("host.example.", dns.Type(dns.TypeHTTPS), "198.51.100.1")
				msg := new(dns.Msg).SetReply(request.Req)
				rr, err := dns.NewRR(tc.rr)
				require.NoError(t, err)
				answer, err := dns.NewRR("host.example. 60 IN HTTPS 1 edge.example.")
				require.NoError(t, err)
				msg.Answer = []dns.RR{answer}
				switch section {
				case "answer":
					msg.Answer = append(msg.Answer, rr)
				case "authority":
					msg.Ns = []dns.RR{rr}
				case "additional":
					msg.Extra = []dns.RR{rr}
				}
				caching, err := NewCachingResolver(t.Context(), config.Caching{}, config.DNSSEC{})
				require.NoError(t, err)
				upstream := NewMockChainedResolver(t)
				upstream.EXPECT().GetNext().Return(nil)
				upstream.EXPECT().Resolve(mock.Anything, mock.Anything).
					Return(&model.Response{Res: msg, RType: model.ResponseTypeRESOLVED}, nil).Once()
				blocking.Next(caching)
				caching.Next(upstream)
				for attempt := range 2 {
					response, err := blocking.Resolve(t.Context(), request)
					require.NoError(t, err)
					want := tc.want
					if attempt > 0 && want == model.ResponseTypeRESOLVED {
						want = model.ResponseTypeCACHED
					}
					require.Equal(t, want, response.RType)
				}
			})
		}
	}
}
