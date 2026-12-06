package config

import (
	"strings"
	"testing"

	"github.com/dbulashev/dasha/internal/metrics"
)

func TestHealthScoreValidateBindings(t *testing.T) {
	hs := HealthScoreConfig{Metrics: metrics.Config{
		Enabled:     true,
		Datasources: map[string]metrics.NamedDatasource{"onprem": {}},
	}}

	cases := []struct {
		name      string
		clusters  []Cluster
		discovery map[string]DiscoveryEntry
		wantErr   string
	}{
		{"no bindings", []Cluster{{Name: "billing"}}, map[string]DiscoveryEntry{"prod": {Type: SourceYandexMDB}}, ""},
		{"known bindings",
			[]Cluster{{Name: "billing", MetricsDatasource: "onprem"}, {Name: "web", MetricsDatasource: "default"}},
			map[string]DiscoveryEntry{"dc-patroni": {Type: SourcePatroni, MetricsDatasource: "onprem"}}, ""},
		{"unknown in cluster", []Cluster{{Name: "billing", MetricsDatasource: "onprm"}}, nil,
			`clusters.billing: metrics_datasource "onprm" is not defined in health_score.metrics.datasources`},
		{"unknown in discovery", nil, map[string]DiscoveryEntry{"dc-patroni": {Type: SourcePatroni, MetricsDatasource: "onprm"}},
			`discovery.dc-patroni: metrics_datasource "onprm" is not defined in health_score.metrics.datasources`},
		{"case matters", []Cluster{{Name: "billing", MetricsDatasource: "OnPrem"}}, nil,
			`clusters.billing: metrics_datasource "OnPrem" is not defined`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := hs.ValidateBindings(tc.clusters, tc.discovery)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateBindings: %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateBindings = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestHealthScoreValidateBindings_DisabledMetrics(t *testing.T) {
	hs := HealthScoreConfig{}

	err := hs.ValidateBindings([]Cluster{{Name: "billing", MetricsDatasource: "nope"}},
		map[string]DiscoveryEntry{"x": {MetricsDatasource: "nope"}})
	if err != nil {
		t.Fatalf("disabled metrics: ValidateBindings = %v, want nil", err)
	}
}
