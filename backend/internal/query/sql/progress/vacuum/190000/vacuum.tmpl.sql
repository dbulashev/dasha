-- PG 17+ counts dead tuples via TID-store memory (dead_tuple_bytes) and
-- num_dead_item_ids; there is no row-count limit, hence NULL max_dead_tuples.
SELECT
    pid,
    datname,
    relid::regclass AS table_name,
    phase,
    heap_blks_total,
    heap_blks_scanned,
    heap_blks_vacuumed,
    index_vacuum_count,
    NULL::bigint AS max_dead_tuples,
    num_dead_item_ids AS num_dead_tuples,
    dead_tuple_bytes,
    max_dead_tuple_bytes,
    NULL::text AS started_by,
    NULL::text AS mode
FROM
    pg_stat_progress_vacuum;
