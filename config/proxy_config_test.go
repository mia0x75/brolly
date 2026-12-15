package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadConfigAcceptsPerTargetProxyProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	data := `proxies:
  gateway: socks5://127.0.0.1:2080
upstreams:
  groups:
    default:
      - 223.5.5.5
      - upstream: 1.1.1.1
        proxy: gateway
blocking:
  denylists:
    ads:
      - https://example.test/list.txt?key=-proxy=none -proxy=gateway
      - https://example.test/plain?key=-proxy=none
hostsFile:
  sources:
    - https://example.test/hosts -proxy=none
`
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(t, err)
	require.Empty(t, cfg.Upstreams.Groups[UpstreamDefaultCfgName][0].Proxy)
	require.Equal(t, "gateway", cfg.Upstreams.Groups[UpstreamDefaultCfgName][1].Proxy)
	require.Equal(t, "gateway", cfg.Blocking.Denylists["ads"][0].Proxy)
	require.Equal(t, "https://example.test/list.txt?key=-proxy=none", cfg.Blocking.Denylists["ads"][0].From)
	require.Empty(t, cfg.Blocking.Denylists["ads"][1].Proxy)
	require.Empty(t, cfg.HostsFile.Sources[0].Proxy)
}

func TestLoadConfigAcceptsDirectProxySelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	data := `upstreams:
  groups:
    default:
      - upstream: https://dns.example/dns-query
        proxy: none
blocking:
  denylists:
    ads:
      - https://example.com/list3.txt -proxy=none
      - https://example.com/list3.txt
`
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(t, err)
	require.Empty(t, cfg.Upstreams.Groups[UpstreamDefaultCfgName][0].Proxy)
	require.Equal(t, cfg.Blocking.Denylists["ads"][1], cfg.Blocking.Denylists["ads"][0])
	require.Equal(t, "https://example.com/list3.txt", cfg.Blocking.Denylists["ads"][0].From)
}

func TestLoadConfigAcceptsProxySelectionsOnAllUpstreamKinds(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		got  func(*Config) string
	}{
		{
			name: "conditional",
			data: "proxies: {gateway: socks5://127.0.0.1:2080}\nconditional: {mapping: {example.test: [{upstream: 1.1.1.1, proxy: gateway}]}}",
			got:  func(cfg *Config) string { return cfg.Conditional.Mapping.Upstreams["example.test"][0].Proxy },
		},
		{
			name: "bootstrap",
			data: "proxies: {gateway: socks5://127.0.0.1:2080}\nbootstrapDns: [{upstream: 9.9.9.9, proxy: gateway, ips: [9.9.9.9]}]",
			got:  func(cfg *Config) string { return cfg.BootstrapDNS[0].Upstream.Proxy },
		},
		{
			name: "client lookup",
			data: "proxies: {gateway: socks5://127.0.0.1:2080}\nclientLookup: {upstream: {upstream: 192.0.2.1, proxy: gateway}}",
			got:  func(cfg *Config) string { return cfg.ClientLookup.Upstream.Proxy },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))
			cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			require.NoError(t, err)
			require.Equal(t, "gateway", tc.got(cfg))
		})
	}
}

func TestLoadConfigRejectsInvalidProxyReferencesAndProtocols(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{name: "missing host", yaml: "proxies: {gateway: http://:3128}", want: "host"},
		{name: "empty selection", yaml: "hostsFile: {sources: [https://example.test/hosts -proxy=]}", want: "-proxy="},
		{name: "duplicate selection", yaml: "hostsFile: {sources: [https://example.test/hosts -proxy=none -proxy=none]}", want: "-proxy="},
		{name: "reserved name", yaml: "proxies: {none: http://proxy.example}", want: "invalid proxy profile name"},
		{name: "unknown selection", yaml: "blocking: {allowlists: {ads: [https://example.test/list -proxy=missing]}}", want: "unknown proxy profile"},
		{name: "invalid port", yaml: "proxies: {gateway: http://proxy.example:65536}", want: "port"},
		{name: "unknown conditional key", yaml: "conditional: {mapping: {example.test: [{upstream: 192.0.2.2, prxy: missing}]}}", want: "prxy"},
		{name: "local list", yaml: "blocking: {allowlists: {ads: [/list -proxy=none]}}", want: "HTTP(S)"},
		{name: "source object", yaml: "hostsFile: {sources: [{from: https://example.test/hosts, proxy: none}]}", want: "list source"},
		{name: "remote hosts", yaml: "hostsFile: {sources: [https://example.test/hosts -proxy=missing]}", want: "unknown proxy profile"},
		{name: "unknown profile", yaml: "upstreams:\n  groups:\n    default:\n      - upstream: 1.1.1.1\n        proxy: missing", want: "unknown proxy profile"},
		{name: "invalid proxy URL", yaml: "proxies: {gateway: ftp://proxy.example}\nupstreams: {groups: {default: [192.0.2.53]}}", want: "unsupported proxy scheme"},
		{name: "HTTP proxy for UDP DNS", yaml: "proxies: {gateway: http://proxy.example:3128}\nupstreams:\n  groups:\n    default:\n      - upstream: 1.1.1.1\n        proxy: gateway", want: "cannot proxy UDP DNS"},
		{name: "HTTP proxy for DoQ", yaml: "proxies: {gateway: http://proxy.example:3128}\nupstreams:\n  groups:\n    default:\n      - upstream: quic://dns.example\n        proxy: gateway", want: "cannot proxy DoQ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := tc.yaml + "\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			_, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestReadBlockingRejectsUnknownProxy(t *testing.T) {
	cfg := Config{}
	cfg.Blocking.BlockType = "ZEROIP"
	cfg.Blocking.Denylists = map[string][]BytesSource{"ads": {{Type: BytesSourceTypeHttp, From: "https://example.test", Proxy: "missing"}}}
	_, err := cfg.ReadBlocking()
	require.ErrorContains(t, err, "unknown proxy profile")
}

func TestTCPUpstreamAddress(t *testing.T) {
	u, err := ParseUpstream("tcp://dns.example")
	require.NoError(t, err)
	require.Equal(t, NetProtocolTcp, u.Net)
	require.EqualValues(t, 53, u.Port)
}
