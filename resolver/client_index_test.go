package resolver

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func newTestClientIndex() clientIndex[string] {
	return newClientIndex(map[string]string{
		"laptop": "name", "tablet": "second name", "lap*": "glob lap*", "l*": "glob l*",
		"192.0.2.5": "ip", "192.0.0.0/16": "cidr /16", "192.0.2.0/24": "cidr /24",
		"192.0.2.1/24": "cidr /24 tie", "client.example": "fqdn",
	})
}

func TestClientIndexForEachMatch(t *testing.T) {
	idx := newTestClientIndex()
	var got []string
	idx.forEachMatch([]string{"Laptop"}, net.ParseIP("192.0.2.5"), func(value string) { got = append(got, value) })
	require.Equal(t, []string{"name", "glob l*", "glob lap*", "ip", "cidr /16", "cidr /24", "cidr /24 tie"}, got)
}

func TestClientIndexMostSpecific(t *testing.T) {
	for _, tc := range []struct {
		name, ip, want string
		names          []string
	}{
		{name: "literal name over IP", names: []string{"LAPTOP"}, ip: "192.0.2.5", want: "name"},
		{name: "later literal name over earlier glob", names: []string{"lapdog", "tablet"}, ip: "192.0.2.5", want: "second name"},
		{name: "literal request order", names: []string{"tablet", "laptop"}, ip: "192.0.2.5", want: "second name"},
		{name: "IP over glob", names: []string{"lapdog"}, ip: "192.0.2.5", want: "ip"},
		{name: "glob over CIDR and sorted tie", names: []string{"lapdog"}, ip: "192.0.2.9", want: "glob l*"},
		{name: "longest prefix and sorted tie", ip: "192.0.2.9", want: "cidr /24"},
		{name: "shorter prefix", ip: "192.0.3.9", want: "cidr /16"},
		{name: "FQDN literal", names: []string{"CLIENT.EXAMPLE"}, ip: "198.51.100.1", want: "fqdn"},
		{name: "no match", names: []string{"phone"}, ip: "198.51.100.1"},
		{name: "no client IP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 10 {
				idx := newTestClientIndex()
				got, found := idx.mostSpecific(tc.names, net.ParseIP(tc.ip))
				require.Equal(t, tc.want != "", found)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestClientIndexKeepsAddressesOutOfFQDNRefreshes(t *testing.T) {
	idx := newClientIndex(map[string]string{
		"192.0.2.1": "IPv4", "192.0.2.0/24": "IPv4 CIDR", "2001:db8::1": "IPv6",
		"2001:db8::/64": "IPv6 CIDR", "::ffff:192.0.2.1": "mapped IPv4",
		"host.example": "FQDN", "host*.example": "glob",
	})
	require.Len(t, idx.fqdns, 1)
	require.Equal(t, "host.example", idx.fqdns[0].identifier)
	var got []string
	idx.forEachMatch(nil, net.ParseIP("198.51.100.1"), func(value string) { got = append(got, value) })
	require.Empty(t, got, "FQDNs must not be resolved implicitly")
}
