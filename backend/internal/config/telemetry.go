package config

import (
	"fmt"
	"net"
	"strconv"
)

// APIPort is the fixed port of the HTTP API.
const APIPort = 8000

// Default metrics addresses differ by process, so that dasha and dasha
// autosnapshot run from one config on one host.
const (
	DefaultMetricsListen             = ":9090"
	DefaultAutosnapshotMetricsListen = ":9091"
)

// TelemetryConfig covers Dasha's own metrics, apart from health_score.metrics
// about the fleet.
type TelemetryConfig struct {
	Metrics MetricsEndpointConfig `mapstructure:"metrics"`
}

type MetricsEndpointConfig struct {
	// Enabled is a pointer because the endpoint is on unless set to false.
	Enabled *bool `mapstructure:"enabled"`
	// Listen is empty for the process default.
	Listen string `mapstructure:"listen"`
}

func (c MetricsEndpointConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// ListenOr returns the configured address, or def when none is set.
func (c MetricsEndpointConfig) ListenOr(def string) string {
	if c.Listen == "" {
		return def
	}

	return c.Listen
}

func (c TelemetryConfig) Validate() error {
	if !c.Metrics.IsEnabled() || c.Metrics.Listen == "" {
		return nil
	}

	_, port, err := net.SplitHostPort(c.Metrics.Listen)
	if err != nil {
		return fmt.Errorf("telemetry.metrics.listen: %w", err)
	}

	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("telemetry.metrics.listen: port must be a number from 1 to 65535, got %q", port)
	}

	if n == APIPort {
		return fmt.Errorf("telemetry.metrics.listen: port %d is taken by the API", n)
	}

	return nil
}
