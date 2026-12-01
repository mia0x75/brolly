package resolver

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/mia0x75/brolly/config"
	"github.com/mia0x75/brolly/model"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestUpstreamValidatesDoHResponseBeforeCaching(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*dns.Msg)
		valid  bool
	}{
		{name: "matching", valid: true},
		{name: "case insensitive", valid: true, change: func(m *dns.Msg) { m.Question[0].Name = "HOST.EXAMPLE." }},
		{name: "wrong name", change: func(m *dns.Msg) { m.Question[0].Name = "other.example." }},
		{name: "wrong type", change: func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeAAAA }},
		{name: "wrong class", change: func(m *dns.Msg) { m.Question[0].Qclass = dns.ClassCHAOS }},
		{name: "query instead of response", change: func(m *dns.Msg) { m.Response = false }},
		{name: "wrong opcode", change: func(m *dns.Msg) { m.Opcode = dns.OpcodeStatus }},
		{name: "empty success question", change: func(m *dns.Msg) { m.Question = nil }},
		{name: "unsolicited TSIG", change: func(m *dns.Msg) {
			m.SetTsig("unexpected.example.", dns.HmacSHA256, 300, time.Now().Unix())
		}},
		{name: "empty refused question", valid: true, change: func(m *dns.Msg) { m.Question = nil; m.Answer = nil; m.Rcode = dns.RcodeRefused }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)

					return
				}
				query := new(dns.Msg)
				if err := query.Unpack(body); err != nil {
					t.Error(err)

					return
				}
				response := new(dns.Msg).SetReply(query)
				response.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: "host.example.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.IPv4(192, 0, 2, 1)}}
				if tc.change != nil {
					tc.change(response)
				}
				packed, err := response.Pack()
				if err != nil {
					t.Error(err)

					return
				}
				w.Header().Set("Content-Type", dnsContentType)
				_, _ = w.Write(packed)
			}))
			defer server.Close()
			host, port, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(t, err)
			portNumber, err := strconv.ParseUint(port, 10, 16)
			require.NoError(t, err)
			cfg := newUpstreamConfig(config.Upstream{Net: config.NetProtocolHttps, Host: host, Port: uint16(portNumber)}, config.Upstreams{Timeout: config.Duration(time.Second)})
			upstream := newUpstreamResolverUnchecked(cfg, &Bootstrap{})
			defer upstream.upstreamClient.Close()
			upstream.upstreamClient.(*httpUpstreamClient).client.Transport = server.Client().Transport
			cache, err := NewCachingResolver(t.Context(), config.Caching{}, config.DNSSEC{})
			require.NoError(t, err)
			cache.Next(upstream)
			response, err := cache.Resolve(t.Context(), &model.Request{Req: new(dns.Msg).SetQuestion("host.example.", dns.TypeA)})
			if tc.valid {
				require.NoError(t, err)
				require.NotNil(t, response)
			} else {
				require.Error(t, err)
				require.Zero(t, cache.EntryCount())
			}
		})
	}
}
