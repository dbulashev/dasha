# Метрики самой Dasha

[English version](../en/monitoring.md) · [← README](../../README.ru.md)

Dasha отдаёт свои метрики в формате Prometheus: как отвечает API, как работают пулы к кластерам, запросы в
VictoriaMetrics и источники логов, автоснимки, discovery и фоновые задачи. По ним видно, что тормозит или
сломалось в самой Dasha, а не в наблюдаемых кластерах.

## Где и как включить

Метрики отдаются на отдельном порту по `GET /metrics`, без авторизации. Порт API их не отдаёт.

| Процесс | Адрес по умолчанию | Как поменять |
| --- | --- | --- |
| `dasha` | `:9090` | `telemetry.metrics` в `dasha.yaml` или `DASHA_TELEMETRY_METRICS_*` |
| `dasha autosnapshot` | `:9091` | то же |
| `dasha-mcp --http` | `:9090` | `--metrics-listen` или `DASHA_MCP_METRICS_LISTEN` |
| `dasha-mcp` в stdio | выключен | то же |

`dasha migrate` порт не открывает. Подробности о настройке — в
[конфигурации](configuration.md#метрики-самой-dasha) и [MCP-коннекторе](mcp.md#метрики).

Если порт занят, процесс не запустится и напишет, какую настройку поменять.

Наружу порт публиковать не нужно, на нём нет авторизации:

- **Helm.** У `backend`, `autosnapshot` и `mcp` появляется порт `metrics` и отдельные ClusterIP-сервисы
  `<release>-<компонент>-metrics`, даже если основной сервис — `LoadBalancer`. Ingress и HTTPRoute на этот
  порт не ведут. Если стоит Prometheus Operator, включите `metrics.serviceMonitor.enabled`, см.
  [развёртывание](deployment.md#метрики).
- **Docker Compose.** Prometheus в той же сети собирает `backend:9090` напрямую. На хост порт не
  пробрасывается: там 9090 обычно занят самим Prometheus. Если нужно, раскомментируйте строку проброса в
  `deploy/compose/docker-compose.yaml`.

В метках нет SQL, адресов хостов, пользователей и токенов. Значения меток берутся из заранее известных
наборов, всё незнакомое пишется как `other` или `unknown`.

## Дашборд Grafana

Готовый дашборд лежит в [`deploy/monitoring/grafana/dasha.json`](../../deploy/monitoring/grafana/dasha.json).
Нужен источник данных Prometheus или VictoriaMetrics. Переменная `job` выбирает таргеты Dasha, имена job могут
быть любыми.

Разделы: обзор, HTTP API, пулы и кластеры, VictoriaMetrics, логи, обзор флота, автоснимки, discovery со
storage и фоновыми задачами, MCP, рантайм Go.

В полном демо-стенде (`make demo-lab-full`) Grafana с этим дашбордом открывается на <http://localhost:3001>.

Правила алертов в комплект не входят: пишите их по метрикам ниже.

## Каталог метрик

C — счётчик, G — gauge, H — гистограмма.

### Процесс

| Метрика | Тип | Метки | Что это |
| --- | --- | --- | --- |
| `dasha_build_info` | G | `version`, `build_date`, `mode` | версия; `mode` — `api`, `autosnapshot` или `mcp` |
| `go_*`, `process_*` | | | стандартные метрики Go и процесса |

### HTTP API

| Метрика | Тип | Метки |
| --- | --- | --- |
| `dasha_http_requests_total` | C | `route`, `method`, `code` (`2xx`…`5xx`) |
| `dasha_http_request_duration_seconds` | H | `route`, `method` |
| `dasha_http_requests_in_flight` | G | |
| `dasha_http_rate_limited_total` | C | `limiter`: `api`, `logs`, `logs_compare` |
| `dasha_http_auth_rejections_total` | C | `reason`: `unauthenticated`, `casbin`, `pii_gate`, `https_required` |

`route` — шаблон пути, как в swagger: `/api/autosnapshot/clusters/{name}`. Пути, которым не нашлось маршрута,
пишутся как `unmatched`. Запросы, отклонённые авторизацией или лимитом, тоже считаются, со своим маршрутом.
Редирект на страницу входа считается отказом `unauthenticated`. Длинный опрос `activity/profile` идёт минутами,
поэтому на дашборде он исключён из p95.

### Пулы и кластеры

| Метрика | Тип | Метки | Что это |
| --- | --- | --- | --- |
| `dasha_cluster_pools` | G | | число пулов |
| `dasha_cluster_pool_connections` | G | `state`: `acquired`, `idle`, `constructing` | соединения всех пулов |
| `dasha_cluster_pool_max_connections` | G | | сумма лимитов пулов |
| `dasha_cluster_pool_empty_acquires_total` | C | | сколько раз ждали свободного соединения |
| `dasha_cluster_pool_empty_acquire_wait_seconds_total` | C | | сколько всего ждали |
| `dasha_cluster_pool_busy_total` | C | | отказы из-за занятого пула |
| `dasha_cluster_query_duration_seconds` | H | | время SQL-запросов к кластерам |
| `dasha_cluster_errors_total` | C | `pg_cluster`, `kind` | ошибки запросов к кластеру |

Метрики пулов суммарные, без метки кластера. Значения `kind`:

| `kind` | Когда |
| --- | --- |
| `connect` | не удалось подключиться: сеть, аутентификация, лимит соединений, база запускается |
| `timeout` | запрос не уложился в таймаут |
| `lock_timeout` | не дождался блокировки |
| `canceled` | клиент отменил запрос |
| `permission_denied` | не хватает прав |
| `missing_extension` | нет расширения или представления |
| `pool_busy` | пул занят |
| `other` | остальное |

Ряды появляются только у кластеров с ошибками. Метки хоста нет: упавшая реплика выглядит как упавший кластер,
какой хост — видно в логе. Проверки прав и расширений в обычной работе тоже дают `permission_denied` и
`missing_extension`, это не обязательно сбой.

### Обзор флота

| Метрика | Тип | Метки | Что это |
| --- | --- | --- | --- |
| `dasha_fleet_runs_total` | C | `result`: `complete`, `incomplete` | проходы обзора флота |
| `dasha_fleet_last_run_duration_seconds` | G | | длительность последнего прохода |
| `dasha_fleet_last_run_timestamp_seconds` | G | | когда он закончился |
| `dasha_fleet_last_run_instances` | G | `state`: `total`, `metrics`, `sql_fallback`, `uncomputed` | инстансы последнего прохода |

`metrics` — инстансы, посчитанные по VictoriaMetrics, `sql_fallback` — по SQL-снимку, в сумме это `total`.
`uncomputed` — инстансы, которые не уложились во время и остались без балла.

### VictoriaMetrics

| Метрика | Тип | Метки |
| --- | --- | --- |
| `dasha_vm_requests_total` | C | `datasource`, `kind`: `instant`, `range`; `status`: `2xx`, `429`, `503`, `4xx`, `5xx`, `timeout`, `canceled`, `error` |
| `dasha_vm_request_duration_seconds` | H | `datasource`, `kind` |
| `dasha_vm_rejected_total` | C | `datasource` |
| `dasha_vm_in_flight` | G | `datasource` |
| `dasha_vm_max_concurrency` | G | `datasource` |

429 и 503 вынесены отдельно: так VictoriaMetrics отбивается от нагрузки. `rejected_total` растёт, когда
склеенный запрос оказался слишком большим и Dasha делит его пополам (`max_query_bytes`). `in_flight` и
`max_concurrency` показывают, насколько занят лимит одновременных запросов.

### Источники логов

| Метрика | Тип | Метки |
| --- | --- | --- |
| `dasha_log_requests_total` | C | `source`, `result`: `ok`, `error`, `timeout`, `canceled` |
| `dasha_log_request_duration_seconds` | H | `source` |

### Автоснимки

| Метрика | Тип | Метки |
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

Как понять, что с демоном:

| Состояние | Признак |
| --- | --- |
| ждёт лидерства | `leader == 0`, `/metrics` отвечает |
| лидер, работает | `leader == 1`, `last_tick` и `heartbeat` свежие |
| лидер, но завис | `leader == 1`, `last_tick` или `heartbeat` давно не менялись |

Без `storage.leader_election` демон сразу считает себя лидером. Таймстемпы равны 0, пока не было первого такта.

`triggers_total` — сколько раз сработал триггер, то есть попыток снять снимок. Ретеншн удаляет дневные
партиции, поэтому считаются партиции, а не снимки.

### Discovery

| Метрика | Тип | Метки |
| --- | --- | --- |
| `dasha_discovery_runs_total` | C | `entry`, `result`: `ok`, `error` |
| `dasha_discovery_last_run_duration_seconds` | G | `entry` |
| `dasha_discovery_last_success_timestamp_seconds` | G | `entry` |
| `dasha_discovery_clusters` | G | `entry` |
| `dasha_discovery_instances` | G | `entry` |

`entry` — имя записи в `discovery`. Кластеры, отклонённые из-за совпадения имён, не считаются.

Если источник discovery недоступен, пробы этого не заметят: готовность выставляется только на старте, а
перезапуск пода облачный API не починит. Поэтому нужен алерт. Пример для `refresh_interval: 5m`, вторая
ветка срабатывает на запись, у которой не было ни одного удачного прохода:

```yaml
- alert: DashaDiscoveryStale
  expr: |
    time() - dasha_discovery_last_success_timestamp_seconds > 3 * 300
    or (dasha_discovery_last_run_duration_seconds unless dasha_discovery_last_success_timestamp_seconds)
  for: 5m
```

### Storage и фоновые задачи

| Метрика | Тип | Метки |
| --- | --- | --- |
| `dasha_storage_pool_connections` | G | `state` |
| `dasha_storage_pool_max_connections` | G | |
| `dasha_storage_pool_empty_acquire_wait_seconds_total` | C | |
| `dasha_storage_errors_total` | C | `kind`, те же значения, что у кластеров |
| `dasha_job_last_success_timestamp_seconds` | G | `task` |
| `dasha_job_errors_total` | C | `task` |

`task`: `pat_sweeper`, `pii_catalog`, `autosnapshot_retention`, `io_retention`, `hot_retention`,
`insights_retention`. Задача, прерванная остановкой процесса, не считается ни успехом, ни ошибкой. Если база
недоступна при сборе каталога PII, это видно в статусе базы, а не в ошибках задачи.

### MCP

| Метрика | Тип | Метки |
| --- | --- | --- |
| `dasha_mcp_tool_calls_total` | C | `tool` |
| `dasha_mcp_tool_errors_total` | C | `tool` |
| `dasha_mcp_tool_shrunk_total` | C | `tool` |
| `dasha_mcp_tool_refused_total` | C | `tool` |
| `dasha_mcp_tool_result_bytes` | H | `tool` |
| `dasha_mcp_api_requests_total` | C | `code`: `2xx`…`5xx`, `timeout`, `error` |
| `dasha_mcp_api_request_duration_seconds` | H | |

Счётчики общие для всех токенов. `shrunk` — ответ пришлось сузить под бюджет, `refused` — tool отказал из-за
размера ответа, такой отказ входит и в ошибки. Незнакомое имя tool пишется как `unknown`.
`dasha_mcp_api_*` — запросы `dasha-mcp` к API Dasha.

## Сколько рядов

У `dasha` в режиме API до 2400 рядов, почти независимо от числа кластеров. Обычно 1200–1500: ряды HTTP
появляются только у маршрутов, которые кто-то вызывал. Больше всего рядов даёт гистограмма HTTP. К этому
добавляется по ряду на каждый вид ошибки у сбойных кластеров.

У `dasha autosnapshot` около 200 рядов плюс ошибки по кластерам, у `dasha-mcp` до 500.

Проверить: `curl -s localhost:9090/metrics | grep -vc '^#'`.
