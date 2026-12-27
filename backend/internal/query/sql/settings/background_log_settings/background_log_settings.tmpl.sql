SELECT name, setting
FROM pg_catalog.pg_settings
WHERE name IN (
  'log_checkpoints', 'log_autovacuum_min_duration', 'max_wal_size',
  'checkpoint_timeout', 'lc_messages'
)
UNION ALL
SELECT 'in_recovery', pg_catalog.pg_is_in_recovery()::text
