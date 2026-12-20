package healthscore

import (
	"github.com/dbulashev/dasha/internal/dto"
	"github.com/dbulashev/dasha/internal/health"
	"github.com/dbulashev/dasha/internal/metrics"
)

// Writes only the catalog facts the collector leaves neutral; time-series fields
// keep their metrics values. Otherwise catalog-only rules stop firing with a datasource.
func overlayCatalogFacts(raw *health.RawMetrics, m *dto.HealthScoreMetrics) {
	raw.InRecovery = m.InRecovery
	raw.Database = m.Database

	raw.LongestTransactionSeconds = m.LongestTransactionSeconds

	// pg_stat_activity only; the datasource never carries it.
	raw.LongestTransactionDatabase = m.LongestTransactionDatabase
	raw.IdleInTransactionDatabase = m.IdleInTransactionDatabase

	raw.TrackIoTimingEnabled = m.TrackIoTimingEnabled

	raw.TablesHighBloat = m.TablesHighBloat
	raw.NewpageUpdateRatio = m.NewpageUpdateRatio

	// The vacuum queue has no metrics signal; without it both vacuum rules drop
	// out in metrics mode.
	raw.VacuumBacklogTables = m.VacuumBacklogTables
	raw.MaxOverdueVacuumAgeHours = m.MaxOverdueVacuumAgeHours
	raw.TablesNeverVacuumed = m.TablesNeverVacuumed
	raw.TablesWithAutovacuumOff = m.TablesWithAutovacuumOff
	raw.MaxRelfrozenxidAge = m.MaxRelfrozenxidAge
	raw.ColdMaxRelfrozenxidAge = m.ColdMaxRelfrozenxidAge
	raw.ColdFreezeRatio = m.ColdFreezeRatio
	raw.StalePlannerStatsTables = m.StalePlannerStatsTables
	raw.AutovacuumEnabled = m.AutovacuumEnabled
	raw.TrackCountsEnabled = m.TrackCountsEnabled

	raw.HorizonLagXids = m.HorizonLagXids
	raw.HorizonDatabase = m.HorizonDatabase

	raw.WalLevel = m.WalLevel
	raw.LogicalSlotsActive = m.LogicalSlotsActive

	raw.LongestLockWaitSeconds = m.LongestLockWaitSeconds
	raw.HeavyweightLocksTotal = m.HeavyweightLocksTotal
	raw.MaxLocksPerTransaction = m.MaxLocksPerTransaction
}

// ToRawMetrics seeds absent signals with healthy-reading values, so partial
// coverage would score green; with only the node/pooler role resolved matched > 0
// still holds and the degraded flag never trips.
func overlaySignalGaps(raw *health.RawMetrics, m *dto.HealthScoreMetrics, sig metrics.Signals) {
	// The five below feed metricsInstanceWideRules, which drop the database name;
	// snapshot values are per-database, so a rule fed from here must keep it.
	if !sig.Has(metrics.SigCacheHitRatio) {
		raw.CacheHitRatio = m.CacheHitRatio
		raw.CacheSampleBlocks = m.CacheSampleBlocks
		raw.MarkSnapshotBacked("low_cache_hit_ratio")
	}

	if !sig.Has(metrics.SigMaxDeadRatio) {
		raw.MaxDeadRatio = m.MaxDeadRatio
		raw.MarkSnapshotBacked("high_max_dead_ratio")
	}

	if !sig.Has(metrics.SigAvgDeadRatio) {
		raw.AvgDeadRatio = m.AvgDeadRatio
		raw.MarkSnapshotBacked("high_avg_dead_ratio")
	}

	if !sig.Has(metrics.SigHotUpdateRatio) {
		raw.HotUpdateRatio = m.HotUpdateRatio
		raw.MarkSnapshotBacked("low_hot_update_ratio")
	}

	if !sig.Has(metrics.SigXactsLeftWrap) {
		raw.MaxXidAge = m.MaxXidAge
		raw.MarkSnapshotBacked("xid_wraparound_risk")
	}

	if !sig.Has(metrics.SigDeadlocksTotal) {
		raw.DeadlocksTotal = m.DeadlocksTotal
	}

	if !sig.Has(metrics.SigLocksNotGranted) {
		raw.UngrantedLocks = m.UngrantedLocks
	}

	if !sig.Has(metrics.SigActiveLockWaiters) {
		raw.ActiveLockWaiters = m.ActiveLockWaiters
	}

	if !sig.Has(metrics.SigTotalConns) {
		raw.TotalConnections = m.TotalConnections
	}

	if !sig.Has(metrics.SigActiveConns) {
		raw.ActiveConnections = m.ActiveConnections
	}

	if !sig.Has(metrics.SigIdleInTx) {
		raw.IdleInTransaction = m.IdleInTransaction
	}

	if !sig.Has(metrics.SigMaxConns) {
		raw.MaxConnections = m.MaxConnections
	}

	if !sig.Has(metrics.SigTimedCheckpoints) {
		raw.TimedCheckpoints = m.TimedCheckpoints
	}

	if !sig.Has(metrics.SigRequestedCheckpoints) {
		raw.RequestedCheckpoints = m.RequestedCheckpoints
	}

	// ToRawMetrics infers ReplicaCount from either signal, so the snapshot wins
	// only when neither arrived; else a lag-bytes-only datasource loses its replica.
	if !sig.Has(metrics.SigReplLagSeconds) && !sig.Has(metrics.SigReplLagBytes) {
		raw.ReplicaCount = m.ReplicaCount
		raw.MaxReplayLagSeconds = m.MaxReplayLagSeconds
		raw.MaxLagBytes = m.MaxLagBytes
		raw.DisconnectedReplicas = m.DisconnectedReplicas
	}
}
