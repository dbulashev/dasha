package discovery

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dbulashev/dasha/internal/config"
)

func TestDiscoverTelemetry(t *testing.T) {
	t.Parallel()

	const entry = "tel-entry"

	forgetEntry(entry)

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

func TestDiscoverTelemetrySkipsShutdown(t *testing.T) {
	t.Parallel()

	const entry = "tel-entry-shutdown"

	forgetEntry(entry)

	engine, _ := newTestEngine(t)
	provider := &fakeProvider{err: context.Canceled} //nolint:exhaustruct

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	engine.discover(ctx, entry, provider)

	if got := testutil.ToFloat64(discoveryRuns.WithLabelValues(entry, "error")); got != 0 {
		t.Errorf("runs error = %v after a pass cut by shutdown, want 0", got)
	}
}

// forgetEntry drops the series of a test-owned entry, so that -count=N starts
// each run from zero.
func forgetEntry(entry string) {
	discoveryRuns.DeletePartialMatch(prometheus.Labels{"entry": entry})

	for _, g := range []*prometheus.GaugeVec{
		discoveryLastDuration, discoveryLastSuccess, discoveryClusters, discoveryInstances,
	} {
		g.DeleteLabelValues(entry)
	}
}

func TestPublished(t *testing.T) {
	t.Parallel()

	cl := func(name string, hosts int) config.Cluster {
		return config.Cluster{Name: config.ClusterName(name), Hosts: make([]config.Host, hosts)} //nolint:exhaustruct
	}

	discovered := []config.Cluster{cl("a", 1), cl("taken", 2), cl("a", 3), cl("b", 4)}

	got := published(discovered, []string{"taken", "a"})

	hosts := 0
	for _, c := range got {
		hosts += len(c.Hosts)
	}

	if len(got) != 2 || hosts != 5 {
		t.Errorf("published %d clusters with %d hosts, want 2 with 5", len(got), hosts)
	}
}
