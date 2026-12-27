package http

import (
	"strings"
	"testing"

	"github.com/dbulashev/dasha/gen/serverhttp"
	"github.com/dbulashev/dasha/internal/logs"
	"github.com/dbulashev/dasha/internal/logs/insights"
)

func TestMapLogOnlyInCurrent(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", planQueryTextLimit+10)

	out := mapLogOnlyInCurrent(insights.CurrentOnly{
		Statements: []insights.CurrentStatement{
			{QueryID: 77, HasQueryID: true, QueryText: long, Count: 40, SumMs: 190000, P50Ms: 4900, P95Ms: 5600},
			{QueryID: 0, HasQueryID: false, QueryText: "SELECT 1", Count: 1, SumMs: 1, P50Ms: 1, P95Ms: 1},
		},
		Total:        14,
		OtherQueryID: 3,
		Skipped:      "",
	})

	if out.Total != 14 || out.OtherQueryId != 3 || out.SkippedReason != nil || len(out.Statements) != 2 {
		t.Fatalf("mapped = %+v, want both statements, the totals and no reason", out)
	}

	first := out.Statements[0]
	if deref(first.QueryId) != "77" || len(first.QueryText) != planQueryTextLimit ||
		deref(first.QueryTextOmittedBytes) != 10 {
		t.Errorf("query id %q, text of %d bytes, %d omitted; want 77 and a clipped text",
			deref(first.QueryId), len(first.QueryText), deref(first.QueryTextOmittedBytes))
	}

	if out.Statements[1].QueryId != nil {
		t.Errorf("query id = %q, want none", *out.Statements[1].QueryId)
	}
}

func TestMapLogOnlyInCurrentWithoutAList(t *testing.T) {
	t.Parallel()

	out := mapLogOnlyInCurrent(insights.CurrentOnly{ //nolint:exhaustruct
		Skipped: insights.SkippedBaselinePartial,
	})

	// null would break a client that reads the required array.
	if out.Statements == nil {
		t.Error("statements = nil, want an empty array")
	}

	if deref(out.SkippedReason) != serverhttp.LogPlansOnlyInCurrentSkippedReason("baseline_partial") {
		t.Errorf("skipped reason = %q, want baseline_partial", deref(out.SkippedReason))
	}
}

func TestMapLogComparisonLeavesTheListOutWithoutABaseline(t *testing.T) {
	t.Parallel()

	if out := mapLogComparison(logs.CompareResult{}); out.OnlyInCurrent != nil { //nolint:exhaustruct
		t.Errorf("only in current = %+v, want it absent", out.OnlyInCurrent)
	}
}
