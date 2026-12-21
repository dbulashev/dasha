# Dasha's own metrics

[Русская версия](../ru/monitoring.md) · [← README](../../README.md)

Dasha exposes its own metrics in the Prometheus format: API responses, pools to the clusters, VictoriaMetrics
and log source requests, auto-snapshots, discovery and background jobs. They show what is slow or broken in
Dasha itself rather than in the clusters it watches.

## Enabling

Metrics are served by `GET /metrics` on a separate port, without authentication. The API port does not serve
them.

| Process | Default address | Set with |
| --- | --- | --- |
| `dasha` | `:9090` | `telemetry.metrics` in `dasha.yaml` or `DASHA_TELEMETRY_METRICS_*` |
| `dasha autosnapshot` | `:9091` | same |
| `dasha-mcp --http` | `:9090` | `--metrics-listen` or `DASHA_MCP_METRICS_LISTEN` |
| `dasha-mcp` over stdio | off | same |

`dasha migrate` opens no port. See [configuration](configuration.md#dashas-own-metrics) and the
[MCP connector](mcp.md#metrics).

If the port is taken, the process does not start and names the setting to change.

The port has no authentication, so do not publish it:

- **Helm.** `backend`, `autosnapshot` and `mcp` get a `metrics` port and separate ClusterIP Services
  `<release>-<component>-metrics`, even when the main Service is a `LoadBalancer`. Ingress and HTTPRoute do not
  route to it. With the Prometheus Operator, turn on `metrics.serviceMonitor.enabled`, see
  [deployment](deployment.md#metrics).
- **Docker Compose.** A Prometheus in the same network scrapes `backend:9090` directly. The port is not
  published on the host, where Prometheus itself usually holds 9090. To publish it, uncomment the line in
  `deploy/compose/docker-compose.yaml`.

Labels carry no SQL, host addresses, users or tokens. Label values come from fixed sets; anything else is
written as `other` or `unknown`.

## Grafana dashboard

The dashboard is [`deploy/monitoring/grafana/dasha.json`](../../deploy/monitoring/grafana/dasha.json). It needs
a Prometheus or VictoriaMetrics data source. The `job` variable selects Dasha's targets, whatever the jobs are
named.

Rows: overview, HTTP API, pools and clusters, VictoriaMetrics, logs, fleet overview, auto-snapshots, discovery
with storage and background jobs, MCP, Go runtime.

The full demo lab (`make demo-lab-full`) serves Grafana with this dashboard at <http://localhost:3001>.

Alerting rules are not shipped: write them from the metrics below.

## Metric catalog

C — counter, G — gauge, H — histogram.

### Process

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `dasha_build_info` | G | `version`, `build_date`, `mode` | version; `mode` is `api`, `autosnapshot` or `mcp` |
| `go_*`, `process_*` | | | standard Go and process metrics |

### HTTP API

| Metric | Type | Labels |
| --- | --- | --- |
| `dasha_http_requests_total` | C | `route`, `method`, `code` (`2xx`…`5xx`) |
| `dasha_http_request_duration_seconds` | H | `route`, `method` |
| `dasha_http_requests_in_flight` | G | |
| `dasha_http_rate_limited_total` | C | `limiter`: `api`, `logs`, `logs_compare` |
| `dasha_http_auth_rejections_total` | C | `reason`: `unauthenticated`, `casbin`, `pii_gate`, `https_required` |

`route` is the path template as in swagger: `/api/autosnapshot/clusters/{name}`. Paths with no route are
`unmatched`. Requests rejected by auth or a rate limit are counted under their route too. A redirect to the
login page counts as `unauthenticated`. The `activity/profile` long poll lasts minutes, so the dashboard leaves
it out of p95.

### Pools and clusters

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `dasha_cluster_pools` | G | | number of pools |
| `dasha_cluster_pool_connections` | G | `state`: `acquired`, `idle`, `constructing` | connections of all pools |
| `dasha_cluster_pool_max_connections` | G | | sum of pool limits |
| `dasha_cluster_pool_empty_acquires_total` | C | | acquires that had to wait |
| `dasha_cluster_pool_empty_acquire_wait_seconds_total` | C | | total wait |
| `dasha_cluster_pool_busy_total` | C | | rejections on a busy pool |
| `dasha_cluster_query_duration_seconds` | H | | SQL query time against the clusters |
| `dasha_cluster_errors_total` | C | `pg_cluster`, `kind` | query errors per cluster |

Pool metrics are totals without a cluster label. `kind` values:

| `kind` | When |
| --- | --- |
| `connect` | could not connect: network, authentication, connection limit, database starting up |
| `timeout` | query timed out |
| `lock_timeout` | lock wait timed out |
| `canceled` | the client canceled the request |
| `permission_denied` | insufficient privileges |
| `missing_extension` | missing extension or view |
| `pool_busy` | pool busy |
| `other` | anything else |

Only clusters with errors have series. There is no host label: a failed replica looks like a failed cluster;
the log names the host. Privilege and extension probes produce `permission_denied` and `missing_extension` in
normal operation, so these are not necessarily failures.

### Fleet overview

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `dasha_fleet_runs_total` | C | `result`: `complete`, `incomplete` | fleet overview runs |
| `dasha_fleet_last_run_duration_seconds` | G | | duration of the last run |
| `dasha_fleet_last_run_timestamp_seconds` | G | | when it finished |
| `dasha_fleet_last_run_instances` | G | `state`: `total`, `metrics`, `sql_fallback`, `uncomputed` | instances of the last run |

`metrics` are instances scored from VictoriaMetrics, `sql_fallback` from the SQL snapshot; together they make
`total`. `uncomputed` are instances left without a score because time ran out.

### VictoriaMetrics

| Metric | Type | Labels |
| --- | --- | --- |
| `dasha_vm_requests_total` | C | `datasource`, `kind`: `instant`, `range`; `status`: `2xx`, `429`, `503`, `4xx`, `5xx`, `timeout`, `canceled`, `error` |
| `dasha_vm_request_duration_seconds` | H | `datasource`, `kind` |
| `dasha_vm_rejected_total` | C | `datasource` |
| `dasha_vm_in_flight` | G | `datasource` |
| `dasha_vm_max_concurrency` | G | `datasource` |

429 and 503 are separate: this is VictoriaMetrics shedding load. `rejected_total` grows when a merged query is
too large and Dasha splits it in half (`max_query_bytes`). `in_flight` against `max_concurrency` shows how much
of the concurrency limit is in use.

### Log sources

| Metric | Type | Labels |
| --- | --- | --- |
| `dasha_log_requests_total` | C | `source`, `result`: `ok`, `error`, `timeout`, `canceled` |
| `dasha_log_request_duration_seconds` | H | `source` |

### Auto-snapshots

| Metric | Type | Labels |
| --- | --- | --- |
| `dasha_autosnapshot_leader` | G | |
| `dasha_autosnapshot_heartbeat_timestamp_seconds` | G | |
| `dasha_autosnapshot_last_tick_timestamp_seconds` | G | |
| `dasha_autosnapshot_tick_duration_seconds` | H | |
| `dasha_autosnapshot_tick_errors_total` | C | |
| `dasha_autosnapshot_triggers_total` | C | `pg_cluster`, `trigger`: `activity_spike`, `role_change`, `activity_drop`, `deferred` |
| `dasha_autosnapshot_snapshots_total` | C | `kind`: `activity`, `io`, `locks`, `hot` |
| `dasha_autosnapshot_snapshot_errors_total` | C | `pg_cluster`, `kind` |
| `dasha_autosnapshot_retention_partitions_dropped_total` | C | `kind`: `snapshots`, `io`, `hot` |

Daemon state:

| State | Sign |
| --- | --- |
| waiting for leadership | `leader == 0`, `/metrics` responds |
| leader, working | `leader == 1`, fresh `last_tick` and `heartbeat` |
| leader, stuck | `leader == 1`, stale `last_tick` or `heartbeat` |

Without `storage.leader_election` the daemon is leader from the start. Timestamps are 0 until the first tick.

`triggers_total` counts fired triggers, that is, snapshot attempts. Retention drops daily partitions, so it
counts partitions, not snapshots.

### Discovery

| Metric | Type | Labels |
| --- | --- | --- |
| `dasha_discovery_runs_total` | C | `entry`, `result`: `ok`, `error` |
| `dasha_discovery_last_run_duration_seconds` | G | `entry` |
| `dasha_discovery_last_success_timestamp_seconds` | G | `entry` |
| `dasha_discovery_clusters` | G | `entry` |
| `dasha_discovery_instances` | G | `entry` |

`entry` is the name of the `discovery` entry. Clusters rejected for a duplicate name are not counted.

Probes do not catch a failing discovery source: readiness is set once, and restarting the pod would not fix
the cloud API. An alert for `refresh_interval: 5m` (the second branch covers an entry that never succeeded):

```yaml
- alert: DashaDiscoveryStale
  expr: |
    time() - dasha_discovery_last_success_timestamp_seconds > 3 * 300
    or (dasha_discovery_last_run_duration_seconds unless dasha_discovery_last_success_timestamp_seconds)
  for: 5m
```

### Storage and background jobs

| Metric | Type | Labels |
| --- | --- | --- |
| `dasha_storage_pool_connections` | G | `state` |
| `dasha_storage_pool_max_connections` | G | |
| `dasha_storage_pool_empty_acquire_wait_seconds_total` | C | |
| `dasha_storage_errors_total` | C | `kind`, same values as for clusters |
| `dasha_job_last_success_timestamp_seconds` | G | `task` |
| `dasha_job_errors_total` | C | `task` |

`task`: `pat_sweeper`, `pii_catalog`, `autosnapshot_retention`, `io_retention`, `hot_retention`,
`insights_retention`. A job interrupted by process shutdown counts as neither success nor error. A database
that is unreachable during the PII catalog run shows in that database's status, not in the job errors.

### MCP

| Metric | Type | Labels |
| --- | --- | --- |
| `dasha_mcp_tool_calls_total` | C | `tool` |
| `dasha_mcp_tool_errors_total` | C | `tool` |
| `dasha_mcp_tool_shrunk_total` | C | `tool` |
| `dasha_mcp_tool_refused_total` | C | `tool` |
| `dasha_mcp_tool_result_bytes` | H | `tool` |
| `dasha_mcp_api_requests_total` | C | `code`: `2xx`…`5xx`, `timeout`, `error` |
| `dasha_mcp_api_request_duration_seconds` | H | |

Counters cover all tokens. `shrunk` means the result was narrowed to fit the budget, `refused` means the tool
refused because of the result size; a refusal is also an error. An unknown tool name is written as `unknown`.
`dasha_mcp_api_*` are requests from `dasha-mcp` to the Dasha API.

## Series count

`dasha` in API mode exposes up to 2400 series, almost regardless of the number of clusters; typically
1200–1500, since HTTP series appear only for routes that were called. The HTTP histogram is the largest part.
Failing clusters add one series per error kind.

`dasha autosnapshot` exposes about 200 series plus per-cluster errors, `dasha-mcp` up to 500.

To check: `curl -s localhost:9090/metrics | grep -vc '^#'`.
