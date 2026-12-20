package metrics

import (
	"slices"
	"sort"
	"time"
)

// Median per hour-of-week bucket (0..167, Sunday 00:00 = 0, UTC) over a history window.
type Baseline struct {
	ByHourOfWeek [168]float64
	Count        [168]int
	Enough       bool
}

func hourOfWeek(t time.Time) int {
	u := t.UTC()

	return int(u.Weekday())*24 + u.Hour()
}

// minPoints counts samples overall, not per bucket.
func BuildBaseline(points []SeriesPoint, minPoints int) Baseline {
	var (
		b       Baseline
		buckets [168][]float64
	)

	b.Enough = len(points) >= minPoints && minPoints > 0

	for _, p := range points {
		h := hourOfWeek(p.Time)
		buckets[h] = append(buckets[h], p.Value)
	}

	for h := range buckets {
		if len(buckets[h]) == 0 {
			continue
		}

		b.Count[h] = len(buckets[h])
		b.ByHourOfWeek[h] = median(buckets[h])
	}

	return b
}

func (b Baseline) Value(t time.Time) (float64, bool) {
	if !b.Enough {
		return 0, false
	}

	h := hourOfWeek(t)
	if b.Count[h] == 0 {
		return 0, false
	}

	return b.ByHourOfWeek[h], true
}

func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}

	s := slices.Clone(vals)
	sort.Float64s(s)

	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}

	return (s[n/2-1] + s[n/2]) / 2
}
