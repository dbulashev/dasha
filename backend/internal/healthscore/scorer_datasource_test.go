package healthscore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/metrics"
)

var glueIndexRe = regexp.MustCompile(`"dasha_q", "(\d+)"`)

// fakeVM answers every glued term of an instant query with one sample and range
// queries with no series; down makes it fail every request with 503.
func fakeVM(t *testing.T, down bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)

		if down {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)

			return
		}

		data := map[string]any{"resultType": "matrix", "result": []any{}}

		if r.URL.Path == "/api/v1/query" {
			now := float64(time.Now().Unix())
			result := []any{}

			matches := glueIndexRe.FindAllStringSubmatch(r.FormValue("query"), -1)
			if len(matches) == 0 {
				result = append(result, map[string]any{"metric": map[string]string{}, "value": []any{now, "1"}})
			}

			for _, m := range matches {
				result = append(result, map[string]any{"metric": map[string]string{"dasha_q": m[1]}, "value": []any{now, "1"}})
			}

			data = map[string]any{"resultType": "vector", "result": result}
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
	}))
	t.Cleanup(srv.Close)

	return srv, &calls
}

// Card on two datasources: the failed one only sends its own instance to the
// snapshot.
func TestScore_FailedDatasourceAffectsOnlyItsInstance(t *testing.T) {
	prod, _ := fakeVM(t, false)
	dc, dcCalls := fakeVM(t, true)

	cfg := metrics.Default()
	cfg.Enabled = true
	cfg.Datasource.URL = prod.URL
	cfg.Datasources = map[string]metrics.NamedDatasource{
		"onprem": {DatasourceConfig: metrics.DatasourceConfig{URL: dc.URL}},
	}
	cfg.Targets = []metrics.TargetMapping{
		{Cluster: "web", Instance: "w1", Env: "prod", Service: "web", Container: "w1prod"},
		{Cluster: "billing", Instance: "b1", Env: "dc", Service: "billing", Container: "b1dc", Datasource: "onprem"},
	}

	ms, err := metrics.NewService(cfg.WithDefaults(), nil, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	repo := &fakeRepo{snap: snapshotFixture()}
	s := newScorer(&config.Config{}, repo, ms)

	web, err := s.Score(t.Context(), metrics.TargetRef{Cluster: "web", Instance: "w1"}, nil)
	if err != nil {
		t.Fatalf("Score web/w1: %v", err)
	}

	if web.Source != SourceMetrics || web.MetricsDegraded {
		t.Errorf("web/w1: source %q, degraded %v; want metrics from the default datasource", web.Source, web.MetricsDegraded)
	}

	billing, err := s.Score(t.Context(), metrics.TargetRef{Cluster: "billing", Instance: "b1"}, nil)
	if err != nil {
		t.Fatalf("Score billing/b1: %v", err)
	}

	if billing.Source != SourceSnapshot {
		t.Errorf("billing/b1: source %q, want snapshot while onprem is down", billing.Source)
	}

	if dcCalls.Load() == 0 {
		t.Error("onprem datasource was never queried")
	}
}
