# Health score rules & thresholds

The health score is 0–100 (higher is better): `100 − Σ(category_penalty × weight)`.
Default category weights: connections 0.15, performance 0.15, replication 0.15,
maintenance 0.15, storage 0.10, horizon 0.10, wal_checkpoint 0.10, locks 0.10.
Score bands: ≥80 healthy, 40–79 degraded, <40 critical.

**Critical ceiling:** one catastrophic condition clamps the whole score to ≤30
regardless of other categories: XID age past the failsafe zone, autovacuum
globally off, track_counts off, a sequence past the `schema_lint` error
threshold (under 5% of its values left by default, moves with
`schema_lint.sequence_thresholds`), any checksum failure, or host disk ≥90%
full. The first four are evaluated on the
primary only — a standby runs no autovacuum and advances no sequences. Checksum
failures and a full disk are role-agnostic and clamp any instance.

**Key XID constants:** 150M — aggressive freezing starts
(vacuum_freeze_table_age); 200M — forced anti-wraparound autovacuum
(autovacuum_freeze_max_age); 1.6B — VACUUM failsafe (skips index cleanup);
~2.1B — server refuses new XIDs (downtime, single-user VACUUM).

Below: every rule ID as reported by get_health_recommendations, when it fires
(LOW / MED / HIGH), and the first action to take.

**The `database` field** on each recommendation is the database to query for
evidence — use it instead of the one you were asked about. A null means the
finding is cluster-wide and no single database owns it. In metrics mode the
signals that come from the datasource are aggregates over the whole instance,
so `low_cache_hit_ratio`, `high_max_dead_ratio`, `high_avg_dead_ratio`,
`low_hot_update_ratio`, `xid_wraparound_risk`, `checksum_failures`,
`host_disk_space`, `latency_regression` and `seq_scan_regression` come back
null there and per-database in snapshot mode — do not read a null as "the
problem is not in any database". `sequence_exhaustion` is null at instance
scope in either mode (it is the worst sequence anywhere on the instance) and
named only in the per-database drill-down.

**Cold tables:** tables with no writes (n_tup_ins + n_tup_upd + n_tup_del
unchanged) on the primary for longer than the inactivity threshold, 7 days by
default. The
marker needs hot objects enabled and the snapshot storage; `cold_tables` in
get_health_score gives its status and the count for the scored database.
Autovacuum has no reason to visit a cold table, so its dead rows and missing
vacuum are not penalized: it is left out of high_max_dead_ratio,
high_avg_dead_ratio, many_bloated_tables and tables_never_vacuumed and listed
by cold_tables_maintenance instead. In metrics mode the two dead-ratio rules
come from the datasource and still include cold tables. A single write makes
the table active again at the next score.

## connections (weight 0.15)

### high_connection_ratio
Used share of max_connections. LOW ≥60%, MED ≥80%, HIGH ≥95%.
First: `connections` — find who holds them (leaking app pool?); consider pgbouncer.

### idle_in_transaction
Sessions idle in transaction longer than 30s. LOW ≥2, MED ≥5, HIGH ≥10.
They hold locks and the xmin horizon (VACUUM cannot clean). First:
`running_queries` — find the oldest, terminate it (pg_terminate_backend),
set idle_in_transaction_session_timeout.

### long_running_transaction
Oldest transaction age. LOW ≥300s, MED ≥600s, HIGH ≥1800s.
First: `running_queries` — decide whether to terminate; long transactions
also hold the horizon (see horizon_lag_xids). Check backend_type before
advising termination: an autovacuum worker legitimately runs for hours on a
large table or a freeze, and killing it only restarts the same work. The
recommendation names the database the session runs in — it is often not the
one currently selected.

### host_cpu_saturation
15-min load average / vCPU (metrics mode only). LOW ≥1, MED ≥2, HIGH ≥4.
Run queue exceeds cores — latency grows. First: `top_queries` (by=time).

### pooler_saturation
Pooler server connections / pool capacity (metrics mode only).
LOW ≥50%, MED ≥60%, HIGH ≥80%. Clients start queueing. First: `connections`.

## performance (weight 0.15)

### low_cache_hit_ratio
Instance cache hit ratio. LOW <95%, MED <90%, HIGH <85% (relaxed on purpose:
large sequential scans on OLAP make lower values normal).
Skipped entirely below 50,000 blocks of read traffic — on a tiny database the
ratio is noise. The floor needs the block count of the SQL snapshot; a metrics
datasource reports the ratio alone, and there the rule fires as before.
First: `top_queries` — find disk-heavy queries; consider shared_buffers (~25% RAM).

### track_io_timing_disabled
track_io_timing=off. Always LOW. Without it EXPLAIN ANALYZE and
pg_stat_statements lack I/O timings. Overhead is minimal on modern OS — enable it.

### latency_regression
Current query latency vs its seasonal baseline (metrics mode only).
LOW >1.5×, MED >3×, HIGH >6×. First: `top_queries` (by=time), compare with a
snapshot via `query_compare`.

### seq_scan_regression
Rows read by seq scans vs seasonal baseline (metrics mode only).
LOW >1.5×, MED >3×, HIGH >6×. Planner left an index (stale stats) or an index
is missing/invalid. First: `list_indexes` (kind=usage, then missing); ANALYZE hot tables.

## storage (weight 0.10)

### high_max_dead_ratio
Worst table dead-tuple ratio. LOW ≥10%, MED ≥20%, HIGH ≥30%.
Cold tables excluded. First: `top_tables` / `describe_table` — VACUUM ANALYZE
the worst table.

### high_avg_dead_ratio
Average dead ratio across tables, cold tables excluded. LOW ≥5%, MED ≥15%, HIGH ≥25%.
Autovacuum is not keeping up: tune autovacuum_vacuum_scale_factor / cost_limit.

### many_bloated_tables
Tables with dead ratio >20%, cold tables excluded. LOW ≥5, MED ≥10, HIGH ≥20.
First: `vacuum_danger` and per-table VACUUM.

### low_hot_update_ratio
Share of HOT updates. LOW <80%, MED <65%, HIGH <50%. Non-HOT updates touch
every index (bloat). Two conditions must BOTH hold for HOT, so check both with
describe_table before advising anything:
1. The UPDATE must not touch an indexed column. If it does, HOT is impossible
   at any fillfactor — the only fix is dropping that index (check it first with
   unused_index_report), not tuning storage.
2. The page must have free space. LOWER fillfactor to 70–90 to create it —
   lower, never higher. Free space is exactly what HOT needs, so raising
   fillfactor toward 100 DESTROYS HOT. A hot table already at fillfactor 70
   with a high HOT ratio is configured correctly — leave it alone.

### high_newpage_update_ratio
PG16+: updates that had to move to a new page (broken HOT chain).
LOW ≥5%, MED ≥10%, HIGH ≥20%. Lower fillfactor on the affected table.

### checksum_failures
Any data-page checksum failure. Always HIGH and clamps the score ≤30:
data corruption. Check disks and backups immediately.

### sequence_exhaustion
Worst sequence usage vs the limit that actually applies (an int4 owner column
caps a bigint sequence at 2147483647). LOW below 20% free, MED below 10%, HIGH
below 5% (which also clamps the score to ≤30) — the same points `schema_lint`
uses, moving together when `schema_lint.sequence_thresholds` is configured. But
`schema_lint` raises the level one step for an `integer` owner column and this
rule does not: its level can be one below the schema check's. Fed by metrics
when a datasource is configured; otherwise read from the catalog across every
database of the instance, so the number is the worst sequence anywhere on it.
Widen the sequence, and the owning column too when it is int4: that part
rewrites the table and needs a window. See `schema_lint` for the sequences
behind the number.

### host_disk_space
Fullest host filesystem (metrics mode only). LOW ≥70%, MED ≥80%, HIGH ≥90%
(≥90% clamps score ≤30 — a full data volume stops writes and can corrupt data).
Free WAL/logs/temp, check bloat and inactive replication slots (`get_replication`).

## replication (weight 0.15)

### replication_lag_time
Max standby replay lag. LOW ≥1s, MED ≥5s, HIGH ≥30s.
First: `get_replication` — check standby load (heavy SELECTs), network.

### replication_lag_bytes
Max standby lag in bytes. LOW ≥10MB, MED ≥100MB, HIGH ≥1GB.
Growing lag → check WAL apply speed on the standby, max_wal_size.

### disconnected_replicas
Standbys not streaming. MED =1, HIGH ≥2. Check network from standby to
primary and walreceiver status; an inactive slot retains WAL (disk risk).

## maintenance (weight 0.15) — dropped on standbys (autovacuum cannot run there)

### xid_wraparound_risk
Max database XID age. LOW ≥150M, MED ≥200M, HIGH ≥1.6B (see constants above;
past 1.6B the score is clamped ≤30). First: `vacuum_danger`; VACUUM FREEZE the
worst databases, kill horizon-holding transactions.

### relfrozenxid_age_outlier
Max per-table relfrozenxid age; same thresholds as xid_wraparound_risk.
Tables skipped by autovacuum freeze — find via `vacuum_danger`, VACUUM FREEZE them.
Cold tables (no writes for longer than the inactivity threshold) are rated separately by age over
their effective autovacuum_freeze_max_age: LOW ≥0.9, MED ≥1.0, HIGH at
vacuum_failsafe_age. The worse tier wins; `context.cold` marks the cold one.

### stale_vacuum
Oldest table already past its autovacuum threshold but not vacuumed.
LOW ≥7 days, MED ≥21, HIGH ≥60. Autovacuum starved: tighten scale_factor for
large tables, check worker settings.

### vacuum_backlog
Tables currently eligible for autovacuum (queue depth). LOW ≥6, MED ≥15, HIGH ≥30.
Raise autovacuum_max_workers / cost_limit, lower cost_delay.

### tables_never_vacuumed
Tables never vacuumed at all, cold tables excluded. LOW ≥1, MED ≥2, HIGH ≥5.
Run VACUUM ANALYZE;
check per-table autovacuum_enabled.

### autovacuum_disabled
autovacuum=off globally. Always HIGH. Dead tuples accumulate unbounded — enable it.

### track_counts_disabled
track_counts=off. Always HIGH: autovacuum is blind without usage stats — enable it.

### tables_with_autovacuum_off
Tables with reloptions autovacuum_enabled=false. Always LOW. Usually leftovers
from old migrations — verify each is intentional. Name the tables with
health_details (detail=tables_autovacuum_off). Fix: `ALTER TABLE t RESET
(autovacuum_enabled)` (or `SET (autovacuum_enabled = true)`), then one plain
`VACUUM (ANALYZE) t` to clear the backlog. Tuning autovacuum_* thresholds does
NOTHING while autovacuum_enabled is false — the daemon never looks at the table.
Do not touch fillfactor here: the dead tuples are an autovacuum problem, not a
HOT problem, and a table already at fillfactor 70 with a high HOT ratio is
correctly configured.

### stale_planner_stats
Tables past their autoanalyze threshold (per-table reloptions honoured) and not
analyzed for >3 hours — autoanalyze should have fired and did not.
LOW ≥3, MED ≥5, HIGH ≥10. Bad plans likely: run ANALYZE by hand and find out why
autoanalyze never reached the table (autovacuum_enabled=false, workers busy on
large tables). Cold tables below the threshold are not counted: autoanalyze is
not supposed to run for them.

### cold_tables_maintenance
Advisory, does not affect the score; LOW. Cold tables (no writes for longer
than the inactivity threshold) with >10% dead rows (>10k rows), never vacuumed (>10k rows), or
age(relfrozenxid) ≥ vacuum_freeze_table_age. Up to 5 in `context.objects`, the
rest in `more`. Autovacuum will not reach them: run VACUUM (FREEZE, ANALYZE) once.

## horizon (weight 0.10)

### horizon_lag_xids
How far the oldest snapshot/transaction holds the vacuum horizon behind,
in transactions. LOW ≥1M, MED ≥10M, HIGH ≥100M. VACUUM sees dead tuples as
"not yet removable". First: `running_queries` — find the backend with the
oldest xmin (long transaction, idle-in-transaction, stale replication slot)
and terminate/fix it. If that backend is an autovacuum worker, never advise
terminating it: it is the cleanup itself and releases the horizon when done.
The horizon is cluster-wide, but the recommendation names the database of the
session holding it.

## wal_checkpoint (weight 0.10)

### requested_checkpoint_ratio
Share of requested (non-timed) checkpoints; evaluated only after ≥10 checkpoints.
LOW ≥5%, MED ≥10%, HIGH ≥20%. Two causes: WAL accumulated up to the
max_wal_size limit, or the checkpoint was requested (CHECKPOINT, base backup,
CREATE DATABASE). The counter does not tell them apart, the log does when
log_checkpoints is on: `checkpoint starting: wal` is the first cause. Advise
raising max_wal_size only if it prevails. Healthy systems have almost only timed checkpoints.

### wal_level_minimal_with_replicas
wal_level=minimal while standbys are connected. Always HIGH: streaming
replication cannot work — set wal_level=replica (restart required).

### wal_level_logical_without_publications
wal_level=logical with no active logical slots. Always LOW: pure WAL overhead —
switch to replica unless logical replication is planned. Suppressed on managed
platforms (e.g. Yandex MDB) where wal_level is fixed by the provider.

## locks (weight 0.10)

### active_lock_waiters
Backends currently waiting on locks. LOW ≥1, MED ≥3, HIGH ≥10.
First: `blocked_queries` — walk the blocking tree, judge the blocker (never
kill the victim).

### longest_lock_wait_seconds
Longest current lock wait. LOW ≥10s, MED ≥30s, HIGH ≥60s. Typical causes:
long transaction, hot-row contention, table lock from non-CONCURRENTLY DDL.

### ungranted_locks
pg_locks rows with granted=false (queue length). LOW ≥2, MED ≥5, HIGH ≥15.

### deadlocks_rate
Deadlocks since pg_stat_database_reset. LOW when >0. Any deadlock is an app
bug (inconsistent lock ordering) — details are in the server log
(`search_logs` preset on clusters whose log_streams include postgresql).

### lock_pool_saturation
Heavyweight-lock pool usage (max_locks_per_transaction × max_connections).
LOW ≥50%, MED ≥60%, HIGH ≥80%. Overflow raises "out of shared memory" —
raise max_locks_per_transaction (restart) or reduce concurrency.
