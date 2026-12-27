# Health Score

One number from 0 to 100 for how a PostgreSQL instance is doing. 100 means nothing is wrong; the lower it goes, the more there is. It is made up of eight categories.

## Formula

```text
score = 100 − Σ (penalty_i × weight_i)
clamp(0..100)
if a critical condition is present: score = min(score, 30)
```

Each category earns a **penalty** between 0 and 100 that grows with its metric, without steps. The score is 100 minus those penalties, each taken with its category **weight**; the weights add up to one. Weights configured wrongly fall back to the defaults.

When there is nothing to measure on this instance, the category **does not count** towards the score and its weight is shared out among the rest — otherwise missing data would read as a problem:

- `replication` — when the instance has no replicas: there is no lag to measure.
- `maintenance` — on a replica (`pg_is_in_recovery() = true`). Autovacuum and ANALYZE do not run there, so vacuum age, XID age and the autovacuum settings describe the primary rather than the replica — and the primary is where the fixing happens. Those rules drop out of the recommendations as well.

### When the score drops straight into the red

An average across categories can hide a disaster. Imminent transaction-ID wraparound moves the `maintenance` category by at most its weight — around 15 points — so a database minutes from a forced shutdown would show ~85 out of 100 while sitting next to a HIGH wraparound recommendation. To stop the headline number from lying, any of the conditions below pulls the score into the red band (`min(score, 30)`):

- **transaction-ID wraparound at failsafe** — `max(age(datfrozenxid), age(relfrozenxid)) ≥ 1.6 B` (`vacuum_failsafe_age`), where PostgreSQL itself enters emergency VACUUM and skips index cleanup to race the ~2.1 B shutdown wall;
- **autovacuum globally off** (`autovacuum=off`) — dead tuples and XID age grow unbounded;
- **track_counts off** (`track_counts=off`) — autovacuum is blind and effectively never triggers;
- **sequence exhaustion** — under 5 % of a sequence's values left (the `schema_lint` error threshold), where INSERT is about to start failing;
- **a page failed its checksum** — any non-zero counter in `pg_stat_database`, which means data corruption;
- **host disk almost full** — the fullest filesystem ≥90 % used (metrics-backed mode).

The first four are checked on primaries only (`pg_is_in_recovery() = false`): a replica does not run autovacuum, gets its frozen-xid horizon from the primary and never advances a sequence — so both the red score and the work behind it belong to the primary. Corrupted pages and a full disk do not care about the role: they pull the score down on any instance, replicas included. All of these also show up as HIGH recommendations.

The same metrics are read in parallel by a **set of rules**, which produce the LOW / MEDIUM / HIGH recommendations with links to the relevant Dasha page. The score answers "how bad is it", the rules answer "what exactly to do". They share the metrics, but the mapping is not strict: `sequence_exhaustion` and `checksum_failures` carry no penalty of their own and move the score only through the red band, while `high_avg_dead_ratio` and `many_bloated_tables` show up as recommendations before the category penalty starts to grow.

## Categories and default weights

| Category        | Weight | What it measures                                                  |
|-----------------|--------|-------------------------------------------------------------------|
| `connections`   | 0.15   | Connection utilisation, idle-in-tx, long-running transactions     |
| `performance`   | 0.15   | Cache hit ratio, `track_io_timing`                                |
| `storage`       | 0.10   | Dead-tuple ratio, bloat, HOT-update efficiency                    |
| `replication`   | 0.15   | Lag (time and bytes), disconnected standbys                       |
| `maintenance`   | 0.15   | XID age, vacuum backlog & freshness, autovacuum/track_counts GUCs, ANALYZE  |
| `horizon`       | 0.10   | MVCC horizon lag (oldest snapshot blocking VACUUM)                |
| `wal_checkpoint`| 0.10   | Requested vs. timed checkpoints, `wal_level` mismatch             |
| `locks`         | 0.10   | Lock-waiters, ungranted locks, deadlocks, lock-pool saturation    |


## Penalty thresholds (overview)

Penalties grow smoothly with the metric. A **breakpoint** is the metric value at which the slope of the penalty function changes: before the first one the penalty is zero, between the points it grows linearly, after the last one it reaches the category's maximum. The `→` arrows in the right column read exactly that way: first breakpoint → second → third.

| Category       | Metric                              | Breakpoints (no penalty → full penalty)        |
|----------------|--------------------------------------|------------------------------------------------|
| connections    | `total / max_connections`           | 0.60 → 0.80 → 0.95+                             |
| connections    | `idle_in_transaction` (count)       | linear 5 pts each, capped at 30                |
| connections    | `longest_transaction_seconds`       | >300 s, capped at 20 pts                        |
| performance    | `cache_hit_ratio` (%)               | ≥95 → ≥90 → ≥85 → below (only at ≥50,000 blocks) |
| performance    | `track_io_timing` off               | flat 5 pts (LOW)                               |
| storage        | `max_dead_ratio` (%)                | ≤20 → 20–30 → >30                               |
| storage        | `avg_dead_ratio` (%)                | >15 adds up to 30 pts                           |
| storage        | `tables_high_bloat` (count)         | >5 adds up to 30 pts                            |
| storage        | `hot_update_ratio`                  | <0.80 → <0.65 → <0.50 (5 / 15 / 30 pts)        |
| storage        | `newpage_update_ratio` (PG 16+)     | >0.05 → >0.10 → >0.20 (5 / 10 / 20 pts)        |
| replication    | `max_replay_lag_seconds`            | >1 s → >5 s → >30 s (up to 50 pts)              |
| replication    | `max_lag_bytes`                     | >100 MiB — up to 30 pts                         |
| replication    | `disconnected_replicas`             | 30 pts per replica, capped at 60                |
| maintenance    | `max(xid_age, relfrozenxid_age)`    | 200 M → 1.6 B → 2.1 B (escalates to 100)       |
| maintenance    | `vacuum_backlog_tables`             | >5 tables → +1.5 pts each, capped at 15         |
| maintenance    | `max_overdue_vacuum_age_hours`      | >168 h → >504 h → >1440 h (7/21/60 days)        |
| maintenance    | `tables_never_vacuumed`             | each table adds 5 pts, capped at 20             |
| maintenance    | `tables_with_autovacuum_off`        | 3 pts each, capped at 15                        |
| maintenance    | `stale_planner_stats_tables`        | 2 pts each, capped at 15                        |
| maintenance    | `autovacuum` / `track_counts` off   | maxes out the category (and pulls the score into the red) |
| horizon        | `horizon_lag_xids`                  | 1 M → 10 M → 100 M                               |
| wal_checkpoint | `requested / total_checkpoints`     | ≥5 % → ≥10 % → ≥20 %                            |
| wal_checkpoint | `wal_level` mismatch                | minimal+replicas 80 pts; logical+no slot 5 pts |
| locks          | weighted sum of all lock factors    | accumulative: the factors add up               |

The transaction-ID penalty is calibrated against PostgreSQL's freeze machinery: it starts at `autovacuum_freeze_max_age` (200 M, emergency autovacuum), reaches 80 at `vacuum_failsafe_age` (1.6 B) and 100 at the ~2.1 B shutdown wall — so it keeps climbing through the danger zone instead of flat-lining. The `relfrozenxid_age_outlier` rule shares the same curve via `max(datfrozenxid, relfrozenxid)`. Every rule below matches one of these penalties or one of the red-band conditions.

## Rules and how serious they are (recommendations)

A rule fires when its metric crosses the LOW, MEDIUM or HIGH threshold. What is shown depends on the scope:

- instance-wide categories (`connections`, `replication`, `horizon`, `wal_checkpoint`, `locks`) are not shown once a single database is selected;
- the whole `maintenance` category is hidden on a replica (`pg_is_in_recovery() = true`).

Every recommendation carries the database it belongs to, and the UI shows it next to the rule. Per-database rules carry the database the snapshot was taken in; the activity-driven instance-wide ones (`long_running_transaction`, `idle_in_transaction`, `horizon_lag_xids`) carry the database of the session behind the finding — `pg_stat_activity` is instance-wide, so that is usually *not* the database currently selected in the header. `idle_in_transaction` counts sessions, so it names the database holding the most of them (oldest transaction breaks a tie), while the two "oldest wins" rules name the database of that one session. Rules that no single database owns show up as cluster-wide. The "Open" link passes that database along, so Running Queries opens against the one the problem is in instead of the current selection.

In [metrics-backed mode](#metrics-backed-mode-history-baseline-richer-signals) the picture shifts: the signals the datasource provides are aggregates over the whole instance (`sum()`/`max()` across every database), so the rules they feed — `low_cache_hit_ratio`, `high_max_dead_ratio`, `high_avg_dead_ratio`, `low_hot_update_ratio`, `xid_wraparound_risk`, `checksum_failures`, `host_disk_space`, `latency_regression`, `seq_scan_regression` — are reported cluster-wide rather than pinned to a database that did not necessarily cause them. Rules fed by the catalog overlay (bloat count, vacuum queue, `high_newpage_update_ratio`, `relfrozenxid`, planner stats) keep naming the database the snapshot was read from, in both modes.

`sequence_exhaustion` is cluster-wide at instance scope in *both* modes: the datasource series is a `max()`, and the SQL fallback likewise sweeps every database pool of the instance and returns the worst sequence anywhere on it. Only the per-database drill-down reads a single database, and there the finding is attributed to it.

Each bullet: what's measured / how it's computed, then LOW / MEDIUM / HIGH thresholds.

### Connections
- `high_connection_ratio` — `count(*) from pg_stat_activity / max_connections`. Headroom before the server starts rejecting new sessions. Thresholds ≥0.60 / ≥0.80 / ≥0.95.
- `idle_in_transaction` — sessions in `pg_stat_activity` with `state='idle in transaction'` for over 30 seconds. Each one holds locks and pins the MVCC horizon, blocking VACUUM. Thresholds ≥2 / ≥5 / ≥10.
- `long_running_transaction` — `now() - xact_start` of the longest running transaction. Long transactions amplify bloat and prevent freezing. Thresholds ≥300 / ≥600 / ≥1800 seconds. Autovacuum workers are counted too: they are the ones that clean up bloat, so hours-long runs on a big table (or a freeze) are expected — `backend_type` tells them apart, and terminating one only makes it start over.

### Performance
- `low_cache_hit_ratio` — `heap_blks_hit / (heap_blks_hit + heap_blks_read)` over `pg_statio_user_tables`, in %. Share of page reads served from `shared_buffers` rather than the OS / disk. Thresholds <95 / <90 / <85. Not graded below 50,000 blocks of traffic: a database of a few small tables serves so few blocks that their first, cold reads alone drop the ratio. The floor needs the block count the SQL snapshot reads along with the ratio; a metrics datasource reports the ratio alone, so there the rule is graded the way it always was.
- `track_io_timing_disabled` — GUC `track_io_timing` is off, so `pg_stat_statements.*_blk_*_time` are always zero and slow-query I/O cannot be analysed. LOW.

### Storage
- `high_max_dead_ratio` — worst per-table `n_dead_tup / NULLIF(n_live_tup + n_dead_tup, 0)` from `pg_stat_user_tables`, in %. Identifies a table autovacuum can't keep clean. Thresholds ≥10 / ≥20 / ≥30.
- `high_avg_dead_ratio` — same ratio averaged across tables with > 1000 live tuples. Background bloat level. Thresholds ≥5 / ≥15 / ≥25.
- `many_bloated_tables` — number of tables with a dead ratio above 20 %, counting only tables over 10,000 rows. Thresholds ≥5 / ≥10 / ≥20.

The three rules above leave out [cold tables](#cold-tables).
- `low_hot_update_ratio` — `n_tup_hot_upd / NULLIF(n_tup_upd, 0)` over all user tables. Lower means UPDATEs allocate new tuples and rewrite every index, bloating indexes. Thresholds <0.80 / <0.65 / <0.50.
- `high_newpage_update_ratio` — `n_tup_newpage_upd / NULLIF(n_tup_upd, 0)` (PG 16+). Share of UPDATEs that broke a HOT chain by placing the new tuple on a fresh page. Thresholds ≥0.05 / ≥0.10 / ≥0.20.
- `sequence_exhaustion` — worst sequence against the ceiling that actually applies: a bigint sequence owned by an `integer` column is measured against 2147483647, not against its own `maxvalue`. Once the values run out, INSERT fails. Thresholds are stated as percent of values still free and are shared with the Schema Checks page (`schema_lint.sequence_thresholds`): <20 % free / <10 % / <5 %. Fed by the metrics datasource when one is configured, otherwise read from the system catalog for every database of the instance.

### Replication
- `replication_lag_time` — `EXTRACT(EPOCH FROM replay_lag)` of the worst row in `pg_stat_replication`. How far behind in WAL replay any standby is. Thresholds ≥1 / ≥5 / ≥30 seconds.
- `replication_lag_bytes` — `pg_current_wal_lsn() - replay_lsn`, worst standby. Backlog of WAL still to apply. Thresholds ≥10 MB / ≥100 MB / ≥1 GB.
- `disconnected_replicas` — replicas configured in `dasha.yaml` (or discovered) but not present in `pg_stat_replication`. MEDIUM at one, HIGH at two or more.

### Maintenance
- `xid_wraparound_risk` — `max(age(datfrozenxid))` across `pg_database`. Number of transactions until wraparound forces shutdown. Calibrated against `autovacuum_freeze_max_age=200M` (autovacuum should already be in anti-wraparound mode) and the 2 B hard limit. Thresholds ≥150 M / ≥200 M / ≥1.6 B.
- `stale_vacuum` — oldest `last_vacuum`/`last_autovacuum` age, in days, **among the backlog tables** (those past their autovacuum trigger). Static / read-mostly tables never enter the queue, so they no longer false-positive. Detects stalled autovacuum. Thresholds ≥7 / ≥21 / ≥60 days.
- `vacuum_backlog` — tables currently past their autovacuum trigger: `n_dead_tup` over `autovacuum_vacuum_threshold + autovacuum_vacuum_scale_factor·reltuples`, or `n_ins_since_vacuum` over the insert threshold. Per-table `reloptions` override the global GUCs (PostgreSQL's own trigger). The vacuum-queue depth — a deep queue means autovacuum is outpaced. Thresholds ≥6 / ≥15 / ≥30 tables.
- `tables_never_vacuumed` — tables with both `last_vacuum IS NULL` and `last_autovacuum IS NULL`, [cold tables](#cold-tables) excluded. Thresholds ≥1 / ≥2 / ≥5.
- `autovacuum_disabled` — global GUC `autovacuum=off`. Bloat and XID age grow unchecked. HIGH.
- `track_counts_disabled` — global GUC `track_counts=off`. Autovacuum has no statistics to act on and effectively stops. HIGH.
- `tables_with_autovacuum_off` — tables with `autovacuum_enabled=false` in `pg_class.reloptions`. LOW as soon as there is one; the count itself is not graded.
- `relfrozenxid_age_outlier` — worst per-table `age(relfrozenxid)` from `pg_class`. Per-table flavour of `xid_wraparound_risk`. Thresholds ≥150 M / ≥200 M / ≥1.6 B. [Cold tables](#cold-tables) are rated by age over their own `autovacuum_freeze_max_age`: LOW ≥0.9, MEDIUM ≥1.0, HIGH at `vacuum_failsafe_age`; the worse of the two ratings wins.
- `stale_planner_stats` — tables whose `n_mod_since_analyze` exceeds their (reloption-aware) auto-analyze threshold and that have not been analyzed in 3 h (planner has outdated stats). Thresholds ≥3 / ≥5 / ≥10 tables.
- `cold_tables_maintenance` — [cold tables](#cold-tables) with over 10 % dead rows (over 10,000 rows), never vacuumed (over 10,000 rows), or with `age(relfrozenxid)` at `vacuum_freeze_table_age` or above. Up to five tables with the SQL for the worst one. Informational: LOW, no effect on the score.

### Horizon
- `horizon_lag_xids` — `txid_current() - min(backend_xmin)` over `pg_stat_activity`. Number of transactions VACUUM cannot reclaim because some session still sees them (long tx, abandoned replication slot, prepared tx). Thresholds ≥1 M / ≥10 M / ≥100 M. The drill-down lists `backend_type` next to each session: an autovacuum worker holding the horizon is doing its job and releases it on its own.

### WAL / checkpoints
- `requested_checkpoint_ratio` — `checkpoints_req / (checkpoints_req + checkpoints_timed)` from `pg_stat_bgwriter` (PG <17) / `pg_stat_checkpointer` (PG 17+). A high share means either WAL keeps reaching the `max_wal_size` limit or checkpoints are requested (`CHECKPOINT`, base backup, database creation). With `log_checkpoints` on, the log shows the reason: `checkpoint starting: wal` is the first case, and only then does raising `max_wal_size` help. Needs ≥10 samples. Thresholds ≥5 % / ≥10 % / ≥20 %.
- `wal_level_minimal_with_replicas` — GUC `wal_level=minimal` cannot drive physical replication; any standby is silently broken. HIGH.
- `wal_level_logical_without_publications` — GUC `wal_level=logical` is configured but `pg_publication` is empty; the extra WAL volume buys nothing. LOW.

### Locks
- `active_lock_waiters` — sessions in `pg_stat_activity` with `wait_event_type='Lock'`. They are blocked right now. Thresholds ≥1 / ≥3 / ≥10.
- `longest_lock_wait_seconds` — `EXTRACT(EPOCH FROM now() - state_change)` of the longest current Lock-wait. Thresholds ≥10 / ≥30 / ≥60 seconds.
- `ungranted_locks` — rows in `pg_locks` with `granted=false`. Queued lock requests piling up behind a holder. Thresholds ≥2 / ≥5 / ≥15.
- `deadlocks_rate` — the `deadlocks` counter from `pg_stat_database`, accumulating since the last `pg_stat_database_reset`. There is no per-day rate here, so the fact itself is what counts: above zero is already worth a look at the log. LOW when the total is > 0.
- `lock_pool_saturation` — `count(*) from pg_locks` divided by `max_connections × max_locks_per_transaction` (size of the heavyweight-lock shared pool). Thresholds ≥0.5 / ≥0.6 / ≥0.8.

## Cold tables

A cold table is one nothing has written to on the primary for longer than the inactivity threshold: `n_tup_ins + n_tup_upd + n_tup_del`, summed over the partitions of a partitioned table, has not changed. Autovacuum never gets to such a table, so its dead rows and missing vacuum are not penalized:

| Rule | Cold tables |
| ---- | ----------- |
| `high_max_dead_ratio`, `high_avg_dead_ratio`, `many_bloated_tables` | excluded |
| `tables_never_vacuumed` | excluded |
| `relfrozenxid_age_outlier` | rated by age over their own `autovacuum_freeze_max_age` |
| `cold_tables_maintenance` | lists the ones worth a single `VACUUM (FREEZE, ANALYZE)` |
| `xid_wraparound_risk`, `vacuum_backlog`, `stale_vacuum`, `stale_planner_stats` | unchanged |

The marker is shown under the score, in the "high dead ratio" drill-down and on the Maintenance page, where an All / Active / Cold filter lists the tables.

Requirements:

- snapshot storage and the auto-snapshot daemon with hot-object capture on;
- a hot-objects snapshot of the database within the last 48 hours;
- history on this host as the primary at least as long as the threshold. A promotion or `pg_stat_reset()` starts the count again.

The threshold is **Inactivity threshold, days** in the Hot objects block of the auto-snapshot settings: 7 days by default, 1–90. Eligibility is checked at each hot-objects capture: the count starts at the capture that sees the last write, and the table becomes cold at the first capture at least the threshold later. The delay past the threshold depends only on capture timing and stays under two schedule periods; no extra full period is added. One write makes it active again at the next score. With monthly batch loads, set the threshold to 35 days to keep the tables between batches counted.

In metrics mode `high_max_dead_ratio` and `high_avg_dead_ratio` come from the datasource and include cold tables.

## Per-database detail

The "Databases" table collects the same metrics per database as it does for the instance: cache hit ratio, dead row versions, vacuum age, HOT-update efficiency. Each row is aggregated into a `DatabaseScore`. The rules are recomputed in the context of the selected database, and instance-wide categories are hidden. The table sorts by size or score, and a database can be pinned as the context for the recommendations.

## Metrics-backed mode (history, baseline, richer signals)

By default the score is a **point-in-time SQL snapshot**. When a Prometheus/VictoriaMetrics-compatible datasource is configured (`health_score.metrics` in `dasha.yaml`), Dasha computes the **score**, **recommendations** and a **trend** from time-series metrics instead. The fallback is scoped to the **score and recommendations only**: if the datasource is unavailable or a target is not mapped, those revert to the point-in-time SQL snapshot, and the `source` field on `GET /api/common/health-score` reports which path produced the number. The **trend/history** endpoint (`GET /api/common/health-score/history`) has **no snapshot fallback** — it is time-series-only and returns **404** when metrics mode is disabled, unavailable, or the target mapping is missing.

Catalog and GUC facts that a time-series datasource cannot express — per-table `autovacuum_enabled=false`, never-vacuumed tables, `relfrozenxid` age, planner-stat drift, `wal_level`, the `autovacuum`/`track_counts` GUCs, the MVCC horizon and lock-pool sizing — are **overlaid from the SQL snapshot** onto the metrics signals. That keeps the catalog rules working in metrics mode too: the per-table `tables_with_autovacuum_off` recommendation does not silently disappear when a datasource is attached. If the SQL snapshot cannot be read, Dasha falls back to the pure snapshot score rather than emit a metrics-only number with zeroed catalog facts — which would misread as, say, "autovacuum off". (The historical **trend** stays time-series-only — catalog facts are "now" values, so the gauge may sit slightly below the latest trend point by the catalog penalty.)

### Providers and label matching

The score consumes a **normalized signal set**; provider adapters translate each source's metrics and labels:

| Role | Self-managed | Managed (Yandex MDB) |
|------|--------------|----------------------|
| PG internals (`core`) | pgSCV | pgSCV (remote scrape) |
| Pooler | pgbouncer (via pgSCV) | YC pooler |
| Host | pgSCV system collector | YC host metrics |

Label schemes differ per provider/deployment, so **selector templates are configurable** per target (`selectors:` + `targets:`). `GET /api/common/health-score/datasource/status?cluster_name=…&instance=…` reports, per role, the chosen provider, the rendered selector and how many series matched (exactly one = OK) — use it to validate matching.

When the instance resolves but **no series matches any selector**, the score is metrics-backed yet built from absent signals, which read as healthy — the gauge goes green on no data at all. Both the Home card and the Health Score page flag that state, and the page adds that the Databases table stays on the SQL snapshot, so a green gauge above a red database is the expected symptom of broken label matching rather than a contradiction.

**Service-discovered clusters** (from `discovery:`, e.g. Yandex MDB) are auto-mapped from their discovery metadata, so they need no `targets:` entry: the host FQDN becomes `{{.Host}}`, the cloud resource id (MDB cluster id) `{{.Service}}`, the `folder_id` label `{{.Env}}` and the short host `{{.Container}}`; providers come from `providers_default` (e.g. `core: pgscv`, `pooler/host: yc_native`). Only the selector templates stay your customization surface. A static `targets:` entry always overrides the derived mapping; set `auto_map_discovered: false` to require explicit targets, or `discovery_env_label` to feed `{{.Env}}` from a different discovery label.

**Patroni clusters** (`type: patroni`) are mapped by scope and member instead: `{{.Service}}` and `{{.ServiceID}}` are the scope name without the entry prefix, `{{.Container}}` is the member name, `{{.Host}}` the member's address without the port. Patroni discovery sets no `folder_id` label, so with the default `discovery_env_label` `{{.Env}}` is empty: point `discovery_env_label` at a Patroni label (`patroni.scope`, `patroni.namespace`, `patroni.dcs`) whose value matches the `cluster` label of your metrics, or drop `{{.Env}}` from the selectors. These match how pgscv and patroni-exporter are usually labelled; adjust the selector templates if your labels differ.

### Stock exporters (postgres_exporter, node_exporter, pgbouncer_exporter)

The prometheus-community exporters work as providers without hand-written labels:

| Role | Provider | Validation metric |
|------|----------|-------------------|
| `core` | `postgres_exporter` | `pg_up` |
| `host` | `node_exporter` | `node_uname_info` |
| `pooler` | `pgbouncer_exporter` or `none` | `pgbouncer_up` |

`none` switches a role off, for a stack without pgbouncer or node_exporter. A provider in a role it cannot serve, or an unknown provider name, stops Dasha at startup.

```yaml
health_score:
  metrics:
    enabled: true
    datasource: { url: http://victoriametrics:8428 }
    providers_default:
      core: postgres_exporter
      host: node_exporter
      pooler: pgbouncer_exporter   # or none
    # optional: a template other than the default turns the lookup off for that provider
    selectors:
      node_exporter: 'job="node",instance="{{.HostShort}}:9100"'
```

A mixed stack keeps its model: `core: pgscv`, `host: node_exporter`. Static clusters then still need `targets:` (the pgSCV selector needs `env`/`service`).

**How a host is found.** Each exporter reports the address it watches: `pg_static{server}` (postgres_exporter), `node_uname_info{nodename}`, `pgbouncer_databases_pool_size{host,port}` (the pool's backend). Dasha reads these series for the whole fleet in one query per exporter type, compares the address with the host's name, short name, Patroni member name or IP (case-insensitively, without DNS; two full names must be equal, a short name matches the first label), and queries that scrape by its `instance` and `job`. When several scrapes name the host, the PostgreSQL port picks one. The lookup is cached for a minute (a failed query for 30 seconds); the status endpoint refreshes it. When no scrape or more than one names the host, the fallback template `instance=~"{{promre .Host}}(:[0-9]+)?"` applies. `promre` quotes the host as a regex literal (dots match only dots) and is available in your own selector templates too.

**Static clusters** need no `targets:` entry when `core` is `postgres_exporter` (`auto_map_static: false` turns that off). `{{.Host}}`, `{{.Instance}}`, `{{.HostShort}}` and the PostgreSQL port come from the cluster config.

**Exporter setup:**

- postgres_exporter flags: `--collector.stat_checkpointer --collector.database_wraparound --collector.stat_statements`. On PG < 17 `stat_checkpointer` logs a WARN and the scrape still succeeds; checkpoints then come from `pg_stat_bgwriter`.
- The exporter's DSN uses the address Dasha knows the host by (same name or same IP), not `localhost`, and points at the application's main database: table signals (dead tuples, HOT, seq scans) cover that one database.
- Two exporters on one server, or several pgbouncers in front of one primary, are ambiguous: set `selectors.<provider>` with a `job` explicitly.
- Relabel `instance` to a stable name in Prometheus/vmagent. History and the baseline are read under the scrape's current identity, so a pod restart that changes `instance` leaves the older history empty.

```yaml
# Prometheus / vmagent
scrape_configs:
  - job_name: postgres
    static_configs: [{ targets: ["db1.example.com:9187"] }]
    relabel_configs:
      - { source_labels: [__address__], regex: "([^:]+):.*", target_label: instance, replacement: "$1:9187" }
```

**Coverage and limits.** Connections, max_connections, autovacuum/track_counts, cache hit, deadlocks, checkpoints, replication lag in bytes (on the primary), wraparound, dead tuples, HOT, seq scans, latency, load/vCPU, disk, pooler saturation. Not covered, so filled from the SQL snapshot: replication lag in seconds, ungranted locks, checksum failures, bloat, sequence and type exhaustion. Latency follows pg_stat_statements' top-N (`--collector.stat_statements.limit`).

**Diagnostics.** `GET /api/common/health-score/datasource/status?cluster_name=…&instance=…` adds per role:

- `match`: `anchor` (found by address), `template` (fallback template), `explicit` (your template), `static` (label mapping of pgSCV/YC);
- `matched`: series behind the selector, exactly one is OK;
- `missing_signals`: signals the provider can serve that did not come back, with the exporter `flag` that enables them. Replication lag and dead-ratio signals are not listed: they are absent in normal operation.

### Trend, seasonal baseline and dips

`GET /api/common/health-score/history?cluster_name=…&instance=…&from=…&to=…&step_seconds=…` returns the per-timestamp overall score, per-category scores and latency over `[from, to]`. The chart on `/health-score` plots score, baseline and latency with dips marked.

#### What "seasonal baseline" means

Database load is almost always **cyclic**: weekdays differ from weekends, day from night, Monday 09:00 from Sunday 03:00. A flat average or a fixed threshold ignores this — it either cries wolf at the nightly batch or misses a real slowdown during the peak. The seasonal baseline is the **expected value of a metric for a given point in the weekly cycle**, not a global average. It is built as:

1. **Split the history by hour of the week.** Every sample falls into one of **168 slots** (7 days × 24 hours): `hour_of_week = weekday*24 + hour` (UTC).
2. **Take the median of each slot** over a longer window, 28 days by default. A median rather than a mean, because it is not thrown off by outliers: one nightly `VACUUM` or a deploy will not move the baseline.

The result is a "week profile": the normal score (and latency) for each hour of each weekday.

#### How it is used

The current value is compared to **its own norm for this hour-of-week**, not to a global average:

- **Dips:** "it is Tuesday 14:00, score 70, but Tuesdays at 14:00 are normally 92 → a 22-point dip" → marked on the trend. A regular nightly batch that drops the score is *not* flagged (its norm is low too) — no false alarm.
- **Latency regression** → `performance`: `current latency / seasonal baseline` answers "is this query slower than usual *for this time of week*", which works on any workload because it compares against itself, not an absolute `50/200/1000 ms` threshold.

Example: 50 ms at Monday 14:00 (norm 45 ms) is barely above normal; the same 50 ms at Monday 03:00 (norm 12 ms) is ~4× the norm — a real anomaly. One value, two verdicts.

The baseline and the dips appear as history accumulates; until there is enough, the chart simply omits the baseline line and the dip markers.

### Richer signals (vs. the SQL snapshot)

- **Host CPU saturation** (`load_avg_15 / vCPU`) and **pooler saturation** (`server_conns / pool_size`) → `connections` — better pressure signals than `total / max_connections` on pooled setups.
- **Query-latency regression** → `performance`: windowed mean latency from `pg_stat_statements` compared to its own seasonal baseline (×1.5 / ×3 / ×6), so `performance` moves on real latency rather than just cache-hit ratio. Latency is always collected; the penalty needs a baseline.
- **Checksum failures** (data-page corruption) and **a sequence running out of values** → the red band plus a HIGH recommendation.
- **Sequential-scan regression** → `performance`: the rate of tuples read by seq scans vs its own seasonal baseline (×1.5 / ×3 / ×6) — a rise flags indexes going unused or stale planner stats (run `ANALYZE` / review indexes), without false-firing on normal analytical scans. Collected always; the penalty needs a baseline.
- **Host disk space** → `storage`: used/total of the fullest host filesystem (pgSCV `node_filesystem_*`, Yandex Cloud `disk_used_bytes`/`disk_total_bytes`). LOW/MED/HIGH at ≥70/80/90%, and from 90% the score goes into the red.

### Configuration

```yaml
health_score:
  database_concurrency: 4   # databases of one instance read at once
  metrics:
    enabled: true
    datasource:
      url: "http://victoria-metrics:8428"
      # auth (treat as secret): type none|bearer|basic, credentials via env
      auth: { type: bearer, token_from_env: DASHA_METRICS_DATASOURCE_TOKEN }
      timeout: 10s           # one request
      max_query_bytes: 14000 # one batched query
      max_concurrency: 4     # requests in flight
    providers_default: { core: pgscv, pooler: pgbouncer, host: pgscv_system }
    selectors: { … }   # per-provider label templates (sensible defaults shipped)
    targets:           # map each Dasha (cluster, instance) to datasource labels
      - { cluster: …, instance: …, env: …, service: …, host: …, container: … }
```

Datasource auth supports `token_from_env` (bearer) and `username` + `password_from_env` (basic), resolved from the environment like the other `*_from_env` secrets — so credentials are injected from a Secret rather than stored inline. `type: none` (default) needs no credentials.

The fleet overview batches queries for many instances into one. Keep `max_query_bytes` under vmselect's
`-search.maxQueryLen` (16 KB by default): VictoriaMetrics rejects a longer query and Dasha has to split it
in half. `max_concurrency` caps how many batched fleet queries run at once. Health Score history of an
instance fetches its signals under the same cap, counted separately, so it does not wait for the fleet
overview.

### Several VictoriaMetrics instances

If each environment is scraped by its own VictoriaMetrics (say, the cloud and your own data center), describe the extra datasources under `datasources` and bind clusters to them:

```yaml
health_score:
  metrics:
    enabled: true
    providers_default: { core: pgscv, pooler: yc_native, host: yc_native }
    datasource:                       # the default datasource, named default
      url: http://vmselect-prod:8481/select/0/prometheus
      auth: { type: bearer, token_from_env: VM_PROD_TOKEN }
    datasources:
      onprem:
        url: http://vmselect-dc:8481/select/0/prometheus
        auth: { type: basic, username: dasha, password_from_env: VM_DC_PASSWORD }
        max_concurrency: 8
        providers_default: { core: postgres_exporter, pooler: none, host: node_exporter }
    targets:
      - cluster: billing
        instance: pg-billing-3.dc.local
        datasource: default           # this host is scraped by the prod VM
        env: prod                     # pgscv labels; explicit targets get no defaults
        service: billing
        container: pg-billing-3

clusters:
  - name: billing
    metrics_datasource: onprem
    hosts: [pg-billing-1.dc.local, pg-billing-2.dc.local, pg-billing-3.dc.local]

discovery:
  dc-patroni:
    type: patroni
    metrics_datasource: onprem        # every cluster of this entry
    config: { … }
```

**Names.** The key under `datasources` is the datasource name: lowercase Latin letters, digits, `_` and `-`, starting with a letter or a digit. The name `default` belongs to the `datasource` block.

**What is inherited.** Unset `timeout`, `max_query_bytes` and `max_concurrency` come from the `datasource` block. `url` and `auth` are per datasource and must be given. Limits apply to each datasource separately: a glued query never mixes instances of different environments.

**Which datasource an instance uses.** Dasha takes the first one set:

1. `datasource` in the `targets[]` entry, `default` included, so a single host can be sent back to the default datasource;
2. the cluster's `metrics_datasource`: from `clusters[]` for a static cluster, from its `discovery` entry for a discovered one;
3. `default`.

**Providers** are picked per role: the global `providers_default`, then the datasource's `providers_default`, then `providers` in the `targets[]` entry. A role the datasource leaves unset comes from the global block. A static cluster needs no `targets:` entry when the effective `core` of its datasource is `postgres_exporter`.

**If one environment is down**, the score and recommendations of its instances come from the SQL snapshot (`source: snapshot`); instances of the other environments are scored from metrics as usual. No trend is drawn for instances of the unavailable environment. In the fleet overview `metrics_unavailable` is set only when no datasource answered. While one environment is down or slow, the fleet overview may take longer and come back `incomplete` more often.

**Checks and logs.** A reference to a datasource missing from `datasources` stops startup and names the place: `clusters.billing`, `discovery.dc-patroni` or `targets[3]`. At startup and after every discovery pass Dasha logs `metrics: datasource bindings`: how many clusters each datasource serves and how many match none. The datasource name appears only in the log, never in the API or the UI.

