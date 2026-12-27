# Features

[Русская версия](../ru/features.md) · [← README](../../README.md)

## Query Analysis
- Top-10 queries by execution time and WAL volume
- Comprehensive query report (rows, calls, planning/execution time, cache hit ratio, WAL, temp buffers, contribution %)
- Running and blocked queries monitoring
- `pg_stat_statements` status and reset time tracking — on Postgres Pro clusters `pgpro_stats` is detected and used instead, with no configuration
- **pgss snapshots**: save point-in-time snapshots to a dedicated storage database, view and share via URL
- **Snapshot comparison**: side-by-side diff of two snapshots or one snapshot vs live data, sortable by any metric
- **Auto-snapshots**: separate `dasha autosnapshot` daemon creates snapshots automatically on activity spikes (sliding-window avg on `pg_stat_activity`) or master↔replica role changes; configurable per cluster via UI, retention by total size
- **Lock snapshots**: an activity-spike snapshot can also capture the `pg_blocking_pids` lock-contention graph — a background blocked-count sampler runs during the spike, then a short burst of probes keeps the harshest graph (most distinct blocked sessions); also available on demand via a "with locks" manual snapshot

## Index Analysis
- Top-K by size, bloat estimation, duplicate detection
- B-tree on array columns (potential misuse detection)
- Invalid / not ready indexes
- Three similarity detection algorithms
- Unused indexes (cross-host analysis), usage statistics, cache hit rate
- **Index recommendations**: parses the statements of `pg_stat_statements` across every cluster host with a real PostgreSQL parser and proposes the btree indexes that are missing — the columns, the key order and a ready `CREATE INDEX` (for a partitioned table, the `ON ONLY` + `CONCURRENTLY` + `ATTACH PARTITION` script), the share of load behind each candidate, the write cost of the table and the statements the candidate covers; a candidate an existing index already covers as a prefix is dropped, and statements that yielded nothing are listed with the reason. Dasha never executes DDL — the recommendation is a heuristic you check and run yourself. With `log_insights.index_advisor_evidence` on, a candidate also carries what the logged plans say: how many of them read its table sequentially and what those nodes cost, a `stale_statistics` warning where the planner misestimated that table, and a plain statement when nothing looked at the plans at all
- **Hot indexes**: which indexes do the actual work — scheduled activity delta snapshots (reads / physical I/O) summed across every cluster host; the natural complement of the unused-index analysis

## Table Analysis
- Top-K by size with TOAST breakdown (main, FSM, VM layers)
- Sequential vs. index scan ratio
- Cache hit rate, partitioned table info
- Custom storage parameters (fillfactor, autovacuum overrides)
- Detailed table describe: columns, indexes, constraints, bloat, partitions, vacuum stats with computed thresholds, row-size / TOAST estimate
- **Hot tables**: what is loading the database — activity delta snapshots (reads / writes / physical I/O) captured on a cron schedule from every cluster host and summed; an exact top-N per metric class plus a tail histogram with a coverage ratio (how representative the top is), per-host breakdown with primary/replica badges, and a per-table activity percentile on the describe page. Requires snapshot storage.

## Foreign Key Analysis
- Invalid constraints
- Type mismatches between FK columns
- Nullable FK attributes
- Similar FK detection

## Maintenance & Vacuum
- Autovacuum freeze max age, transaction ID wraparound danger
- Per-table vacuum/analyze statistics with custom parameter awareness
- **Autovacuum summary**: how many tables are currently past their autovacuum/autoanalyze trigger thresholds (pie chart, reloption-aware formula) plus the maintenance processes running right now
- Autovacuum queue (`pg_stat_autovacuum_scores`, PostgreSQL 19+): tables of the current database by score, the five components with the dominant one highlighted, `do_vacuum` / `do_analyze` / `for_wraparound` flags
- On PostgreSQL 19+ the autovacuum summary counts due tables from `pg_stat_autovacuum_scores` and splits running processes into manual, autovacuum and anti-wraparound

## Connections & Locks
- Connection states and sources breakdown
- Active session details (`pg_stat_activity`)
- Wait events grouped by type/event
- Lock tree visualization
- Long lock wait statistics (`pg_stat_lock`, PostgreSQL 19+): a chart of waits and wait time by lock type, and a table for the window with the wait count, total and average wait time and `fastpath_exceeded`
  - Collected in snapshots taken together with the I/O ones: same switch, schedule and retention
  - Only waits longer than `deadlock_timeout` are counted; the threshold in effect is shown, with a warning if it changed within the window
  - A statistics reset, restart or major upgrade breaks the series instead of drawing a zero

## Activity & Waits (PostgreSQL 14+)
- Live chart of active sessions by class: CPU, wait event type (`IO`, `Lock`, `LWLock`, …) and idle in transaction; `pg_stat_activity` sampled every 1–10 s
- Split by the ten top wait events, drag to select an interval, freeze the chart
- Top statements, sessions, databases, users, applications, events, process types; a click on a value adds a filter
- Statements are grouped by `query_id`, and approximately by parse fingerprint without it; links to the query report and the lock tree
- Live only: the buffer lives in the browser while the page is open (`activity.window_minutes`); however many people view the page, each Dasha instance reads the host's `pg_stat_activity` at most once per second
- MCP tool `sample_activity`: load profile over a 5–60 s window
- Needs `pg_read_all_stats` (otherwise only the role's own sessions are visible) and `compute_query_id`: `on`, or `auto` with `pg_stat_statements` or `pgpro_stats` preloaded
- Buffer waits form the Buffer class: the `BufferPin` wait type on PostgreSQL 14–18, and on PostgreSQL 19+ the `Buffer` type, which also covers buffer content locks that used to be `LWLock:BufferContent`

## I/O (pg_stat_io, PostgreSQL 16+)
- Server I/O split by backend type, object and context (`normal` / `vacuum` / `bulkread` / `bulkwrite`)
- History from scheduled snapshots plus a live mode polling every 3–30 s, or one snapshot per click, that needs no snapshot storage
- shared_buffers efficiency, vacuum cost and bulk-operation cost as summary cards
- Count and Time metrics; the Time mode needs `track_io_timing = on` for relation rows and `track_wal_io_timing = on` for the WAL rows, and is available whenever either is on
- Broken series (statistics reset, restart, major upgrade) are drawn as gaps, never as zeros
- Write-ahead log I/O (PostgreSQL 18) in both the chart and the breakdown

## Progress Tracking
- ANALYZE, VACUUM, CLUSTER / VACUUM FULL, REPACK, CREATE INDEX, BASE BACKUP, COPY
- COPY (PostgreSQL 14+): table, source type, bytes and rows processed, rows excluded and skipped; a percentage with ETA when the total is known (the file size for `COPY FROM` a server-side file, the row estimate for `COPY TO`)
- VACUUM / ANALYZE (PostgreSQL 19+): who started it (`started_by`) and the VACUUM mode (`normal` / `aggressive` / `failsafe`); failsafe and anti-wraparound runs are flagged with a warning
- REPACK (PostgreSQL 19+): CLUSTER / VACUUM FULL progress comes from `pg_stat_progress_repack` with the command (`REPACK` / `CLUSTER` / `VACUUM FULL`), the ordering index or none, inserted / updated / deleted tuples, and the `catch-up` phase of `REPACK CONCURRENTLY`
- BASE BACKUP (PostgreSQL 19+): full or incremental

## Replication
- Replication slot invalidation forecast: the WAL rate over a chosen window (30 s – 5 min), and for every slot the WAL it retains, the remaining `max_slot_wal_keep_size` reserve and the time until it is lost
- Replication slots: `failover` and `synced` (PostgreSQL 17+), and on a PostgreSQL 19+ replica the reason a synced slot is not being synchronized (`slotsync_skip_reason`)
- Recovery state of a replica (`pg_stat_recovery`, PostgreSQL 19+): pause state, requested promotion, last replayed and current replay LSN with timeline, time since the last replayed transaction. Tells a host that is no longer in recovery from a role without `pg_read_all_stats`

## Settings Analysis
- Excessive logging detection
- `from_collapse_limit` / `join_collapse_limit` deviations
- `huge_pages`, TOAST/WAL compression algorithm checks
- Checkpoint ratio analysis (`checkpoint_req` vs `checkpoint_timed`)
- Autovacuum and autoanalyze configuration review
- `track_wal_io_timing` left off

## Schema Checks
- 17 structural checks: a sequence running out of values, a table without a primary key or without any unique key, an `UNLOGGED` relation or sequence, a schema `PUBLIC` may create objects in (CVE-2018-1058), a UUID kept as `varchar`, a relation with no columns left, a reserved keyword or a quoting-unsafe character in an object name, tables outside any foreign key
- Three severities (`error` / `warning` / `notice`); findings on the partitions of one table roll up to the root table
- A check that cannot run (no privilege, unsupported version, timeout) is listed as skipped with its reason
- Instance-wide overview: per-database counts for every configured database
- Heuristic and noisy checks (a UUID kept as `varchar`, tables outside any foreign key, similar keys and indexes) are suppressible by check and by schema mask; the noisiest are off until switched on
- Invalid constraints, foreign-key type mismatches, nullable keys, similar keys and indexes and B-tree on arrays appear both in the schema report and on their own pages
- Every finding carries what the defect leads to and how to fix it, with a copyable SQL statement where the fix is unambiguous
- Hidden on standbys

## Health Score
- Composite 0–100 instance score across eight categories (connections, performance, storage, replication, maintenance, horizon, WAL/checkpoint, locks) with continuous penalty functions — top-level `/health-score` page plus a Home-page gauge
- Parallel rules engine producing prioritized recommendations: severity, metric values, the database each finding belongs to, per-database drill-down
- Cold tables, with no writes for longer than the inactivity threshold (7 days by default), are not penalized for dead rows and missing vacuum; an informational recommendation lists the ones that need a single `VACUUM (FREEZE, ANALYZE)`. Requires hot-object capture
- Optional **metrics-backed mode**: with a Prometheus/VictoriaMetrics datasource configured (`health_score.metrics`), the score, recommendations and a trend with seasonal baseline and dip detection are computed from time series (pgSCV, Yandex MDB, pgbouncer, host metrics) instead of point-in-time SQL; the SQL snapshot stays the zero-config fallback
- Scoring model details: [README-health-score.md](../../README-health-score.md)

## Log Search
- Search PostgreSQL server and connection-pooler logs from an existing log store — top-level `/logs` page. Yandex MDB clusters work out of the box through the MDB API; self-managed clusters read from an OpenSearch/Elasticsearch index or a VictoriaLogs stream declared in `log_search.sources`
- Native severity/host filters plus Dasha-side message substrings (AND), `grep -v`-style excludes and database/user filters; cursor pagination and partial results on timeout
- Optional deduplication groups near-identical messages by masked template (`<*>` placeholders) with count and first/last seen
- Frequency histogram (time × severity) with click/drag zoom, one-click presets (deadlocks, autovacuum, checkpoints, …), shareable URL filters, Grafana time-range clipboard interop
- Per-user rate limiting, configurable per source so a metered cloud API and a local index do not share one budget (`log_search.rate_limit`, separate admin limit)
- `GET /api/logs/check` (admin) reports the resolved index name or LogsQL expression, the mapped fields found and missing, and one masked sample record

## Log Insights
- The `/log-insights` page reads a window once and shows what the logs hold: event categories (deadlocks, lock waits, cancellations, checkpoints, autovacuum, temporary files, errors) with their share, the frequent message templates of each, and a mark on the categories whose records arrived in a burst
- The `auto_explain` plans of the same read are grouped by statement and plan shape: count, total and slowest time, p50/p95, and a plan tree marking what the rules found — a sequential scan of a large table, a row estimate off by orders of magnitude, a sort that went to disk, a node repeated far more often than planned
- A scan is kept as a snapshot: its link opens the same numbers for as long as the snapshot lives (a day), and the group table pages through the whole snapshot without reading the log store again
- A comparison against a baseline window (the preceding period, a day or a week earlier, or a custom one) lists the statements whose plans got worse: a new plan shape, an index no longer read, a p95 that grew, far more slow runs. A separate list, "First time above the threshold", holds the statements the baseline has no plans of: such a statement may have slowed down, be new, or simply not have run
- The query report opens the plans of one `queryid`. An empty result names its cause: `auto_explain` is not loaded, `auto_explain.log_min_duration` is -1, the plan format is not parsed, `compute_query_id` is off
- Switched off globally with `log_insights.enabled`

## Authentication & Authorization
- Three modes: `none` (open), `token` (static API keys), `oidc` (OpenID Connect)
- OIDC: BFF pattern with encrypted session cookies (Keycloak, Google, any OIDC provider)
- Role-based access control (RBAC) via Casbin: `admin` (full access) and `viewer` (read-only)
- Per-identity rate limiting (token bucket): by authenticated user, session cookie, or client IP
- API keys with constant-time comparison, configurable per-key roles
- Secure session management: HttpOnly/Secure/SameSite cookies, AES-256 encryption, HMAC-SHA256 signing
- CSRF protection via OAuth2 state parameter with constant-time validation
- Token revocation on logout (RFC 7009, when supported by provider)
- Personal access tokens (PAT): user-minted API tokens for scripts and the MCP connector — hashed at rest, least-privilege, one-time secret reveal, revoke and optional expiry
- Token administration (admin): view and revoke **every** user's tokens, and a user directory recording first/last sign-in — both requiring an interactive OIDC admin session, so an admin-scoped PAT cannot revoke the tokens that would replace it

## Infrastructure
- Multi-cluster support with per-cluster host/database selection
- Service discovery: Patroni clusters from etcd v3 or Consul (member names, standby cluster links, metrics auto-mapping) and Yandex Managed Service for PostgreSQL — [Configuration](configuration.md#patroni-clusters-from-etcd-or-consul-optional)
- In-cluster database discovery — the database list comes from the cluster itself and refreshes without a restart
- Primary / replica role display
- Optional snapshot storage database (daily-partitioned tables, `dasha migrate` CLI)
- [MCP connector](mcp.md) (`dasha-mcp`): read-only MCP server exposing fleet diagnostics to AI assistants (34 tools, 5 prompts)

## User Preferences

Settings dialog — the gear in the user menu.

- Interface language: English, Russian, German — auto-detected from the browser when unset, switchable at runtime, persisted locally (untranslated keys fall back to English)
- Theme: system (follows the OS), light or dark
- Time zone for every displayed timestamp: local, UTC, or any of the eleven Russian zones (listed by IANA id, the same ids PostgreSQL's `timezone` GUC and the server logs use); fixed zones are labelled on the timestamp (`… GMT+3`), and chart axes follow the same setting as the tables
- Rows per page (10–100) — this is the server-side `limit`, so it also controls how much each table requests

