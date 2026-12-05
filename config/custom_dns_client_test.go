package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mia0x75/brolly/log"
	"github.com/stretchr/testify/require"
)

func loadCustomDNSClientConfig(t *testing.T, content string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	logger, _ := log.NewMockLogger()

	return LoadConfigWithLogger(logger, path, true)
}

func TestCustomDNSClientMappingLoads(t *testing.T) {
	cfg, err := loadCustomDNSClientConfig(t, `customDNS:
  clientMapping:
    'Laptop*, 192.0.2.1':
      service.example: 198.51.100.10,2001:db8::10
`)
	require.NoError(t, err)
	require.True(t, cfg.CustomDNS.IsEnabled(), "client-only mappings must enable custom DNS")
	require.Len(t, cfg.CustomDNS.ClientMapping["Laptop*, 192.0.2.1"]["service.example"], 2)
}

func TestCustomDNSClientMappingRejectsInvalidIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		name, key, want string
	}{
		{name: "CIDR", key: "192.0.2.0/33", want: "invalid CIDR"},
		{name: "IPv4", key: "192.0.2.300", want: "invalid IP address"},
		{name: "IPv6", key: "2001:db8::g", want: "invalid IP address"},
		{name: "glob", key: "laptop[", want: "invalid client name pattern"},
		{name: "empty key", key: "", want: "empty client identifier"},
		{name: "empty part", key: "laptop, ", want: "empty client identifier"},
		{name: "default", key: " Default ", want: "use customDNS.mapping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadCustomDNSClientConfig(t, "customDNS:\n  clientMapping:\n    '"+tc.key+"':\n      service.example: 198.51.100.10\n")
			require.ErrorContains(t, err, "customDNS.clientMapping")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestCustomDNSClientMappingRejectsNormalizedDuplicates(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, want string
	}{
		{name: "name", first: "Laptop, 192.0.2.1", second: " laptop ", want: "laptop"},
		{name: "glob", first: " Laptop* ", second: "laptop*", want: "laptop*"},
		{name: "IPv6", first: "2001:DB8:0::1", second: "2001:db8::1", want: "2001:db8::1"},
		{name: "mapped IPv4", first: "::ffff:192.0.2.1", second: "192.0.2.1", want: "192.0.2.1"},
		{name: "CIDR", first: "192.0.2.5/24", second: "192.0.2.0/24", want: "192.0.2.0/24"},
		{name: "IPv6 CIDR", first: "2001:DB8::abcd/64", second: "2001:db8::/64", want: "2001:db8::/64"},
		{name: "within key", first: "Laptop, laptop", second: "phone", want: "laptop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := "customDNS:\n  clientMapping:\n    '" + tc.first + "': {}\n    '" + tc.second + "': {}\n"
			_, err := loadCustomDNSClientConfig(t, content)
			require.ErrorContains(t, err, "customDNS.clientMapping")
			require.ErrorContains(t, err, "client '"+tc.want+"' is listed under both")
		})
	}
}

func TestParseClientIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		name, key, wantErr string
		want               []string
	}{
		{name: "canonical forms", key: " Laptop* ,192.0.2.10/24,2001:DB8::1,::ffff:192.0.2.1", want: []string{"laptop*", "192.0.2.0/24", "2001:db8::1", "192.0.2.1"}},
		{name: "numeric client ID", key: "42", want: []string{"42"}},
		{name: "valid parts and first error", key: "laptop,192.0.2.0/33,phone,2001:db8::g", want: []string{"laptop", "phone"}, wantErr: "invalid CIDR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseClientIdentifiers(tc.key)
			require.Equal(t, tc.want, got)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestCustomDNSClientMappingLogConfig(t *testing.T) {
	cfg, err := loadCustomDNSClientConfig(t, "customDNS:\n  clientMapping:\n    laptop:\n      service.example: 198.51.100.10\n")
	require.NoError(t, err)
	logger, hook := log.NewMockLogger()
	cfg.CustomDNS.LogConfig(logger)
	messages := strings.Join(hook.Messages(), "\n")
	require.Contains(t, messages, "clientMapping:\n  laptop:\n    service.example = ")
}
