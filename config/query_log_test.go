package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/creasty/defaults"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestQueryLogHistoryMonths(t *testing.T) {
	for _, months := range []int{-1, 0, 1, 12, 13} {
		t.Run(strconv.Itoa(months), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := fmt.Sprintf("queryLog:\n  retention:\n    historyMonths: %d\n", months)
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

			cfg, err := LoadConfig(path, true)
			if months < 0 || months > 12 {
				require.ErrorContains(t, err, "queryLog.retention.historyMonths")

				return
			}
			require.NoError(t, err)
			require.Equal(t, max(1, months), cfg.QueryLog.Retention.EffectiveHistoryMonths())
		})
	}
}

func TestQueryLogCreationAttempts(t *testing.T) {
	for _, tt := range []struct {
		name     string
		attempts int
		wantErr  bool
	}{
		{name: "negative", attempts: -1, wantErr: true},
		{name: "unlimited", attempts: 0},
		{name: "bounded", attempts: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			data := fmt.Sprintf("queryLog:\n  creationAttempts: %d\n", tt.attempts)
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

			cfg, err := LoadConfig(path, true)
			if tt.wantErr {
				require.ErrorContains(t, err, "queryLog.creationAttempts")

				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.attempts, cfg.QueryLog.CreationAttempts)
		})
	}
}

var _ = Describe("QueryLogConfig", func() {
	var cfg QueryLog

	suiteBeforeEach()

	BeforeEach(func() {
		cfg = QueryLog{
			Target:           "/dev/null",
			Type:             QueryLogTypeSqlite,
			CreationAttempts: 1,
			CreationCooldown: Duration(time.Millisecond),
		}
	})

	Describe("IsEnabled", func() {
		It("should be true by default", func() {
			cfg := QueryLog{}
			Expect(defaults.Set(&cfg)).Should(Succeed())

			Expect(cfg.IsEnabled()).Should(BeTrue())
		})

		When("enabled", func() {
			It("should be true", func() {
				Expect(cfg.IsEnabled()).Should(BeTrue())
			})
		})

		When("disabled", func() {
			It("should be false", func() {
				cfg := QueryLog{
					Type: QueryLogTypeNone,
				}

				Expect(cfg.IsEnabled()).Should(BeFalse())
			})
		})
	})

	Describe("LogConfig", func() {
		It("should log configuration", func() {
			cfg.LogConfig(logger)

			Expect(hook.Records()).ShouldNot(BeEmpty())
			Expect(hook.Messages()).Should(ContainElement(ContainSubstring("retention:")))
			Expect(hook.Messages()).Should(ContainElement(ContainSubstring("sudn:")))
		})

		It("should log the ignored domains", func() {
			cfg.Ignore.Domains = []string{"example.com", "*.lan", "/\\.arpa$/"}

			cfg.LogConfig(logger)

			Expect(hook.Messages()).Should(ContainElement(ContainSubstring("domains (3):")))
		})
	})

	Describe("ignore.domains parsing", func() {
		It("parses the domains list", func() {
			yamlStr := "type: console\nignore:\n  domains:\n    - example.com\n    - \"*.lan\"\n"

			var qlCfg QueryLog
			Expect(yaml.UnmarshalStrict([]byte(yamlStr), &qlCfg)).Should(Succeed())
			Expect(qlCfg.Ignore.Domains).Should(Equal([]string{"example.com", "*.lan"}))
		})
	})

	Describe("secret target handling", func() {
		It("loads the target from a file", func() {
			dir := GinkgoT().TempDir()
			path := filepath.Join(dir, "dbpath")
			Expect(os.WriteFile(path, []byte("/var/lib/brolly/querylog.db\n"), 0o600)).Should(Succeed())

			yamlStr := "type: sqlite\ntarget: file:" + path + "\n"

			var qlCfg QueryLog
			Expect(yaml.UnmarshalStrict([]byte(yamlStr), &qlCfg)).Should(Succeed())
			Expect(qlCfg.Target.Reveal()).Should(Equal("/var/lib/brolly/querylog.db"))
		})
	})

	Describe("QueryLogType enum", func() {
		It("parses the sqlite type", func() {
			t, err := ParseQueryLogType("sqlite")
			Expect(err).Should(Succeed())
			Expect(t).Should(Equal(QueryLogTypeSqlite))
		})

		It("defaults to sqlite when the type is omitted", func() {
			var cfg QueryLog
			Expect(cfg.Type).Should(Equal(QueryLogTypeSqlite))

			Expect(defaults.Set(&cfg)).Should(Succeed())
			Expect(cfg.Type).Should(Equal(QueryLogTypeSqlite))
		})
	})

	Describe("SetDefaults", func() {
		It("should log configuration", func() {
			cfg := QueryLog{}
			Expect(cfg.Fields).Should(BeEmpty())

			Expect(defaults.Set(&cfg)).Should(Succeed())

			Expect(cfg.Fields).ShouldNot(BeEmpty())
		})
	})
})
