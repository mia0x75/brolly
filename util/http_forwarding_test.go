package util

import (
	"net"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTTPClientIPTrustedChains(t *testing.T) {
	_, v4, err := net.ParseCIDR("192.0.2.0/24")
	require.NoError(t, err)
	_, v6, err := net.ParseCIDR("fe80::/64")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, peer     string
		forwarded, xff []string
		want           string
	}{
		{"direct", "203.0.113.10:1234", nil, []string{"198.51.100.1"}, "203.0.113.10"},
		{"trusted", "192.0.2.10:1234", nil, []string{"198.51.100.1"}, "198.51.100.1"},
		{"scoped peer", "[fe80::1%eth0]:1234", nil, []string{"198.51.100.1"}, "198.51.100.1"},
		{"invalid peer", "invalid", nil, []string{"198.51.100.1"}, ""},
		{"repeated XFF", "192.0.2.10:1234", nil, []string{"203.0.113.1, 198.51.100.1", "192.0.2.20"}, "198.51.100.1"},
		{"repeated Forwarded", "192.0.2.10:1234", []string{"for=203.0.113.1, for=198.51.100.1", "for=192.0.2.20"}, nil, "198.51.100.1"},
		{"both equal mapped", "192.0.2.10:1234", []string{`for="[::ffff:198.51.100.1]:443", for=192.0.2.20`}, []string{"198.51.100.1", "192.0.2.20"}, "198.51.100.1"},
		{"both conflicting tail", "192.0.2.10:1234", []string{"for=198.51.100.1, for=192.0.2.20"}, []string{"198.51.100.1, 192.0.2.21"}, "192.0.2.10"},
		{"empty repeated", "192.0.2.10:1234", nil, []string{"198.51.100.1", ""}, "192.0.2.10"},
		{"invalid member", "192.0.2.10:1234", nil, []string{"unknown, 198.51.100.1"}, "192.0.2.10"},
		{"invalid port", "192.0.2.10:1234", []string{`for="198.51.100.1:invalid"`}, nil, "192.0.2.10"},
		{"empty field", "192.0.2.10:1234", []string{""}, []string{"198.51.100.1"}, "192.0.2.10"},
		{"duplicate for", "192.0.2.10:1234", []string{"for=198.51.100.1;For=198.51.100.2"}, nil, "192.0.2.10"},
		{"missing for", "192.0.2.10:1234", []string{"proto=https"}, nil, "192.0.2.10"},
		{"quoted delimiter", "192.0.2.10:1234", []string{`for=198.51.100.1;host="example;by=proxy"`}, nil, "192.0.2.10"},
		{"escape", "192.0.2.10:1234", []string{`for="198.51.100.1\""`}, nil, "192.0.2.10"},
		{"quoted IPv6", "192.0.2.10:1234", []string{`for="[2001:db8::1]:443";proto=https`}, nil, "2001:db8::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), "GET", "/", nil)
			r.RemoteAddr = tc.peer
			for _, s := range tc.forwarded {
				r.Header.Add("Forwarded", s)
			}
			for _, s := range tc.xff {
				r.Header.Add("X-Forwarded-For", s)
			}
			require.Equal(t, net.ParseIP(tc.want), HTTPClientIP(r, v4, v6))
			require.Equal(t, tc.peer, r.RemoteAddr)
		})
	}
}
