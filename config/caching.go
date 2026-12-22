package config

import (
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// Caching configuration for domain caching
type Caching struct {
	// Minimum TTL for cached entries; if the response TTL is smaller, this value is used instead.
	// Never extends negative responses. Responses with DNSSEC signatures (RRSIG records) in the answer or authority
	// section are cached for no longer than the smallest TTL of the records of these two sections.
	MinCachingTime Duration `yaml:"minTime"`
	// Maximum TTL for cached entries. If <0, caching is disabled. If 0, the response TTL is used.
	MaxCachingTime Duration `yaml:"maxTime"`
	// Maximum TTL for negative responses (NXDOMAIN / NODATA). Use -1 to disable negative caching.
	// SOA TTL, SOA MINIMUM, answer TTLs and DNSSEC proof lifetimes may shorten this limit; minTime never extends it.
	// Responses without an SOA retain the configured limit, subject to any answer or DNSSEC proof TTLs.
	CacheTimeNegative Duration `default:"30m" yaml:"cacheTimeNegative"`
	// Maximum number of cache entries (soft limit). 0 means unlimited.
	MaxItemsCount int `default:"4096" yaml:"maxItemsCount"`
	// If true, brolly preloads DNS results for frequently queried names before they expire.
	Prefetching bool `yaml:"prefetching"`
	// Time window used to track query frequency for prefetch eligibility.
	PrefetchExpires Duration `default:"2h" yaml:"prefetchExpires"`
	// Minimum number of queries within prefetchExpires required to trigger prefetching.
	PrefetchThreshold int `default:"5" yaml:"prefetchThreshold"`
	// Maximum number of domains tracked for prefetching (soft limit). 0 means unlimited.
	PrefetchMaxItemsCount int `yaml:"prefetchMaxItemsCount"`
	// Regex list of domains that are never cached.
	Exclude []string `yaml:"exclude"`
}

// IsEnabled implements `config.Configurable`.
func (c *Caching) IsEnabled() bool {
	return c.MaxCachingTime.IsAtLeastZero()
}

func (c *Caching) validate() error {
	for _, setting := range []struct {
		name  string
		value Duration
	}{
		{name: "caching.minTime", value: c.MinCachingTime},
		{name: "caching.maxTime", value: c.MaxCachingTime},
	} {
		if setting.value.IsAboveZero() {
			if err := validateDNSRecordTTL(setting.name, setting.value); err != nil {
				return err
			}
		}
	}

	if _, err := c.CompileExclude(); err != nil {
		return err
	}

	return nil
}

// CompileExclude compiles the slash-delimited cache exclusion patterns.
func (c *Caching) CompileExclude() ([]*regexp.Regexp, error) {
	compiled := make([]*regexp.Regexp, 0, len(c.Exclude))

	for _, entry := range c.Exclude {
		pattern, opened := strings.CutPrefix(entry, "/")
		pattern, closed := strings.CutSuffix(pattern, "/")
		if !opened || !closed {
			return nil, fmt.Errorf("cache exclusion configuration '%s' fail because of missing slashes", entry)
		}

		re, err := regexp.Compile(strings.TrimSpace(pattern))
		if err != nil {
			return nil, fmt.Errorf("cache exclusion configuration '%s' fail because '%w'", entry, err)
		}

		compiled = append(compiled, re)
	}

	return compiled, nil
}

// LogConfig implements `config.Configurable`.
func (c *Caching) LogConfig(logger *slog.Logger) {
	logger.Info(fmt.Sprintf("minTime = %s", c.MinCachingTime))
	logger.Info(fmt.Sprintf("maxTime = %s", c.MaxCachingTime))
	logger.Info(fmt.Sprintf("cacheTimeNegative = %s", c.CacheTimeNegative))
	logger.Info("exclude:")
	for _, val := range c.Exclude {
		logger.Info(fmt.Sprintf("- %v", val))
	}

	if c.Prefetching {
		logger.Info("prefetching:")
		logger.Info(fmt.Sprintf("  expires   = %s", c.PrefetchExpires))
		logger.Info(fmt.Sprintf("  threshold = %d", c.PrefetchThreshold))
		logger.Info(fmt.Sprintf("  maxItems  = %d", c.PrefetchMaxItemsCount))
	} else {
		logger.Debug("prefetching: disabled")
	}
}

// EnablePrefetch enables prefetching, forcing caching on with a one day max TTL
// if caching was disabled.
func (c *Caching) EnablePrefetch() {
	const day = Duration(24 * time.Hour)

	if !c.IsEnabled() {
		// make sure resolver gets enabled
		c.MaxCachingTime = day
	}

	c.Prefetching = true
	c.PrefetchThreshold = 0
}
