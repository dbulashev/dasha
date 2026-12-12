package config

import "testing"

func TestTelemetryConfig(t *testing.T) {
	t.Parallel()

	off := false
	on := true

	if c := (TelemetryConfig{}); !c.Metrics.IsEnabled() || c.Validate() != nil ||
		c.Metrics.ListenOr(DefaultAutosnapshotMetricsListen) != ":9091" {
		t.Fatalf("defaults = %+v, want enabled on the process default", c.Metrics)
	}

	if got := (MetricsEndpointConfig{Listen: ":9100"}).ListenOr(DefaultMetricsListen); got != ":9100" {
		t.Errorf("explicit listen = %q, want :9100", got)
	}

	for _, listen := range []string{":9090", "127.0.0.1:9100", "[::1]:9090"} {
		c := TelemetryConfig{Metrics: MetricsEndpointConfig{Enabled: &on, Listen: listen}}
		if err := c.Validate(); err != nil {
			t.Errorf("listen %q: %v", listen, err)
		}
	}

	for _, listen := range []string{"9090", ":http", ":0", ":70000", ":8000", "localhost"} {
		c := TelemetryConfig{Metrics: MetricsEndpointConfig{Listen: listen}}
		if err := c.Validate(); err == nil {
			t.Errorf("listen %q: no error", listen)
		}
	}

	c := TelemetryConfig{Metrics: MetricsEndpointConfig{Enabled: &off, Listen: ":8000"}}
	if c.Metrics.IsEnabled() || c.Validate() != nil {
		t.Error("a disabled endpoint must skip validation")
	}
}
