package health

import (
	"cmp"
	"math"
	"sort"

	"github.com/dbulashev/dasha/internal/schemalint"
)

// Schema-lint thresholds are in percent free; this engine measures the consumed ratio, 0..1.
func freePctOf(usedRatio float64) float64 {
	return 100 * (1 - usedRatio)
}

func severityForLevel(l schemalint.Level) Severity {
	switch l {
	case schemalint.LevelError:
		return SeverityHigh
	case schemalint.LevelWarning:
		return SeverityMedium
	default:
		return SeverityLow
	}
}

type Severity string

const (
	SeverityHigh   Severity = "HIGH"
	SeverityMedium Severity = "MEDIUM"
	SeverityLow    Severity = "LOW"
)

// Values are the wire/DB keys (JSON "category", health_score_weights columns): renaming needs a migration.
type Category string

const (
	CategoryConnections   Category = "connections"
	CategoryPerformance   Category = "performance"
	CategoryStorage       Category = "storage"
	CategoryReplication   Category = "replication"
	CategoryMaintenance   Category = "maintenance"
	CategoryHorizon       Category = "horizon"
	CategoryWalCheckpoint Category = "wal_checkpoint"
	CategoryLocks         Category = "locks"
)

func CategoryStrings(cs []Category) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = string(c)
	}

	return out
}

func severityRank(s Severity) int {
	switch s {
	case SeverityHigh:
		return 0
	case SeverityMedium:
		return 1
	case SeverityLow:
		return 2
	default:
		return 3
	}
}

// Database is set only by rules that can pin a finding to one database (the session holding the horizon);
// see databaseOf for the rest.
type Hit struct {
	Severity    Severity
	MetricValue float64
	Database    string
	Context     map[string]any
}

// Texts (title, description, instructions, SQL) live in the frontend i18n bundle under
// healthScore.recommendations.<id>.*.
type Rule struct {
	ID           string
	Category     Category
	RelatedRoute string
	// Advisory rules report a finding without affecting the score.
	Advisory bool
	Evaluate func(RawMetrics) *Hit
}

// Database is empty for an instance-wide finding.
type Recommendation struct {
	RuleID       string         `json:"rule_id"`
	Category     Category       `json:"category"`
	Severity     Severity       `json:"severity"`
	MetricValue  float64        `json:"metric_value"`
	Database     string         `json:"database,omitempty"`
	Context      map[string]any `json:"context,omitempty"`
	RelatedRoute string         `json:"related_route,omitempty"`
	Advisory     bool           `json:"advisory,omitempty"`
}

// Categories that have no meaning at the per-database level; skipped when database != "".
var instanceOnlyCategories = map[Category]bool{
	CategoryConnections:   true,
	CategoryReplication:   true,
	CategoryHorizon:       true,
	CategoryWalCheckpoint: true,
	CategoryLocks:         true,
}

// Rules in a per-database category whose metrics-backed value is a datasource aggregate over every database
// (sum()/max() in the PromQL catalog), so attributing RawMetrics.Database would be wrong.
// Not applied when RawMetrics.MetricsInstanceWide is false (snapshot mode is per-database) or the rule is in
// RawMetrics.SnapshotBackedRules (MarkSnapshotBacked).
//
// Rules fed by overlayCatalogFacts stay per-database in both modes; sequence_exhaustion is in
// instanceScopeAggregateRules instead.
var metricsInstanceWideRules = map[string]bool{
	"low_cache_hit_ratio":  true, // SigCacheHitRatio
	"high_max_dead_ratio":  true, // SigMaxDeadRatio
	"high_avg_dead_ratio":  true, // SigAvgDeadRatio
	"low_hot_update_ratio": true, // SigHotUpdateRatio
	"xid_wraparound_risk":  true, // SigXactsLeftWrap
	"checksum_failures":    true, // SigChecksumFailRate
	"host_disk_space":      true, // SigDiskUsedRatio — host-wide, not even instance
	"latency_regression":   true, // SigLatencyMs vs baseline
	"seq_scan_regression":  true, // SigSeqScanRate vs baseline
}

// Rules whose value covers every database when the evaluation is not database-scoped, in both modes;
// outranks metricsInstanceWideRules.
var instanceScopeAggregateRules = map[string]bool{
	// GetSequenceHeadroom sweeps every pool and returns the worst when called without a database;
	// the datasource series is a max() as well.
	"sequence_exhaustion": true,
}

// Sorted by severity (HIGH first), then rule ID.
// Instance-only categories are skipped when databaseScoped; maintenance rules are skipped when m.InRecovery
// (standbys cannot vacuum; mirrors the maintenance-weight drop in CalculateWithWeights).
func Evaluate(m RawMetrics, databaseScoped bool) []Recommendation {
	out := make([]Recommendation, 0, len(Registry))

	for _, r := range Registry {
		if databaseScoped && instanceOnlyCategories[r.Category] {
			continue
		}

		if m.InRecovery && r.Category == CategoryMaintenance {
			continue
		}

		hit := r.Evaluate(m)
		if hit == nil {
			continue
		}

		out = append(out, Recommendation{
			RuleID:       r.ID,
			Category:     r.Category,
			Severity:     hit.Severity,
			MetricValue:  hit.MetricValue,
			Database:     databaseOf(m, r, hit, databaseScoped),
			Context:      hit.Context,
			RelatedRoute: r.RelatedRoute,
			Advisory:     r.Advisory,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if a, b := severityRank(out[i].Severity), severityRank(out[j].Severity); a != b {
			return a < b
		}

		return out[i].RuleID < out[j].RuleID
	})

	return out
}

// A database pinned by the rule wins. Instance-wide categories and rules whose value spans the instance
// (instanceScopeAggregateRules, metricsInstanceWideRules) get ""; the rest get the snapshot's database.
func databaseOf(m RawMetrics, r Rule, hit *Hit, databaseScoped bool) string {
	if hit.Database != "" {
		return hit.Database
	}

	if instanceOnlyCategories[r.Category] {
		return ""
	}

	if !databaseScoped && instanceScopeAggregateRules[r.ID] {
		return ""
	}

	if m.MetricsInstanceWide && metricsInstanceWideRules[r.ID] && !m.SnapshotBackedRules[r.ID] {
		return ""
	}

	return m.Database
}

var Registry = []Rule{
	{
		ID: "high_connection_ratio", Category: CategoryConnections, RelatedRoute: "/queries",
		Evaluate: func(m RawMetrics) *Hit {
			if m.MaxConnections == 0 {
				return nil
			}

			ratio := float64(m.TotalConnections) / float64(m.MaxConnections)

			sev := severityFor(ratio, 0.95, 0.80, 0.60)
			if sev == "" {
				return nil
			}

			return &Hit{
				Severity:    sev,
				MetricValue: ratio,
				Context: map[string]any{
					"total":           m.TotalConnections,
					"max_connections": m.MaxConnections,
				},
			}
		},
	},
	{
		ID: "idle_in_transaction", Category: CategoryConnections, RelatedRoute: "/queries",
		Evaluate: func(m RawMetrics) *Hit {
			// Loose: on busy OLTP one idle-in-tx >30s is a regular blip; HIGH 10 catches connection-leak storms.
			sev := severityFor(m.IdleInTransaction, 10, 5, 2)
			if sev == "" {
				return nil
			}

			return &Hit{
				Severity:    sev,
				MetricValue: float64(m.IdleInTransaction),
				Database:    m.IdleInTransactionDatabase,
			}
		},
	},
	{
		ID: "long_running_transaction", Category: CategoryConnections, RelatedRoute: "/queries",
		Evaluate: func(m RawMetrics) *Hit {
			sec := m.LongestTransactionSeconds

			sev := severityFor(sec, 1800, 600, 300)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: sec, Database: m.LongestTransactionDatabase}
		},
	},
	{
		ID: "low_cache_hit_ratio", Category: CategoryPerformance, RelatedRoute: "/tables",
		Evaluate: func(m RawMetrics) *Hit {
			if !cacheHitRatioMeaningful(m) {
				return nil
			}

			r := m.CacheHitRatio

			// Relaxed from 99/95/90: those over-trigger on OLAP with large sequential scans.
			sev := severityForBelow(r, 85, 90, 95)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: r}
		},
	},
	{
		ID: "high_max_dead_ratio", Category: CategoryStorage, RelatedRoute: "/tables",
		Evaluate: func(m RawMetrics) *Hit {
			// On OLTP with a working autovacuum bloat rarely passes 5%, so 30% is serious.
			sev := severityFor(m.MaxDeadRatio, 30, 20, 10)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: m.MaxDeadRatio}
		},
	},
	{
		ID: "high_avg_dead_ratio", Category: CategoryStorage, RelatedRoute: "/tables",
		Evaluate: func(m RawMetrics) *Hit {
			// 5-15% average dead ratio is normal background for active OLTP.
			sev := severityFor(m.AvgDeadRatio, 25, 15, 5)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: m.AvgDeadRatio}
		},
	},
	{
		ID: "many_bloated_tables", Category: CategoryStorage, RelatedRoute: "/tables",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.TablesHighBloat, 20, 10, 5)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.TablesHighBloat)}
		},
	},
	{
		ID: "replication_lag_time", Category: CategoryReplication, RelatedRoute: "/replication",
		Evaluate: func(m RawMetrics) *Hit {
			if m.ReplicaCount == 0 {
				return nil
			}

			sev := severityFor(m.MaxReplayLagSeconds, 30, 5, 1)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: m.MaxReplayLagSeconds}
		},
	},
	{
		ID: "replication_lag_bytes", Category: CategoryReplication, RelatedRoute: "/replication",
		Evaluate: func(m RawMetrics) *Hit {
			if m.ReplicaCount == 0 {
				return nil
			}

			mb := float64(m.MaxLagBytes) / (1024 * 1024)

			sev := severityFor(mb, 1024, 100, 10)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.MaxLagBytes)}
		},
	},
	{
		ID: "disconnected_replicas", Category: CategoryReplication, RelatedRoute: "/replication",
		Evaluate: func(m RawMetrics) *Hit {
			if m.DisconnectedReplicas == 0 {
				return nil
			}

			sev := SeverityMedium
			if m.DisconnectedReplicas >= 2 {
				sev = SeverityHigh
			}

			return &Hit{Severity: sev, MetricValue: float64(m.DisconnectedReplicas)}
		},
	},
	{
		// 150M = vacuum_freeze_table_age (aggressive freeze starts),
		// 200M = autovacuum_freeze_max_age (emergency autovacuum),
		// 1.6B = vacuum_failsafe_age (failsafe skips index cleanup).
		ID: "xid_wraparound_risk", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.MaxXidAge, xidFailsafeAge, xidFreezeMaxAge, xidFreezeTableAge)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.MaxXidAge)}
		},
	},
	{
		ID: "stale_vacuum", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			days := m.MaxOverdueVacuumAgeHours / 24

			// Age of the oldest table actually due for vacuum (the queue); tables under their autovacuum threshold never count.
			sev := severityFor(days, 60, 21, 7)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: m.MaxOverdueVacuumAgeHours}
		},
	},
	{
		// Tables eligible for autovacuum right now (dead-tuple or insert trigger, reloption-aware).
		ID: "vacuum_backlog", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.VacuumBacklogTables, 30, 15, 6)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.VacuumBacklogTables)}
		},
	},
	{
		ID: "tables_never_vacuumed", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.TablesNeverVacuumed, 5, 2, 1)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.TablesNeverVacuumed)}
		},
	},
	{
		ID: "autovacuum_disabled", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			if m.AutovacuumEnabled {
				return nil
			}

			return &Hit{Severity: SeverityHigh, MetricValue: 0}
		},
	},
	{
		// Without track_counts autovacuum can't decide which tables to clean, even if enabled.
		ID: "track_counts_disabled", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			if m.TrackCountsEnabled {
				return nil
			}

			return &Hit{Severity: SeverityHigh, MetricValue: 0}
		},
	},
	{
		ID: "tables_with_autovacuum_off", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			if m.TablesWithAutovacuumOff <= 0 {
				return nil
			}

			return &Hit{Severity: SeverityLow, MetricValue: float64(m.TablesWithAutovacuumOff)}
		},
	},
	{
		// Same thresholds as xid_wraparound_risk; cold tables are rated by their own freeze threshold, the worse tier wins.
		ID: "relfrozenxid_age_outlier", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.MaxRelfrozenxidAge, xidFailsafeAge, xidFreezeMaxAge, xidFreezeTableAge)

			if cold := coldFreezeSeverity(m); cold != "" && severityRank(cold) < severityRank(sev) {
				return &Hit{
					Severity:    cold,
					MetricValue: float64(m.ColdMaxRelfrozenxidAge),
					Context:     map[string]any{"cold": true, "freeze_ratio": math.Round(m.ColdFreezeRatio*100) / 100},
				}
			}

			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.MaxRelfrozenxidAge)}
		},
	},
	{
		ID: "cold_tables_maintenance", Category: CategoryMaintenance, RelatedRoute: "/maintenance", Advisory: true,
		Evaluate: func(m RawMetrics) *Hit {
			if m.Cold == nil || len(m.Cold.Tables) == 0 {
				return nil
			}

			return &Hit{
				Severity:    SeverityLow,
				MetricValue: float64(len(m.Cold.Tables) + m.Cold.More),
				Context:     m.Cold.context(),
			}
		},
	},
	{
		// A long-running transaction holding the horizon blocks vacuum even on healthy tables.
		ID: "horizon_lag_xids", Category: CategoryHorizon, RelatedRoute: "/queries",
		Evaluate: func(m RawMetrics) *Hit {
			lag := float64(m.HorizonLagXids)

			sev := severityFor(lag, 100_000_000, 10_000_000, 1_000_000)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: lag, Database: m.HorizonDatabase}
		},
	},
	{
		// Needs a minimum sample (10 checkpoints) to avoid noise on freshly started instances.
		ID: "requested_checkpoint_ratio", Category: CategoryWalCheckpoint, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			total := m.TimedCheckpoints + m.RequestedCheckpoints
			if total < 10 {
				return nil
			}

			ratio := float64(m.RequestedCheckpoints) / float64(total)

			// The counter mixes WAL-driven checkpoints with ones requested by a command.
			sev := severityFor(ratio, 0.20, 0.10, 0.05)
			if sev == "" {
				return nil
			}

			return &Hit{
				Severity:    sev,
				MetricValue: ratio,
				Context: map[string]any{
					"timed":     m.TimedCheckpoints,
					"requested": m.RequestedCheckpoints,
				},
			}
		},
	},
	{
		ID: "track_io_timing_disabled", Category: CategoryPerformance, RelatedRoute: "/settings",
		Evaluate: func(m RawMetrics) *Hit {
			if m.TrackIoTimingEnabled {
				return nil
			}

			return &Hit{Severity: SeverityLow, MetricValue: 0}
		},
	},

	{
		ID: "active_lock_waiters", Category: CategoryLocks, RelatedRoute: "/locks",
		Evaluate: func(m RawMetrics) *Hit {
			// A healthy DB almost always has 0 waiters.
			sev := severityFor(m.ActiveLockWaiters, 10, 3, 1)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.ActiveLockWaiters)}
		},
	},
	{
		ID: "longest_lock_wait_seconds", Category: CategoryLocks, RelatedRoute: "/locks",
		Evaluate: func(m RawMetrics) *Hit {
			sec := m.LongestLockWaitSeconds

			sev := severityFor(sec, 60, 30, 10)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: sec}
		},
	},
	{
		// Counts each ungranted pg_locks row, not blocked processes (one process may wait for several locks).
		ID: "ungranted_locks", Category: CategoryLocks, RelatedRoute: "/locks",
		Evaluate: func(m RawMetrics) *Hit {
			// Healthy OLTP keeps ungranted = 0 almost always.
			sev := severityFor(m.UngrantedLocks, 15, 5, 2)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.UngrantedLocks)}
		},
	},
	{
		// Cumulative counter since the pg_stat_database reset; context.stats_reset helps interpret it.
		ID: "deadlocks_rate", Category: CategoryLocks, RelatedRoute: "/locks",
		Evaluate: func(m RawMetrics) *Hit {
			// Without per-day normalisation any threshold above 0 depends on uptime, so LOW only.
			if m.DeadlocksTotal <= 0 {
				return nil
			}

			return &Hit{Severity: SeverityLow, MetricValue: float64(m.DeadlocksTotal)}
		},
	},
	{
		// Total pg_locks rows vs max_locks_per_transaction × max_connections; near the limit
		// lock acquisition fails with "out of shared memory".
		ID: "lock_pool_saturation", Category: CategoryLocks, RelatedRoute: "/locks",
		Evaluate: func(m RawMetrics) *Hit {
			if m.MaxLocksPerTransaction <= 0 || m.MaxConnections <= 0 {
				return nil
			}

			capacity := float64(m.MaxLocksPerTransaction) * float64(m.MaxConnections)
			if capacity <= 0 {
				return nil
			}

			ratio := float64(m.HeavyweightLocksTotal) / capacity

			sev := severityFor(ratio, 0.8, 0.6, 0.5)
			if sev == "" {
				return nil
			}

			return &Hit{
				Severity:    sev,
				MetricValue: ratio,
				Context: map[string]any{
					"total":    m.HeavyweightLocksTotal,
					"capacity": int64(capacity),
				},
			}
		},
	},

	{
		// Healthy OLTP usually keeps the HOT ratio above 0.8.
		ID: "low_hot_update_ratio", Category: CategoryStorage, RelatedRoute: "/tables",
		Evaluate: func(m RawMetrics) *Hit {
			r := m.HotUpdateRatio

			// Below half-HOT most UPDATEs allocate fresh tuples and update every index.
			sev := severityForBelow(r, 0.50, 0.65, 0.80)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: r}
		},
	},
	{
		// Only meaningful on PG 16+; the 170000/ template returns 0 on older versions, so the rule stays silent.
		ID: "high_newpage_update_ratio", Category: CategoryStorage, RelatedRoute: "/tables",
		Evaluate: func(m RawMetrics) *Hit {
			r := m.NewpageUpdateRatio

			sev := severityFor(r, 0.20, 0.10, 0.05)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: r}
		},
	},
	{
		ID: "stale_planner_stats", Category: CategoryMaintenance, RelatedRoute: "/maintenance",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.StalePlannerStatsTables, 10, 5, 3)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: float64(m.StalePlannerStatsTables)}
		},
	},
	{
		// wal_level=minimal forbids streaming replication.
		ID: "wal_level_minimal_with_replicas", Category: CategoryWalCheckpoint, RelatedRoute: "/replication",
		Evaluate: func(m RawMetrics) *Hit {
			if m.WalLevel != "minimal" || m.ReplicaCount == 0 {
				return nil
			}

			return &Hit{
				Severity:    SeverityHigh,
				MetricValue: float64(m.ReplicaCount),
				Context:     map[string]any{"replicas": m.ReplicaCount},
			}
		},
	},
	{
		// Skipped on managed platforms where wal_level is not user-configurable.
		ID: "wal_level_logical_without_publications", Category: CategoryWalCheckpoint, RelatedRoute: "/replication",
		Evaluate: func(m RawMetrics) *Hit {
			if m.WalLevel != "logical" || m.LogicalSlotsActive > 0 || m.WalLevelManaged {
				return nil
			}

			return &Hit{Severity: SeverityLow, MetricValue: 0}
		},
	},

	// === Metrics-backed only (host/pooler saturation, data integrity) ===
	{
		// Any non-zero rate is critical and also drives the score floor.
		ID: "checksum_failures", Category: CategoryStorage, RelatedRoute: "/home",
		Evaluate: func(m RawMetrics) *Hit {
			if m.ChecksumFailuresRate <= 0 {
				return nil
			}

			return &Hit{Severity: SeverityHigh, MetricValue: m.ChecksumFailuresRate}
		},
	},
	{
		// 15-min load average per vCPU; > 1 means the run queue exceeds the cores.
		ID: "host_cpu_saturation", Category: CategoryConnections, RelatedRoute: "/queries",
		Evaluate: func(m RawMetrics) *Hit {
			if m.NumVCPU <= 0 {
				return nil
			}

			sat := m.LoadAvg15 / m.NumVCPU

			sev := severityFor(sat, 4, 2, 1)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: sat}
		},
	},
	{
		ID: "pooler_saturation", Category: CategoryConnections, RelatedRoute: "/connections",
		Evaluate: func(m RawMetrics) *Hit {
			if m.PoolerPoolSize <= 0 {
				return nil
			}

			sat := m.PoolerServerConns / m.PoolerPoolSize

			sev := severityFor(sat, 0.8, 0.6, 0.5)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: sat}
		},
	},
	{
		// Rule-only: the critical floor handles near-overflow. Fed by the metrics datasource or the schema-lint
		// report, so it fires in both scoring modes.
		ID: "sequence_exhaustion", Category: CategoryStorage, RelatedRoute: "/schema-lint",
		Evaluate: func(m RawMetrics) *Hit {
			// Severity comes from the schema-lint classifier so both share thresholds. It can differ by one step:
			// the page raises the level for an int4-owned sequence, the ratio here has no column type.
			level, found := schemalint.LevelForFreePct(freePctOf(m.SequenceExhaustionMax), m.SequenceThresholds)
			if !found {
				return nil
			}

			return &Hit{Severity: severityForLevel(level), MetricValue: m.SequenceExhaustionMax}
		},
	},
	{
		// Metrics-only; compared to this instance's own seasonal baseline.
		ID: "latency_regression", Category: CategoryPerformance, RelatedRoute: "/queries",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.LatencyRegressionRatio, 6, 3, 1.5)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: m.LatencyRegressionRatio}
		},
	},
	{
		// Metrics-only; a rise in tuples read by seq scans signals unused indexes or stale planner stats.
		ID: "seq_scan_regression", Category: CategoryPerformance, RelatedRoute: "/indexes-usage",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.SeqScanRegressionRatio, 6, 3, 1.5)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: m.SeqScanRegressionRatio}
		},
	},
	{
		// Metrics-only; >=90% also drives the critical floor.
		ID: "host_disk_space", Category: CategoryStorage, RelatedRoute: "/tables",
		Evaluate: func(m RawMetrics) *Hit {
			sev := severityFor(m.DiskUsedRatio, diskUsedCritical, 0.80, 0.70)
			if sev == "" {
				return nil
			}

			return &Hit{Severity: sev, MetricValue: m.DiskUsedRatio}
		},
	},
}

// Thresholds descend (higher value = worse); "" when below all of them.
func severityFor[T cmp.Ordered](v, high, med, low T) Severity {
	switch {
	case v >= high:
		return SeverityHigh
	case v >= med:
		return SeverityMedium
	case v >= low:
		return SeverityLow
	default:
		return ""
	}
}

// Thresholds ascend (high < med < low); lower value = worse.
func severityForBelow[T cmp.Ordered](v, high, med, low T) Severity {
	switch {
	case v < high:
		return SeverityHigh
	case v < med:
		return SeverityMedium
	case v < low:
		return SeverityLow
	default:
		return ""
	}
}
