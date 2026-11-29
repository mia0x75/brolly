package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/mia0x75/denyzer/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
)

func TestStatisticsScaleAlgo(t *testing.T) {
	for _, tc := range []struct {
		name, statistics, want string
		valid                  bool
	}{
		{"default", "", "sqrt", true},
		{"linear", "statistics: {scaleAlgo: linear}\n", "linear", true},
		{"sqrt", "statistics: {scaleAlgo: sqrt}\n", "sqrt", true},
		{"symlog", "statistics: {scaleAlgo: symlog}\n", "symlog", true},
		{"unsupported", "statistics: {scaleAlgo: log}\n", "", false},
		{"empty", "statistics: {scaleAlgo: ''}\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := "upstreams:\n  groups: {default: [192.0.2.53]}\n" + tc.statistics
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			cfg, err := LoadConfigWithLogger(slog.New(slog.DiscardHandler), path, true)
			if !tc.valid {
				require.ErrorContains(t, err, "statistics.scaleAlgo")

				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.Statistics.ScaleAlgo)
		})
	}
}

var _ = Describe("StatisticsConfig", func() {
	var cfg Statistics

	BeforeEach(func() {
		cfg = Statistics{Enable: true}
	})

	Describe("IsEnabled", func() {
		It("is true when enabled", func() {
			Expect(cfg.IsEnabled()).Should(BeTrue())
		})

		It("is false when disabled", func() {
			cfg = Statistics{}
			Expect(cfg.IsEnabled()).Should(BeFalse())
		})
	})

	Describe("LogConfig", func() {
		It("logs the enabled state", func() {
			logger, hook := log.NewMockLogger()

			cfg.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
		})
	})
})
