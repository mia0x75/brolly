package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPortsRejectInvalidListenAddresses(t *testing.T) {
	t.Parallel()
	for _, family := range []string{"dns", "admin", "http", "https", "tls"} {
		for _, address := range []string{"65536", ":65536", ":-1", ":service", "[::1:53", ":"} {
			t.Run(family+"/"+address, func(t *testing.T) {
				t.Parallel()
				ports := Ports{DOHPath: "/dns-query"}
				listeners := map[string]*ListenConfig{
					"dns": &ports.DNS, "admin": &ports.Admin, "http": &ports.HTTP,
					"https": &ports.HTTPS, "tls": &ports.TLS,
				}
				*listeners[family] = ListenConfig{":53", address}
				require.ErrorContains(t, ports.validate(), "ports."+family)
			})
		}
	}
}

func TestPortsAcceptSupportedListenAddresses(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"0", ":53", "65535", "127.0.0.1:0", "[::1]:853", "localhost:5353"} {
		t.Run(address, func(t *testing.T) {
			t.Parallel()
			ports := Ports{DOHPath: "/dns-query", DNS: ListenConfig{address}, TLS: ListenConfig{address}}
			require.NoError(t, ports.validate())
		})
	}
	ports := Ports{DOHPath: "/dns-query"}
	require.NoError(t, ports.validate())
}
