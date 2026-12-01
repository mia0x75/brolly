package resolver

import (
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestFilteringIPv6MandatoryHints(t *testing.T) {
	for _, qtype := range []string{"HTTPS", "SVCB"} {
		for _, tc := range []struct {
			name      string
			mandatory string
			want      string
		}{
			{name: "only IPv6", mandatory: "mandatory=ipv6hint "},
			{name: "mixed", mandatory: "mandatory=alpn,ipv6hint ", want: "mandatory=alpn "},
			{name: "other required key", mandatory: "mandatory=alpn ", want: "mandatory=alpn "},
			{name: "no mandatory"},
		} {
			t.Run(qtype+"/"+tc.name, func(t *testing.T) {
				prefix := "host.example. 60 IN " + qtype + " 1 . "
				rr, err := dns.NewRR(prefix + tc.mandatory + "alpn=h2 ipv4hint=192.0.2.1 ipv6hint=2001:db8::1")
				require.NoError(t, err)
				want, err := dns.NewRR(prefix + tc.want + "alpn=h2 ipv4hint=192.0.2.1")
				require.NoError(t, err)
				var mandatory *dns.SVCBMandatory
				if tc.mandatory != "" {
					if https, ok := rr.(*dns.HTTPS); ok {
						mandatory = https.Value[0].(*dns.SVCBMandatory)
					} else {
						mandatory = rr.(*dns.SVCB).Value[0].(*dns.SVCBMandatory)
					}
				}
				before := ""
				if mandatory != nil {
					before = mandatory.String()
				}
				msg := &dns.Msg{Answer: []dns.RR{rr}}
				msg.AuthenticatedData = true
				removeIPv6Hints(msg)
				require.Equal(t, want.String(), msg.Answer[0].String())
				require.False(t, msg.AuthenticatedData)
				if mandatory != nil {
					require.Equal(t, before, mandatory.String())
				}
			})
		}
	}
}
