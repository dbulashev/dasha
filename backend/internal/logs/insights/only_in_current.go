package insights

import (
	"cmp"
	"slices"

	"github.com/dbulashev/dasha/internal/logs/pattern"
)

const (
	SkippedBaselinePartial = "baseline_partial"
	SkippedBaselineNoPlans = "baseline_no_plans"
)

const maxCurrentOnly = 10

type CurrentOnly struct {
	// By total time, at most maxCurrentOnly.
	Statements []CurrentStatement
	Total      int
	// Left out: the baseline holds their text under another query id, and
	// Compare does not match them either.
	OtherQueryID int
	// Why the list was not built; empty when it was.
	Skipped string
}

type CurrentStatement struct {
	QueryID    int64
	HasQueryID bool
	QueryText  string
	// Over every shape, nested statements left out.
	Count int
	SumMs float64
	// Of the dominant shape.
	P50Ms float64
	P95Ms float64
}

func OnlyInCurrent(current, baseline Side) CurrentOnly {
	var out CurrentOnly

	switch {
	case baseline.Partial:
		out.Skipped = SkippedBaselinePartial

		return out
	case len(baseline.Rows) == 0:
		out.Skipped = SkippedBaselineNoPlans

		return out
	}

	base, texts := statements(baseline.Rows), textKeys(baseline.Rows)

	for key, s := range statements(current.Rows) {
		if _, ok := base[key]; ok {
			continue
		}

		// The dominant shape alone: a nested statement carries the query id of its
		// caller, and its familiar text would hide a new function.
		if _, ok := texts[pattern.SQLKey(s.dominant.QueryText)]; ok {
			out.OtherQueryID++

			continue
		}

		plans, sumMs := s.ownTotals()

		out.Statements = append(out.Statements, CurrentStatement{
			QueryID:    s.dominant.QueryID,
			HasQueryID: s.dominant.HasQueryID,
			QueryText:  s.dominant.QueryText,
			Count:      plans,
			SumMs:      sumMs,
			P50Ms:      s.dominant.Durations.P50,
			P95Ms:      s.dominant.Durations.P95,
		})
	}

	slices.SortFunc(out.Statements, func(x, y CurrentStatement) int {
		return cmp.Or(
			cmp.Compare(y.SumMs, x.SumMs),
			cmp.Compare(x.QueryID, y.QueryID),
			cmp.Compare(x.QueryText, y.QueryText),
		)
	})

	out.Total = len(out.Statements)
	out.Statements = out.Statements[:min(out.Total, maxCurrentOnly)]

	return out
}

func textKeys(rows []GroupRow) map[string]struct{} {
	out := make(map[string]struct{}, len(rows))

	for _, r := range rows {
		if key := pattern.SQLKey(r.QueryText); key != "" {
			out[key] = struct{}{}
		}
	}

	return out
}
