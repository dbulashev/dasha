package insights

import (
	"cmp"
	"slices"
	"strconv"

	"github.com/dbulashev/dasha/internal/health"
	"github.com/dbulashev/dasha/internal/logs/pattern"
	"github.com/dbulashev/dasha/internal/pkg/mapstruct"
)

const (
	ReasonNewShape  = "new_shape"
	ReasonLostIndex = "lost_index"
	ReasonSlower    = "slower"
)

// p95 growth for a regression and for a severe one.
const (
	slowdownFactor = 2.0
	severeFactor   = 10.0
)

// Plans needed in both windows: below this the nearest-rank p95 is the slowest
// run, and ordinary spread reads as a slowdown.
const minSlowerPlans = 20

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
	P50Ratio      float64
	P95Ratio      float64
	Severity      health.Severity
}

// A statement present in one window only is not a regression. indexesKnown false
// skips indexes: a window that recorded none cannot tell a dropped index from an
// unrecorded one.
func Compare(current, baseline []GroupRow, indexesKnown bool) []Regression {
	cur, base := statements(current), statements(baseline)

	out := make([]Regression, 0, len(cur))

	for key, c := range cur {
		b, ok := base[key]
		if !ok {
			continue
		}

		if r, ok := compareStatement(c, b, indexesKnown); ok {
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
	hashes   []string
	indexes  []string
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
			s = &statement{dominant: r, hashes: nil, indexes: nil}
			out[key] = s
		}

		if r.Durations.Sum > s.dominant.Durations.Sum {
			s.dominant = r
		}

		s.hashes = appendNew(s.hashes, r.Hash)
		s.indexes = appendNew(s.indexes, r.Indexes...)
	}

	return out
}

// A group with neither query id nor text is left out, else all such groups
// would merge into one statement.
func statementKey(r GroupRow) (string, bool) {
	if r.HasQueryID {
		return "q:" + strconv.FormatInt(r.QueryID, 10), true
	}

	if key := pattern.Key(r.QueryText); key != "" {
		return "t:" + key, true
	}

	return "", false
}

func compareStatement(cur, base *statement, indexesKnown bool) (Regression, bool) {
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

	if len(r.Reasons) == 0 {
		return Regression{}, false
	}

	r.Severity = regressionSeverity(r)

	return r, true
}

func regressionSeverity(r Regression) health.Severity {
	slower := slices.Contains(r.Reasons, ReasonSlower)

	switch {
	case len(r.LostIndexes) > 0, slower && r.P95Ratio >= severeFactor:
		return health.SeverityHigh
	case slower:
		return health.SeverityMedium
	default:
		return health.SeverityLow
	}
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
