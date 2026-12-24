# SXIII Service Map

Интерактивная карта домашних сервисов с проверками доступности.
Один бинарь (Go, без CGO): scheduler проверок (http/tcp/icmp), SSE-трансляция
статусов, UI на чистом JS (Canvas-карта + таблица), публичная и админ-роли.

Реализовано по ТЗ `SXIII_Service_Map_TZ.pdf` (стадии 1–8).

## Быстрый старт

```sh
# генерация админ-токена (показывается ОДИН раз)
go run ./cmd/svcmap token new

# запуск локально
export ADMIN_TOKEN_HASHES=<hash>
go run ./cmd/svcmap -config services.yaml -addr :8080
```

Открыть `http://localhost:8080`. Админ-вход: `http://localhost:8080/#k=<TOKEN>`
(фрагмент немедленно удаляется из URL и не уходит на сервер).

## Конфигурация (`services.yaml`)

См. `services.yaml` в корне репозитория — полный пример с external/internal
эндпоинтами, группами, тегами и интервалами. Валидатор отклоняет: дубли id,
висячие родители, циклы, публичные узлы с непубличными предками.
Конфиг перечитывается на лету (fsnotify или `kill -HUP`); невалидный файл
отклоняется, предыдущая версия остаётся в силе.

## Переменные окружения

| Переменная | По умолчанию | Назначение |
|---|---|---|
| `SVCMAP_CONFIG` | `services.yaml` | путь к конфигу |
| `SVCMAP_ADDR` | `:8080` | адрес прослушивания |
| `SVCMAP_DB` | `data/svcmap.db` | SQLite (WAL) |
| `ADMIN_TOKEN_HASHES` | — | comma-separated SHA-256 (hex) админ-токенов; ротация и несколько устройств |
| `SESSION_TTL` | `720h` | TTL сессии |
| `ALLOW_ANY_TARGET` | `false` | разрешить manual probe любых целей (по умолчанию только RFC1918 + домены из конфига) |
| `COOLIFY_URL` / `COOLIFY_TOKEN` | — | авто-discovery Coolify |
| `XO_URL` / `XO_TOKEN` | — | авто-discovery Xen Orchestra |

## Ротация токена

1. `svcmap token new` → новый токен + hash.
2. Добавить hash в `ADMIN_TOKEN_HASHES` через запятую (старые можно оставить
   на время перехода, затем убрать).
3. Перезапустить контейнер. Токены сессий живут до `SESSION_TTL`.

## Deployment (Coolify)

```sh
mkdir -p config data
chown 65534 data   # контейнер работает под non-root uid 65534
cp services.yaml config/
# docker-compose.yml уже в репозитории
docker compose up -d --build
```

- Образ: scratch, ~7 МБ, non-root (uid 65534), `CGO_ENABLED=0`.
- `cap_add: NET_RAW` нужен только для ICMP-проверок; без него HTTP/TCP работают.
- Healthcheck: бинарный `/app/svcmap healthcheck` (без шелла и curl в образе).
- Лимиты по ТЗ: ≤50 МБ RAM и <1% CPU на 100 узлов / 60s интервал;
  compose ставит `mem_limit: 64m`.

## Клиентский доступ (stage 7)

Админ может выдавать scope-токены для частичного доступа к карте:

```sh
# выдача (сырой токен показывается один раз, хранится только SHA-256)
curl -X POST http://host/api/v1/access-tokens \
  -H "Cookie: svcmap_sess=..." -H 'Content-Type: application/json' \
  -d '{"label":"guest","node_ids":["gitea"],"ttl_hours":24}'

# клиентский доступ
curl http://host/c/<TOKEN>            # топология только из scope (+ предки-заглушки)
curl -N http://host/c/<TOKEN>/stream # SSE, отфильтрованный по scope
```

Токен никогда не получает ничего вне своего scope, включая SSE-дельты.
Отзыв: `DELETE /api/v1/access-tokens/<hash>`.

## Тесты

```sh
go vet ./... && go test -race ./...
```

Покрытие: валидатор конфига, логика статусов, роли/фильтрация DTO,
SSRF-фильтр, SSE (snapshot/delta/reconnect), 404-идентичность админ-роутов,
goleak на 1000 SSE-циклов, load-тест на 200 синтетических узлов.

## Архитектура

```
cmd/svcmap        точка входа (flags, subcommands, graceful shutdown)
internal/config   загрузка/валидация services.yaml, hot reload, atomic swap
internal/checker  worker pool (20), jitter, http/tcp/icmp, статусы
internal/store    in-memory состояние + ring buffers (60 точек/узел)
internal/db       SQLite WAL: sessions, settings, discovery cache
internal/auth     токены, сессии, rate limiting
internal/hub      SSE-хабы (public/admin), replay, bounded buffers
internal/discovery Coolify/XO коннекторы, кеш в SQLite
internal/api      deny-by-default роутер, DTO, SSE, admin tools
internal/web      go:embed статика (публичный бандл < 60 KB)
```