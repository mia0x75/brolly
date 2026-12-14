package resolver

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestCustomDNSReverseNamesChooseStableClientView(t *testing.T) {
	for _, address := range []string{"192.0.2.10", "2001:db8::10"} {
		t.Run(address, func(t *testing.T) {
			cfg := config.CustomDNS{
				CustomTTL: config.Duration(time.Minute), Mapping: make(config.CustomDNSMapping),
				ClientMapping: make(config.CustomDNSClientMapping),
			}
			for i := range 8 {
				name := fmt.Sprintf("client%d.example", i)
				if net.ParseIP(address).To4() != nil {
					cfg.Mapping[name] = config.CustomDNSEntries{&dns.A{A: net.ParseIP(address)}}
				} else {
					cfg.Mapping[name] = config.CustomDNSEntries{&dns.AAAA{AAAA: net.ParseIP(address)}}
				}
				cfg.ClientMapping[name] = config.CustomDNSMapping{
					"view.example": {&dns.A{A: net.IPv4(198, 51, 100, byte(i+1))}},
				}
			}
			for range 64 {
				custom := NewCustomDNSResolver(cfg)
				client, err := NewClientNamesResolver(t.Context(), config.ClientLookup{}, defaultUpstreamsConfig, nil, custom)
				require.NoError(t, err)
				client.Next(custom)
				response, err := client.Resolve(t.Context(), newRequestWithClient("view.example.", dns.Type(dns.TypeA), address))
				require.NoError(t, err)
				requireCustomDNSClientRecord(t, response, "view.example.", dns.TypeA, "198.51.100.1", 60)
				reverse, err := dns.ReverseAddr(address)
				require.NoError(t, err)
				ptr, err := custom.Resolve(t.Context(), newRequestWithClient(reverse, dns.Type(dns.TypePTR), "192.0.2.99"))
				require.NoError(t, err)
				require.Len(t, ptr.Res.Answer, 8)
				for i, rr := range ptr.Res.Answer {
					require.Equal(t, fmt.Sprintf("client%d.example.", i), rr.(*dns.PTR).Ptr)
				}
			}
		})
	}
}
