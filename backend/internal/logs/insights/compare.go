package insights

import (
	"cmp"
	"slices"
	"strconv"
	"time"

	"github.com/dbulashev/dasha/internal/health"
	"github.com/dbulashev/dasha/internal/logs/pattern"
	"github.com/dbulashev/dasha/internal/pkg/mapstruct"
)

const (
	ReasonNewShape     = "new_shape"
	ReasonLostIndex    = "lost_index"
	ReasonSlower       = "slower"
	ReasonMoreSlowRuns = "more_slow_runs"
)

// p95 growth for a regression and for a severe one.
const (
	slowdownFactor = 2.0
	severeFactor   = 10.0
)

// Plans needed in both windows: below this the nearest-rank p95 is the slowest
// run, and ordinary spread reads as a slowdown.
const minSlowerPlans = 20

const (
	minMoreRunsPlans     = 20
	moreRunsFactor       = 5.0
	moreRunsMediumFactor = 10.0
)

// Length is the window asked for, not the stretch read: growth in a current
// window cut short is then understated, never overstated.
type Side struct {
	Rows    []GroupRow
	Length  time.Duration
	Partial bool
}

// Current and Baseline are of the shape that took the most time in each window:
// percentiles of two shapes cannot be merged.
type Regression struct {
	QueryID       int64
	HasQueryID    bool
	QueryText     string
	Reasons       []string
	AddedHashes   []string
	RemovedHashes []string
	AddedIndexes  []string
	LostIndexes   []string
	Current       DurationStats
	Baseline      DurationStats
	// Plans behind the dominant shape, which the ratios are measured over.
	CurrentCount  int
	BaselineCount int
	// Plans of every shape, unlike CurrentCount and BaselineCount.
	CurrentTotal  int
	BaselineTotal int
	// Per unit of time; 0 when the baseline was cut short.
	CountRatio float64
	P50Ratio   float64
	P95Ratio   float64
	Severity   health.Severity
}

// A statement present in one window only is not a regression. indexesKnown false
// skips indexes: a window that recorded none cannot tell a dropped index from an
// unrecorded one.
func Compare(current, baseline Side, indexesKnown bool) []Regression {
	cur, base := statements(current.Rows), statements(baseline.Rows)

	out := make([]Regression, 0, len(cur))

	for key, c := range cur {
		b, ok := base[key]
		if !ok {
			continue
		}

		if r, ok := compareStatement(c, b, countRatio(c.plans, b.plans, current, baseline), indexesKnown); ok {
			out = append(out, r)
		}
	}

	slices.SortFunc(out, func(x, y Regression) int {
		return cmp.Or(
			cmp.Compare(severityRank(x.Severity), severityRank(y.Severity)),
			cmp.Compare(y.P95Ratio, x.P95Ratio),
			cmp.Compare(y.Current.Sum, x.Current.Sum),
			cmp.Compare(x.QueryID, y.QueryID),
			cmp.Compare(x.QueryText, y.QueryText),
		)
	})

	return out
}

type statement struct {
	dominant GroupRow
	rows     []GroupRow
	// Over every shape.
	plans   int
	hashes  []string
	indexes []string
}

func statements(rows []GroupRow) map[string]*statement {
	out := make(map[string]*statement, len(rows))

	for _, r := range rows {
		key, ok := statementKey(r)
		if !ok {
			continue
		}

		s, ok := out[key]
		if !ok {
			s = &statement{dominant: r, rows: nil, plans: 0, hashes: nil, indexes: nil}
			out[key] = s
		}

		if r.Durations.Sum > s.dominant.Durations.Sum {
			s.dominant = r
		}

		s.rows = append(s.rows, r)
		s.plans += r.Count
		s.hashes = appendNew(s.hashes, r.Hash)
		s.indexes = appendNew(s.indexes, r.Indexes...)
	}

	return out
}

type textTotals struct {
	key      string
	dominant GroupRow
	plans    int
	sumMs    float64
}

// Texts are weighed over all their shapes: a nested statement carries the query id
// of its caller and may hold the largest single shape. Its time is already in the
// caller's, so the totals are of the one text.
func (s *statement) heaviestText() textTotals {
	texts := make([]textTotals, 0, 1)

	for _, r := range s.rows {
		key := pattern.SQLKey(r.QueryText)

		i := slices.IndexFunc(texts, func(t textTotals) bool { return t.key == key })
		if i < 0 {
			i = len(texts)
			texts = append(texts, textTotals{key: key, dominant: r, plans: 0, sumMs: 0})
		}

		t := &texts[i]
		t.plans += r.Count
		t.sumMs += r.Durations.Sum

		if r.Durations.Sum > t.dominant.Durations.Sum {
			t.dominant = r
		}
	}

	return slices.MaxFunc(texts, func(x, y textTotals) int { return cmp.Compare(x.sumMs, y.sumMs) })
}

// A group with neither query id nor text is left out, else all such groups
// would merge into one statement.
func statementKey(r GroupRow) (string, bool) {
	if r.HasQueryID {
		return "q:" + strconv.FormatInt(r.QueryID, 10), true
	}

	if key := pattern.SQLKey(r.QueryText); key != "" {
		return "t:" + key, true
	}

	return "", false
}

func compareStatement(cur, base *statement, growth float64, indexesKnown bool) (Regression, bool) {
	r := Regression{
		QueryID:       cur.dominant.QueryID,
		HasQueryID:    cur.dominant.HasQueryID,
		QueryText:     cur.dominant.QueryText,
		Reasons:       nil,
		AddedHashes:   missingFrom(cur.hashes, base.hashes),
		RemovedHashes: missingFrom(base.hashes, cur.hashes),
		AddedIndexes:  nil,
		LostIndexes:   nil,
		Current:       cur.dominant.Durations,
		Baseline:      base.dominant.Durations,
		CurrentCount:  cur.dominant.Count,
		BaselineCount: base.dominant.Count,
		CurrentTotal:  cur.plans,
		BaselineTotal: base.plans,
		CountRatio:    growth,
		P50Ratio:      ratio(cur.dominant.Durations.P50, base.dominant.Durations.P50),
		P95Ratio:      ratio(cur.dominant.Durations.P95, base.dominant.Durations.P95),
		Severity:      "",
	}

	if indexesKnown {
		r.AddedIndexes = missingFrom(cur.indexes, base.indexes)
		r.LostIndexes = missingFrom(base.indexes, cur.indexes)
	}

	if len(r.AddedHashes) > 0 {
		r.Reasons = append(r.Reasons, ReasonNewShape)
	}

	if len(r.LostIndexes) > 0 {
		r.Reasons = append(r.Reasons, ReasonLostIndex)
	}

	measured := r.CurrentCount >= minSlowerPlans && r.BaselineCount >= minSlowerPlans

	if measured && r.P95Ratio >= slowdownFactor {
		r.Reasons = append(r.Reasons, ReasonSlower)
	}

	if r.CurrentTotal >= minMoreRunsPlans && r.CountRatio >= moreRunsFactor {
		r.Reasons = append(r.Reasons, ReasonMoreSlowRuns)
	}

	if len(r.Reasons) == 0 {
		return Regression{}, false
	}

	r.Severity = regressionSeverity(r)

	return r, true
}

func regressionSeverity(r Regression) health.Severity {
	slower := slices.Contains(r.Reasons, ReasonSlower)
	moreRuns := slices.Contains(r.Reasons, ReasonMoreSlowRuns)

	switch {
	case len(r.LostIndexes) > 0, slower && r.P95Ratio >= severeFactor:
		return health.SeverityHigh
	case slower, moreRuns && r.CountRatio >= moreRunsMediumFactor:
		return health.SeverityMedium
	default:
		return health.SeverityLow
	}
}

// Whole milliseconds and a single division: growth of exactly the factor must
// not round below it.
func countRatio(curPlans, basePlans int, current, baseline Side) float64 {
	if baseline.Partial {
		return 0
	}

	cur := float64(curPlans) * float64(baseline.Length.Milliseconds())
	base := float64(basePlans) * float64(current.Length.Milliseconds())

	return ratio(cur, base)
}

// Growth from zero is not a multiple.
func ratio(cur, base float64) float64 {
	if base <= 0 {
		return 0
	}

	return cur / base
}

func missingFrom(values, other []string) []string {
	out := mapstruct.SliceMissing(values, other)

	slices.Sort(out)

	return out
}

func appendNew(values []string, add ...string) []string {
	for _, v := range add {
		if v != "" && !slices.Contains(values, v) {
			values = append(values, v)
		}
	}

	return values
}

func severityRank(s health.Severity) int {
	switch s {
	case health.SeverityHigh:
		return 0
	case health.SeverityMedium:
		return 1
	default:
		return 2
	}
}
