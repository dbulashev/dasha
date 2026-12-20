package metrics

import "time"

type Dip struct {
	Time     time.Time `json:"time"`
	Value    float64   `json:"value"`
	Baseline float64   `json:"baseline"`
	Drop     float64   `json:"drop"` // baseline - value (score points)
}

func DetectScoreDips(points []SeriesPoint, b Baseline, minDrop float64) []Dip {
	if !b.Enough || minDrop <= 0 {
		return nil
	}

	var out []Dip

	for _, p := range points {
		base, ok := b.Value(p.Time)
		if !ok {
			continue
		}

		if drop := base - p.Value; drop > minDrop {
			out = append(out, Dip{Time: p.Time, Value: p.Value, Baseline: base, Drop: drop})
		}
	}

	return out
}
