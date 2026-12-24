# SXIII Service Map

Интерактивная карта домашних сервисов с проверками доступности (http/tcp/icmp).
Один бинарь, две роли (public/admin), SSE-трансляция статусов, UI на чистом JS.

Реализуется по ТЗ (`SXIII_Service_Map_TZ.pdf`) поэтапно, стадии 1–8.

## Запуск (stage 1)

```sh
go run ./cmd/svcmap -config services.yaml -addr :8080
```

- `GET /healthz` — healthcheck; `svcmap healthcheck` — бинарный probe для Docker.
- Hot reload: правка `services.yaml` (fsnotify) или `kill -HUP`; невалидный конфиг
  отклоняется, предыдущая версия остаётся в силе.
- Переменные: `SVCMAP_CONFIG`, `SVCMAP_ADDR`.

## Тесты

```sh
go vet ./... && go test -race ./...
```
