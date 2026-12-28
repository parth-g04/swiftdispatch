# SwiftDispatch — common commands. Run `make help` for the list.
SHELL := /bin/bash
COMPOSE := docker compose -f infra/docker-compose.yml
SCENARIO ?= normal_day
STRATEGY ?= hungarian
SEED ?= 0
INDEX ?= h3
API ?= http://localhost:8080
DRIVERS ?= 0
SPEEDUP ?= 1
# Use the local OSRM container if it answers, otherwise the synthetic router.
OSRM_URL ?= $(shell curl -s -m 2 -o /dev/null -w '%{http_code}' 'http://localhost:5000/nearest/v1/driving/79.08,21.14' 2>/dev/null | grep -q 200 && echo http://localhost:5000)

.PHONY: help setup up up-scale down clean logs ps osrm-prepare test test-race test-integration test-lua lint fmt bench \
        sim sim-all sim-live sim-stub experiments web web-build smoke invariants chaos k6 loadtest-ingest

help: ## show this help
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

setup: ## resolve Go modules (writes go.sum) and install web deps
	go mod tidy
	cd web && npm install

up: ## start the full stack (needs `make osrm-prepare` once)
	@test -f infra/osrm/data/city.osrm.mldgr || { echo "OSRM data missing: run 'make osrm-prepare' first"; exit 1; }
	$(COMPOSE) up -d --build
	@echo "Map: http://localhost:8080   Grafana: http://localhost:3000   Prometheus: http://localhost:9090"

up-scale: ## start the stack with two dispatch-svc instances and zone leases (Phase 8)
	ZONE_LEASES=true DISPATCH_INSTANCES=2 $(COMPOSE) --profile scale up -d --build

down: ## stop the stack
	$(COMPOSE) --profile scale down

clean: ## stop the stack and delete volumes
	$(COMPOSE) --profile scale down -v

logs: ## follow service logs
	$(COMPOSE) logs -f --tail=100 location-svc dispatch-svc order-svc pricing-svc ops-gateway history-writer

ps:
	$(COMPOSE) ps

osrm-prepare: ## download + clip + build the OSRM graph (CITY=nagpur|bengaluru)
	./infra/osrm/prepare.sh

test: ## unit tests (no external services)
	go test ./...

test-race: ## unit tests with the race detector
	go test -race ./...

test-integration: ## tests against the running stack (Postgres, OSRM)
	go test -tags integration -count=1 ./...

test-lua: ## Lua script tests against Redis on localhost:6379 (uses DB 15)
	./scripts/test_lua.sh 127.0.0.1 6379

lint: ## gofmt + go vet
	@out=$$(gofmt -l $$(git ls-files '*.go' 2>/dev/null || find . -name '*.go' -not -path './web/*')); \
	  if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet -composites=false ./...

fmt:
	gofmt -w $$(find . -name '*.go' -not -path './web/*')

bench: ## Hungarian benchmarks n = 50, 100, 200
	go test -run '^$$' -bench BenchmarkSolve -benchmem ./internal/assignment/

sim: ## offline experiment: make sim SCENARIO=rush_hour STRATEGY=hungarian
	go run ./cmd/sim -mode offline -scenario scenarios/$(SCENARIO).yaml -strategy $(STRATEGY) -seed $(SEED) \
	  -index $(INDEX) -drivers $(DRIVERS) $(if $(OSRM_URL),-osrm $(OSRM_URL),)

sim-all: ## offline: all three strategies on one scenario
	$(MAKE) sim STRATEGY=all

sim-live: ## drive the running stack: make sim-live SCENARIO=rush_hour DRIVERS=20000
	go run ./cmd/sim -mode live -scenario scenarios/$(SCENARIO).yaml -api $(API) -drivers $(DRIVERS) -speedup $(SPEEDUP) \
	  -index $(INDEX) $(if $(OSRM_URL),-osrm $(OSRM_URL),)

sim-stub: ## Phase 1 stub ping receiver on :7070
	go run ./cmd/sim -mode stub

experiments: ## run every experiment from docs/RESULTS.md and print the tables
	./scripts/run_experiments.sh

web: ## run the map dev server on :5173 (proxies /v1 to $(API))
	cd web && (test -d node_modules || npm install) && VITE_API_TARGET=$(API) npm run dev

web-build:
	cd web && npm install && npm run build

smoke: ## end-to-end smoke test against the running stack
	./scripts/smoke.sh $(API)

invariants: ## Phase 8: no double assignment (SQL checks)
	$(COMPOSE) exec -T postgres psql -U swift -d swiftdispatch -f - < scripts/check_invariants.sql

chaos: ## Phase 8: restart redis and dispatch-svc during a live run, measure recovery
	./scripts/chaos.sh $(API)

k6: ## Phase 8: API load test (needs k6 installed)
	k6 run -e API=$(API) infra/k6/orders.js

loadtest-ingest: ## Phase 2: 20k drivers at 1 ping / 3 s, prints ingest p99 from Prometheus
	./scripts/loadtest_ingest.sh $(API)
