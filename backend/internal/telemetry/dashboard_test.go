package telemetry_test

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	// Packages that declare Dasha's metrics register them on import.
	_ "github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/autosnapshot"
	_ "github.com/dbulashev/dasha/internal/discovery"
	_ "github.com/dbulashev/dasha/internal/healthscore"
	_ "github.com/dbulashev/dasha/internal/http"
	_ "github.com/dbulashev/dasha/internal/logs"
	_ "github.com/dbulashev/dasha/internal/mcpserver"
	_ "github.com/dbulashev/dasha/internal/metrics"
	_ "github.com/dbulashev/dasha/internal/repository"
	_ "github.com/dbulashev/dasha/internal/storage"
	"github.com/dbulashev/dasha/internal/telemetry"
)

const dashboardPath = "../../../deploy/monitoring/grafana/dasha.json"

var metricNameRe = regexp.MustCompile(`\b(?:dasha|go|process)_[a-zA-Z0-9_]+`) //nolint:gochecknoglobals

// TestDashboardMetrics checks that every metric the dashboard queries is
// registered and that every panel query is limited to the chosen jobs.
func TestDashboardMetrics(t *testing.T) {
	if err := telemetry.RegisterProcess(); err != nil {
		t.Fatal(err)
	}

	autosnapshot.NewDaemon(nil, nil, nil, zap.NewNop())

	raw, err := os.ReadFile(dashboardPath)
	if err != nil {
		t.Fatal(err)
	}

	var dash any
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatalf("parse %s: %v", dashboardPath, err)
	}

	var exprs, queries []string

	walkQueries(dash, &exprs, &queries)

	if len(exprs) == 0 {
		t.Fatal("no panel queries found")
	}

	names := map[string]struct{}{}

	for _, q := range append(slices.Clone(exprs), queries...) {
		for _, name := range metricNameRe.FindAllString(q, -1) {
			names[name] = struct{}{}
		}
	}

	for name := range names {
		if !known(telemetry.Registry, name) {
			t.Errorf("dashboard queries %s, which is not registered (a new histogram goes into histograms)", name)
		}
	}

	// Without the filter go_*, process_* and up would take in every target.
	for _, e := range exprs {
		if !strings.Contains(e, `job=~"$job"`) {
			t.Errorf("query without the job filter: %s", e)
		}
	}
}

// walkQueries collects panel queries ("expr") and variable queries.
func walkQueries(v any, exprs, queries *[]string) {
	switch v := v.(type) {
	case map[string]any:
		for k, child := range v {
			s, ok := child.(string)

			switch {
			case ok && k == "expr":
				*exprs = append(*exprs, s)
			case ok && (k == "query" || k == "definition"):
				*queries = append(*queries, s)
			default:
				walkQueries(child, exprs, queries)
			}
		}
	case []any:
		for _, child := range v {
			walkQueries(child, exprs, queries)
		}
	}
}

// histograms lists the histograms and summaries the dashboard may query by
// their _bucket, _count and _sum series. The registry does not tell a metric's
// type, and without the list a typo like dasha_http_requests_total_count would
// pass as a series of a registered counter.
//
//nolint:gochecknoglobals
var histograms = map[string]bool{
	"dasha_autosnapshot_tick_duration_seconds": true,
	"dasha_cluster_query_duration_seconds":     true,
	"dasha_http_request_duration_seconds":      true,
	"dasha_log_request_duration_seconds":       true,
	"dasha_mcp_api_request_duration_seconds":   true,
	"dasha_mcp_tool_result_bytes":              true,
	"dasha_vm_request_duration_seconds":        true,
	"go_gc_duration_seconds":                   true,
}

func known(reg *prometheus.Registry, name string) bool {
	for _, suffix := range []string{"_bucket", "_count", "_sum"} {
		if base, ok := strings.CutSuffix(name, suffix); ok && histograms[base] {
			return registered(reg, base)
		}
	}

	return registered(reg, name)
}

// registered tells whether reg holds a metric named name. The registry has no
// listing, but refuses a descriptor whose name is taken with other labels or
// help. A free name stays reserved for the probe's labels after Unregister,
// which only matters to a test that fails anyway.
func registered(reg *prometheus.Registry, name string) bool {
	p := probe{prometheus.NewDesc(name, "dashboard test probe", nil, nil)}
	if err := reg.Register(p); err != nil {
		return true
	}

	reg.Unregister(p)

	return false
}

type probe struct{ desc *prometheus.Desc }

func (p probe) Describe(ch chan<- *prometheus.Desc) { ch <- p.desc }

func (probe) Collect(chan<- prometheus.Metric) {}
