package config

import (
	"fmt"
	"log/slog"
)

// DNSSEC is the configuration for DNSSEC validation
type DNSSEC struct {
	// Enable DNSSEC validation of DNS responses.
	Validate bool `default:"false" yaml:"validate"`
	// Custom trust anchors accept only complete DNSKEY records with the SEP flag set.
	// An empty list uses built-in IANA root trust anchors.
	TrustAnchors []string `yaml:"trustAnchors"`
	// Bound delegated zones below the trust anchor to prevent unbounded chain walks.
	MaxChainDepth uint `default:"10" yaml:"maxChainDepth"`
	// Cap validation caching in hours; proof lifetimes can expire results earlier.
	CacheExpirationHours uint `default:"1"   yaml:"cacheExpirationHours"`
	MaxNSEC3Iterations   uint `default:"150" yaml:"maxNSEC3Iterations"` // RFC 5155 §10.3
	// Share this upstream query budget across both validations of one client query.
	MaxUpstreamQueries uint `default:"30" yaml:"maxUpstreamQueries"`
	// Clock skew tolerance in seconds for signature validation (default: 3600 = 1 hour).
	// Allows validation to succeed even if the system clock is off by this amount.
	ClockSkewToleranceSec uint `default:"3600" yaml:"clockSkewToleranceSec"`
}

// IsEnabled returns true if DNSSEC validation is enabled
func (c *DNSSEC) IsEnabled() bool {
	return c.Validate
}

// LogConfig logs the DNSSEC configuration
func (c *DNSSEC) LogConfig(logger *slog.Logger) {
	logger.Info(fmt.Sprintf("Validation = %t", c.Validate))

	if c.Validate {
		if len(c.TrustAnchors) > 0 {
			logger.Info(fmt.Sprintf("Custom trust anchors = %d", len(c.TrustAnchors)))
		} else {
			logger.Info("Using default root trust anchors")
		}
		logger.Info(fmt.Sprintf("Max chain depth = %d", c.MaxChainDepth))
		logger.Info(fmt.Sprintf("Cache expiration = %d hour(s)", c.CacheExpirationHours))
		logger.Info(fmt.Sprintf("Max NSEC3 iterations = %d", c.MaxNSEC3Iterations))
		logger.Info(fmt.Sprintf("Max upstream queries per client query = %d", c.MaxUpstreamQueries))
		logger.Info(fmt.Sprintf("Clock skew tolerance = %d second(s)", c.ClockSkewToleranceSec))
	}
}
