#!/bin/bash
set -e

echo "=== PG19 Master: initializing pgbench ==="
pgbench -i -s 3 -U demo demo

echo "=== PG19 Master: creating replication slots ==="
psql -U demo -d demo -c "SELECT pg_create_physical_replication_slot('pg19_replica_slot', true);"
# Logical failover slot for slot synchronization on pg19-replica; the workload
# generator drains it, otherwise it would retain WAL forever.
psql -U demo -d demo -c "SELECT pg_create_logical_replication_slot('demo_failover_slot', 'test_decoding', false, false, true);"

echo "=== PG19 Master: creating publication for logical replication ==="
psql -U demo -d demo -c "CREATE PUBLICATION orders_pub FOR TABLE orders;"

echo "=== PG19 Master: init complete ==="
