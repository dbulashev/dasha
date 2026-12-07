package config

import (
	"fmt"
	"net"
	"strconv"
)

// APIPort is the fixed port of the HTTP API.
const APIPort = 8000

const DefaultMetricsListen = ":9090"

// TelemetryConfig covers Dasha's own metrics, apart from health_score.metrics
// about the fleet.
type TelemetryConfig struct {
	Metrics MetricsEndpointConfig `mapstructure:"metrics"`
}

type MetricsEndpointConfig struct {
	// Enabled is a pointer because the endpoint is on unless set to false.
	Enabled *bool  `mapstructure:"enabled"`
	Listen  string `mapstructure:"listen"`
}

func (c MetricsEndpointConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

func (c TelemetryConfig) WithDefaults() TelemetryConfig {
	if c.Metrics.Listen == "" {
		c.Metrics.Listen = DefaultMetricsListen
	}

	return c
}

func (c TelemetryConfig) Validate() error {
	if !c.Metrics.IsEnabled() {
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
