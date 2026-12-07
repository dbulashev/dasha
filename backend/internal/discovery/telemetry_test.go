package discovery

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dbulashev/dasha/internal/config"
)

func TestDiscoverTelemetry(t *testing.T) {
	t.Parallel()

	const entry = "tel-entry"

	engine, _ := newTestEngine(t)
	provider := &fakeProvider{ //nolint:exhaustruct
		clusters: []config.Cluster{ //nolint:exhaustruct
			{Name: "a", Hosts: []config.Host{"a-1", "a-2"}},
			{Name: "b", Hosts: []config.Host{"b-1"}},
		},
	}

	engine.discover(t.Context(), entry, provider)

	success := testutil.ToFloat64(discoveryLastSuccess.WithLabelValues(entry))
	if success == 0 {
		t.Error("last_success_timestamp not set after a successful pass")
	}

	provider.err = errors.New("api unavailable")
	engine.discover(t.Context(), entry, provider)

	for name, c := range map[string]struct{ got, want float64 }{
		"runs ok":    {testutil.ToFloat64(discoveryRuns.WithLabelValues(entry, "ok")), 1},
		"runs error": {testutil.ToFloat64(discoveryRuns.WithLabelValues(entry, "error")), 1},
		"clusters":   {testutil.ToFloat64(discoveryClusters.WithLabelValues(entry)), 2},
		"instances":  {testutil.ToFloat64(discoveryInstances.WithLabelValues(entry)), 3},
		"success":    {testutil.ToFloat64(discoveryLastSuccess.WithLabelValues(entry)), success},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", name, c.got, c.want)
		}
	}
}
