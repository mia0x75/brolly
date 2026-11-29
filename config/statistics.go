package config

import (
	"fmt"
	"log/slog"
)

// Statistics contains the config for the in-memory statistics subsystem.
type Statistics struct {
	// If true, enables in-memory statistics collection and the /api/stats endpoint.
	Enable bool `default:"false" yaml:"enable"`
	// Nonlinear scales keep low-volume activity visible alongside busy periods.
	ScaleAlgo string `default:"sqrt" jsonschema:"enum=linear,enum=sqrt,enum=symlog" yaml:"scaleAlgo"`
}

func (c *Statistics) validate() error {
	switch c.ScaleAlgo {
	case "linear", "sqrt", "symlog":
		return nil
	default:
		return fmt.Errorf("statistics.scaleAlgo must be linear, sqrt or symlog, got %q", c.ScaleAlgo)
	}
}

// IsEnabled implements `config.Configurable`.
func (c *Statistics) IsEnabled() bool {
	return c.Enable
}

// LogConfig implements `config.Configurable`.
func (c *Statistics) LogConfig(logger *slog.Logger) {
	logger.Info(fmt.Sprintf("enable = %t, scaleAlgo = %s", c.Enable, c.ScaleAlgo))
}
