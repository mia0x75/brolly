package resolver

import (
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestCustomDNSRewriteRestoresNegativeSOAOwner(t *testing.T) {
	r := NewCustomDNSResolver(config.CustomDNS{
		Rewrite:   map[string]string{"source.example": "target.example"},
		CustomTTL: config.Duration(time.Minute), FilterUnmappedTypes: true,
		Mapping: config.CustomDNSMapping{"printer.target.example": {&dns.A{A: net.ParseIP("192.0.2.1")}}},
	})
	request := &model.Request{Req: new(dns.Msg).SetQuestion("Printer.Source.Example.", dns.TypeAAAA)}
	response, err := r.Resolve(t.Context(), request)
	require.NoError(t, err)
	require.Empty(t, response.Res.Answer)
	require.Len(t, response.Res.Ns, 1)
	require.Equal(t, "Printer.Source.Example.", response.Res.Question[0].Name)
	require.Equal(t, "Printer.Source.Example.", response.Res.Ns[0].Header().Name)
	require.True(t, dns.IsSubDomain(response.Res.Ns[0].Header().Name, response.Res.Question[0].Name))
}

func TestRewriteRestoresOnlyMatchingRecordOwners(t *testing.T) {
	for _, section := range []string{"answer", "authority", "additional"} {
		t.Run(section, func(t *testing.T) {
			matching, err := dns.NewRR("HOST.TARGET.EXAMPLE. 60 IN CNAME data.target.example.")
			require.NoError(t, err)
			unrelated, err := dns.NewRR("other.target.example. 60 IN NS ns.target.example.")
			require.NoError(t, err)
			message := new(dns.Msg).SetQuestion("host.target.example.", dns.TypeA)
			records := []dns.RR{matching, unrelated}
			switch section {
			case "answer":
				message.Answer = records
			case "authority":
				message.Ns = records
			case "additional":
				message.Extra = records
			}
			revertRewritesInResponse(message, map[string]string{"host.target.example.": "Host.Source.Example."})
			require.Equal(t, "Host.Source.Example.", message.Question[0].Name)
			require.Equal(t, "Host.Source.Example.", matching.Header().Name)
			require.Equal(t, "data.target.example.", matching.(*dns.CNAME).Target)
			require.Equal(t, "other.target.example.", unrelated.Header().Name)
			require.Equal(t, "ns.target.example.", unrelated.(*dns.NS).Ns)
		})
	}
}
