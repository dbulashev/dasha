package health

import "math"

type PerDBMetrics struct {
	Database  string
	SizeBytes int64

	CacheHitRatio     float64
	CacheSampleBlocks int64

	MaxDeadRatio       float64
	AvgDeadRatio       float64
	TablesHighBloat    int
	HotUpdateRatio     float64
	NewpageUpdateRatio float64

	MaxXidAge                int64
	VacuumBacklogTables      int
	MaxOverdueVacuumAgeHours float64
	TablesNeverVacuumed      int
}

type DatabaseScore struct {
	Database   string           `json:"database"`
	SizeBytes  int64            `json:"size_bytes"`
	Score      float64          `json:"score"`
	Categories []CategoryResult `json:"categories"`
}

var PerDBApplicableCategories = []Category{CategoryPerformance, CategoryStorage, CategoryMaintenance}

// Weights are renormalized to the applicable categories. With inRecovery, maintenance
// is dropped as in CalculateWithWeights: autovacuum and ANALYZE do not run on a standby.
func ComputePerDB(metrics []PerDBMetrics, w Weights, inRecovery bool) []DatabaseScore {
	w = perDBWeights(w, inRecovery)

	result := make([]DatabaseScore, 0, len(metrics))

	for _, m := range metrics {
		raw := RawMetrics{
			Database:                 m.Database,
			CacheHitRatio:            m.CacheHitRatio,
			CacheSampleBlocks:        m.CacheSampleBlocks,
			MaxDeadRatio:             m.MaxDeadRatio,
			AvgDeadRatio:             m.AvgDeadRatio,
			TablesHighBloat:          m.TablesHighBloat,
			HotUpdateRatio:           m.HotUpdateRatio,
			NewpageUpdateRatio:       m.NewpageUpdateRatio,
			MaxXidAge:                m.MaxXidAge,
			VacuumBacklogTables:      m.VacuumBacklogTables,
			MaxOverdueVacuumAgeHours: m.MaxOverdueVacuumAgeHours,
			TablesNeverVacuumed:      m.TablesNeverVacuumed,
		}

		cats := []CategoryResult{
			penaltyPerformance(raw),
			penaltyStorage(raw),
			penaltyMaintenance(raw),
		}

		// Graded as in the instance aggregate, otherwise a database with HOT
		// recommendations still scores 100.
		addPenalty(cats, CategoryStorage, hotUpdatePenalty(m.HotUpdateRatio))
		setDetail(cats, CategoryStorage, "hot_update_ratio", m.HotUpdateRatio)

		if inRecovery {
			// A standby cannot perform primary-side work.
			for i := range cats {
				if cats[i].Name == CategoryMaintenance {
					cats[i].Penalty = 0
				}
			}
		}

		totalPenalty := 0.0

		for i := range cats {
			cats[i].Weight = w.byCategory(cats[i].Name)
			totalPenalty += cats[i].Penalty * cats[i].Weight
			cats[i].Score = 100 - cats[i].Penalty
		}

		score := math.Max(0, math.Min(100, 100-totalPenalty))

		// Imminent wraparound clamps the score into the red, as at instance level.
		// Skipped on a standby: the inherited horizon is the primary's to fix.
		if !inRecovery {
			if c := criticalXidCeiling(m.MaxXidAge); c < score {
				score = c
			}
		}

		result = append(result, DatabaseScore{
			Database:   m.Database,
			SizeBytes:  m.SizeBytes,
			Score:      math.Round(score*10) / 10,
			Categories: cats,
		})
	}

	return result
}

func WorstDatabase(scores []DatabaseScore) *DatabaseScore {
	if len(scores) == 0 {
		return nil
	}

	worst := scores[0]

	for i := 1; i < len(scores); i++ {
		if scores[i].Score < worst.Score {
			worst = scores[i]
		}
	}

	return &worst
}

// Instance-only weights are dropped. If all applicable weights are zero, falls back
// to defaults projected onto the applicable set, not the full default vector, which
// would count instance-only categories.
func perDBWeights(w Weights, inRecovery bool) Weights {
	out := Weights{
		Performance: w.Performance,
		Storage:     w.Storage,
		Maintenance: w.Maintenance,
	}

	if inRecovery {
		out.Maintenance = 0
	}

	// After the recovery drop: otherwise an all-zero vector makes Normalize return
	// it unchanged and every score becomes 100. On a standby maintenance stays zero.
	if out.Sum() <= 0 {
		def := DefaultWeights()
		out.Performance = def.Performance
		out.Storage = def.Storage

		if !inRecovery {
			out.Maintenance = def.Maintenance
		}
	}

	return out.Normalize()
}
