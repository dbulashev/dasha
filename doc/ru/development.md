# Разработка

[English version](../en/development.md) · [← README](../../README.ru.md)

## Локальный запуск

```bash
# Бэкенд (API на :8000)
make run-backend

# Фронтенд (dev-сервер на :5173, проксирует /api на :8000)
make run-frontend

# MCP-сервер (HTTP/SSE на :8765, к бэкенду на :8000)
make run-mcp
```

<a id="demo-lab"></a>

## Демо-лаборатория

Два варианта, оба из опубликованных образов `dbulashev/dasha-*`. Оба занимают порты 3000 и 8765,
поэтому запуск одного останавливает другой.

```bash
make demo-lab             # Лёгкая: один кластер PG19, без авторизации (http://localhost:3000)
make demo-lab-full        # Полная: три кластера, Keycloak, метрики, поиск по логам
make demo-lab-build       # Лёгкая с Dasha, собранной из исходников
make demo-lab-full-build  # Полная с Dasha, собранной из исходников
make demo-lab-logs        # Логи лёгкой; make demo-lab-full-logs — полной
make demo-lab-down        # Остановить обе и удалить тома (хранилище снимков и данные PG теряются)
```

По умолчанию образы `latest`; другой тег — `DASHA_TAG=1.10.2 make demo-lab`.
Конфиги демо (`demo/lite/dasha.yaml`, `demo/dasha-demo.yaml`) меняются вместе с `main`. Если в
них уже есть функция, которой ещё нет в релизе, запускайте вариант с `-build`.

**Лёгкая** (`demo/lite/`):
- **Кластер PG19**: мастер + потоковая реплика. Реплика синхронизирует failover-слоты мастера, а генератор нагрузки каждые 2 минуты на 30 с ставит на ней воспроизведение WAL на паузу, поэтому отставание реплики время от времени растёт. Отключается так: `RECOVERY_PAUSE_GENERATOR=off`
- **Без авторизации**: `auth.mode: none`, у любого посетителя роль admin
- **БД хранилища** и демон автоснимков
- **Генератор нагрузки**: непрерывная фоновая нагрузка
- **MCP-сервер** на `http://localhost:8765`, без токена

**Полная** (`demo/`) добавляет:
- **Кластер PG17**: мастер + 2 реплики (с намеренно «плохими» настройками для анализа)
- **PG19 standalone**: подписчик логической репликации, базы находит discovery
- **Keycloak**: OIDC-провайдер с настроенным realm, пользователи `admin`/`admin` и `viewer`/`viewer`.
  Браузер уходит на `http://keycloak:8080`, поэтому один раз добавьте `127.0.0.1 keycloak` в `/etc/hosts`
- **Метрики**: VictoriaMetrics, pgSCV и pgbouncer для Health Score по метрикам
- **Поиск по логам**: VictoriaLogs и Fluent Bit, планы `auto_explain` для Log insights
- **MCP-сервер** на `http://localhost:8765`, токен `demo-api-token-for-testing` (роль viewer)

### MCP в демо

Claude Code:

```bash
claude mcp add --transport http dasha-demo http://localhost:8765
# полная лаба:
claude mcp add --transport http dasha-demo http://localhost:8765 \
  --header "Authorization: Bearer demo-api-token-for-testing"
```

Другие клиенты — см. [MCP-коннектор](mcp.md).

## Структура проекта

```text
├── doc/swagger.yaml              # Спецификация OpenAPI 3.0 (источник истины)
├── doc/en/, doc/ru/              # Пользовательская документация (английская / русская)
├── backend/
│   ├── cmd/main.go               # Точка входа (Cobra CLI + Echo-сервер)
│   ├── cmd/dasha-mcp/            # Точка входа MCP-сервера (stdio / HTTP)
│   ├── gen/serverhttp/           # Сгенерированные серверные заглушки (oapi-codegen)
│   ├── gen/apiclient/            # Сгенерированный API-клиент (oapi-codegen, для dasha-mcp)
│   ├── internal/
│   │   ├── auth/                 # Аутентификация, RBAC (Casbin), rate limiting
│   │   ├── autosnapshot/         # Демон авто-снимков (триггеры, ретеншн, выбор лидера)
│   │   ├── config/               # Типы конфигурации
│   │   ├── deps/                 # DI-контейнер (samber/do)
│   │   ├── discovery/            # Сервис-дискавери (Yandex MDB, базы внутри кластера)
│   │   ├── dto/                  # Структуры данных ответов
│   │   ├── enums/                # Перечисления запросов (автогенерация)
│   │   ├── health/               # Движок Health Score (штрафы, правила)
│   │   ├── http/                 # Обработчики (v1_*.go, strictserver.go)
│   │   ├── logs/                 # Поиск по логам Yandex Cloud (фильтры, дедуп, пагинация)
│   │   ├── mcpserver/            # MCP-коннектор (tools, prompts, транспорты)
│   │   ├── metrics/              # Health Score на метриках (PromQL-источник)
│   │   ├── query/sql/            # SQL-шаблоны с версионными переопределениями
│   │   ├── repository/           # Слой доступа к данным (pgx-пулы)
│   │   ├── storage/              # Хранилище снимков (миграции, CRUD, PAT)
│   │   └── testinfra/            # Инфраструктура тестов (testcontainers)
│   └── dasha.yaml                # Пример конфигурации
├── frontend/
│   ├── src/
│   │   ├── api/gen/              # Сгенерированный API-клиент (orval)
│   │   ├── api/models/           # Сгенерированные TypeScript-типы
│   │   ├── views/                # Компоненты страниц (20 представлений)
│   │   ├── components/           # Компоненты секций по доменам
│   │   ├── stores/               # Pinia-хранилища (clusters, hosts, theme, auth)
│   │   ├── composables/          # Vue composables
│   │   └── locales/              # i18n (ru_RU, de_DE)
│   └── package.json
├── demo/                         # Docker Compose демо-окружение
└── mk/                           # Include-файлы для Makefile
```

## Команды

```bash
# Кодогенерация (после изменения swagger.yaml)
make generate

# Линтинг
make lint-go  # Go: revive + gosec
make lint-vue # Vue: eslint

# Тестирование
make test-unit                                     # Юнит-тесты
make test-integration                              # Все интеграционные наборы (нужен Docker)
make test-integration-pg                           # Только наборы на PostgreSQL
POSTGRES_VERSION=14 make test-integration-pg       # Конкретная версия PG
make test-integration-logs                         # Только OpenSearch и VictoriaLogs
cd frontend && npm run test:unit                   # Юнит-тесты фронтенда

# Зависимости
make deps-install      # Установить инструменты
make deps              # go mod tidy + download
```

## Пайплайн кодогенерации

```text
doc/swagger.yaml
       │
       ├──> oapi-codegen ──> backend/gen/serverhttp/api.gen.go
       │    (.oapi-codegen.yaml)
       │
       ├──> oapi-codegen ──> backend/gen/apiclient/    (API-клиент для dasha-mcp)
       │    (.oapi-codegen.client.yaml)
       │
       └──> orval ──> frontend/src/api/gen/    (Vue Query хуки)
                    └> frontend/src/api/models/ (TypeScript-типы)
```

## Версионирование SQL-шаблонов

SQL-запросы находятся в `backend/internal/query/sql/<домен>/<запрос>/`. Версионные переопределения используют нумерованные директории:

```text
sql/queries/running/
├── running.tmpl.sql          # Базовый шаблон (последняя версия PG)
├── 100000/running.tmpl.sql   # Для PG < 10
└── 90600/running.tmpl.sql    # Для PG < 9.6
```

Движок запросов выбирает наиболее подходящий шаблон: наименьшую версионную директорию, превышающую версию подключённого сервера, с откатом на базовый шаблон.


## CI/CD

- **CI** запускается при каждом push/PR в `main`: линтинг Go (revive + gosec), линтинг фронтенда (ESLint), юнит-тесты, интеграционные тесты (матрица PG 14–19), проверки уязвимостей `govulncheck` + `npm audit`, Trivy-скан зависимостей/IaC, линтинг Helm, проверка сборки
- **CodeQL** (Go + TypeScript, `security-extended`) на push, PR и еженедельно по расписанию
- **Релиз** запускается по тегу `v*`: проверяет прохождение CI, собирает мультиархитектурные Docker-образы (backend, frontend, MCP) с attestation provenance/SBOM, гейтит их Trivy-сканом, публикует Helm-чарт в GHCR
- **Dependabot** автоматически обновляет Go-модули, npm-пакеты, базовые Docker-образы и GitHub Actions

