package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mia0x75/brolly/util"
	"github.com/stretchr/testify/require"
)

func TestReadBlockingRereadsOnlyBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte("blocking:\n  denylists:\n    ads:\n      - |\n        old.example\n  clientGroupsBlock:\n    default: [ads]\n"), 0o600))
	cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(t, err)
	privacy := util.LogPrivacy.Load()
	t.Cleanup(func() { util.LogPrivacy.Store(privacy) })
	util.LogPrivacy.Store(false)
	require.NoError(t, os.WriteFile(path, []byte("log:\n  privacy: true\nports:\n  dns: invalid-port\nblocking:\n  denylists:\n    ads:\n      - |\n        new.example\n  allowlists:\n    ads:\n      - |\n        allowed.example\n  clientGroupsBlock:\n    default: [ads]\n  blockType: nxDomain\n  blockTTL: 45s\n"), 0o600))
	blocking, err := cfg.ReadBlocking()
	require.NoError(t, err)
	require.Equal(t, "new.example\n", blocking.Denylists["ads"][0].From)
	require.Equal(t, "allowed.example\n", blocking.Allowlists["ads"][0].From)
	require.Equal(t, "nxDomain", blocking.BlockType)
	require.Equal(t, Duration(45*time.Second), blocking.BlockTTL)
	require.Equal(t, uint(4), blocking.Loading.Concurrency)
	require.False(t, util.LogPrivacy.Load())
	require.Equal(t, "old.example\n", cfg.Blocking.Denylists["ads"][0].From)
}

func TestReadBlockingDirectoryAndValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{name: "unknown field", data: "blocking:\n  misspelled: true\n"},
		{name: "undefined group", data: "blocking:\n  clientGroupsBlock:\n    default: [missing]\n"},
		{name: "invalid schedule", data: "blocking:\n  schedules:\n    night:\n      start: wrong\n      end: 06:00\n"},
		{name: "multiple documents", data: "blocking: {}\n---\nblocking: {}\n"},
		{name: "missing section", data: "log:\n  level: info\n"},
		{name: "null section", data: "blocking: null\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))
			cfg := Config{sourcePath: path}
			_, err := cfg.ReadBlocking()
			require.Error(t, err)
		})
	}
	t.Run("directory merge", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.yml"), []byte("blocking:\n  denylists:\n    ads:\n      - |\n        old.example\n  clientGroupsBlock:\n    default: [ads]\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "z.yaml"), []byte("blocking:\n  denylists:\n    ads:\n      - |\n        new.example\n"), 0o600))
		cfg := Config{sourcePath: dir}
		blocking, err := cfg.ReadBlocking()
		require.NoError(t, err)
		require.Equal(t, "new.example\n", blocking.Denylists["ads"][0].From)
		require.Equal(t, []string{"ads"}, blocking.ClientGroupsBlock["default"])
	})
	t.Run("missing file", func(t *testing.T) {
		cfg := Config{sourcePath: filepath.Join(t.TempDir(), "missing.yml")}
		_, err := cfg.ReadBlocking()
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("in-memory defaults", func(t *testing.T) {
		cfg, err := WithDefaults[Config]()
		require.NoError(t, err)
		blocking, err := cfg.ReadBlocking()
		require.NoError(t, err)
		require.Equal(t, Duration(6*time.Hour), blocking.BlockTTL)
	})
	t.Run("explicit empty section", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yml")
		require.NoError(t, os.WriteFile(path, []byte("blocking: {}\n"), 0o600))
		cfg := Config{sourcePath: path}
		blocking, err := cfg.ReadBlocking()
		require.NoError(t, err)
		require.False(t, blocking.IsEnabled())
	})
}

func TestReadBlockingMatchesStartupDecoding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(`blocking:
  denylists: &sources
    numbers: [1.0, yes, 0700]
  allowlists: *sources
  blockType: NxDoMaIn
`), 0o600))
	cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
	require.NoError(t, err)
	blocking, err := cfg.ReadBlocking()
	require.NoError(t, err)
	require.Equal(t, cfg.Blocking, blocking)
}
