#!/usr/bin/env bash
# Listmonk, unchanged, on PostgreSQL 18 through isowatch-proxy, under a mix
# of admin requests. Shows how much of its SQL IsoWatch tracks. See README.md.
#
#   ./listmonk.sh up       install Listmonk's tables, start the proxy and Listmonk
#   ./listmonk.sh load     a new list, 40 subscribers at once, admin pages, a campaign
#   ./listmonk.sh report   what the proxy saw
#   ./listmonk.sh down     stop Listmonk and the proxy
set -euo pipefail
source "$(dirname "$0")/common.sh"
need docker curl python3 openssl ss

WORK=${WORK:-${TMPDIR:-/tmp}/isowatch-trial-listmonk}
IMAGE=${LISTMONK_IMAGE:-listmonk/listmonk:latest} # the published trial used 6.2
NAME=iw-listmonk
DB=${LISTMONK_DB:-listmonk}
PROXY_PORT=6433
HTTP_PORT=9188
B=http://127.0.0.1:9000/api
mkdir -p "$WORK"
C=(-s -b "$WORK/cookies" -H "Content-Type: application/json")

env_args() { # env_args <database port>
	echo -e "LISTMONK_app__address=0.0.0.0:9000\nLISTMONK_db__user=postgres\nLISTMONK_db__password=$PG_PASSWORD"
	echo -e "LISTMONK_db__database=$DB\nLISTMONK_db__ssl_mode=disable\nLISTMONK_db__host=host.docker.internal\nLISTMONK_db__port=$1"
	echo -e "LISTMONK_ADMIN_USER=iwadmin\nLISTMONK_ADMIN_PASSWORD=$(cat "$WORK/password")"
}

case "${1:-}" in
up)
	create_db "$DB"
	[ -f "$WORK/password" ] || { openssl rand -hex 16 >"$WORK/password"; chmod 600 "$WORK/password"; }
	env_args "$PG_PORT" >"$WORK/env.install" && chmod 600 "$WORK/env.install"
	docker run --rm --env-file "$WORK/env.install" --add-host=host.docker.internal:host-gateway "$IMAGE" \
		./listmonk --install --idempotent --yes >/dev/null
	start_proxy "$DB" "$PROXY_PORT" "$HTTP_PORT" "$WORK/proxy.log" "$WORK/proxy.pid"
	env_args "$PROXY_PORT" >"$WORK/env" && chmod 600 "$WORK/env"
	docker run -d --name "$NAME" --env-file "$WORK/env" --add-host=host.docker.internal:host-gateway \
		-p 127.0.0.1:9000:9000 "$IMAGE" >/dev/null
	wait_http http://127.0.0.1:9000/admin/login
	nonce=$(curl -s -c "$WORK/cookies" -b "$WORK/cookies" http://127.0.0.1:9000/admin/login |
		grep -oE 'name="nonce" value="[^"]+"' | cut -d'"' -f4)
	curl -s -o /dev/null -w "login %{http_code}\n" -c "$WORK/cookies" -b "$WORK/cookies" -X POST \
		http://127.0.0.1:9000/admin/login --data-urlencode "nonce=$nonce" --data-urlencode "next=/admin" \
		--data-urlencode "username=iwadmin" --data-urlencode "password=$(cat "$WORK/password")"
	;;
load)
	lid=$(curl "${C[@]}" -X POST "$B/lists" -d "{\"name\":\"trial-$RANDOM\",\"type\":\"public\",\"optin\":\"single\"}" | json_field '["data"]["id"]')
	echo "== 40 subscribers added to list $lid, 20 at a time"
	seq 1 40 | xargs -P 20 -I{} curl -s -o /dev/null -w "%{http_code}\n" -b "$WORK/cookies" -H "Content-Type: application/json" \
		-X POST "$B/subscribers" -d "{\"email\":\"sub{}-$RANDOM@example.com\",\"name\":\"Sub {}\",\"status\":\"enabled\",\"lists\":[$lid]}" |
		sort | uniq -c
	for u in lists "lists/$lid" "subscribers?list_id=$lid&per_page=20" "subscribers?query=subscribers.name%20LIKE%20'Sub%25'" \
		campaigns templates dashboard/counts dashboard/charts settings bounces "subscribers/export?list_id=$lid" maintenance/stats about; do
		curl "${C[@]}" -o /dev/null -w "GET $u %{http_code}\n" "$B/$u"
	done
	campaign='"subject":"hi","lists":['$lid'],"from_email":"a <a@example.com>","content_type":"richtext","messenger":"email"'
	cid=$(curl "${C[@]}" -X POST "$B/campaigns" -d "{\"name\":\"trial\",$campaign,\"body\":\"<p>x</p>\",\"type\":\"regular\"}" | json_field '["data"]["id"]')
	curl "${C[@]}" -o /dev/null -w "GET campaign %{http_code}\n" "$B/campaigns/$cid"
	curl "${C[@]}" -o /dev/null -w "PUT campaign %{http_code}\n" -X PUT "$B/campaigns/$cid" -d "{\"name\":\"trial 2\",$campaign,\"body\":\"<p>y</p>\"}"
	ids=$(curl "${C[@]}" "$B/subscribers?list_id=$lid&per_page=5" | python3 -c "import sys, json; print(','.join(str(s['id']) for s in json.load(sys.stdin)['data']['results']))")
	curl "${C[@]}" -o /dev/null -w "PUT unsubscribe 5 %{http_code}\n" -X PUT "$B/subscribers/lists" -d "{\"ids\":[$ids],\"action\":\"unsubscribe\",\"target_list_ids\":[$lid]}"
	curl "${C[@]}" -o /dev/null -w "PUT blocklist 1 %{http_code}\n" -X PUT "$B/subscribers/blocklist" -d "{\"ids\":[${ids%%,*}]}"
	curl "${C[@]}" -o /dev/null -w "DELETE 1 %{http_code}\n" -X DELETE "$B/subscribers?id=${ids##*,}"
	echo "list $lid: rows | unsubscribed (expect 39 | 4)"
	psql_in "$DB" "SELECT count(*), count(*) FILTER (WHERE status = 'unsubscribed') FROM subscriber_lists WHERE list_id = $lid"
	;;
report)
	proxy_report "$HTTP_PORT" "$WORK/proxy.log"
	;;
down)
	docker rm -f -v "$NAME" >/dev/null 2>&1 || true
	stop_proxy "$WORK/proxy.pid"
	echo "stopped; the $DB database stays"
	;;
*)
	sed -n '2,9p' "$0"
	exit 1
	;;
esac
