WITH {{.ColdCTE}},
connection_metrics AS (
    SELECT
        COUNT(*) FILTER (WHERE state IS NOT NULL AND pid != pg_backend_pid()) AS total_connections,
        COUNT(*) FILTER (WHERE state = 'active' AND pid != pg_backend_pid()) AS active_connections,
        COUNT(*) FILTER (
            WHERE state = 'idle in transaction'
            AND pid != pg_backend_pid()
            AND now() - xact_start > interval '30 seconds'
        ) AS idle_in_transaction,
        COALESCE(
            EXTRACT(EPOCH FROM (now() - MIN(xact_start) FILTER (WHERE xact_start IS NOT NULL AND pid != pg_backend_pid()))),
            0
        )::float8 AS longest_transaction_seconds,
        -- pg_stat_activity is instance-wide, so the offending session usually lives
        -- in a database other than the one this snapshot is connected to.
        COALESCE((
            SELECT datname
            FROM pg_stat_activity
            WHERE xact_start IS NOT NULL AND pid != pg_backend_pid()
            ORDER BY xact_start
            LIMIT 1
        ), '') AS longest_transaction_database,
        -- The metric is a count: most offenders wins, oldest transaction breaks a tie.
        COALESCE((
            SELECT datname
            FROM pg_stat_activity
            WHERE state = 'idle in transaction'
              AND pid != pg_backend_pid()
              AND now() - xact_start > interval '30 seconds'
            GROUP BY datname
            ORDER BY count(*) DESC, MIN(xact_start)
            LIMIT 1
        ), '') AS idle_in_transaction_database,
        (SELECT setting::int FROM pg_settings WHERE name = 'max_connections') AS max_connections
    FROM pg_stat_activity
),
performance_metrics AS (
    SELECT
        COALESCE(
            round(
                100.0 * sum(heap_blks_hit) /
                nullif(sum(heap_blks_hit) + sum(heap_blks_read), 0),
                2
            ),
            100
        )::float8 AS cache_hit_ratio,
        COALESCE(sum(heap_blks_hit) + sum(heap_blks_read), 0)::bigint AS cache_sample_blocks
    FROM pg_statio_user_tables
),
storage_metrics AS (
    SELECT
        COALESCE(MAX(
            CASE WHEN n_live_tup + n_dead_tup > 10000
                 THEN round(100.0 * n_dead_tup / nullif(n_live_tup + n_dead_tup, 0), 2)
                 ELSE 0
            END
        ), 0)::float8 AS max_dead_ratio,
        COALESCE(AVG(
            CASE WHEN n_live_tup + n_dead_tup > 10000
                 THEN round(100.0 * n_dead_tup / nullif(n_live_tup + n_dead_tup, 0), 2)
                 ELSE NULL
            END
        ), 0)::float8 AS avg_dead_ratio,
        COUNT(*) FILTER (
            WHERE n_live_tup + n_dead_tup > 10000
            AND round(100.0 * n_dead_tup / nullif(n_live_tup + n_dead_tup, 0), 2) > 20
        )::int AS tables_high_bloat
    FROM pg_stat_user_tables
    WHERE NOT EXISTS (SELECT 1 FROM cold WHERE cold.relid = pg_stat_user_tables.relid)
),
replication_metrics AS (
    SELECT
        COUNT(*)::int AS replica_count,
        COALESCE(MAX(EXTRACT(EPOCH FROM replay_lag)), 0)::float8 AS max_replay_lag_seconds,
        COALESCE(
            CASE WHEN NOT pg_is_in_recovery()
                 THEN MAX((pg_current_wal_lsn() - replay_lsn)::bigint)
                 ELSE 0
            END,
            0
        )::bigint AS max_lag_bytes,
        COUNT(*) FILTER (WHERE state != 'streaming')::int AS disconnected_replicas
    FROM pg_stat_replication
),
-- Mirrors PostgreSQL's trigger formula (cf. describe_vacuum_stats): a table is
-- due when its change counter exceeds threshold + scale_factor * reltuples.
-- Per-table reloptions override the global GUCs.
table_autovac AS (
    SELECT
        s.relid,
        s.n_dead_tup,
        s.n_live_tup,
        s.n_ins_since_vacuum,
        s.n_mod_since_analyze,
        s.last_vacuum,
        s.last_autovacuum,
        GREATEST(s.last_analyze, s.last_autoanalyze) AS last_any_analyze,
        GREATEST(c.reltuples, 0)::bigint AS reltuples,
        EXTRACT(EPOCH FROM (now() - GREATEST(s.last_vacuum, s.last_autovacuum))) / 3600.0 AS vacuum_age_hours,
        COALESCE(ro.vac_base, g.vac_base) + COALESCE(ro.vac_sf, g.vac_sf) * est.row_estimate AS vacuum_threshold,
        COALESCE(ro.ins_base, g.ins_base) + COALESCE(ro.ins_sf, g.ins_sf) * est.row_estimate AS insert_threshold,
        COALESCE(ro.ana_base, g.ana_base) + COALESCE(ro.ana_sf, g.ana_sf) * est.row_estimate AS analyze_threshold
    FROM pg_stat_user_tables s
    JOIN pg_class c ON c.oid = s.relid
    -- reltuples goes stale when ANALYZE never runs (e.g. autovacuum_enabled=false),
    -- so take the lower of reltuples and live tuples (as maintenance/autovacuum_summary).
    CROSS JOIN LATERAL (
        SELECT LEAST(GREATEST(c.reltuples, 0), s.n_live_tup) AS row_estimate
    ) est
    CROSS JOIN (
        SELECT
            (SELECT setting::bigint FROM pg_settings WHERE name = 'autovacuum_vacuum_threshold')          AS vac_base,
            (SELECT setting::float  FROM pg_settings WHERE name = 'autovacuum_vacuum_scale_factor')        AS vac_sf,
            (SELECT setting::bigint FROM pg_settings WHERE name = 'autovacuum_vacuum_insert_threshold')    AS ins_base,
            (SELECT setting::float  FROM pg_settings WHERE name = 'autovacuum_vacuum_insert_scale_factor') AS ins_sf,
            (SELECT setting::bigint FROM pg_settings WHERE name = 'autovacuum_analyze_threshold')          AS ana_base,
            (SELECT setting::float  FROM pg_settings WHERE name = 'autovacuum_analyze_scale_factor')       AS ana_sf
    ) g
    -- Reloptions overrides pivoted in one pass: one pg_options_to_table() call per table.
    LEFT JOIN LATERAL (
        SELECT
            (max(option_value) FILTER (WHERE option_name = 'autovacuum_vacuum_threshold'))::bigint         AS vac_base,
            (max(option_value) FILTER (WHERE option_name = 'autovacuum_vacuum_scale_factor'))::float        AS vac_sf,
            (max(option_value) FILTER (WHERE option_name = 'autovacuum_vacuum_insert_threshold'))::bigint   AS ins_base,
            (max(option_value) FILTER (WHERE option_name = 'autovacuum_vacuum_insert_scale_factor'))::float AS ins_sf,
            (max(option_value) FILTER (WHERE option_name = 'autovacuum_analyze_threshold'))::bigint         AS ana_base,
            (max(option_value) FILTER (WHERE option_name = 'autovacuum_analyze_scale_factor'))::float       AS ana_sf
        FROM pg_options_to_table(c.reloptions)
    ) ro ON true
),
maintenance_metrics AS (
    -- max_xid_age is its own subquery so an empty pg_stat_user_tables cannot zero
    -- out a dangerous XID age. The vacuum queue comes from table_autovac (PG's own
    -- thresholds), so large static tables/partitions never inflate it.
    SELECT
        (
            SELECT COALESCE(age(datfrozenxid), 0)::bigint
            FROM pg_database
            WHERE datname = current_database()
        ) AS max_xid_age,
        -- Eligible by the dead-tuple trigger or the insert-only trigger (append-only tables).
        (
            SELECT COUNT(*) FROM table_autovac
            WHERE n_dead_tup > vacuum_threshold OR n_ins_since_vacuum > insert_threshold
        )::int AS vacuum_backlog_tables,
        -- High only when autovacuum is genuinely behind (eligible but unvacuumed for long).
        (
            SELECT COALESCE(MAX(vacuum_age_hours), 0) FROM table_autovac
            WHERE n_dead_tup > vacuum_threshold OR n_ins_since_vacuum > insert_threshold
        )::float8 AS max_overdue_vacuum_age_hours,
        (
            SELECT COUNT(*) FROM table_autovac
            WHERE n_live_tup + n_dead_tup > 10000
              AND last_vacuum IS NULL AND last_autovacuum IS NULL
              AND NOT EXISTS (SELECT 1 FROM cold WHERE cold.relid = table_autovac.relid)
        )::int AS tables_never_vacuumed
),
-- Cluster-wide, no datname filter: the oldest backend_xmin pins the MVCC horizon
-- for VACUUM in every database. health_score_horizon_blocking_sessions shares the
-- scope so its sessions match this number.
horizon_metrics AS (
    SELECT
        COALESCE(MAX(age(backend_xmin))::bigint, 0) AS horizon_lag_xids,
        COALESCE((
            SELECT datname
            FROM pg_stat_activity
            WHERE backend_xmin IS NOT NULL
            ORDER BY age(backend_xmin) DESC
            LIMIT 1
        ), '') AS horizon_database
    FROM pg_stat_activity
    WHERE backend_xmin IS NOT NULL
),
per_table_metrics AS (
    SELECT
        -- reloptions keeps the user's spelling (off/0/f/no), so parse it. CASE, not a
        -- bare AND: the cast must not reach other options (fillfactor=70 would fail)
        -- and AND does not guarantee evaluation order.
        COUNT(*) FILTER (
            WHERE EXISTS (
                SELECT 1
                FROM pg_options_to_table(COALESCE(reloptions, ARRAY[]::text[])) o
                WHERE NOT CASE
                    WHEN o.option_name = 'autovacuum_enabled'
                    THEN o.option_value::boolean
                    ELSE true
                END
            )
        )::int AS tables_with_autovacuum_off,
        COALESCE(MAX(age(relfrozenxid)) FILTER (
            WHERE NOT EXISTS (SELECT 1 FROM cold_rel cr WHERE cr.relid = pg_class.oid)
        )::bigint, 0) AS max_relfrozenxid_age
    FROM pg_class
    WHERE relkind IN ('r','m','t')
),
cold_freeze_metrics AS (
    SELECT
        COALESCE(MAX(age(c.relfrozenxid)), 0)::bigint AS cold_max_relfrozenxid_age,
        COALESCE(MAX(age(c.relfrozenxid)::float8 / LEAST(
            g.freeze_max_age,
            COALESCE(ro.freeze_max_age, g.freeze_max_age))), 0)::float8 AS cold_freeze_ratio
    FROM (SELECT DISTINCT relid FROM cold_rel) cr
    JOIN pg_class c ON c.oid = cr.relid AND c.relkind IN ('r','m','t')
    CROSS JOIN (
        SELECT setting::float8 AS freeze_max_age FROM pg_settings WHERE name = 'autovacuum_freeze_max_age'
    ) g
    LEFT JOIN LATERAL (
        SELECT (max(option_value) FILTER (WHERE option_name = 'autovacuum_freeze_max_age'))::float8 AS freeze_max_age
        FROM pg_options_to_table(c.reloptions)
    ) ro ON true
),
-- pg_settings instead of current_setting() to avoid session-level overrides;
-- setting is text 'on'/'off' for boolean GUCs.
guc_metrics AS (
    SELECT
        COALESCE(BOOL_OR(name = 'autovacuum'      AND setting = 'on'), false) AS autovacuum_enabled,
        COALESCE(BOOL_OR(name = 'track_counts'    AND setting = 'on'), false) AS track_counts_enabled,
        COALESCE(BOOL_OR(name = 'track_io_timing' AND setting = 'on'), false) AS track_io_timing_enabled
    FROM pg_settings
    WHERE name IN ('autovacuum', 'track_counts', 'track_io_timing')
),
-- PG 17+ reads pg_stat_checkpointer; earlier versions (170000/ override) read pg_stat_bgwriter.
checkpoint_metrics AS (
    SELECT
        COALESCE(num_timed, 0)::bigint AS timed_checkpoints,
        COALESCE(num_requested, 0)::bigint AS requested_checkpoints
    FROM pg_stat_checkpointer
    LIMIT 1
),
-- Wait-event 'Lock' covers heavy locks (relation/tuple/transactionid/...).
lock_activity AS (
    SELECT
        COUNT(*) FILTER (
            WHERE wait_event_type = 'Lock' AND state = 'active'
        )::int AS active_lock_waiters,
        -- FILTER attaches to the aggregate (MAX), not to the EXTRACT wrapper.
        COALESCE(
            EXTRACT(EPOCH FROM MAX(now() - state_change) FILTER (
                WHERE wait_event_type = 'Lock'
            )), 0
        )::float8 AS longest_lock_wait_seconds
    FROM pg_stat_activity
),
lock_pool AS (
    SELECT
        COUNT(*) FILTER (WHERE NOT granted)::int AS ungranted_locks,
        COUNT(*)::int AS heavyweight_total
    FROM pg_locks
),
deadlock_metrics AS (
    SELECT COALESCE(SUM(deadlocks), 0)::bigint AS deadlocks_total
    FROM pg_stat_database
),
locks_guc AS (
    SELECT setting::int AS max_locks_per_transaction
    FROM pg_settings
    WHERE name = 'max_locks_per_transaction'
),
-- Newpage ratio measures HOT-chain breaks (PG 16+ only; the 160000/ override
-- sets it to 0 since the column does not exist in PG 14/15).
hot_update_metrics AS (
    SELECT
        COALESCE(
            SUM(n_tup_hot_upd)::float8 / NULLIF(SUM(n_tup_upd), 0),
            1.0
        )::float8 AS hot_update_ratio,
        COALESCE(
            SUM(n_tup_newpage_upd)::float8 / NULLIF(SUM(n_tup_upd), 0),
            0
        )::float8 AS newpage_update_ratio
    FROM pg_stat_user_tables
    WHERE n_tup_upd > 1000
),
-- Modified past the auto-analyze threshold and not analyzed in 3h: autoanalyze
-- should have fired. The full threshold is required: below it autoanalyze never
-- fires by design, so a cold table with a one-off small batch would be flagged
-- forever. 3h is an anti-flap guard (absorbs workers busy on huge tables and
-- long ANALYZE runs).
stale_stats_metric AS (
    SELECT COUNT(*)::int AS stale_planner_stats_tables
    FROM table_autovac
    WHERE reltuples > 0
      AND n_mod_since_analyze > analyze_threshold
      AND COALESCE(last_any_analyze, '-infinity'::timestamptz) < now() - interval '3 hours'
),
wal_level_metric AS (
    SELECT setting AS wal_level
    FROM pg_settings
    WHERE name = 'wal_level'
),
logical_slots AS (
    SELECT
        COALESCE(COUNT(*) FILTER (WHERE slot_type = 'logical' AND active), 0)::int AS active_count
    FROM pg_replication_slots
)
SELECT
    -- Standbys cannot run autovacuum/ANALYZE, so the maintenance category is
    -- dropped (its weight is redistributed) when this is true.
    pg_is_in_recovery() AS in_recovery,
    -- The per-database metrics below (cache hit, dead tuples, vacuum queue, HOT)
    -- describe this database, not the instance.
    current_database()::text AS database,
    c.total_connections,
    c.active_connections,
    c.idle_in_transaction,
    c.idle_in_transaction_database,
    c.longest_transaction_seconds,
    c.longest_transaction_database,
    c.max_connections,
    p.cache_hit_ratio,
    p.cache_sample_blocks,
    g.track_io_timing_enabled,
    s.max_dead_ratio,
    s.avg_dead_ratio,
    s.tables_high_bloat,
    r.replica_count,
    r.max_replay_lag_seconds,
    r.max_lag_bytes,
    r.disconnected_replicas,
    m.max_xid_age,
    m.vacuum_backlog_tables,
    m.max_overdue_vacuum_age_hours,
    m.tables_never_vacuumed,
    g.autovacuum_enabled,
    g.track_counts_enabled,
    pt.tables_with_autovacuum_off,
    pt.max_relfrozenxid_age,
    h.horizon_lag_xids,
    h.horizon_database,
    cp.timed_checkpoints,
    cp.requested_checkpoints,
    la.active_lock_waiters,
    la.longest_lock_wait_seconds,
    lp.ungranted_locks,
    dl.deadlocks_total,
    lp.heavyweight_total,
    lg.max_locks_per_transaction,
    -- minor (P3)
    hot.hot_update_ratio,
    hot.newpage_update_ratio,
    ss.stale_planner_stats_tables,
    wl.wal_level,
    ls.active_count AS logical_slots_active,
    cf.cold_max_relfrozenxid_age,
    cf.cold_freeze_ratio
FROM connection_metrics c,
     performance_metrics p,
     storage_metrics s,
     replication_metrics r,
     maintenance_metrics m,
     horizon_metrics h,
     per_table_metrics pt,
     guc_metrics g,
     checkpoint_metrics cp,
     lock_activity la,
     lock_pool lp,
     deadlock_metrics dl,
     locks_guc lg,
     hot_update_metrics hot,
     stale_stats_metric ss,
     wal_level_metric wl,
     logical_slots ls,
     cold_freeze_metrics cf
