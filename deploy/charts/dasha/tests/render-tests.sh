#!/usr/bin/env bash
# Render tests for the chart: assert that `helm template` accepts valid value
# combinations and rejects invalid ones. Run from anywhere: tests/render-tests.sh
set -uo pipefail

CHART="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FAILED=0

# render_ok <name> <helm --set args...>
render_ok() {
  local name="$1"; shift
  local out
  if out=$(helm template test "$CHART" "$@" 2>&1); then
    echo "ok       $name"
  else
    echo "FAIL     $name — expected a successful render, helm said:"
    echo "$out" | sed 's/^/           /'
    FAILED=1
  fi
}

# render_fails <name> <expected substring> <helm --set args...>
render_fails() {
  local name="$1" want="$2"; shift 2
  local out
  if out=$(helm template test "$CHART" "$@" 2>&1); then
    echo "FAIL     $name — expected the render to be rejected, but it succeeded"
    FAILED=1
  elif [[ "$out" != *"$want"* ]]; then
    echo "FAIL     $name — rejected, but not for the expected reason; helm said:"
    echo "$out" | sed 's/^/           /'
    FAILED=1
  else
    echo "ok       $name"
  fi
}

GW_TLS=(
  --set gatewayAPI.enabled=true
  --set gatewayAPI.tls.enabled=true
  --set gatewayAPI.tls.redirect=true
  --set gatewayAPI.createGateway=false
  --set gatewayAPI.existingGateway.name=shared-gw
)

render_ok "existing gateway: distinct listeners for main and redirect route" \
  "${GW_TLS[@]}" \
  --set gatewayAPI.existingGateway.sectionName=https \
  --set gatewayAPI.existingGateway.redirectSectionName=http

render_fails "existing gateway: same listener for main and redirect route" \
  "are both \"https\"" \
  "${GW_TLS[@]}" \
  --set gatewayAPI.existingGateway.sectionName=https \
  --set gatewayAPI.existingGateway.redirectSectionName=https

render_fails "existing gateway: redirect listener without a main listener" \
  "existingGateway.sectionName is empty" \
  "${GW_TLS[@]}" \
  --set gatewayAPI.existingGateway.redirectSectionName=http

render_fails "existing gateway without a name" \
  "requires gatewayAPI.existingGateway.name" \
  --set gatewayAPI.enabled=true \
  --set gatewayAPI.createGateway=false

render_fails "ingress and gateway API at the same time" \
  "mutually exclusive" \
  --set ingress.enabled=true \
  --set gatewayAPI.enabled=true

render_ok "prefix: nested path" --set config.base_path=/tools/dasha/
render_ok "prefix: headless backend" --set config.base_path=/dasha --set frontend.enabled=false --set ingress.enabled=true
for prefix in "" / /apiary /authentication /mcp-tools /tools/api; do
  render_ok "prefix: ${prefix:-root}" --set-string "config.base_path=$prefix"
done
render_fails "prefix: relative path" "config.base_path" --set config.base_path=dasha
render_fails "prefix: traversal" "config.base_path" --set config.base_path=/tools/../dasha
render_fails "prefix: foreign origin" "config.base_path" --set config.base_path=//example.com
render_fails "prefix: invalid type" "config.base_path" --set config.base_path=false
for prefix in /api /api/ /auth /auth/ /mcp /mcp/ /api/auth /api/autosnapshot/clusters /auth/tools /mcp/tools; do
  render_fails "prefix: reserved first segment $prefix" "config.base_path" --set "config.base_path=$prefix"
done

out=$(helm template test "$CHART" --set config.base_path=/tools/dasha/ --set ingress.enabled=true)
for expected in 'base_path: /tools/dasha' 'value: "/tools/dasha"' 'path: "/tools/dasha/"' 'path: /tools/dasha'; do
  if ! grep -Fq "$expected" <<<"$out"; then
    echo "FAIL: chart prefix lost: $expected"
    FAILED=1
  fi
done


out=$(helm template test "$CHART")
if ! grep -A1 -F 'name: API_PROXY_READ_TIMEOUT' <<<"$out" | grep -Fq 'value: "30s"'; then
  echo "FAIL: default API_PROXY_READ_TIMEOUT is not 30s"
  FAILED=1
fi
if grep -Fq 'http_server' <<<"$out"; then
  echo "FAIL: http_server rendered without being set"
  FAILED=1
fi

out=$(helm template test "$CHART" --set frontend.proxyReadTimeout=150s \
  --set config.http_server.read_timeout=2m --set config.http_server.write_timeout=2m)
if ! grep -A1 -F 'name: API_PROXY_READ_TIMEOUT' <<<"$out" | grep -Fq 'value: "150s"'; then
  echo "FAIL: frontend.proxyReadTimeout not passed to the frontend"
  FAILED=1
fi
for expected in 'read_timeout: 2m' 'write_timeout: 2m'; do
  if ! grep -Fq "$expected" <<<"$out"; then
    echo "FAIL: http_server lost: $expected"
    FAILED=1
  fi
done

render_ok "proxyReadTimeout: bare seconds" --set frontend.proxyReadTimeout=90
render_ok "proxyReadTimeout: null falls back to 30s" --set frontend.proxyReadTimeout=null
render_fails "proxyReadTimeout: integer 0" "frontend.proxyReadTimeout" --set frontend.proxyReadTimeout=0
for value in 0s 1d '30 s' '30s;'; do
  render_fails "proxyReadTimeout: invalid $value" "frontend.proxyReadTimeout" --set-string "frontend.proxyReadTimeout=$value"
done

# doc <rendered> <kind> <name>: one manifest out of a `helm template` stream.
doc() {
  awk -v kind="$2" -v name="$3" '
    function flush() { if (k && n) printf "%s", buf; buf = ""; k = 0; n = 0 }
    /^---/ { flush(); next }
    { buf = buf $0 "\n" }
    $0 == "kind: " kind { k = 1 }
    $0 == "  name: " name { n = 1 }
    END { flush() }' <<<"$1"
}

# expect <what> <text> <substring>; expect_not is the reverse.
expect() {
  grep -Fq -- "$3" <<<"$2" || { echo "FAIL: $1: missing $3"; FAILED=1; }
}
expect_not() {
  ! grep -Fq -- "$3" <<<"$2" || { echo "FAIL: $1: unexpected $3"; FAILED=1; }
}

# env_value <manifest> <variable>: the value line right after the name.
env_value() {
  grep -A1 -F "name: $2" <<<"$1" | tail -n1 | sed 's/^ *//'
}

ALL=(--set autosnapshot.enabled=true --set mcp.enabled=true)

out=$(helm template test "$CHART" "${ALL[@]}" --set 'backend.extraEnv[0].name=EXTRA' --set 'backend.extraEnv[0].value=1')
for c in backend autosnapshot; do
  d=$(doc "$out" Deployment "test-dasha-$c")
  expect "metrics: $c port" "$d" 'name: metrics'
  expect "metrics: $c port" "$d" 'containerPort: 9090'
  [[ $(env_value "$d" DASHA_TELEMETRY_METRICS_ENABLED) == 'value: "true"' ]] \
    || { echo "FAIL: metrics: $c endpoint not enabled"; FAILED=1; }
  [[ $(env_value "$d" DASHA_TELEMETRY_METRICS_LISTEN) == 'value: ":9090"' ]] \
    || { echo "FAIL: metrics: $c listen is not :9090"; FAILED=1; }
done
expect "metrics: backend extraEnv kept" "$(doc "$out" Deployment test-dasha-backend)" 'name: EXTRA'
d=$(doc "$out" Deployment test-dasha-mcp)
expect "metrics: mcp port" "$d" 'containerPort: 9090'
expect "metrics: mcp flag" "$d" '- "--metrics-listen=:9090"'
for c in backend autosnapshot mcp; do
  d=$(doc "$out" Service "test-dasha-$c-metrics")
  expect "metrics: $c service" "$d" 'type: ClusterIP'
  expect "metrics: $c service" "$d" 'dasha.io/metrics: "true"'
  expect "metrics: $c service" "$d" 'targetPort: metrics'
  expect "metrics: $c service selector" "$d" "app.kubernetes.io/component: $c"
  expect_not "metrics: $c main service" "$(doc "$out" Service "test-dasha-$c")" 'metrics'
done
expect_not "metrics: no ServiceMonitor by default" "$out" 'kind: ServiceMonitor'

out=$(helm template test "$CHART")
expect_not "metrics: autosnapshot service without autosnapshot" "$out" 'test-dasha-autosnapshot-metrics'
expect_not "metrics: mcp service without mcp" "$out" 'test-dasha-mcp-metrics'

out=$(helm template test "$CHART" "${ALL[@]}" --set metrics.enabled=false)
expect_not "metrics off: port" "$out" 'name: metrics'
expect_not "metrics off: services" "$out" 'dasha.io/metrics'
expect "metrics off: mcp flag" "$(doc "$out" Deployment test-dasha-mcp)" '- --metrics-listen='
for c in backend autosnapshot; do
  d=$(doc "$out" Deployment "test-dasha-$c")
  [[ $(env_value "$d" DASHA_TELEMETRY_METRICS_ENABLED) == 'value: "false"' ]] \
    || { echo "FAIL: metrics off: $c endpoint not turned off"; FAILED=1; }
  expect_not "metrics off: $c listen" "$d" 'DASHA_TELEMETRY_METRICS_LISTEN'
done
expect_not "metrics off: ServiceMonitor" \
  "$(helm template test "$CHART" --set metrics.enabled=false --set metrics.serviceMonitor.enabled=true)" \
  'kind: ServiceMonitor'

out=$(helm template test "$CHART" "${ALL[@]}" --set metrics.port=9100 \
  --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.labels.release=kps)
d=$(doc "$out" ServiceMonitor test-dasha)
expect "serviceMonitor: extra label" "$d" 'release: kps'
expect "serviceMonitor: selector" "$d" 'dasha.io/metrics: "true"'
expect "serviceMonitor: port" "$d" '- port: metrics'
expect "serviceMonitor: interval" "$d" 'interval: 30s'
expect "metrics: custom port" "$(doc "$out" Service test-dasha-mcp-metrics)" 'port: 9100'
expect "metrics: custom port" "$(doc "$out" Deployment test-dasha-mcp)" '- "--metrics-listen=:9100"'

out=$(helm template test "$CHART" "${ALL[@]}" --set service.type=LoadBalancer --set mcp.service.type=LoadBalancer)
expect "metrics: main service follows service.type" "$(doc "$out" Service test-dasha-backend)" 'type: LoadBalancer'
for c in backend autosnapshot mcp; do
  expect "metrics: $c service stays ClusterIP" "$(doc "$out" Service "test-dasha-$c-metrics")" 'type: ClusterIP'
done

for mode in "--set ingress.enabled=true" "--set gatewayAPI.enabled=true"; do
  # shellcheck disable=SC2086
  out=$(helm template test "$CHART" "${ALL[@]}" --set config.base_path=/dasha $mode)
  for kind in Ingress HTTPRoute; do
    d=$(awk '/^---/{if (b ~ /\nkind: '"$kind"'\n/) printf "%s", b; b="\n"; next} {b = b $0 "\n"}
      END {if (b ~ /\nkind: '"$kind"'\n/) printf "%s", b}' <<<"$out")
    expect_not "metrics: $kind" "$d" 'metrics'
    expect_not "metrics: $kind" "$d" '9090'
  done
done

# `helm upgrade --reuse-values` from a chart without the metrics block: null
# drops the key, as the old chart's defaults do.
out=$(helm template test "$CHART" "${ALL[@]}" --set metrics=null)
d=$(doc "$out" Deployment test-dasha-backend)
expect "metrics: no values block, backend port" "$d" 'containerPort: 9090'
[[ $(env_value "$d" DASHA_TELEMETRY_METRICS_LISTEN) == 'value: ":9090"' ]] \
  || { echo "FAIL: metrics: no values block, backend listen is not :9090"; FAILED=1; }
expect "metrics: no values block, mcp flag" "$(doc "$out" Deployment test-dasha-mcp)" '- "--metrics-listen=:9090"'
expect "metrics: no values block, service" "$(doc "$out" Service test-dasha-autosnapshot-metrics)" 'port: 9090'

expect_not "metrics: no values block, ServiceMonitor" "$out" 'kind: ServiceMonitor'

# A Service name is at most 63 characters; the metrics suffix must survive a long fullname.
long=$(printf 'a%.0s' {1..60})
out=$(helm template test "$CHART" "${ALL[@]}" --set fullnameOverride="$long")
for c in backend autosnapshot mcp; do
  name=$(printf '%s\n' "$out" | grep -A3 '^kind: Service$' | sed -n "s/^  name: \(.*-$c-metrics\)$/\1/p")
  if [[ -z "$name" || ${#name} -gt 63 ]]; then
    echo "FAIL: metrics: long fullname, $c service name '$name' (${#name} chars)"; FAILED=1
  fi
done

# Two releases that differ only in the part the cut drops keep distinct Services.
stem=$(printf 'a%.0s' {1..47})
for c in backend autosnapshot mcp; do
  names=()
  for rel in "${stem}b" "${stem}c"; do
    names+=("$(helm template "$rel" "$CHART" "${ALL[@]}" | grep -A3 '^kind: Service$' \
      | sed -n "s/^  name: \(.*-$c-metrics\)$/\1/p")")
  done
  if [[ -z "${names[0]}" || "${names[0]}" == "${names[1]}" || ${#names[0]} -gt 63 || ${#names[1]} -gt 63 ]]; then
    echo "FAIL: metrics: long release names, $c services '${names[0]}' and '${names[1]}'"; FAILED=1
  fi
done
render_ok "metrics: serviceMonitor block missing" --set metrics.serviceMonitor=null

render_fails "metrics: port of the API" "backend.port" --set metrics.port=8000
render_fails "metrics: port of MCP" "mcp.port" --set mcp.enabled=true --set metrics.port=8765
render_fails "metrics: port out of range" "metrics.port" --set metrics.port=0
render_ok "metrics: MCP port free while MCP is off" --set metrics.port=8765
render_ok "metrics: off with a clashing port" --set metrics.enabled=false --set metrics.port=8000

d=$(doc "$(helm template test "$CHART")" Deployment test-dasha-backend)
expect "probes: readiness path" "$d" 'path: /readyz'
expect "probes: preStop" "$d" 'command: ["sleep", "5"]'
expect_not "probes: preStop off" "$(doc "$(helm template test "$CHART" --set backend.preStopSleepSeconds=0)" \
  Deployment test-dasha-backend)" 'lifecycle:'
# `helm upgrade --reuse-values` from a chart without these keys.
expect_not "probes: no values" "$(doc "$(helm template test "$CHART" --set backend.readinessProbe=null \
  --set backend.livenessProbe=null)" Deployment test-dasha-backend)" 'null'

exit "$FAILED"
