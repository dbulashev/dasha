# Развёртывание

[English version](../en/deployment.md) · [← README](../../README.ru.md)

## Docker Compose

Самый простой способ запустить Dasha с готовыми образами:

```bash
cd deploy/compose
# Отредактируйте dasha.yaml под ваши кластеры
docker compose up -d
# Откройте http://localhost:3000
```

Prometheus из той же сети собирает метрики самой Dasha с `backend:9090`. На хост этот порт не пробрасывается, см. [Метрики самой Dasha](monitoring.md).

## Docker-образы

Мультиархитектурные образы (`linux/amd64`, `linux/arm64`) публикуются на Docker Hub при каждом релизе:

| Образ | Описание |
|-------|----------|
| `dbulashev/dasha-backend` | Go API-сервер |
| `dbulashev/dasha-frontend` | Nginx + Vue SPA, проксирует `/api/` на бэкенд |
| `dbulashev/dasha-mcp` | MCP-коннектор для AI-ассистентов (stdio / HTTP) |

Фронтенд принимает переменную окружения `BACKEND_URL` (по умолчанию: `backend:8000`). `API_PROXY_READ_TIMEOUT` (по умолчанию `30s`) задаёт `proxy_read_timeout` для `/api/`, см. [Таймауты HTTP](configuration.md#таймауты-http).

## Helm Chart

Чарт публикуется как OCI-артефакт в GitHub Container Registry:

```bash
helm install dasha oci://ghcr.io/dbulashev/charts/dasha --version 0.1.5
```

### Минимальная конфигурация (статические кластеры)

```yaml
config:
  clusters:
    - name: production
      username: monitoring_user
      password_from_env: PG_PASSWORD
      databases: [myapp]
      hosts: [pg-master.example.com]

secrets:
  existingSecret: my-pg-credentials  # должен содержать ключ PG_PASSWORD
```

### С ESO (External Secrets Operator)

```yaml
config:
  clusters:
    - name: production
      username: monitoring_user
      password_from_env: PG_PASSWORD
      databases: [myapp]
      hosts: [pg-master.example.com]

secrets:
  externalSecret:
    enabled: true
    refreshInterval: "1m"
    secretStoreRef:
      name: vault-backend
      kind: ClusterSecretStore
    data:
      - secretKey: PG_PASSWORD
        remoteRef:
          key: dasha/production
          property: password
```

### Дополнительные переменные окружения (`extraEnv` / `extraEnvFrom`)

Блок `secrets.` подключает к поду ровно один Secret через `envFrom`, поэтому имена переменных обязаны совпадать с именами ключей в этом Secret. Если Secret создаёт кто-то другой — Dex, оператор, соседний чарт, — ключи в нём названы по-своему, а `envFrom` переименовывать не умеет. `backend.extraEnv` объявляет каждую переменную явно и ссылается на конкретный ключ, за счёт чего переименование и происходит:

```yaml
config:
  auth:
    mode: oidc
    oidc:
      issuer_url: "https://dex.example.com"
      client_id: dasha
      client_secret_from_env: DASHA_OIDC_SECRET

backend:
  extraEnv:
    - name: DASHA_OIDC_SECRET     # переменная, которую ждёт конфиг
      valueFrom:
        secretKeyRef:
          name: dasha-oidc-secret
          key: clientSecret       # ключ, который реально создал Dex
```

`backend.extraEnvFrom` закрывает вторую проблему — подключение источников сверх единственного собственного Secret'а чарта (`secrets.existingSecret` либо созданного через `secrets.externalSecret`). Он импортирует Secret/ConfigMap целиком, имена переменных равны именам ключей, поэтому каждый ключ обязан быть валидным именем переменной окружения — остальные Kubernetes молча пропускает: ключ `client-secret` до пода не доедет, а `clientSecret` доедет:

```yaml
backend:
  extraEnvFrom:
    - secretRef:
        name: dasha-db-passwords
```

Оба параметра есть и у `autosnapshot` — демон читает тот же конфиг, значит ему нужны те же переменные. При совпадении имён `extraEnv` побеждает всё, что приходит через `envFrom`, а внутри `envFrom` побеждает источник, указанный позже: собственный Secret чарта идёт первым, поэтому `extraEnvFrom` его перекрывает.

Переменные `DASHA_TELEMETRY_METRICS_*` чарт задаёт сам. Не дублируйте их в `extraEnv`: порт метрик меняется через `metrics.port`, выключаются метрики через `metrics.enabled`. Дубль имени в списке `env` server-side apply (Helm 4, Argo CD с `ServerSideApply`) отвергает. Обычный apply может его пропустить, и тогда всё зависит от значения: если `DASHA_TELEMETRY_METRICS_LISTEN` расходится с `metrics.port`, процесс слушает не тот порт, на который смотрят `containerPort` и metrics-Service, и скрейп ломается, а `DASHA_TELEMETRY_METRICS_ENABLED` может выключить endpoint совсем.

### С сервис-дискавери Yandex MDB

```yaml
config:
  discovery:
    yandex_mdb_prod:
      type: yandex-mdb
      config:
        authorized_key: /secrets/prod/authorized_key.json
        folder_id: "b1g..."
        user: monitoring_user
        password_from_env: DISCOVERY_PROD_PASSWORD
        refresh_interval: 5m
        clusters:
          - name: ".*"

secrets:
  externalSecret:
    enabled: true
    refreshInterval: "1m"
    secretStoreRef:
      name: vault-backend
      kind: ClusterSecretStore
    data:
      - secretKey: DISCOVERY_PROD_PASSWORD
        remoteRef:
          key: dasha/discovery
          property: password

cloudSAKeys:
  - name: prod
    mountPath: /secrets/prod
    externalSecret:
      enabled: true
      refreshInterval: "1m"
      secretStoreRef:
        name: vault-backend
        kind: ClusterSecretStore
      remoteRef:
        key: dasha/discovery
        property: sa_cloud_auth_key
```

### Ingress с TLS (cert-manager)

```yaml
ingress:
  enabled: true
  className: nginx
  domain: dasha.example.com
  tls:
    enabled: true
    certManager:
      enabled: true
      issuer: cluster-issuer
```

cert-manager создаст ресурс `Certificate` в namespace приложения.

### Gateway API с TLS (cert-manager)

Портативная альтернатива Ingress — работает с любой реализацией Gateway API (Istio, NGINX Gateway Fabric, Envoy Gateway, Cilium):

```yaml
gatewayAPI:
  enabled: true
  gatewayClassName: istio
  hostname: dasha.example.com
  # Если Gateway живёт в namespace контроллера (например, istio-system),
  # задайте gatewayNamespace — Certificate создаётся в том же namespace.
  # gatewayNamespace: istio-system
  tls:
    enabled: true
    certManager:
      enabled: true
      issuer: cluster-issuer
```

`Certificate` от cert-manager создаётся в namespace Gateway (`gatewayNamespace`, по умолчанию — release namespace). Cross-namespace ссылки на secret потребовали бы `ReferenceGrant`, который чарт не рендерит — поэтому Certificate и Gateway держим в одном namespace.

Рендеримые ресурсы (все условны от `gatewayAPI.enabled: true`):
- `Gateway` — только при `gatewayAPI.createGateway: true` (по умолчанию); HTTP-listener всегда, HTTPS-listener только при `gatewayAPI.tls.enabled: true`.
- `HTTPRoute` (основной) — привязан к HTTPS-listener при `tls.enabled`, иначе к HTTP-listener.
- `HTTPRoute` (редирект HTTP→HTTPS, filter `RequestRedirect`) — только при `gatewayAPI.tls.enabled && gatewayAPI.tls.redirect`, а для чужого Gateway — дополнительно при заданном `existingGateway.redirectSectionName`.
- `Certificate` (cert-manager) — только при `gatewayAPI.tls.certManager.enabled` и когда Gateway создаёт сам чарт.

`ingress.enabled` и `gatewayAPI.enabled` взаимоисключаются — `helm template` падает, если оба true.

### HTTPRoute к уже существующему Gateway

Если в кластере уже есть общий Gateway, который живёт вне этого чарта вместе со своими сертификатами, поставьте `createGateway: false` — чарт отрендерит только `HTTPRoute` и привяжет его к этому Gateway:

```yaml
gatewayAPI:
  enabled: true
  hostname: dasha.example.com
  createGateway: false
  existingGateway:
    name: shared-gateway
    namespace: istio-system
    # Listener для привязки — при tls.enabled указывайте HTTPS.
    sectionName: https
    # Задавайте, только если редирект HTTP→HTTPS должен рендерить чарт.
    # redirectSectionName: http
  tls:
    enabled: true
```

Важное:
- `existingGateway.name` обязателен — без него `helm template` падает.
- `gatewayClassName`, `allowedRoutes` и `tls.certManager` описывают Gateway и в этом режиме игнорируются: listener'ы, сертификат и политика привязки маршрутов — на стороне владельца Gateway. `tls.enabled` по-прежнему важен: он говорит чарту, что точка входа работает по HTTPS (`auth.require_https` в конфиге), и включает рендер редирект-маршрута.
- Пустой `sectionName` привязывает маршрут ко всем подходящим listener'ам этого Gateway, включая обычный HTTP, — и Dasha начинает отдаваться открытым текстом. При `tls.enabled: true` в конфиг попадает ещё и `auth.require_https`, так что через такой HTTP-listener вход не сработает вовсе. Указывайте HTTPS-listener явно.
- Привязку из другого namespace должен разрешать `allowedRoutes` самого Gateway (`from: All` или `Selector` под namespace релиза) — чарт это проверить не может, непривязанный маршрут виден как `Accepted=False` у `HTTPRoute`.
- Редирект-маршрут рендерится только если `existingGateway.redirectSectionName` указывает на HTTP-listener: без `sectionName` он привязался бы и к HTTPS-listener, зациклив редирект на себя. Ещё требуется заданный `existingGateway.sectionName`, причём другой listener — иначе оба маршрута окажутся на одном listener'е и основной выиграет у редиректа (или редирект зациклится на себя); на таких комбинациях `helm template` падает.

### Метрики

Backend, autosnapshot и MCP отдают метрики Prometheus на порту `metrics.port` (по умолчанию 9090). Для каждого
компонента чарт создаёт отдельный ClusterIP-сервис `<release>-<компонент>-metrics` с меткой
`dasha.io/metrics: "true"`. Он остаётся ClusterIP, даже если `service.type` — `LoadBalancer`, а Ingress и
HTTPRoute на этот порт не ведут.

```yaml
metrics:
  enabled: true      # false — ни порта, ни сервисов, эндпоинт выключен
  port: 9090         # не должен совпадать с backend.port и mcp.port
  serviceMonitor:
    enabled: true    # нужны CRD Prometheus Operator
    interval: 30s
    labels:
      release: kube-prometheus-stack
```

ServiceMonitor один на релиз и выбирает сервисы по `dasha.io/metrics`. Если `mcp.port` был 9090, поменяйте
его или `metrics.port`, иначе чарт не отрендерится. Каталог метрик и дашборд — в
[Метриках самой Dasha](monitoring.md).

### Пробы

Эндпоинты `/livez` и `/readyz` backend отдаёт на основном порту. Авторизация им не нужна, HTTPS тоже, даже при
`require_https`; префикс `base_path` можно указывать, можно нет. В `dasha_http_*` они не попадают. Ingress и
HTTPRoute из чарта на них не ведут, но если backend-сервис открыт наружу напрямую, например через
`service.type: LoadBalancer`, до проб можно достучаться снаружи, а `/readyz` покажет имена записей discovery,
которые ещё не прошли первый проход.

| Эндпоинт | Код | Тело |
| --- | --- | --- |
| `/livez` | 200 | `{"status":"ok"}` |
| `/readyz`, ждёт discovery | 503 | `{"status":"starting","pending":["yc-prod"]}` |
| `/readyz`, готов | 200 | `{"status":"ready"}` |

- Под становится готов, когда каждая запись `discovery` прошла первый проход, неважно, удачно или нет.
  Обратно в неготовые он уже не переходит. Проход, который длится дольше 4 минут, обрывается и считается
  неудачным.
- Storage и OIDC backend проверяет ещё до того, как откроет порт. Если IdP не отвечает, под всё равно
  готов: токены работают, а войти через браузер можно будет, как только IdP оживёт.
- Если источник вернул ошибку, под тоже готов, но кластеров этой записи не будет до первого удачного
  прохода. Такое ловит алерт из раздела [Discovery](monitoring.md#discovery).
- Если в Deployment задан `progressDeadlineSeconds`, он должен быть не меньше 5 минут: первый проход может
  занять 4 минуты, и ещё сколько-то уходит на запуск backend.

Параметры проб, `preStopSleepSeconds` и `terminationGracePeriodSeconds` лежат в секции `backend` файла
`values.yaml`.

### Режим только API (без фронтенда)

```yaml
frontend:
  enabled: false

ingress:
  enabled: true
  domain: dasha-api.example.com
```

### Ключевые возможности чарта

- **Конфиг как ConfigMap** — `dasha.yaml` рендерится из values, пароли не хранятся в открытом виде
- **Пароли через env** — `password_from_env` + ESO или существующий Kubernetes Secret; `extraEnv` / `extraEnvFrom` для Secret'ов, которыми управляет не чарт
- **Ключи сервисных аккаунтов** — отдельный `authorized_key.json` для каждого фолдера через ESO или существующий Secret
- **Фронтенд опционален** — можно развернуть только бэкенд для доступа через API
- **Ingress / Gateway API** — одно правило `/` на фронтенд (который проксирует `/api/` и `/auth/` на бэкенд); редирект HTTP→HTTPS при включённом TLS — через аннотации nginx для Ingress и через отдельный `HTTPRoute` для Gateway, созданного чартом (на существующем Gateway дополнительно нужен `existingGateway.redirectSectionName`); поддержка cert-manager; взаимоисключающий `gatewayAPI.enabled` для K8s Gateway API (`gateway.networking.k8s.io/v1`)
- **Метрики** — `/metrics` у backend, autosnapshot и MCP на отдельных ClusterIP-сервисах, ServiceMonitor по флагу, см. [Метрики](#метрики)
- **Безопасность** — `podSecurityContext`, `securityContext`, отдельные настройки для фронтенда и бэкенда

