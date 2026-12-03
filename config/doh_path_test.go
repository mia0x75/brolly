package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDoHPathRejectsRoutePatterns(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/dns-query/{", "/dns-query/}", "/dns-query/{name}", "/dns-query/*"} {
		t.Run(path, func(t *testing.T) {
			cfg := Ports{DOHPath: path}
			require.Error(t, cfg.validate())
		})
	}
	for _, path := range []string{"/", "/dns-query", "/custom/dns-query/"} {
		t.Run(path, func(t *testing.T) {
			cfg := Ports{DOHPath: path}
			require.NoError(t, cfg.validate())
		})
	}
}

func TestLoadConfigRejectsDoHRoutePatterns(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/dns-query/{", "/dns-query/}", "/dns-query/{name}", "/dns-query/*"} {
		t.Run(path, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "config.yml")
			require.NoError(t, os.WriteFile(file, []byte("ports:\n  dohPath: "+strconv.Quote(path)+"\n"), 0o600))
			_, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), file, true)
			require.ErrorContains(t, err, "dohPath")
		})
	}
}
