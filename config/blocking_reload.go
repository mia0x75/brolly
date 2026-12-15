package config

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
)

type blockingSection struct {
	value Blocking
}

func (s *blockingSection) UnmarshalYAML(unmarshal func(any) error) error {
	blocking, err := WithDefaults[Blocking]()
	if err != nil {
		return err
	}
	if err := unmarshal(&blocking); err != nil {
		return err
	}
	s.value = blocking

	return nil
}

// ReadBlocking rereads only blocking, without applying unrelated process settings.
func (cfg *Config) ReadBlocking() (Blocking, error) {
	if cfg.sourcePath == "" {
		blocking := cfg.Blocking
		blocking.Schedules = maps.Clone(blocking.Schedules)
		blocking.Loading.ProxyProfiles = cfg.Proxies
		if err := blocking.validateProxySelections(cfg.Proxies); err != nil {
			return Blocking{}, err
		}

		return blocking, blocking.validate()
	}
	info, err := os.Stat(cfg.sourcePath)
	if err != nil {
		return Blocking{}, fmt.Errorf("read blocking configuration: %w", err)
	}
	logger := slog.New(slog.DiscardHandler)
	data, _, _, err := readConfigSource(logger, cfg.sourcePath, info)
	if err != nil {
		return Blocking{}, err
	}
	var document struct {
		Blocking *blockingSection `yaml:"blocking"`
		Other    map[string]any   `yaml:",inline"`
	}
	if err := decodeConfigYAML(data, &document); err != nil {
		return Blocking{}, fmt.Errorf("decode blocking configuration: %w", err)
	}
	if document.Blocking == nil {
		return Blocking{}, errors.New("blocking section is missing or null; use blocking: {} to disable blocking explicitly")
	}
	blocking := document.Blocking.value
	blocking.Loading.ProxyProfiles = cfg.Proxies
	blocking.migrate(logger)
	if err := blocking.validateProxySelections(cfg.Proxies); err != nil {
		return Blocking{}, err
	}
	if err := blocking.validate(); err != nil {
		return Blocking{}, err
	}

	return blocking, nil
}
