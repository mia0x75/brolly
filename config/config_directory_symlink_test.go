package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadConfigDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	for _, valid := range []bool{true, false} {
		name := "valid policy"
		if !valid {
			name = "unknown field"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			directory := filepath.Join(root, "real")
			require.NoError(t, os.Mkdir(directory, 0o700))
			data := "upstreams:\n  groups:\n    default: [192.0.2.53]\nblocking:\n  denylists:\n    restricted:\n      - |\n        blocked.example\n  clientGroupsBlock:\n    default: [restricted]\n"
			if !valid {
				data += "unknown_setting: true\n"
			}
			file := filepath.Join(directory, "policy.yaml")
			require.NoError(t, os.WriteFile(file, []byte(data), 0o600))
			linkedDirectory := filepath.Join(root, "current")
			linkedFile := filepath.Join(root, "policy.yaml")
			require.NoError(t, os.Symlink(directory, linkedDirectory))
			require.NoError(t, os.Symlink(file, linkedFile))
			logger := slog.New(slog.DiscardHandler)
			for _, path := range []string{directory, linkedDirectory, file, linkedFile} {
				cfg, err := LoadConfigWithLogger(logger, path, true)
				if !valid {
					require.ErrorContains(t, err, "unknown_setting", path)

					continue
				}
				require.NoError(t, err)
				require.True(t, cfg.Blocking.IsEnabled(), path)
				require.Equal(t, []string{"restricted"}, cfg.Blocking.ClientGroupsBlock["default"])
				require.Equal(t, path, cfg.sourcePath)
			}
		})
	}
}

func TestSetAuthDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	root := t.TempDir()
	directory := filepath.Join(root, "real")
	require.NoError(t, os.Mkdir(directory, 0o700))
	first := filepath.Join(directory, "a.yml")
	firstData := []byte("auth: {trustedIPs: [192.0.2.0/24]}\n")
	require.NoError(t, os.WriteFile(first, firstData, 0o600))
	last := filepath.Join(directory, "z.yml")
	require.NoError(t, os.WriteFile(last, []byte("log: {level: info}\n"), 0o600))
	link := filepath.Join(root, "current")
	require.NoError(t, os.Symlink(directory, link))
	require.NoError(t, SetAuth(link, testAuth()))
	updated, err := os.ReadFile(last)
	require.NoError(t, err)
	require.Contains(t, string(updated), "passwordHash:")
	cfg := Config{sourcePath: link}
	credentials, err := cfg.ReadAuth()
	require.NoError(t, err)
	want := testAuth()
	want.TrustedIPs = []string{"192.0.2.0/24"}
	require.Equal(t, want, credentials)
	untouched, err := os.ReadFile(first)
	require.NoError(t, err)
	require.Equal(t, firstData, untouched)
	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	_, err = os.Stat(filepath.Join(directory, "auth.yml"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
