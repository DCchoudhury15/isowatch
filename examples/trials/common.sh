# shellcheck shell=bash
# Shared settings for the trial scripts. Source it, do not run it.

REPO=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
PROXY_BIN=${PROXY_BIN:-$REPO/build/isowatch-proxy}
PG_CONTAINER=${PG_CONTAINER:-isowatch-pg} # started by "make db"
PG_PORT=${PG_PORT:-55432}
PG_PASSWORD=${PG_PASSWORD:-postgres}

need() {
	for c in "$@"; do
		command -v "$c" >/dev/null || { echo "needs $c" >&2; exit 1; }
	done
}

psql_in() { # psql_in <database> <sql>
	docker exec "$PG_CONTAINER" psql -U postgres -d "$1" -tA -F ' | ' -c "$2"
}

create_db() {
	docker exec "$PG_CONTAINER" psql -U postgres -tAc "SELECT 1 FROM pg_database WHERE datname = '$1'" | grep -q 1 ||
		docker exec "$PG_CONTAINER" psql -U postgres -qc "CREATE DATABASE $1"
}

has_tables() { # has_tables <database>
	[ "$(psql_in "$1" "SELECT count(*) FROM pg_tables WHERE schemaname = 'public'")" != 0 ]
}

# start_proxy <database> <listen port> <http port> <log file> <pid file>
start_proxy() {
	[ -x "$PROXY_BIN" ] || { echo "build the proxy first: make proxy" >&2; exit 1; }
	if ss -ltn | awk '{print $4}' | grep -qE ":($2|$3)\$"; then
		echo "port $2 or $3 is in use: is an older proxy still running?" >&2
		exit 1
	fi
	# It listens on every interface: the app runs in Docker and reaches it
	# through the host's gateway address.
	"$PROXY_BIN" -listen ":$2" -upstream "localhost:$PG_PORT" \
		-dsn "postgres://postgres:$PG_PASSWORD@localhost:$PG_PORT/$1" \
		-watch-all -http "127.0.0.1:$3" >"$4" 2>&1 &
	echo $! >"$5"
	for _ in $(seq 1 50); do
		curl -sf "127.0.0.1:$3/stats" >/dev/null && return
		sleep 0.2
	done
	echo "the proxy did not start, see $4" >&2
	exit 1
}

stop_proxy() { # stop_proxy <pid file>
	if [ -f "$1" ]; then
		pid=$(cat "$1")
		kill "$pid" 2>/dev/null || true
		# It waits up to 10s for open connections before it exits.
		for _ in $(seq 1 60); do
			kill -0 "$pid" 2>/dev/null || break
			sleep 0.25
		done
	fi
	rm -f "$1"
}

wait_http() { # wait_http <url>
	for _ in $(seq 1 60); do
		curl -sf "$1" >/dev/null && return
		sleep 2
	done
	echo "no answer from $1" >&2
	exit 1
}

json_field() { python3 -c "import sys, json; print(json.load(sys.stdin)$1)"; }

proxy_report() { # proxy_report <http port> <log file>
	echo "== proxy stats"
	curl -s "127.0.0.1:$1/stats"
	echo
	echo "== anomalies logged: $(grep -c 'msg="isolation anomaly"' "$2" || true)"
	echo "== errors logged: $(grep -c 'level=ERROR' "$2" || true)"
	echo "== coverage"
	curl -s "127.0.0.1:$1/coverage?format=text" | head -20
}
