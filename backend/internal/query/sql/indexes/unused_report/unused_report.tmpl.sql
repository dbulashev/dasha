-- idx_scan is a since-reset counter, so the caller normalizes it to a per-day rate
-- over window_days.
-- window_days is fractional and not clamped. Without stats_reset it falls back to
-- postmaster start, which understates the window (statistics survive clean restarts).
--
-- Unique indexes are excluded: their idx_scan does not grow when the index enforces
-- a constraint, so it can never prove them unused.
--
-- pg_stat_user_indexes lists only per-partition child indexes, never the partitioned
-- parent. A cold child legitimately shows zero scans, and a child cannot be dropped
-- ("cannot drop index <child> because index <parent> requires it"). Each row therefore
-- carries its root index (root_*) and the caller sums the children's scans up to it.
-- The walk is recursive because partitions can themselves be partitioned.
WITH RECURSIVE idx_up AS (
    SELECT inh.inhrelid AS idx, inh.inhparent AS anc, 1 AS lvl
    FROM pg_inherits inh
        INNER JOIN pg_class ic ON ic.oid = inh.inhrelid AND ic.relkind IN ('i', 'I')
    UNION ALL
    SELECT u.idx, inh.inhparent, u.lvl + 1
    FROM idx_up u
        INNER JOIN pg_inherits inh ON inh.inhrelid = u.anc
),
idx_root AS (
    SELECT DISTINCT ON (idx) idx, anc AS root
    FROM idx_up
    ORDER BY idx, lvl DESC
)
SELECT
    ui.schemaname AS schema,
    ui.relname AS table,
    ui.indexrelname AS index,
    COALESCE(rn.nspname, ui.schemaname) AS root_schema,
    COALESCE(rc.relname, ui.indexrelname) AS root_index,
    COALESCE(rt.relname, ui.relname) AS root_table,
    (r.root IS NOT NULL) AS is_partitioned,
    pg_relation_size(i.indexrelid) AS size_bytes,
    ui.idx_scan AS index_scans,
    d.stats_reset AS stats_reset,
    EXTRACT(EPOCH FROM (now() - COALESCE(d.stats_reset, pg_postmaster_start_time()))) / 86400.0 AS window_days,
    pg_is_in_recovery() AS in_recovery
FROM
    pg_stat_user_indexes ui
        INNER JOIN
    pg_index i ON ui.indexrelid = i.indexrelid
        LEFT JOIN
    idx_root r ON r.idx = i.indexrelid
        LEFT JOIN
    pg_class rc ON rc.oid = r.root
        LEFT JOIN
    pg_namespace rn ON rn.oid = rc.relnamespace
        LEFT JOIN
    pg_index ri ON ri.indexrelid = r.root
        LEFT JOIN
    pg_class rt ON rt.oid = ri.indrelid
        CROSS JOIN
    (SELECT stats_reset FROM pg_stat_database WHERE datname = current_database()) d
WHERE
    NOT i.indisunique
    -- NOT EXISTS rather than NOT IN: pg_locks.relation is NULL for non-relation locks
    -- (ALTER DATABASE takes one in AccessExclusiveLock), and one NULL in a NOT IN list
    -- empties the whole result.
    AND NOT EXISTS (
        SELECT 1
        FROM pg_locks l
        WHERE l.relation = ui.relid
          AND l.mode = 'AccessExclusiveLock'
          AND l.granted
    )
ORDER BY
    pg_relation_size(i.indexrelid) DESC,
    ui.relname ASC
