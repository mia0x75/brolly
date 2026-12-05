package config

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTrustedProxiesConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		count      int
		invalid    bool
	}{
		{"absent", "", 0, false},
		{"empty", "trustedProxies: []", 0, false},
		{"mixed", "trustedProxies: [192.0.2.10, '2001:db8::1', 198.51.100.0/24]", 3, false},
		{"invalid", "trustedProxies: [proxy.example]", 0, true},
		{"empty member", "trustedProxies: ['']", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadCustomDNSClientConfig(t, tc.yaml)
			if tc.invalid {
				require.ErrorContains(t, err, "trustedProxies")

				return
			}
			require.NoError(t, err)
			require.Len(t, cfg.ParsedTrustedProxies(), tc.count)
			cfg.TrustedProxies = nil
			require.NoError(t, cfg.validate(slog.New(slog.DiscardHandler)))
			require.Empty(t, cfg.ParsedTrustedProxies())
		})
	}
	require.Empty(t, (&Config{TrustedProxies: []string{"192.0.2.10"}}).ParsedTrustedProxies())
}
