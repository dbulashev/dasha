package health

import (
	"math"

	"github.com/dbulashev/dasha/internal/schemalint"
)

// RawMetrics contains raw metrics collected from PostgreSQL for health score calculation.
type RawMetrics struct {
	// Standbys cannot run autovacuum/ANALYZE, so the maintenance category is
	// dropped from the score and its rules are hidden from recommendations.
	InRecovery bool

	// The per-database signals below (cache hit, dead tuples, vacuum queue, HOT)
	// describe it, so their recommendations name it instead of the instance.
	Database string

	// Time-series signals are datasource aggregates over the whole instance, not
	// facts about Database; metricsInstanceWideRules drop the attribution.
	// Catalog facts overlaid from the SQL snapshot keep theirs.
	MetricsInstanceWide bool

	// metricsInstanceWideRules whose input came from the per-database SQL snapshot,
	// so they keep Database attribution. Fill via MarkSnapshotBacked.
	SnapshotBackedRules map[string]bool

	TotalConnections  int
	ActiveConnections int
	IdleInTransaction int
	// pg_stat_activity is instance-wide, so these are usually not Database.
	IdleInTransactionDatabase  string
	LongestTransactionSeconds  float64
	LongestTransactionDatabase string
	MaxConnections             int

	CacheHitRatio        float64
	CacheSampleBlocks    int64
	TrackIoTimingEnabled bool

	MaxDeadRatio    float64
	AvgDeadRatio    float64
	TablesHighBloat int

	ReplicaCount         int
	MaxReplayLagSeconds  float64
	MaxLagBytes          int64
	DisconnectedReplicas int

	MaxXidAge                int64
	VacuumBacklogTables      int     // tables currently eligible for autovacuum (queue depth)
	MaxOverdueVacuumAgeHours float64 // oldest vacuum among queued tables
	TablesNeverVacuumed      int
	AutovacuumEnabled        bool
	TrackCountsEnabled       bool
	TablesWithAutovacuumOff  int
	MaxRelfrozenxidAge       int64
	ColdMaxRelfrozenxidAge   int64
	ColdFreezeRatio          float64 // age(relfrozenxid) / effective autovacuum_freeze_max_age
	// Cold is read only for recommendations; nil when unavailable.
	Cold *ColdFacts

	HorizonLagXids  int64
	HorizonDatabase string

	TimedCheckpoints     int64
	RequestedCheckpoints int64

	ActiveLockWaiters      int
	LongestLockWaitSeconds float64
	UngrantedLocks         int
	DeadlocksTotal         int64
	HeavyweightLocksTotal  int
	MaxLocksPerTransaction int

	HotUpdateRatio          float64
	NewpageUpdateRatio      float64
	StalePlannerStatsTables int
	WalLevel                string
	LogicalSlotsActive      int
	// Platform-fixed wal_level (e.g. Yandex MDB forces logical): the wasted-overhead
	// rule would nag about a setting the user cannot change.
	WalLevelManaged bool

	// Percent of values still free at which a sequence becomes a problem; nil means
	// defaults. Shared with the Schema Checks page.
	SequenceThresholds map[string]float64

	// Metrics-backed only (host/pooler saturation, data integrity). The SQL
	// snapshot leaves these zero, which reads as "absent" and stays neutral.
	LoadAvg15              float64 // host 15-min load average
	NumVCPU                float64 // host CPU count (saturation = load / vcpu)
	PoolerServerConns      float64 // active server-side pooler connections
	PoolerPoolSize         float64 // configured pool capacity
	ChecksumFailuresRate   float64 // data-page checksum failures per window (>0 = critical)
	SequenceExhaustionMax  float64 // worst sequence usage ratio (0..1; near 1 = ID overflow)
	LatencyRegressionRatio float64 // current latency / seasonal baseline (0 = absent; >1 = regressed)
	SeqScanRegressionRatio float64 // current seq-scan rate / seasonal baseline (0 = absent; >1 = regressed)
	DiskUsedRatio          float64 // host disk used/total (0..1; 0 = absent; >=0.90 = critical)
}

func (m *RawMetrics) MarkSnapshotBacked(ruleIDs ...string) {
	if m.SnapshotBackedRules == nil {
		m.SnapshotBackedRules = make(map[string]bool, len(ruleIDs))
	}

	for _, id := range ruleIDs {
		m.SnapshotBackedRules[id] = true
	}
}

type CategoryResult struct {
	Name    Category           `json:"name"`
	Score   float64            `json:"score"`
	Weight  float64            `json:"weight"`
	Penalty float64            `json:"penalty"`
	Details map[string]float64 `json:"details"`
}

type Result struct {
	Score          float64          `json:"score"`
	Categories     []CategoryResult `json:"categories"`
	HasReplication bool             `json:"has_replication"`
	InRecovery     bool             `json:"in_recovery"`
}

// Default category weights, sum to 1.00.
const (
	weightConnections   = 0.15
	weightPerformance   = 0.15
	weightStorage       = 0.10
	weightReplication   = 0.15
	weightMaintenance   = 0.15
	weightHorizon       = 0.10
	weightWalCheckpoint = 0.10
	weightLocks         = 0.10
)

// Transaction-ID age thresholds shared by the maintenance penalty curve, the xid
// wraparound rules and the critical score ceiling:
//   - xidFreezeTableAge  vacuum_freeze_table_age default: VACUUM starts freezing whole tables.
//   - xidFreezeMaxAge    autovacuum_freeze_max_age default: forced anti-wraparound autovacuum.
//   - xidFailsafeAge     vacuum_failsafe_age default: VACUUM skips index cleanup.
//   - xidShutdownAge     ~2^31 less a safety margin: the server refuses new XIDs.
const (
	xidFreezeTableAge int64 = 150_000_000
	xidFreezeMaxAge   int64 = 200_000_000
	xidFailsafeAge    int64 = 1_600_000_000
	xidShutdownAge    int64 = 2_100_000_000
)

// Caps the overall score on a catastrophic condition. 30 is in the frontend's red
// band (< 40); a weighted average would dilute it (wraparound moves maintenance by
// ~15 points at most).
const criticalScoreCeiling = 30.0

// A full data volume stops writes, so it clamps the score on any role.
const diskUsedCritical = 0.90

func Calculate(m RawMetrics) Result {
	return CalculateWithWeights(m, DefaultWeights())
}

// Invalid weights (NaN, Inf, negative, zero sum) fall back to DefaultWeights.
//
// Categories with no signal are dropped and their weight is redistributed proportionally:
//   - replication: no replicas
//   - maintenance: standby, where autovacuum/ANALYZE cannot run
func CalculateWithWeights(m RawMetrics, w Weights) Result {
	hasReplication := m.ReplicaCount > 0

	if err := w.Validate(); err != nil {
		w = DefaultWeights()
	}

	w = w.Normalize()

	categories := []CategoryResult{
		penaltyConnections(m),
		penaltyPerformance(m),
		penaltyStorage(m),
		penaltyReplication(m),
		penaltyMaintenance(m),
		penaltyHorizon(m),
		penaltyWalCheckpoint(m),
		penaltyLocks(m),
	}

	// Applied before the weight drop so a standby's maintenance bumps get zeroed.
	applyInstanceAdjustments(categories, m)

	for i := range categories {
		categories[i].Weight = w.byCategory(categories[i].Name)
	}

	var dropped []Category
	if !hasReplication {
		dropped = append(dropped, CategoryReplication)
	}

	if m.InRecovery {
		dropped = append(dropped, CategoryMaintenance)
	}

	if len(dropped) > 0 {
		redistributeWeights(categories, dropped)
	}

	totalPenalty := 0.0
	for i := range categories {
		totalPenalty += categories[i].Penalty * categories[i].Weight
		categories[i].Score = 100 - categories[i].Penalty
	}

	score := math.Max(0, math.Min(100, 100-totalPenalty))

	if ceiling := criticalCeiling(m); ceiling < score {
		score = ceiling
	}

	return Result{
		Score:          math.Round(score*10) / 10,
		Categories:     categories,
		HasReplication: hasReplication,
		InRecovery:     m.InRecovery,
	}
}

func Floored(m RawMetrics) bool {
	return criticalCeiling(m) < 100
}

// Maintenance-class conditions are gated on !InRecovery: a standby inherits its
// frozen-xid horizon from the primary, so any action belongs there.
func criticalCeiling(m RawMetrics) float64 {
	// Data integrity catastrophe on any role, so checked before the recovery gate.
	if m.ChecksumFailuresRate > 0 {
		return criticalScoreCeiling
	}

	// A full data volume stops writes; also floors before the recovery gate.
	if m.DiskUsedRatio >= diskUsedCritical {
		return criticalScoreCeiling
	}

	if m.InRecovery {
		return 100
	}

	// The larger of datfrozenxid and relfrozenxid age; the latter also covers an
	// empty datfrozenxid metric.
	xidAge := max(m.MaxRelfrozenxidAge, m.MaxXidAge)

	if c := criticalXidCeiling(xidAge); c < 100 {
		return c
	}

	// Autovacuum off, or track_counts off (autovacuum is blind), lets dead tuples and
	// xid age grow unbounded.
	if !m.AutovacuumEnabled || !m.TrackCountsEnabled {
		return criticalScoreCeiling
	}

	// Writes stop on overflow; floors exactly where the schema checks call it an error.
	if level, found := schemalint.LevelForFreePct(freePctOf(m.SequenceExhaustionMax), m.SequenceThresholds); found &&
		level == schemalint.LevelError {
		return criticalScoreCeiling
	}

	return 100
}

// Mirrors low_hot_update_ratio's thresholds. Not in penaltyStorage: that is also fed
// zero-value metrics, where 0.0 means "not collected". The SQL returns 1.0 when no
// table has enough UPDATEs, so quiet databases stay unpenalised.
func hotUpdatePenalty(ratio float64) float64 {
	switch {
	case ratio < 0.50:
		return 30
	case ratio < 0.65:
		return 15
	case ratio < 0.80:
		return 5
	default:
		return 0
	}
}

// Shared with the per-DB path, where the instance-level GUC conditions do not apply.
func criticalXidCeiling(xidAge int64) float64 {
	if xidAge >= xidFailsafeAge {
		return criticalScoreCeiling
	}

	return 100
}

// Kept out of the shared penalty functions: those are reused for per-DB scoring with
// a zero-value RawMetrics, where a false bool or 0.0 HOT ratio would read as "broken".
// Magnitudes mirror the corresponding rule's severity (LOW ≈ 5, HIGH ≈ 80+).
func applyInstanceAdjustments(categories []CategoryResult, m RawMetrics) {
	// Maintenance: autovacuum / track_counts off are silent killers — the same
	// Saturated so the breakdown turns red to match the floored aggregate.
	if !m.AutovacuumEnabled {
		addPenalty(categories, CategoryMaintenance, 100)
	}

	if !m.TrackCountsEnabled {
		addPenalty(categories, CategoryMaintenance, 100)
	}

	// So a saturated bar reads as "autovacuum off" rather than the benign numbers next to it.
	setDetail(categories, CategoryMaintenance, "autovacuum_enabled", b2f(m.AutovacuumEnabled))
	setDetail(categories, CategoryMaintenance, "track_counts_enabled", b2f(m.TrackCountsEnabled))

	if !m.TrackIoTimingEnabled {
		addPenalty(categories, CategoryPerformance, 5)
	}

	setDetail(categories, CategoryPerformance, "track_io_timing_enabled", b2f(m.TrackIoTimingEnabled))

	// Metrics-only; 0 = absent, neutral.
	switch {
	case m.LatencyRegressionRatio >= 6:
		addPenalty(categories, CategoryPerformance, 50)
	case m.LatencyRegressionRatio >= 3:
		addPenalty(categories, CategoryPerformance, 30)
	case m.LatencyRegressionRatio >= 1.5:
		addPenalty(categories, CategoryPerformance, 10)
	}

	if m.LatencyRegressionRatio > 0 {
		setDetail(categories, CategoryPerformance, "latency_regression", math.Round(m.LatencyRegressionRatio*100)/100)
	}

	// Sequential-scan regression vs the seasonal baseline, same shape as latency.
	switch {
	case m.SeqScanRegressionRatio >= 6:
		addPenalty(categories, CategoryPerformance, 40)
	case m.SeqScanRegressionRatio >= 3:
		addPenalty(categories, CategoryPerformance, 25)
	case m.SeqScanRegressionRatio >= 1.5:
		addPenalty(categories, CategoryPerformance, 10)
	}

	if m.SeqScanRegressionRatio > 0 {
		setDetail(categories, CategoryPerformance, "seq_scan_regression", math.Round(m.SeqScanRegressionRatio*100)/100)
	}

	addPenalty(categories, CategoryStorage, hotUpdatePenalty(m.HotUpdateRatio))
	setDetail(categories, CategoryStorage, "hot_update_ratio", m.HotUpdateRatio)

	// Below the critical floor (>=90%) but already hurting; metrics-only, neutral at 0.
	switch {
	case m.DiskUsedRatio >= diskUsedCritical:
		addPenalty(categories, CategoryStorage, 80)
	case m.DiskUsedRatio >= 0.80:
		addPenalty(categories, CategoryStorage, 30)
	case m.DiskUsedRatio >= 0.70:
		addPenalty(categories, CategoryStorage, 10)
	}

	if m.DiskUsedRatio > 0 {
		setDetail(categories, CategoryStorage, "disk_used_ratio", math.Round(m.DiskUsedRatio*1000)/1000)
	}

	// Details is float64-only, so the condition is flagged by presence (1) and the
	// frontend renders the text.
	if m.WalLevel == "minimal" && m.ReplicaCount > 0 {
		addPenalty(categories, CategoryWalCheckpoint, 80) // HIGH: replicas can't stream
		setDetail(categories, CategoryWalCheckpoint, "wal_level_minimal_with_replicas", 1)
	}

	if m.WalLevel == "logical" && m.LogicalSlotsActive == 0 && !m.WalLevelManaged {
		addPenalty(categories, CategoryWalCheckpoint, 5) // LOW: wasted WAL overhead
		setDetail(categories, CategoryWalCheckpoint, "wal_level_logical_without_slots", 1)
	}

	// Metrics-only; neutral when absent. Better pressure signals than
	// total/max_connections on pooled setups.
	if m.NumVCPU > 0 {
		sat := m.LoadAvg15 / m.NumVCPU

		switch {
		case sat >= 4:
			addPenalty(categories, CategoryConnections, 60)
		case sat >= 2:
			addPenalty(categories, CategoryConnections, 30)
		case sat >= 1:
			addPenalty(categories, CategoryConnections, 10)
		}

		setDetail(categories, CategoryConnections, "host_load_per_vcpu", math.Round(sat*100)/100)
	}

	if m.PoolerPoolSize > 0 {
		sat := m.PoolerServerConns / m.PoolerPoolSize

		switch {
		case sat >= 0.8:
			addPenalty(categories, CategoryConnections, 30)
		case sat >= 0.6:
			addPenalty(categories, CategoryConnections, 15)
		case sat >= 0.5:
			addPenalty(categories, CategoryConnections, 5)
		}

		setDetail(categories, CategoryConnections, "pooler_saturation", math.Round(sat*1000)/1000)
	}

	// Rounded once after every addition so per-call rounding does not accumulate.
	for i := range categories {
		categories[i].Penalty = math.Round(categories[i].Penalty*10) / 10
	}
}

func addPenalty(categories []CategoryResult, name Category, delta float64) {
	for i := range categories {
		if categories[i].Name == name {
			categories[i].Penalty = math.Min(categories[i].Penalty+delta, 100)
			return
		}
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}

	return 0
}

func setDetail(categories []CategoryResult, name Category, key string, value float64) {
	for i := range categories {
		if categories[i].Name == name {
			if categories[i].Details == nil {
				categories[i].Details = map[string]float64{}
			}

			categories[i].Details[key] = value

			return
		}
	}
}

func redistributeWeights(categories []CategoryResult, drop []Category) {
	dropped := make(map[Category]bool, len(drop))
	for _, n := range drop {
		dropped[n] = true
	}

	var droppedSum, otherSum float64

	for _, c := range categories {
		if dropped[c.Name] {
			droppedSum += c.Weight
		} else {
			otherSum += c.Weight
		}
	}

	if droppedSum == 0 {
		return
	}

	// Zero the dropped categories even when otherSum == 0, or the early return below
	// would leave their weight driving the score.
	for i := range categories {
		if dropped[categories[i].Name] {
			categories[i].Weight = 0
			categories[i].Penalty = 0
		}
	}

	if otherSum == 0 {
		return
	}

	for i := range categories {
		if !dropped[categories[i].Name] {
			categories[i].Weight += droppedSum * (categories[i].Weight / otherSum)
		}
	}
}

func penaltyConnections(m RawMetrics) CategoryResult {
	if m.MaxConnections == 0 {
		return CategoryResult{Name: CategoryConnections, Weight: weightConnections, Details: map[string]float64{}}
	}

	ratio := float64(m.TotalConnections) / float64(m.MaxConnections)
	penalty := 0.0

	switch {
	case ratio > 0.95:
		penalty = 70 + (ratio-0.95)/0.05*30
	case ratio > 0.80:
		penalty = 30 + (ratio-0.80)/0.15*40
	case ratio > 0.60:
		penalty = (ratio - 0.60) / 0.20 * 30
	}

	idlePenalty := math.Min(float64(m.IdleInTransaction)*5, 30)
	penalty += idlePenalty

	if m.LongestTransactionSeconds > 300 {
		txPenalty := math.Min((m.LongestTransactionSeconds-300)/60*5, 20)
		penalty += txPenalty
	}

	penalty = math.Min(penalty, 100)

	return CategoryResult{
		Name:    CategoryConnections,
		Weight:  weightConnections,
		Penalty: math.Round(penalty*10) / 10,
		Details: map[string]float64{
			"connection_ratio":            math.Round(ratio*1000) / 1000,
			"idle_in_transaction":         float64(m.IdleInTransaction),
			"longest_transaction_seconds": m.LongestTransactionSeconds,
		},
	}
}

// Below this block traffic the ratio is noise: first (cold) reads of a few tiny
// tables dominate it.
const minCacheSampleBlocks = 50_000

// Zero means no sample was taken (metrics mode carries the ratio alone), and an
// idle database reads no blocks but reports 100, so only a non-zero sample below
// the floor is skipped.
func cacheHitRatioMeaningful(m RawMetrics) bool {
	return m.CacheSampleBlocks == 0 || m.CacheSampleBlocks >= minCacheSampleBlocks
}

func penaltyPerformance(m RawMetrics) CategoryResult {
	penalty := 0.0

	// Aligned with low_cache_hit_ratio rule thresholds; OLAP workloads with cold cache
	// should not be penalised indiscriminately.
	switch {
	case !cacheHitRatioMeaningful(m):
		penalty = 0
	case m.CacheHitRatio >= 95:
		penalty = 0
	case m.CacheHitRatio >= 90:
		penalty = (95 - m.CacheHitRatio) / 5 * 20
	case m.CacheHitRatio >= 85:
		penalty = 20 + (90-m.CacheHitRatio)/5*30
	default:
		penalty = 50 + (85-m.CacheHitRatio)/10*50
	}

	penalty = math.Min(penalty, 100)

	details := map[string]float64{"cache_hit_ratio": m.CacheHitRatio}
	// Explains a low ratio next to a clean score.
	if !cacheHitRatioMeaningful(m) {
		details["cache_sample_blocks"] = float64(m.CacheSampleBlocks)
	}

	return CategoryResult{
		Name:    CategoryPerformance,
		Weight:  weightPerformance,
		Penalty: math.Round(penalty*10) / 10,
		Details: details,
	}
}

func penaltyStorage(m RawMetrics) CategoryResult {
	penalty := 0.0

	// Aligned with high_max_dead_ratio (30/20/10) and high_avg_dead_ratio (25/15/5).
	switch {
	case m.MaxDeadRatio > 30:
		penalty = 40
	case m.MaxDeadRatio > 20:
		penalty = 20 + (m.MaxDeadRatio-20)/10*20
	default:
		penalty = m.MaxDeadRatio / 20 * 20
	}

	if m.AvgDeadRatio > 15 {
		penalty += math.Min((m.AvgDeadRatio-15)*2, 30)
	}

	if m.TablesHighBloat > 5 {
		penalty += math.Min(float64(m.TablesHighBloat)*3, 30)
	}

	// high_newpage_update_ratio rule. 0 on PG < 16 (column absent), so it stays silent.
	switch {
	case m.NewpageUpdateRatio > 0.20:
		penalty += 20
	case m.NewpageUpdateRatio > 0.10:
		penalty += 10
	case m.NewpageUpdateRatio > 0.05:
		penalty += 5
	}

	penalty = math.Min(penalty, 100)

	return CategoryResult{
		Name:    CategoryStorage,
		Weight:  weightStorage,
		Penalty: math.Round(penalty*10) / 10,
		Details: map[string]float64{
			"max_dead_ratio":       m.MaxDeadRatio,
			"avg_dead_ratio":       m.AvgDeadRatio,
			"tables_high_bloat":    float64(m.TablesHighBloat),
			"newpage_update_ratio": m.NewpageUpdateRatio,
		},
	}
}

func penaltyReplication(m RawMetrics) CategoryResult {
	if m.ReplicaCount == 0 {
		return CategoryResult{
			Name:    CategoryReplication,
			Weight:  weightReplication,
			Penalty: 0,
			Details: map[string]float64{
				"replica_count": 0,
			},
		}
	}

	penalty := 0.0

	switch {
	case m.MaxReplayLagSeconds > 30:
		penalty = 50
	case m.MaxReplayLagSeconds > 5:
		penalty = 10 + (m.MaxReplayLagSeconds-5)/25*40
	case m.MaxReplayLagSeconds > 1:
		penalty = (m.MaxReplayLagSeconds - 1) / 4 * 10
	}

	lagMB := float64(m.MaxLagBytes) / (1024 * 1024)
	if lagMB > 100 {
		penalty += math.Min(lagMB/10, 30)
	}

	if m.DisconnectedReplicas > 0 {
		penalty += math.Min(float64(m.DisconnectedReplicas)*30, 60)
	}

	penalty = math.Min(penalty, 100)

	return CategoryResult{
		Name:    CategoryReplication,
		Weight:  weightReplication,
		Penalty: math.Round(penalty*10) / 10,
		Details: map[string]float64{
			"replica_count":          float64(m.ReplicaCount),
			"max_replay_lag_seconds": m.MaxReplayLagSeconds,
			"max_lag_bytes":          float64(m.MaxLagBytes),
			"disconnected_replicas":  float64(m.DisconnectedReplicas),
		},
	}
}

func penaltyMaintenance(m RawMetrics) CategoryResult {
	penalty := 0.0

	// Worse of datfrozenxid and relfrozenxid age (relfrozenxid_age_outlier rule).
	// Continuous and monotonic: 200M (emergency autovacuum) → 0, 1.6B (failsafe) → 80,
	// 2.1B (shutdown) → 100.
	xidAge := max(m.MaxRelfrozenxidAge, m.MaxXidAge)

	switch {
	case xidAge > xidFailsafeAge:
		penalty = 80 + math.Min(float64(xidAge-xidFailsafeAge)/float64(xidShutdownAge-xidFailsafeAge)*20, 20)
	case xidAge > xidFreezeMaxAge:
		penalty = float64(xidAge-xidFreezeMaxAge) / float64(xidFailsafeAge-xidFreezeMaxAge) * 80
	}

	// Oldest vacuum among queued tables, aligned with stale_vacuum (7/21/60 days =
	// 168/504/1440 h). Middle tier capped at 30 to stay monotonic at 1440 h
	// (15 + 19.5 = 34.5 would dip back to 30).
	if m.MaxOverdueVacuumAgeHours > 1440 { // 60 days
		penalty += 30
	} else if m.MaxOverdueVacuumAgeHours > 504 { // 21 days
		penalty += math.Min(15+(m.MaxOverdueVacuumAgeHours-504)/24*0.5, 30)
	} else if m.MaxOverdueVacuumAgeHours > 168 { // 7 days
		penalty += (m.MaxOverdueVacuumAgeHours - 168) / 24 * 1
	}

	// Tolerate a handful of queued tables (autovacuum picks them up within a naptime
	// cycle), then penalise per table.
	if m.VacuumBacklogTables > 5 {
		penalty += math.Min(float64(m.VacuumBacklogTables-5)*1.5, 15)
	}

	if m.TablesNeverVacuumed > 0 {
		penalty += math.Min(float64(m.TablesNeverVacuumed)*5, 20)
	}

	// Both are 0 under per-DB scoring, which does not collect them, so they stay neutral.
	if m.TablesWithAutovacuumOff > 0 {
		penalty += math.Min(float64(m.TablesWithAutovacuumOff)*3, 15)
	}

	if m.StalePlannerStatsTables > 0 {
		penalty += math.Min(float64(m.StalePlannerStatsTables)*2, 15)
	}

	penalty = math.Min(penalty, 100)

	return CategoryResult{
		Name:    CategoryMaintenance,
		Weight:  weightMaintenance,
		Penalty: math.Round(penalty*10) / 10,
		Details: map[string]float64{
			"max_xid_age":                  float64(m.MaxXidAge),
			"max_relfrozenxid_age":         float64(m.MaxRelfrozenxidAge),
			"vacuum_backlog_tables":        float64(m.VacuumBacklogTables),
			"max_overdue_vacuum_age_hours": m.MaxOverdueVacuumAgeHours,
			"tables_never_vacuumed":        float64(m.TablesNeverVacuumed),
			"tables_with_autovacuum_off":   float64(m.TablesWithAutovacuumOff),
			"stale_planner_stats_tables":   float64(m.StalePlannerStatsTables),
		},
	}
}

// Thresholds mirror the horizon_lag_xids rule: 1M / 10M / 100M xids.
func penaltyHorizon(m RawMetrics) CategoryResult {
	lag := float64(m.HorizonLagXids)
	penalty := 0.0

	switch {
	case lag > 100_000_000:
		penalty = 70 + math.Min((lag-100_000_000)/100_000_000*30, 30)
	case lag > 10_000_000:
		penalty = 30 + (lag-10_000_000)/90_000_000*40
	case lag > 1_000_000:
		penalty = (lag - 1_000_000) / 9_000_000 * 30
	}

	penalty = math.Min(penalty, 100)

	return CategoryResult{
		Name:    CategoryHorizon,
		Weight:  weightHorizon,
		Penalty: math.Round(penalty*10) / 10,
		Details: map[string]float64{
			"horizon_lag_xids": lag,
		},
	}
}

// Needs at least 10 checkpoints to avoid false positives on fresh servers.
func penaltyWalCheckpoint(m RawMetrics) CategoryResult {
	total := m.TimedCheckpoints + m.RequestedCheckpoints
	ratio := 0.0
	penalty := 0.0

	if total >= 10 {
		ratio = float64(m.RequestedCheckpoints) / float64(total)

		// Aligned with requested_checkpoint_ratio rule (0.20 / 0.10 / 0.05).
		switch {
		case ratio > 0.20:
			penalty = 70 + math.Min((ratio-0.20)/0.30*30, 30)
		case ratio > 0.10:
			penalty = 30 + (ratio-0.10)/0.10*40
		case ratio > 0.05:
			penalty = (ratio - 0.05) / 0.05 * 30
		}
	}

	penalty = math.Min(penalty, 100)

	return CategoryResult{
		Name:    CategoryWalCheckpoint,
		Weight:  weightWalCheckpoint,
		Penalty: math.Round(penalty*10) / 10,
		Details: map[string]float64{
			"requested_checkpoint_ratio": math.Round(ratio*10000) / 10000,
			"timed_checkpoints":          float64(m.TimedCheckpoints),
			"requested_checkpoints":      float64(m.RequestedCheckpoints),
		},
	}
}

// Thresholds mirror the locks rules.
func penaltyLocks(m RawMetrics) CategoryResult {
	penalty := 0.0

	// Rule thresholds 1 / 3 / 10 (LOW / MED / HIGH) → ~10 / 30 / 60 points.
	switch {
	case m.ActiveLockWaiters >= 10:
		penalty += 60
	case m.ActiveLockWaiters >= 3:
		penalty += 30
	case m.ActiveLockWaiters >= 1:
		penalty += 10
	}

	// Seconds: 10 / 30 / 60 → up to 40 points.
	switch {
	case m.LongestLockWaitSeconds > 60:
		penalty += 40
	case m.LongestLockWaitSeconds > 30:
		penalty += 20
	case m.LongestLockWaitSeconds > 10:
		penalty += 5
	}

	// Rule thresholds 2 / 5 / 15 (LOW / MED / HIGH) → up to 30 points.
	switch {
	case m.UngrantedLocks >= 15:
		penalty += 30
	case m.UngrantedLocks >= 5:
		penalty += 15
	case m.UngrantedLocks >= 2:
		penalty += 5
	}

	// pg_locks rows / (max_locks_per_transaction * max_connections).
	saturation := 0.0

	if m.MaxLocksPerTransaction > 0 && m.MaxConnections > 0 {
		capacity := float64(m.MaxLocksPerTransaction) * float64(m.MaxConnections)
		if capacity > 0 {
			saturation = float64(m.HeavyweightLocksTotal) / capacity
		}

		switch {
		case saturation > 0.8:
			penalty += 30
		case saturation > 0.6:
			penalty += 15
		case saturation > 0.5:
			penalty += 5
		}
	}

	// Absolute count since stats_reset; capped at 20 so a few historical deadlocks
	// do not dominate.
	switch {
	case m.DeadlocksTotal >= 100:
		penalty += 20
	case m.DeadlocksTotal >= 10:
		penalty += 10
	case m.DeadlocksTotal >= 1:
		penalty += 3
	}

	penalty = math.Min(penalty, 100)

	return CategoryResult{
		Name:    CategoryLocks,
		Weight:  weightLocks,
		Penalty: math.Round(penalty*10) / 10,
		Details: map[string]float64{
			"active_lock_waiters":       float64(m.ActiveLockWaiters),
			"longest_lock_wait_seconds": m.LongestLockWaitSeconds,
			"ungranted_locks":           float64(m.UngrantedLocks),
			"deadlocks_total":           float64(m.DeadlocksTotal),
			"heavyweight_locks":         float64(m.HeavyweightLocksTotal),
			"lock_pool_saturation":      math.Round(saturation*10000) / 10000,
		},
	}
}
