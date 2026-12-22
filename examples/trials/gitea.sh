#!/usr/bin/env bash
# Gitea, unchanged, on PostgreSQL 18 through isowatch-proxy, under requests
# that race on its stored counters. See README.md.
#
#   ./gitea.sh up         start the proxy and Gitea (DIRECT=1: no proxy)
#   ./gitea.sh comments   30 comments at once on a new issue
#   ./gitea.sh close      30 issues with a new label, then all closed at once
#   ./gitea.sh report     what the proxy saw
#   ./gitea.sh down       stop Gitea and the proxy
set -euo pipefail
source "$(dirname "$0")/common.sh"
need docker curl python3 openssl ss

WORK=${WORK:-${TMPDIR:-/tmp}/isowatch-trial-gitea}
IMAGE=${GITEA_IMAGE:-gitea/gitea:latest} # the published trial used 28.4
NAME=iw-gitea
DB=${GITEA_DB:-gitea}
PROXY_PORT=6432
HTTP_PORT=9187
API=http://127.0.0.1:3000/api/v1
mkdir -p "$WORK/data"

token() { cat "$WORK/token"; }
api() { # api <method> <path> [json]
	curl -s -H "Authorization: token $(token)" -H "Content-Type: application/json" -X "$1" "$API$2" ${3:+-d "$3"}
}
repo_sql="(SELECT id FROM repository WHERE name = 'load')"

run_gitea() { # run_gitea <database port>
	docker run -d --name "$NAME" \
		-e GITEA__database__DB_TYPE=postgres -e GITEA__database__NAME="$DB" \
		-e GITEA__database__USER=postgres -e GITEA__database__PASSWD="$PG_PASSWORD" \
		-e GITEA__database__SSL_MODE=disable -e GITEA__database__HOST="host.docker.internal:$1" \
		-e GITEA__security__INSTALL_LOCK=true -e GITEA__server__DISABLE_SSH=true \
		-e GITEA__server__START_SSH_SERVER=false -e GITEA__server__ROOT_URL=http://localhost:3000/ \
		-e GITEA__service__DISABLE_REGISTRATION=true -e GITEA__log__LEVEL=Warn -e GITEA__cron__ENABLED=false \
		--add-host=host.docker.internal:host-gateway -p 127.0.0.1:3000:3000 -v "$WORK/data:/data" "$IMAGE" >/dev/null
	wait_http http://127.0.0.1:3000/api/healthz
}

case "${1:-}" in
up)
	create_db "$DB"
	if [ "${DIRECT:-0}" = 1 ]; then
		run_gitea "$PG_PORT"
	else
		# The proxy finds the tables to watch when it starts, so Gitea
		# creates them first, connected directly.
		if ! has_tables "$DB"; then
			run_gitea "$PG_PORT"
			docker rm -f -v "$NAME" >/dev/null
		fi
		start_proxy "$DB" "$PROXY_PORT" "$HTTP_PORT" "$WORK/proxy.log" "$WORK/proxy.pid"
		run_gitea "$PROXY_PORT"
	fi
	if [ ! -f "$WORK/token" ]; then
		# A random password for a throwaway local admin; only the token is used.
		docker exec -u git "$NAME" gitea admin user create --username iwadmin --email iwadmin@example.com \
			--password "$(openssl rand -hex 16)" --admin --must-change-password=false >/dev/null
		docker exec -u git "$NAME" gitea admin user generate-access-token --username iwadmin \
			--token-name load --scopes all --raw | tail -1 >"$WORK/token"
		chmod 600 "$WORK/token"
		api POST /user/repos '{"name":"load","auto_init":true}' >/dev/null
	fi
	echo "Gitea is up on http://127.0.0.1:3000, data in $WORK"
	;;
comments)
	n=$(api POST /repos/iwadmin/load/issues '{"title":"hot issue"}' | json_field '["number"]')
	seq 1 30 | xargs -P 30 -I{} curl -s -o /dev/null -w "%{http_code}\n" -H "Authorization: token $(token)" \
		-H "Content-Type: application/json" -X POST "$API/repos/iwadmin/load/issues/$n/comments" -d '{"body":"comment {}"}' |
		sort | uniq -c
	echo "issue $n: stored num_comments | real count"
	psql_in "$DB" "SELECT num_comments, (SELECT count(*) FROM comment c WHERE c.issue_id = i.id AND c.type = 0)
		FROM issue i WHERE i.repo_id = $repo_sql AND i.\"index\" = $n"
	;;
close)
	label=$(api POST /repos/iwadmin/load/labels "{\"name\":\"l$RANDOM\",\"color\":\"#00aa00\"}" | json_field '["id"]')
	nums=$(for i in $(seq 1 30); do
		api POST /repos/iwadmin/load/issues "{\"title\":\"issue $i\",\"labels\":[$label]}" | json_field '["number"]'
	done)
	echo "$nums" | xargs -P 30 -I{} curl -s -o /dev/null -w "%{http_code}\n" -H "Authorization: token $(token)" \
		-H "Content-Type: application/json" -X PATCH "$API/repos/iwadmin/load/issues/{}" -d '{"state":"closed"}' |
		sort | uniq -c
	echo "label $label: stored num_issues | real | stored num_closed_issues | real"
	psql_in "$DB" "SELECT l.num_issues, (SELECT count(*) FROM issue_label il WHERE il.label_id = l.id),
		l.num_closed_issues, (SELECT count(*) FROM issue_label il JOIN issue i ON i.id = il.issue_id
		WHERE il.label_id = l.id AND i.is_closed) FROM label l WHERE l.id = $label"
	;;
report)
	proxy_report "$HTTP_PORT" "$WORK/proxy.log"
	;;
down)
	docker rm -f -v "$NAME" >/dev/null 2>&1 || true
	stop_proxy "$WORK/proxy.pid"
	echo "stopped; data stays in $WORK and in the $DB database"
	;;
*)
	sed -n '2,10p' "$0"
	exit 1
	;;
esac
