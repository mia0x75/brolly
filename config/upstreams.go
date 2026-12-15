package config

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/mia0x75/brolly/log"
)

const UpstreamDefaultCfgName = "default"

// QUICConfig holds QUIC-specific upstream settings.
type QUICConfig struct {
	// Maximum idle duration before the QUIC connection is closed.
	MaxIdleTimeout Duration `default:"30s" yaml:"maxIdleTimeout"`
	// Interval at which keep-alive packets are sent to maintain the QUIC connection.
	KeepAlivePeriod Duration `default:"15s" yaml:"keepAlivePeriod"`
}

// Upstreams upstream servers configuration
type Upstreams struct {
	// Initialization strategy controlling when upstream resolvers are tested on startup.
	Init Init `yaml:"init"`
	// Timeout for upstream DNS connections; a value <= 0 is reset to the default.
	Timeout Duration `default:"2s" yaml:"timeout"`
	// Named groups of upstream DNS resolvers; the "default" group is required.
	Groups UpstreamGroups `yaml:"groups"`
	// Strategy for selecting which upstream(s) to use per query (parallel_best, random, strict).
	Strategy UpstreamStrategy `default:"parallel_best" yaml:"strategy"`
	// HTTP User-Agent header sent when connecting to DoH upstream servers.
	UserAgent string `yaml:"userAgent"`
	// QUIC-specific connection settings used when DoQ upstreams are configured.
	QUIC QUICConfig `yaml:"quic"`
	// ProxyProfiles is populated from the root proxies map after YAML decoding.
	ProxyProfiles map[string]Secret `yaml:"-"`
}

type UpstreamGroups map[string][]Upstream

func (c *Upstreams) hasQuicUpstream() bool {
	for _, upstreams := range c.Groups {
		for _, u := range upstreams {
			if u.Net == NetProtocolQuic {
				return true
			}
		}
	}

	return false
}

func (c *Upstreams) validate(logger *slog.Logger) {
	defaults := mustDefault[Upstreams]()

	if !c.Timeout.IsAboveZero() {
		logger.Warn(fmt.Sprintf("upstreams.timeout <= 0, setting to %s", defaults.Timeout))
		c.Timeout = defaults.Timeout
	}

	if c.hasQuicUpstream() {
		if !c.QUIC.MaxIdleTimeout.IsAboveZero() {
			logger.Warn(fmt.Sprintf("upstreams.quic.maxIdleTimeout <= 0, setting to %s", defaults.QUIC.MaxIdleTimeout))
			c.QUIC.MaxIdleTimeout = defaults.QUIC.MaxIdleTimeout
		}

		if !c.QUIC.KeepAlivePeriod.IsAboveZero() {
			logger.Warn(fmt.Sprintf("upstreams.quic.keepAlivePeriod <= 0, setting to %s", defaults.QUIC.KeepAlivePeriod))
			c.QUIC.KeepAlivePeriod = defaults.QUIC.KeepAlivePeriod
		}

		if c.QUIC.KeepAlivePeriod.ToDuration() >= c.QUIC.MaxIdleTimeout.ToDuration() {
			logger.Warn("upstreams.quic.keepAlivePeriod >= maxIdleTimeout, keep-alive won't prevent idle timeout")
		}
	}
}

// ValidateDefaultGroup checks the fallback required by the DNS resolver chain.
func (c *Upstreams) ValidateDefaultGroup() error {
	if len(c.Groups[UpstreamDefaultCfgName]) == 0 {
		return errors.New("no external DNS resolvers configured as default upstream resolvers; " +
			"upstreams.groups.default must contain at least one upstream resolver")
	}

	return nil
}

// IsEnabled implements `config.Configurable`.
func (c *Upstreams) IsEnabled() bool {
	return len(c.Groups) != 0
}

// LogConfig implements `config.Configurable`.
func (c *Upstreams) LogConfig(logger *slog.Logger) {
	logger.Info("init:")
	log.WithIndent(logger, "  ", c.Init.LogConfig)

	logger.Info(fmt.Sprint("timeout: ", c.Timeout))
	logger.Info(fmt.Sprint("strategy: ", c.Strategy))
	logger.Info("groups:")

	for name, upstreams := range c.Groups {
		logger.Info(fmt.Sprintf("  %s:", name))

		for _, upstream := range upstreams {
			logger.Info(fmt.Sprintf("    - %s", upstream))
		}
	}

	if c.hasQuicUpstream() {
		logger.Info("quic:")
		logger.Info(fmt.Sprint("  maxIdleTimeout: ", c.QUIC.MaxIdleTimeout))
		logger.Info(fmt.Sprint("  keepAlivePeriod: ", c.QUIC.KeepAlivePeriod))
	}
}

// UpstreamGroup represents the config for one group (upstream branch)
type UpstreamGroup struct {
	Upstreams

	Name string // group name
}

// NewUpstreamGroup creates an UpstreamGroup with the given name and upstreams.
//
// The upstreams from `cfg.Groups` are ignored.
func NewUpstreamGroup(name string, cfg Upstreams, upstreams []Upstream) UpstreamGroup {
	group := UpstreamGroup{
		Name:      name,
		Upstreams: cfg,
	}

	group.Groups = UpstreamGroups{name: upstreams}

	return group
}

func (c *UpstreamGroup) GroupUpstreams() []Upstream {
	return c.Groups[c.Name]
}

// IsEnabled implements `config.Configurable`.
func (c *UpstreamGroup) IsEnabled() bool {
	return len(c.GroupUpstreams()) != 0
}

// LogConfig implements `config.Configurable`.
func (c *UpstreamGroup) LogConfig(logger *slog.Logger) {
	logger.Info(fmt.Sprint("group: ", c.Name))
	logger.Info("upstreams:")

	for _, upstream := range c.GroupUpstreams() {
		logger.Info(fmt.Sprintf("  - %s", upstream))
	}
}
