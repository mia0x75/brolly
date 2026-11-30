package config

import (
	"github.com/mia0x75/brolly/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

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
