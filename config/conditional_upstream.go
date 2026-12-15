package config

import (
	"fmt"
	"log/slog"
	"strings"
)

// ConditionalUpstream conditional upstream configuration
type ConditionalUpstream struct {
	RewriterConfig `yaml:",inline"`

	// Domain-to-upstream mappings; queries for each domain are forwarded to its configured resolver(s).
	Mapping ConditionalUpstreamMapping `yaml:"mapping"`
}

// ConditionalUpstreamMapping mapping for conditional configuration
type ConditionalUpstreamMapping struct {
	Upstreams map[string][]Upstream
}

// IsEnabled implements `config.Configurable`.
func (c *ConditionalUpstream) IsEnabled() bool {
	return len(c.Mapping.Upstreams) != 0
}

// LogConfig implements `config.Configurable`.
func (c *ConditionalUpstream) LogConfig(logger *slog.Logger) {
	for key, val := range c.Mapping.Upstreams {
		logger.Info(fmt.Sprintf("%s = %v", key, val))
	}
}

// UnmarshalYAML implements `yaml.Unmarshaler`.
func (c *ConditionalUpstreamMapping) UnmarshalYAML(unmarshal func(any) error) error {
	var input map[string]conditionalTargets
	if err := unmarshal(&input); err != nil {
		return err
	}
	c.Upstreams = make(map[string][]Upstream, len(input))
	for key, targets := range input {
		if len(targets) == 0 {
			return fmt.Errorf("conditional mapping %q needs at least one upstream", key)
		}
		c.Upstreams[key] = targets
	}

	return nil
}

type conditionalTargets []Upstream

func (targets *conditionalTargets) UnmarshalYAML(unmarshal func(any) error) error {
	var value string
	if err := unmarshal(&value); err != nil {
		return unmarshal((*[]Upstream)(targets))
	}
	for part := range strings.SplitSeq(value, ",") {
		var upstream Upstream
		if err := upstream.UnmarshalText([]byte(strings.TrimSpace(part))); err != nil {
			return err
		}
		*targets = append(*targets, upstream)
	}

	return nil
}
