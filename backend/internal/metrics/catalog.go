package metrics

import (
	"fmt"
	"maps"
	"slices"
)

// Template verbs: %[1]s label selector, %[2]s rate window, %[3]s role-exclusion
// fragment (leading comma, empty when unused).
type QueryCatalog struct {
	templates map[catalogKey]string
}

type catalogKey struct {
	provider Provider
	signal   SignalKind
}

func NewQueryCatalog() *QueryCatalog {
	t := map[catalogKey]string{
		{ProviderPgSCV, SigLatencyMs}: `1000 * sum(rate(postgres_statements_time_seconds_all_total{%[1]s}[%[2]s])) / ` +
			`clamp_min(sum(rate(postgres_statements_calls_total{%[1]s}[%[2]s])), 1)`,
		{ProviderYCNative, SigLatencyMs}: `pooler_query_0_95{%[1]s}`,

		{ProviderPgSCV, SigXactsLeftWrap}: `min(postgres_xacts_left_before_wraparound{%[1]s})`,

		{ProviderPgSCV, SigChecksumFailRate}: `sum(increase(postgres_database_checksum_failures_total{%[1]s}[%[2]s])) or on() vector(0)`,

		{ProviderPgSCV, SigCacheHitRatio}: `100 * sum(rate(postgres_database_blocks_total{%[1]s,access="hit"}[%[2]s])) / ` +
			`clamp_min(sum(rate(postgres_database_blocks_total{%[1]s}[%[2]s])), 1)`,
		// Tables with <=10000 tuples are skipped so a near-empty one cannot read 100%;
		// same cut as the SQL snapshot and the high-dead-ratio drill-down.
		{ProviderPgSCV, SigMaxDeadRatio}: `100 * max((postgres_table_tuples_dead_total{%[1]s} / ` +
			`clamp_min(postgres_table_tuples_dead_total{%[1]s} + postgres_table_tuples_live_total{%[1]s}, 1)) ` +
			`and (postgres_table_tuples_dead_total{%[1]s} + postgres_table_tuples_live_total{%[1]s} > 10000))`,
		// No vacuum-queue signals: the autovacuum trigger needs reltuples, reloptions
		// and GUCs that providers do not expose, so they come from the SQL snapshot only.
		{ProviderPgSCV, SigAvgDeadRatio}: `100 * avg((postgres_table_tuples_dead_total{%[1]s} / ` +
			`clamp_min(postgres_table_tuples_dead_total{%[1]s} + postgres_table_tuples_live_total{%[1]s}, 1)) ` +
			`and (postgres_table_tuples_dead_total{%[1]s} + postgres_table_tuples_live_total{%[1]s} > 10000))`,
		// At <=0.1 upd/s reads 1.0 so a quiet instance is not flagged, as in the SQL
		// snapshot. The fallback needs the updated metric to exist, so an unmatched
		// target stays absent and trips the metrics-degraded guard.
		{ProviderPgSCV, SigHotUpdateRatio}: `(sum(rate(postgres_table_tuples_hot_updated_total{%[1]s}[%[2]s])) / ` +
			`sum(rate(postgres_table_tuples_updated_total{%[1]s}[%[2]s])) ` +
			`and sum(rate(postgres_table_tuples_updated_total{%[1]s}[%[2]s])) > 0.1) ` +
			`or (sum(rate(postgres_table_tuples_updated_total{%[1]s}[%[2]s])) >= bool 0)`,
		{ProviderPgSCV, SigSeqScanRate}:    `sum(rate(postgres_table_seq_tup_read_total{%[1]s}[%[2]s]))`,
		{ProviderPgSCV, SigDeadlocksTotal}: `sum(postgres_database_deadlocks_total{%[1]s})`,
		// Totals, not rates: the count-based penalty needs them.
		{ProviderPgSCV, SigTimedCheckpoints}:     `sum(postgres_checkpoints_total{%[1]s,type="timed"})`,
		{ProviderPgSCV, SigRequestedCheckpoints}: `sum(postgres_checkpoints_total{%[1]s,type="req"})`,
		{ProviderPgSCV, SigActiveLockWaiters}:    `sum(postgres_activity_wait_events_in_flight{%[1]s,type="Lock"})`,
		{ProviderPgSCV, SigReplLagSeconds}:       `max(postgres_replication_lag_all_seconds{%[1]s})`,
		{ProviderPgSCV, SigReplLagBytes}:         `max(postgres_replication_lag_all_bytes{%[1]s})`,
		{ProviderPgSCV, SigLocksNotGranted}:      `sum(postgres_locks_not_granted_in_flight{%[1]s})`,
		{ProviderPgSCV, SigTotalConns}:           `sum(postgres_activity_connections_all_in_flight{%[1]s})`,
		{ProviderPgSCV, SigActiveConns}:          `sum(postgres_activity_connections_in_flight{%[1]s,state="active"})`,
		{ProviderPgSCV, SigIdleInTx}:             `sum(postgres_activity_connections_in_flight{%[1]s,state="idle in transaction"})`,
		{ProviderPgSCV, SigMaxConns}:             `max(postgres_service_settings_info{%[1]s,name="max_connections"})`,
		// pgSCV exports boolean GUCs as 1/0.
		{ProviderPgSCV, SigAutovacuumOff}:  `min(postgres_service_settings_info{%[1]s,name="autovacuum"}) == bool 0`,
		{ProviderPgSCV, SigTrackCountsOff}: `min(postgres_service_settings_info{%[1]s,name="track_counts"}) == bool 0`,

		{ProviderPgSCV, SigCheckpointsReqRate}: `sum(rate(postgres_checkpoints_total{%[1]s,type="req"}[%[2]s]))`,
		{ProviderPgSCV, SigCheckpointsAllRate}: `sum(rate(postgres_checkpoints_total{%[1]s}[%[2]s]))`,

		// Optional custom collectors.
		{ProviderPgSCV, SigMaxBloatRatio}:     `max(postgres_table_bloat_ratio{%[1]s})`,
		{ProviderPgSCV, SigSeqExhaustionMax}:  `max(postgres_schema_sequence_exhaustion_ratio{%[1]s})`,
		{ProviderPgSCV, SigTypeExhaustionMax}: `max(postgres_table_datatype_exhaustion_ratio{%[1]s})`,

		{ProviderYCNative, SigLoadAvg15}: `max(load_avg_15min{%[1]s})`,
		{ProviderYCNative, SigNumVCPU}:   `max(n_cpus{%[1]s})`,
		// 0..1, not percent.
		{ProviderYCNative, SigDiskUsedRatio}: `max(disk_used_bytes{%[1]s} / disk_total_bytes{%[1]s})`,
		{ProviderPgSCVSystem, SigLoadAvg15}:  `max(node_load15{%[1]s})`,
		{ProviderPgSCVSystem, SigNumVCPU}:    `count(count by (cpu) (node_cpu_seconds_total{%[1]s}))`,
		// pgSCV already filters to ext3/ext4/xfs/btrfs; the numerator's extra usage
		// label needs ignoring(usage).
		{ProviderPgSCVSystem, SigDiskUsedRatio}: `max(node_filesystem_bytes{%[1]s,usage="used"} / ` +
			`ignoring(usage) node_filesystem_bytes_total{%[1]s})`,

		{ProviderPgBouncer, SigPoolerClients}:  `sum(pgbouncer_client_connections_in_flight{%[1]s})`,
		{ProviderPgBouncer, SigPoolerServers}:  `sum(pgbouncer_pool_connections_in_flight{%[1]s})`,
		{ProviderPgBouncer, SigPoolerPoolSize}: `sum(pgbouncer_service_database_pool_size{%[1]s})`,
		// Servers is already the worst role's sessions/conn_limit (conn_limit>0 skips
		// unlimited -1); pool_size is a 1/absent sentinel so the generic
		// servers/pool_size rule takes the ratio unchanged.
		{ProviderYCNative, SigPoolerServers}:  `max(postgres_role_sessions{%[1]s%[3]s} / (postgres_role_conn_limit{%[1]s%[3]s} > 0))`,
		{ProviderYCNative, SigPoolerPoolSize}: `clamp_max(count(postgres_role_conn_limit{%[1]s%[3]s} > 0), 1)`,
	}

	maps.Copy(t, exporterTemplates())

	return &QueryCatalog{templates: t}
}

const (
	pgeClient = `backend_type="client backend"`
	nodeFS    = `fstype=~"ext[34]|xfs|btrfs",device_error=""`
	pgbNoAdm  = `database!="pgbouncer"`
)

// No expression falls back to a constant: a disabled collector leaves the signal
// absent so the snapshot overlay fills it.
func exporterTemplates() map[catalogKey]string {
	const (
		pe  = ProviderPostgresExporter
		ne  = ProviderNodeExporter
		pbe = ProviderPgBouncerExporter
	)

	// Checkpoint counters live in pg_stat_checkpointer on PG 17+ and in
	// pg_stat_bgwriter before; `or` picks whichever the exporter emits.
	ckptTimed := `pg_stat_checkpointer_num_timed_total{%[1]s}`
	ckptReq := `pg_stat_checkpointer_num_requested_total{%[1]s}`
	bgwTimed := `pg_stat_bgwriter_checkpoints_timed_total{%[1]s}`
	bgwReq := `pg_stat_bgwriter_checkpoints_req_total{%[1]s}`
	rate := func(m string) string { return `sum(rate(` + m + `[%[2]s]))` }

	// A state with no backends has no series; read it as 0 while the exporter
	// reports pg_stat_activity_count at all.
	activity := func(m string) string {
		return `sum(pg_stat_activity_count{%[1]s,` + pgeClient + `,` + m + `}) or 0 * sum(pg_stat_activity_count{%[1]s})`
	}

	dead := `pg_stat_user_tables_n_dead_tup{%[1]s}`
	live := `pg_stat_user_tables_n_live_tup{%[1]s}`
	deadRatio := `((` + dead + ` / clamp_min(` + dead + ` + ` + live + `, 1)) and (` + dead + ` + ` + live + ` > 10000))`
	upd := rate(`pg_stat_user_tables_n_tup_upd{%[1]s}`)

	fsSize := `node_filesystem_size_bytes{%[1]s,` + nodeFS + `}`
	fsFree := `node_filesystem_free_bytes{%[1]s,` + nodeFS + `}`

	return map[catalogKey]string{
		{pe, SigTotalConns}:        `sum(pg_stat_activity_count{%[1]s,` + pgeClient + `})`,
		{pe, SigActiveConns}:       activity(`state="active"`),
		{pe, SigIdleInTx}:          activity(`state="idle in transaction"`),
		{pe, SigActiveLockWaiters}: activity(`wait_event_type="Lock"`),
		{pe, SigMaxConns}:          `max(pg_settings_max_connections{%[1]s})`,
		{pe, SigAutovacuumOff}:     `min(pg_settings_autovacuum{%[1]s}) == bool 0`,
		{pe, SigTrackCountsOff}:    `min(pg_settings_track_counts{%[1]s}) == bool 0`,
		{pe, SigCacheHitRatio}: `100 * ` + rate(`pg_stat_database_blks_hit{%[1]s}`) + ` / clamp_min(` +
			rate(`pg_stat_database_blks_hit{%[1]s}`) + ` + ` + rate(`pg_stat_database_blks_read{%[1]s}`) + `, 1)`,
		{pe, SigDeadlocksTotal}:       `sum(pg_stat_database_deadlocks{%[1]s})`,
		{pe, SigTimedCheckpoints}:     `sum(` + ckptTimed + `) or sum(` + bgwTimed + `)`,
		{pe, SigRequestedCheckpoints}: `sum(` + ckptReq + `) or sum(` + bgwReq + `)`,
		{pe, SigCheckpointsReqRate}:   rate(ckptReq) + ` or ` + rate(bgwReq),
		{pe, SigCheckpointsAllRate}:   rate(ckptTimed) + ` + ` + rate(ckptReq) + ` or ` + rate(bgwTimed) + ` + ` + rate(bgwReq),
		// Primary-side lag only: a standby or a primary without replicas has no series.
		{pe, SigReplLagBytes}: `max(pg_stat_replication_pg_wal_lsn_diff{%[1]s})`,
		// The metric is an xid age despite the _seconds suffix.
		{pe, SigXactsLeftWrap}: `2147483648 - max(pg_database_wraparound_age_datfrozenxid_seconds{%[1]s})`,
		{pe, SigMaxDeadRatio}:  `100 * max` + deadRatio,
		{pe, SigAvgDeadRatio}:  `100 * avg` + deadRatio,
		{pe, SigHotUpdateRatio}: `(` + rate(`pg_stat_user_tables_n_tup_hot_upd{%[1]s}`) + ` / ` + upd +
			` and ` + upd + ` > 0.1) or (` + upd + ` >= bool 0)`,
		{pe, SigSeqScanRate}: rate(`pg_stat_user_tables_seq_tup_read{%[1]s}`),
		{pe, SigLatencyMs}: `1000 * ` + rate(`pg_stat_statements_seconds_total{%[1]s}`) +
			` / clamp_min(` + rate(`pg_stat_statements_calls_total{%[1]s}`) + `, 1)`,

		{ne, SigLoadAvg15}:     `max(node_load15{%[1]s})`,
		{ne, SigNumVCPU}:       `count(count by (cpu) (node_cpu_seconds_total{%[1]s}))`,
		{ne, SigDiskUsedRatio}: `max((` + fsSize + ` - ` + fsFree + `) / ` + fsSize + `)`,

		{pbe, SigPoolerClients}: `sum({__name__=~"pgbouncer_pools_client_(active|waiting)_connections",%[1]s,` + pgbNoAdm + `})`,
		{pbe, SigPoolerServers}: `sum({__name__=~"pgbouncer_pools_server_(active|idle|used|testing|login)_connections",%[1]s,` +
			pgbNoAdm + `})`,
		{pbe, SigPoolerPoolSize}: `sum(pgbouncer_databases_pool_size{%[1]s,` + pgbNoAdm + `})`,
	}
}

// These postgres_exporter collectors are off by default upstream.
var exporterFlags = map[SignalKind]string{
	SigTimedCheckpoints:     "--collector.stat_checkpointer",
	SigRequestedCheckpoints: "--collector.stat_checkpointer",
	SigCheckpointsReqRate:   "--collector.stat_checkpointer",
	SigCheckpointsAllRate:   "--collector.stat_checkpointer",
	SigXactsLeftWrap:        "--collector.database_wraparound",
	SigLatencyMs:            "--collector.stat_statements",
}

func (c *QueryCatalog) Expr(p Provider, s SignalKind, selector, window, exclude string) (string, bool) {
	tpl, ok := c.templates[catalogKey{p, s}]
	if !ok {
		return "", false
	}

	return fmt.Sprintf(tpl, selector, window, exclude), true
}

func (c *QueryCatalog) Signals(p Provider, role Role) []SignalKind {
	var out []SignalKind

	for k := range c.templates {
		if k.provider == p && signalRole(k.signal) == role {
			out = append(out, k.signal)
		}
	}

	slices.Sort(out)

	return out
}

func (c *QueryCatalog) Supports(p Provider, s SignalKind) bool {
	_, ok := c.templates[catalogKey{p, s}]

	return ok
}

// A matched target must yield exactly one series of this metric.
func ValidationMetric(p Provider) string {
	switch p {
	case ProviderPgSCV:
		return "postgres_up"
	case ProviderYCNative:
		// The pooler is validated via pooler_is_alive in the matcher.
		return "n_cpus"
	case ProviderPgBouncer:
		return "pgbouncer_up"
	case ProviderPgSCVSystem:
		return "node_load15"
	case ProviderPostgresExporter:
		return "pg_up"
	case ProviderNodeExporter:
		return "node_uname_info"
	case ProviderPgBouncerExporter:
		return "pgbouncer_up"
	default:
		return ""
	}
}
