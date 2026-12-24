# Common tasks. Run "make help" to see them.

REPO_DIR := $(abspath .)
PG_PORT ?= 55432
TEST_DSN ?= postgres://postgres:postgres@localhost:$(PG_PORT)/postgres
PROMETHEUS_IMAGE ?= prom/prometheus:v3.5.0
# "go run" with a version always uses exactly this builder. An older one that
# happens to be installed is never picked up by accident.
BUILDER ?= go run go.opentelemetry.io/collector/cmd/builder@v0.167.0
VULNCHECK ?= go run golang.org/x/vuln/cmd/govulncheck@v1.11.0
# Version printed by "isowatch-collector --version". Releases set it.
VERSION ?= 0.0.0-dev

.PHONY: help test test-db test-alerts vuln db db-stop collector proxy clean demo-up demo-load demo-down

help: ## Show this help
	@grep -E "^[a-z-]+:.*##" $(MAKEFILE_LIST) | sed "s/:.*##/:/"

test: ## Unit tests (no database needed)
	go test -race ./...
	cd processor/isowatchprocessor && go test -race ./...

db: ## Start PostgreSQL 18 in Docker for tests and the demo
	docker run -d --name isowatch-pg -e POSTGRES_PASSWORD=postgres -p $(PG_PORT):5432 postgres:18

db-stop: ## Stop and remove the test database
	docker rm -f -v isowatch-pg

# With ISOWATCH_TEST_PGBOUNCER=/usr/sbin/pgbouncer, the proxy tests also run
# with PgBouncer on either side of the proxy.
test-db: ## All tests, including real PostgreSQL ones (run "make db" first)
	ISOWATCH_TEST_DSN=$(TEST_DSN) go test -race -count=1 ./...
	cd processor/isowatchprocessor && ISOWATCH_TEST_DSN=$(TEST_DSN) go test -race -count=1 ./...
	cd examples/bank && ISOWATCH_TEST_DSN=$(TEST_DSN) go test -race -count=1 ./...

test-alerts: ## Check and unit-test the Prometheus alert rules (needs Docker)
	docker run --rm -v $(CURDIR)/collector:/w -w /w --entrypoint promtool $(PROMETHEUS_IMAGE) check rules alerts.yaml
	docker run --rm -v $(CURDIR)/collector:/w -w /w --entrypoint promtool $(PROMETHEUS_IMAGE) test rules alerts_test.yaml

collector: ## Build the collector with the IsoWatch processor into collector/build
	sed -e "s|REPO_DIR|$(REPO_DIR)|g" -e "s|DIST_VERSION|$(VERSION)|g" collector/builder-config.yaml > collector/.builder.yaml
	cd collector && $(BUILDER) --config=.builder.yaml

proxy: ## Build the IsoWatch PostgreSQL proxy into build/isowatch-proxy
	go build -ldflags "-X main.version=$(VERSION)" -o build/isowatch-proxy ./cmd/isowatch-proxy

# The code of each module, and then the two programs that a release ships. A
# program can hold packages that no code here uses directly.
vuln: collector proxy ## Look for known security problems in Go and the packages used
	$(VULNCHECK) ./...
	cd processor/isowatchprocessor && $(VULNCHECK) ./...
	cd examples/bank && $(VULNCHECK) ./...
	$(VULNCHECK) -mode=binary collector/build/isowatch-collector
	$(VULNCHECK) -mode=binary build/isowatch-proxy

demo-up: ## Start PostgreSQL, Jaeger, the collector and the demo in Docker
	docker compose up -d --build
	@echo "Jaeger UI: http://localhost:16686   demo: http://localhost:8090/state"

demo-load: ## Send buggy traffic to the demo (use MODE=-safe or MODE=-auto)
	docker compose run --rm load $(MODE)

demo-down: ## Stop the Docker demo
	docker compose down -v

clean: ## Remove build output
	rm -rf collector/build collector/.builder.yaml build
