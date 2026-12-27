# MCP Connector (dasha-mcp)

[Русская версия](../ru/mcp.md) · [← README](../../README.md)

`dasha-mcp` is a separate, **read-only** [MCP](https://modelcontextprotocol.io) server over the Dasha API. It lets AI assistants query the fleet's PostgreSQL diagnostics as tools/prompts, forwarding each caller's token to Dasha so its RBAC is preserved. Any MCP-compatible client works — Claude Desktop, Claude Code, Cursor, Continue, **opencode**, etc.

- **Tools (35):** `list_clusters`, `fleet_health`, `get_instance_info`, `get_health_score`, `get_health_recommendations`, `health_details` (turns a recommendation into a target: pass its `rule_id` as `detail` to get the offending tables, databases or sessions — the per-table drill-downs also take a `database`, the instance-wide ones do not), `health_trend`, `health_databases`, `top_queries` (by time/WAL), `query_report`, `list_snapshots`, `query_compare`, `running_queries`, `blocked_queries`, `list_indexes` (missing/unused/usage), `unused_index_report` (cluster-wide verdict on whether an index is safe to DROP: weighs the scan counter against every host of the cluster and against the statistics window behind it, because `idx_scan` is not replicated and a counter without its window means nothing), `index_advisor` (the other side of the same question — which index to create: the statements of every cluster host are parsed and btree candidates no existing index already covers come back with ready DDL, the statements behind each one and the share of workload time they hold, plus the gaps that say when an empty list is not a clean bill of health; built on demand, so it takes a longer timeout), `top_tables`, `schema_lint` / `schema_lint_summary` (structural defects of a schema from the system catalog: sequences running out of values, tables without a primary key, unlogged relations, schemas PUBLIC may create in — with a `skipped` list naming the checks that could not run, so a missing check is never mistaken for a clean result), `hot_tables` / `hot_indexes` (top hot objects per metric class — reads/writes/io — from the daily delta snapshots, summed over every cluster host, with a coverage ratio that says how representative the top is; needs snapshot storage), `describe_table`, `get_replication`, `settings_analyze`, `wait_events`, `connections`, `vacuum_danger`, `search_logs` (PostgreSQL/pooler logs of any cluster with a log source — Yandex MDB, an OpenSearch index or a VictoriaLogs stream; rate-limited per user), `plan_insights` / `query_plans` / `plan_regressions` (the plans `auto_explain` writes to the logs: one read of a window counted by event category with plan groups and their rule findings, the plans of one statement as EXPLAIN-like trees, and a comparison of two windows: the statements whose plan got worse or whose slow runs multiplied, and apart from them the statements with plans in the current window only — every scan is stored under a `scan_id` that later calls read without touching the logs; the plans are only the runs slower than `auto_explain.log_min_duration`), `io_summary` / `io_trend` (physical I/O from `pg_stat_io`, broken down by backend type, object and context, and its shape over time — the only tools that see I/O done by autovacuum, the checkpointer and the WAL writer rather than by client backends; PostgreSQL 16+ and snapshot storage), `sample_activity` (live sampling of `pg_stat_activity` over a 5–60 s window: average active sessions by wait class, the top events, statements, databases, users and applications; the call blocks for the whole window and sees no history; PostgreSQL 14+). All are annotated **read-only** and closed-world so compatible clients can surface (and auto-approve) them as safe. The server also ships usage **instructions** that prime the model on which tool/prompt to reach for.
- **Prompts (5):** `diagnose_cluster`, `explain_health_score`, `find_index_opportunities`, `investigate_slow_queries`, `fleet_overview` — linear playbooks: numbered steps, one tool per step, with an interpretation criterion on each (built for models without deep PostgreSQL expertise; strong models simply move faster through them).
- **Resources (8):** an embedded knowledge base the model can read on demand — `dasha://kb/health-rules` (every health rule with LOW/MED/HIGH thresholds and first actions), `dasha://kb/schema-checks` (every schema-check code, the params it fills and its first action), `dasha://kb/index-advisor` (how to read index candidates, warning codes and gaps), `dasha://kb/log-plans` (how to read plans from the logs: the slow-tail sample, partial windows, empty reasons, every finding code with its threshold, regression reasons, statements only in the current window), `dasha://kb/wait-events` (wait event glossary), `dasha://kb/pg-stat-io` (how to read the `pg_stat_io` counters), `dasha://kb/workflow` (complaint-to-tool-chain playbooks and API care rules). Plus `dasha://mcp/tool-stats` for the operator: per-tool call count, result size (average, maximum, histogram) and how often a result was narrowed or refused, since the server started; in HTTP mode each token sees only its own calls.
- **Language:** `--lang en|ru` (or `DASHA_MCP_LANG`) selects the language of the knowledge base, playbooks and instructions; tool names, schemas and results stay English.
- **Timeouts:** `--timeout` (default 15s) bounds every API call; `index_advisor`, the bloat scan of `describe_table` and the log scans of `plan_insights`, `query_plans` and `plan_regressions`, and `sample_activity` use `--slow-timeout` (default 90s). Raise `--slow-timeout` above the backend's `index_advisor.timeout` if that setting is raised.
- **Result size:** `--max-result-bytes` (or `DASHA_MCP_MAX_RESULT_BYTES`, default 65536) is the budget of one tool result; keep it below the client's inline limit. The budget applies to tools that narrow their own result: such a result opens with a `{"shaped":…}` block naming what was folded and the parameter for the full view. Narrowing tools: `describe_table`, `health_trend`, `list_clusters`, `plan_insights`, `plan_regressions`, `query_compare`, `query_plans`; a result already narrowed as far as it goes is held to the 256 KB ceiling instead. The rest keep a 256 KB ceiling (or the budget, if larger) and refuse above it, naming what to reduce.
- **Unknown names:** a 404 answers with what did not resolve (`scope`: cluster, instance, database; object when a name the cluster list cannot confirm (a table, a snapshot, or a database or host the cluster does not list) does not exist or the endpoint is disabled; feature when the endpoint is disabled in Dasha's configuration) and up to five similar names; the call stays an error and is never repeated under a suggested name.

**Prerequisite:** a Dasha API token — a [personal access token](auth.md#personal-access-tokens-optional) (`dasha_pat_…`) or a static config token. It determines the role (`viewer` is enough).

## Build

```bash
cd backend && go build -o dasha-mcp ./cmd/dasha-mcp
# or a container image:
docker build -f deploy/images/Dockerfile.mcp -t dasha-mcp .
```

## stdio (local — Claude Desktop / Claude Code / opencode / Cursor)

The client launches the binary and talks over stdin/stdout; the token is the `DASHA_MCP_TOKEN` env var.

**Claude Desktop** (`claude_desktop_config.json`) or **Cursor** (`.cursor/mcp.json`):

```json
{
  "mcpServers": {
    "dasha": {
      "command": "/path/to/dasha-mcp",
      "args": ["--dasha-url", "http://localhost:8000"],
      "env": { "DASHA_MCP_TOKEN": "dasha_pat_…" }
    }
  }
}
```

**Claude Code:**

```bash
claude mcp add dasha --env DASHA_MCP_TOKEN=dasha_pat_… -- /path/to/dasha-mcp --dasha-url http://localhost:8000
```

**opencode** (`opencode.json` or `~/.config/opencode/opencode.json`):

```json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "dasha": {
      "type": "local",
      "command": ["/path/to/dasha-mcp", "--dasha-url", "http://localhost:8000"],
      "enabled": true,
      "environment": { "DASHA_MCP_TOKEN": "dasha_pat_…" }
    }
  }
}
```

## HTTP/SSE (shared / multi-user)

Run it as a service; **each request carries its own token** (no shared server token), so per-user RBAC is preserved:

```bash
dasha-mcp --http :8765 --dasha-url http://dasha-backend:8000
# container:
docker run -p 8765:8765 dasha-mcp --http :8765 --dasha-url http://dasha-backend:8000
```

Point a remote-MCP client at `http://<host>:8765` and send the token as `Authorization: Bearer dasha_pat_…` (or `X-API-Key`). For example, **opencode**:

```json
{
  "mcp": {
    "dasha": {
      "type": "remote",
      "url": "http://localhost:8765",
      "enabled": true,
      "headers": { "Authorization": "Bearer dasha_pat_…" }
    }
  }
}
```

The server is read-only (no mutating endpoints are exposed) and runs as a non-root user. Hardening: tool results are size-capped (see Result size above; never truncated into invalid JSON); the per-token server cache is hashed and bounded; tokens are never logged. Put the HTTP transport behind TLS in shared deployments; rate limiting is enforced upstream by Dasha's per-identity limiter (each PAT is a distinct identity), so it applies through the passthrough.

## Metrics

`dasha-mcp` serves Prometheus metrics at `GET /metrics`: calls, errors, narrowed and refused results per
tool, result size, requests to the Dasha API. Catalog: [Dasha's own metrics](monitoring.md#mcp).

Set the address with `--metrics-listen` or `DASHA_MCP_METRICS_LISTEN`; an empty value turns the port off. In
HTTP mode it defaults to `:9090` and must differ from the `--http` port. Over stdio it is off by default: there
the client starts `dasha-mcp` on the user's machine, often several at once, and the second would fail on the
taken port. Set the address explicitly if you need metrics over stdio.

In the Helm chart the address comes from `metrics.port`, and `mcp.port` must differ from it.

## Multiple Dasha instances (environments)

Each environment (dev / stage / prod) runs its own Dasha and its own `dasha-mcp`. Register them as separate MCP servers on the client — the server name namespaces everything (tools, prompts and `dasha://kb/*` resources are tracked per server, so URIs never clash):

```json
"mcpServers": {
  "dasha-dev":  { "command": "dasha-mcp", "args": ["--dasha-url", "https://dasha.dev.example.com"],  "env": { "DASHA_MCP_TOKEN": "dasha_pat_…" } },
  "dasha-prod": { "command": "dasha-mcp", "args": ["--dasha-url", "https://dasha.prod.example.com"], "env": { "DASHA_MCP_TOKEN": "dasha_pat_…" } }
}
```

Personal access tokens are per-instance: a PAT minted on dev is not valid on prod.

## Kubernetes (Helm)

The chart ships an optional, gated MCP Deployment + Service (HTTP mode). Enable it and the server is wired to the in-cluster backend automatically:

```yaml
# values.yaml
mcp:
  enabled: true
  port: 8765
  # dashaUrl: ""   # empty = in-cluster {release}-backend Service
  # lang: ru       # knowledge-base / playbook language (default en)
  # frontendProxy: true   # publish at <dasha-host>/mcp (default); false = expose the Service yourself
```

HTTP mode is strict per-user passthrough: the chart deliberately offers no shared fallback token — every client must send its own credential per request, keeping RBAC and audit per-user.

This creates `{release}-mcp` Deployment + `ClusterIP` Service on port `8765`. By default the frontend nginx proxies `/mcp` to that Service, so the connector is reachable on the dashboard's own host and TLS — no second Ingress or certificate:

```jsonc
{ "url": "https://dasha.example.com/mcp", "headers": { "Authorization": "Bearer dasha_pat_…" } }
```

The SSE stream is passed through unbuffered; the client's token is forwarded untouched, so RBAC stays per-user. Set `mcp.frontendProxy: false` to drop the chart-managed proxy and expose the endpoint yourself instead — front the `{release}-mcp` Service with your own Ingress/Gateway (terminate TLS there), or publish it directly via `mcp.service.type`. In a headless deploy (`frontend.enabled: false`) there is no nginx, so the chart adds the `/mcp` rule to the Ingress/HTTPRoute directly.

