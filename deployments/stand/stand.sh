#!/usr/bin/env bash
# Стенд ddmail: локальная копия сервера для проверки этапов до выкатки
# на основной. Основной сервер этот скрипт не трогает.
#
#   ./stand.sh up      — поднять контейнеры (PostgreSQL)
#   ./stand.sh run     — собрать сервер из текущего дерева и запустить (Ctrl-C — стоп)
#   ./stand.sh admin   — создать администратора сервера stand-admin (пароль печатается)
#   ./stand.sh test    — go test ./... против базы стенда
#   ./stand.sh status  — что запущено
#   ./stand.sh down    — остановить контейнеры (данные сохраняются)
#   ./stand.sh reset   — остановить и удалить данные стенда
#
# Каталоги организаций (Samba AD, OpenLDAP) — отдельно: ./directories.sh up
#
# Веб: http://127.0.0.1:18080  IMAP: 11143  SMTP: 11587  MX: 12525  БД: 127.0.0.1:55432
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
bin="${XDG_CACHE_HOME:-$HOME/.cache}/builds/ddmail-stand/mailserver"
dsn="postgres://mailserver:stand@127.0.0.1:55432/mailserver?sslmode=disable"
db=ddmail-stand-db

# Контейнеры стенда — простым docker run (compose на станциях не ставим).
up() {
	if [ -z "$(docker ps -aq -f name="^$db$")" ]; then
		docker run -d --name "$db" -p 127.0.0.1:55432:5432 \
			-e POSTGRES_USER=mailserver -e POSTGRES_PASSWORD=stand -e POSTGRES_DB=mailserver \
			-v ddmail-stand-db:/var/lib/postgresql postgres:18-alpine >/dev/null
	else
		docker start "$db" >/dev/null
	fi
	for _ in $(seq 60); do
		docker exec "$db" pg_isready -U mailserver -q 2>/dev/null && return 0
		sleep 0.5
	done
	echo "PostgreSQL стенда не поднялся" >&2; return 1
}
down()  { docker stop "$db" >/dev/null 2>&1 || true; }
reset() { docker rm -f "$db" >/dev/null 2>&1 || true; docker volume rm ddmail-stand-db >/dev/null 2>&1 || true; }

build() {
	mkdir -p "$(dirname "$bin")"
	(cd "$repo" && go build -o "$bin" ./cmd/mailserver)
}

case "${1:-}" in
up)     up ;;
down)   down ;;
reset)  reset ;;
status) docker ps -a -f name=ddmail-stand ;;
run)    up; build; cd "$here" && exec "$bin" -config "$here/config.yaml" ;;
admin)  up; build; echo | "$bin" -config "$here/config.yaml" -create-admin "${2:-stand-admin}" ;;
test)   up; build; "$bin" -config "$here/config.yaml" -migrate=only >/dev/null
        cd "$repo" && MAILSERVER_TEST_DSN="$dsn" go test "${@:2}" ./... ;;
*)      sed -n '2,13p' "$0"; exit 1 ;;
esac
