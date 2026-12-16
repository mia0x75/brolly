package config

import (
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"

	. "github.com/mia0x75/brolly/config/migration"
	"github.com/mia0x75/brolly/log"
)

// Blocking configuration for query blocking
type Blocking struct {
	// Named groups of block-list sources (URLs, file paths, or inline content).
	Denylists map[string][]BytesSource `yaml:"denylists"`
	// Named groups of allow-list sources; entries here take precedence over denylists in the same group.
	Allowlists map[string][]BytesSource `yaml:"allowlists"`
	// Named time-based schedules that can gate when list groups are active.
	Schedules map[string]Schedule `yaml:"schedules"`
	// Maps each list group name to the schedule(s) that control when it is active.
	ListSchedules map[string][]string `yaml:"listSchedules"`
	// Maps client identifiers (name, IP, CIDR) to the list groups that apply to them.
	ClientGroupsBlock map[string][]string `yaml:"clientGroupsBlock"`
	// Response for blocked queries: zeroIP (0.0.0.0/:: for A/AAAA, NXDOMAIN for other types),
	// nxDomain, refused (REFUSED for every query type), or custom IPs.
	BlockType string `default:"ZEROIP" yaml:"blockType"`
	// TTL of blocked responses; how long clients cache the block before querying the domain again.
	BlockTTL Duration `default:"6h" yaml:"blockTTL"`
	// Controls how block/allow lists are loaded and periodically refreshed.
	Loading SourceLoading `yaml:"loading"`

	// Deprecated options
	Deprecated struct {
		BlackLists            *map[string][]BytesSource `yaml:"blackLists"`
		WhiteLists            *map[string][]BytesSource `yaml:"whiteLists"`
		DownloadTimeout       *Duration                 `yaml:"downloadTimeout"`
		DownloadAttempts      *uint                     `yaml:"downloadAttempts"`
		DownloadCooldown      *Duration                 `yaml:"downloadCooldown"`
		RefreshPeriod         *Duration                 `yaml:"refreshPeriod"`
		FailStartOnListError  *bool                     `yaml:"failStartOnListError"`
		ProcessingConcurrency *uint                     `yaml:"processingConcurrency"`
		StartStrategy         *InitStrategy             `yaml:"startStrategy"`
		MaxErrorsPerFile      *int                      `yaml:"maxErrorsPerFile"`
	} `yaml:",inline"`
}

func (c *Blocking) migrate(logger *slog.Logger) bool {
	return Migrate(logger, "blocking", c.Deprecated, map[string]Migrator{
		"blackLists":       Move(To("denylists", c)),
		"whiteLists":       Move(To("allowlists", c)),
		"downloadTimeout":  Move(To("loading.downloads.timeout", &c.Loading.Downloads)),
		"downloadAttempts": Move(To("loading.downloads.attempts", &c.Loading.Downloads)),
		"downloadCooldown": Move(To("loading.downloads.cooldown", &c.Loading.Downloads)),
		"refreshPeriod":    Move(To("loading.refreshPeriod", &c.Loading)),
		"failStartOnListError": Apply(To("loading.strategy", &c.Loading.Init), func(oldValue bool) {
			if oldValue {
				c.Loading.Strategy = InitStrategyFailOnError
			}
		}),
		"processingConcurrency": Move(To("loading.concurrency", &c.Loading)),
		"startStrategy":         Move(To("loading.strategy", &c.Loading.Init)),
		"maxErrorsPerFile":      Move(To("loading.maxErrorsPerSource", &c.Loading)),
	})
}

// IsEnabled implements `config.Configurable`.
func (c *Blocking) IsEnabled() bool {
	return len(c.ClientGroupsBlock) != 0
}

// LogConfig implements `config.Configurable`.
func (c *Blocking) LogConfig(logger *slog.Logger) {
	logger.Info("clientGroupsBlock:")

	for key, val := range c.ClientGroupsBlock {
		logger.Info(fmt.Sprintf("  %s = %v", key, val))
	}

	if len(c.Schedules) > 0 {
		logger.Info("schedules:")

		for name, sched := range c.Schedules {
			if sched.Start == "" && sched.End == "" {
				logger.Info(fmt.Sprintf("  %s: all day (weekdays: %v)", name, sched.Weekdays))
			} else {
				logger.Info(fmt.Sprintf("  %s: %s - %s (weekdays: %v)", name, sched.Start, sched.End, sched.Weekdays))
			}
		}
	}

	if len(c.ListSchedules) > 0 {
		logger.Info("listSchedules:")

		for list, scheds := range c.ListSchedules {
			logger.Info(fmt.Sprintf("  %s = %v", list, scheds))
		}
	}

	logger.Info("blockType = " + c.BlockType)
	logger.Info(fmt.Sprintf("blockTTL = %s", c.BlockTTL))

	logger.Info("loading:")
	log.WithIndent(logger, "  ", c.Loading.LogConfig)

	logger.Info("denylists:")
	log.WithIndent(logger, "  ", func(logger *slog.Logger) {
		c.logListGroups(logger, c.Denylists)
	})

	logger.Info("allowlists:")
	log.WithIndent(logger, "  ", func(logger *slog.Logger) {
		c.logListGroups(logger, c.Allowlists)
	})
}

func (c *Blocking) logListGroups(logger *slog.Logger, listGroups map[string][]BytesSource) {
	for group, sources := range listGroups {
		logger.Info(group + ":")

		for _, source := range sources {
			logger.Info(fmt.Sprintf("   - %s", source))
		}
	}
}

// validate checks blocking configuration for validity
func (c *Blocking) validate() error {
	if err := validateDNSRecordTTL("blocking.blockTTL", c.BlockTTL); err != nil {
		return err
	}
	if _, err := c.BlockIPs(); err != nil {
		return err
	}

	if err := c.validateSchedules(); err != nil {
		return err
	}
	if !c.IsEnabled() {
		return nil
	}

	// Validate if all allowlists and denylists referenced
	// in clientGroupsBlock are defined.
	// The set is created without a size hint: adding the two map lengths
	// can overflow the size computation for a pathological configuration,
	// and the number of configured lists is small anyway.
	listKeys := make(map[string]bool)
	for group := range c.Denylists {
		listKeys[group] = true
	}
	for group := range c.Allowlists {
		listKeys[group] = true
	}

	for clientGroupKey, clientGroupLists := range c.ClientGroupsBlock {
		for identifier := range strings.SplitSeq(clientGroupKey, ",") {
			if strings.TrimSpace(identifier) == "" {
				return fmt.Errorf("clientGroupsBlock %q contains an empty client identifier", clientGroupKey)
			}
		}

		for _, listKey := range clientGroupLists {
			if !listKeys[listKey] {
				availableKeys := slices.Sorted(maps.Keys(listKeys))

				return fmt.Errorf("clientGroupsBlock '%s' references undefined allowlist or denylist '%s'. Available: %s",
					clientGroupKey, listKey, strings.Join(availableKeys, ", "))
			}
		}
	}

	// Validate listSchedules references
	for listName, schedNames := range c.ListSchedules {
		if !listKeys[listName] {
			availableKeys := slices.Sorted(maps.Keys(listKeys))

			return fmt.Errorf("listSchedules references undefined list '%s'. Available: %s",
				listName, strings.Join(availableKeys, ", "))
		}

		for _, schedName := range schedNames {
			if _, ok := c.Schedules[schedName]; !ok {
				availableSchedules := slices.Sorted(maps.Keys(c.Schedules))

				return fmt.Errorf("listSchedules '%s' references undefined schedule '%s'. Available: %s",
					listName, schedName, strings.Join(availableSchedules, ", "))
			}
		}
	}

	return nil
}

func (c *Blocking) validateProxySelections(profiles map[string]Secret) error {
	for listName, sources := range c.Denylists {
		if err := validateListProxySelections(profiles, listName, sources); err != nil {
			return err
		}
	}
	for listName, sources := range c.Allowlists {
		if err := validateListProxySelections(profiles, listName, sources); err != nil {
			return err
		}
	}

	return nil
}

func validateListProxySelections(profiles map[string]Secret, listName string, sources []BytesSource) error {
	for _, source := range sources {
		if source.Type == BytesSourceTypeHttp {
			if err := validateProxySelection(profiles, source.Proxy, NetProtocolHttps); err != nil {
				return fmt.Errorf("list %q: %w", listName, err)
			}
		} else if source.Proxy != "" {
			return fmt.Errorf("list %q: proxy selection applies only to HTTP(S) sources", listName)
		}
	}

	return nil
}

func (c *Blocking) validateSchedules() error {
	for name, schedule := range c.Schedules {
		if err := schedule.validate(); err != nil {
			return fmt.Errorf("schedule '%s': %w", name, err)
		}

		// Map values are not addressable, so store the compiled schedule back.
		c.Schedules[name] = schedule
	}

	return nil
}

// BlockIPs parses custom blocking destinations or accepts a named response type.
func (c *Blocking) BlockIPs() ([]net.IP, error) {
	switch strings.ToLower(c.BlockType) {
	case "zeroip", "nxdomain", "refused":
		return nil, nil
	}

	ips := []net.IP{}
	for part := range strings.SplitSeq(c.BlockType, ",") {
		if ip := net.ParseIP(strings.TrimSpace(part)); ip != nil {
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf(
			"unknown blockType '%s', please use one of: ZeroIP, NxDomain, Refused "+
				"or specify destination IP address(es)", c.BlockType,
		)
	}

	return ips, nil
}
