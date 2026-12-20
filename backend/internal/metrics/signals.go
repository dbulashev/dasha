package metrics

import "time"

type SignalKind string

const (
	SigLatencyMs     SignalKind = "latency_ms" // calls-weighted mean | pooler p95
	SigCacheHitRatio SignalKind = "cache_hit_ratio"

	SigLoadAvg15      SignalKind = "load_avg_15"
	SigNumVCPU        SignalKind = "num_vcpu"
	SigTotalConns     SignalKind = "total_connections"
	SigActiveConns    SignalKind = "active_connections"
	SigIdleInTx       SignalKind = "idle_in_transaction"
	SigMaxConns       SignalKind = "max_connections"
	SigPoolerClients  SignalKind = "pooler_client_conns"
	SigPoolerServers  SignalKind = "pooler_server_conns"
	SigPoolerPoolSize SignalKind = "pooler_pool_size"

	SigMaxBloatRatio  SignalKind = "max_bloat_ratio" // optional custom collector
	SigMaxDeadRatio   SignalKind = "max_dead_ratio"
	SigAvgDeadRatio   SignalKind = "avg_dead_ratio"
	SigHotUpdateRatio SignalKind = "hot_update_ratio"
	SigDeadlocksTotal SignalKind = "deadlocks_total"
	SigDiskUsedRatio  SignalKind = "disk_used_ratio" // host disk used/total (0..1; host role)

	// Rate of tuples read by seq scans; a rise vs the seasonal baseline signals
	// unused indexes or stale planner stats.
	SigSeqScanRate SignalKind = "seq_scan_tup_rate"

	// Vacuum-queue signals are snapshot-only: they need reltuples, per-table
	// reloptions and autovacuum GUCs, which the providers don't expose (see catalog.go).
	SigXactsLeftWrap  SignalKind = "xacts_left_before_wraparound"
	SigAutovacuumOff  SignalKind = "autovacuum_off"
	SigTrackCountsOff SignalKind = "track_counts_off"

	SigReplLagBytes         SignalKind = "repl_lag_bytes"
	SigReplLagSeconds       SignalKind = "repl_lag_seconds"
	SigCheckpointsReqRate   SignalKind = "checkpoints_req_rate"
	SigCheckpointsAllRate   SignalKind = "checkpoints_all_rate"
	SigTimedCheckpoints     SignalKind = "timed_checkpoints"
	SigRequestedCheckpoints SignalKind = "requested_checkpoints"
	SigLocksNotGranted      SignalKind = "locks_not_granted"
	SigActiveLockWaiters    SignalKind = "active_lock_waiters"

	SigChecksumFailRate  SignalKind = "checksum_failures_rate"  // optional; floor candidate
	SigSeqExhaustionMax  SignalKind = "sequence_exhaustion_max" // optional collector
	SigTypeExhaustionMax SignalKind = "datatype_exhaustion_max" // optional collector
)

// A zero value is a valid reading, so presence is tracked in Have: an absent
// signal must stay neutral in the score.
type Signals struct {
	At    time.Time
	Value map[SignalKind]float64
	Have  map[SignalKind]bool
}

func NewSignals(t time.Time) Signals {
	return Signals{
		At:    t,
		Value: make(map[SignalKind]float64),
		Have:  make(map[SignalKind]bool),
	}
}

// Pointer receiver with lazily allocated maps, so a zero-value Signals is safe to fill.
func (s *Signals) Set(k SignalKind, v float64) {
	if s.Value == nil {
		s.Value = make(map[SignalKind]float64)
	}

	if s.Have == nil {
		s.Have = make(map[SignalKind]bool)
	}

	s.Value[k] = v
	s.Have[k] = true
}

// Tells "absent" from "read as zero".
func (s Signals) Has(k SignalKind) bool {
	return s.Have[k]
}

func (s Signals) Get(k SignalKind) (float64, bool) {
	v, ok := s.Value[k]
	if !ok {
		return 0, false
	}

	return v, s.Have[k]
}
