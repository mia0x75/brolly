package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLoadConfigRejectsEmptyClientIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		name, key string
	}{
		{name: "empty", key: ""},
		{name: "whitespace", key: " \t "},
		{name: "leading comma", key: ",192.0.2.1"},
		{name: "trailing comma", key: "192.0.2.1,"},
		{name: "consecutive commas", key: "192.0.2.1,,192.0.2.2"},
		{name: "whitespace segment", key: "192.0.2.1, \t ,192.0.2.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := fmt.Sprintf("upstreams:\n  groups: {default: [192.0.2.53]}\nblocking:\n  denylists: {restricted: [/unused/list]}\n  clientGroupsBlock:\n    %q: [restricted]\n", tc.key)
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			_, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			require.ErrorContains(t, err, "empty client identifier")
		})
	}
}

func TestLoadConfigRejectsInvalidBlocking(t *testing.T) {
	for _, tc := range []struct {
		name, blocking, want string
	}{
		{"unknown schedule", "  denylists: {ads: [/unused/list]}\n  clientGroupsBlock: {default: [ads]}\n  listSchedules: {ads: [missing]}\n", "undefined schedule"},
		{"unknown group", "  denylists: {ads: [/unused/list]}\n  clientGroupsBlock: {default: [missing]}\n", "undefined allowlist or denylist"},
		{"unknown block type", "  blockType: wrong\n", "unknown blockType"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(path, []byte("upstreams:\n  groups: {default: [192.0.2.53]}\nblocking:\n"+tc.blocking), 0o600))
			_, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestUpstreamsRequireDefaultGroup(t *testing.T) {
	for _, tc := range []struct {
		name, content string
	}{
		{"absent", ""},
		{"empty groups", "upstreams: {groups: {}}\n"},
		{"missing default", "upstreams: {groups: {laptop: [192.0.2.53]}}\n"},
		{"empty default", "upstreams: {groups: {default: []}}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			require.NoError(t, err)
			require.ErrorContains(t, cfg.Upstreams.ValidateDefaultGroup(), "upstreams.groups.default")
		})
	}
}

func TestLoadConfigAcceptsBlockTypes(t *testing.T) {
	for _, blockType := range []string{"zeroIP", "NXDOMAIN", "Refused", "192.0.2.1", "192.0.2.1, 2001:db8::1"} {
		t.Run(blockType, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := fmt.Sprintf("upstreams: {groups: {default: [192.0.2.53]}}\nblocking: {blockType: %q}\n", blockType)
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			_, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			require.NoError(t, err)
		})
	}
}

func TestLoadConfigValidatesDNSRecordTTLs(t *testing.T) {
	fields := []struct {
		name       string
		section    string
		allowBelow bool
	}{
		{name: "blocking.blockTTL", section: "blocking:\n  blockTTL: %s\n"},
		{name: "customDNS.customTTL", section: "customDNS:\n  customTTL: %s\n"},
		{name: "hostsFile.hostsTTL", section: "hostsFile:\n  hostsTTL: %s\n"},
		{name: "caching.minTime", section: "caching:\n  minTime: %s\n", allowBelow: true},
		{name: "caching.maxTime", section: "caching:\n  maxTime: %s\n", allowBelow: true},
	}
	values := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "zero", value: "0s", valid: true},
		{name: "maximum DNS TTL", value: "4294967295s", valid: true},
		{name: "overflow", value: "4294967296s"},
		{name: "negative", value: "-1s"},
	}

	for _, field := range fields {
		for _, value := range values {
			if value.name == "negative" && field.allowBelow {
				value.valid = true
			}
			t.Run(field.name+"/"+value.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yml")
				content := "upstreams: {groups: {default: [192.0.2.53]}}\n" + fmt.Sprintf(field.section, value.value)
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
				_, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
				if value.valid {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, field.name)
				}
			})
		}
	}
}

func TestLoadConfigYAMLDocuments(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		valid        bool
	}{
		{"single document", "\n# trailing comment\n", true},
		{"second document", "\n---\nports: {dns: 5354}\n", false},
		{"empty second document", "\n---\n", false},
		{"malformed second document", "\n---\n[\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(path, []byte("upstreams:\n  groups: {default: [192.0.2.53]}\n"+tc.suffix), 0o600))
			cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			if tc.valid {
				require.NoError(t, err)
				_, err = cfg.ReadAuth()
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "single YAML document")
			}
		})
	}
	t.Run("directory still merges multiple documents", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yml"), []byte("upstreams:\n  groups: {default: [192.0.2.53]}\n---\nports: {dns: 5354}\n"), 0o600))
		cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), dir, true)
		require.NoError(t, err)
		_, err = cfg.ReadAuth()
		require.NoError(t, err)
	})
}

func TestLoadConfigValidatesSchedulesWithoutClientGroups(t *testing.T) {
	for _, tc := range []struct {
		name, start string
		valid       bool
	}{
		{name: "invalid time", start: "25:99"},
		{name: "valid time", start: "09:00", valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := fmt.Sprintf("upstreams:\n  groups: {default: [192.0.2.53]}\nblocking:\n  schedules:\n    work:\n      start: %q\n      end: '17:00'\n      weekdays: [mon]\n", tc.start)
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			if !tc.valid {
				require.ErrorContains(t, err, "schedule 'work'")

				return
			}
			require.NoError(t, err)
			require.False(t, cfg.Blocking.IsEnabled())
			schedule := cfg.Blocking.Schedules["work"]
			require.True(t, schedule.IsActive(time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)))
		})
	}
}
