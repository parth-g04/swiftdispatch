# SwiftDispatch: real-time logistics dispatch and surge pricing engine

A courier service can compare assigning the nearest driver with matching several orders together.

[Local verification](VERIFICATION-LOCAL.md) · [Architecture](docs/ARCHITECTURE.md)

> A Porter/Uber-style backend that tracks up to 20,000 simulated drivers moving on **real roads of Nagpur** (OpenStreetMap + OSRM). It matches orders to drivers with an **optimal batched assignment algorithm** (hand-written Hungarian), prices trips with **H3 hex-grid surge pricing**, and shows everything on a **live operations map**.

![Go](https://img.shields.io/badge/Go-1.22-00ADD8) ![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16%20%2B%20PostGIS-336791) ![Redis](https://img.shields.io/badge/Redis-7-DC382D) ![Kafka](https://img.shields.io/badge/Kafka-Redpanda-E2231A) ![deck.gl](https://img.shields.io/badge/map-React%20%2B%20deck.gl-6E40C9)

<!-- Record ~20 s of the live map during `make sim-live SCENARIO=rush_hour`, save it as docs/demo.gif and replace this comment with:
![Live operations map](docs/demo.gif) -->
> 📽️ *Demo GIF placeholder: record the live map (moving drivers, order pins, assignment arcs, surge hexes) and save it as `docs/demo.gif`.*

---

## Contents
1. [What it does](#what-it-does)
2. [Architecture](#architecture)
3. [Quick start](#quick-start)
4. [Results](#results)
5. [Algorithms, explained for beginners](#algorithms-explained-for-beginners)
6. [Repository layout](#repository-layout)
7. [Testing](#testing)
8. [Limitations](#limitations)
9. [Next steps](#next-steps)

## What it does

When a customer books a truck, the system has seconds to:

1. **Know where every nearby driver is right now.** Drivers ping GPS every 3 s, about 6,700 writes/s for 20k drivers. Each driver's latest position lives in Redis, indexed by H3 hexagon. Raw history streams through Kafka into a daily-partitioned Postgres table.
2. **Find the best driver by road travel time**, not straight-line distance. It searches H3 rings for candidates, then makes **one** OSRM `/table` call per batch (cached), never one call per driver.
3. **Avoid globally bad choices.** Orders are batched per zone every 2 s and solved with the **Hungarian algorithm**. The two greedy strategies are kept for comparison and can be switched live.
4. **Price for demand and supply** with surge per H3 cell: EWMA smoothing, clamping and hysteresis, so prices don't flicker. Simulated customers walk away from expensive quotes.
5. **Track every order and trip reliably** with state machines, optimistic locking, a Redis offer lock and database invariants. The concurrent "two drivers accept the same order" race always produces exactly one trip.

A **city simulator** replays a normal day, Friday evening rush, a flash crowd and a rain storm. It measures match rate, pickup ETA and driver utilization per strategy, deterministically for a fixed seed.

## Architecture

```mermaid
flowchart LR
  subgraph Sim["sim (Go)"]
    D["virtual drivers<br/>on OSRM routes"]
    C["Poisson customers<br/>+ hotspots"]
  end
  D -->|"pings (HTTP batch / WS)"| L
  D <-.->|"offers / responses (fleet WS)"| L
  C -->|"POST /v1/quotes, /v1/orders"| O

  L["location-svc<br/>H3 index + coalescing"] -->|move_driver.lua| R[("Redis<br/>drv:*, cell:*, locks,<br/>surge:*, config")]
  L -->|driver-locations| K[["Kafka / Redpanda"]]
  K --> H["history-writer"] --> PG[("Postgres + PostGIS<br/>orders, offers, trips,<br/>location_history")]

  O["order-svc<br/>quotes, orders,<br/>expiry, trip events"] --> PG
  O -->|"surge:{cell7}"| R
  O -->|route| OSRM["osrm-backend<br/>city.osrm MLD"]

  DS["dispatch-svc<br/>candidates → /table →<br/>greedy or Hungarian"] --> PG
  DS -->|offer_lock.lua| R
  DS -->|"/table (1 per batch)"| OSRM
  DS <-.->|"pub/sub: driver-offers / driver-events"| L

  P["pricing-svc<br/>EWMA surge every 10 s"] --> R
  P --> PG

  G["ops-gateway<br/>1 Hz deltas"] --> R
  G --> PG
  G -->|"WS /v1/ops/stream"| W["React + deck.gl map"]

  PROM["Prometheus"] -.-> L
  PROM -.-> DS
  PROM -.-> O
  PROM -.-> P
  PROM -.-> G
  PROM -.-> H
  PROM --> GRAF["Grafana"]
```

All services are one Go module with seven binaries in `cmd/`. nginx (in the `web` container) is the single entry point on **:8080**: it serves the map and proxies `/v1/*`.

### Offer flow

```mermaid
sequenceDiagram
  autonumber
  participant C as Customer
  participant O as order-svc
  participant DB as Postgres
  participant D as dispatch-svc
  participant R as Redis
  participant L as location-svc
  participant Dr as Driver

  C->>O: POST /v1/quotes (pickup, dropoff, vehicle)
  O->>R: surge:{cell7}
  O-->>C: quote (fare in paise, valid 2 min)
  C->>O: POST /v1/orders {quote_id}
  O->>DB: INSERT order (SEARCHING)
  loop every 250 ms (Hungarian: per zone every 2 s)
    D->>DB: SEARCHING orders (FIFO)
    D->>R: candidates: k-ring cells → AVAILABLE drivers
    D->>D: one OSRM /table → ETA matrix → strategy
    D->>R: offer_lock.lua (SET NX drv:lock, AVAILABLE→OFFERED)
    D->>DB: tx: order SEARCHING→OFFERED (version check) + INSERT offer
    D->>L: publish offer
    L->>Dr: WS {type: offer, eta_s, fare}
  end
  alt accepts within 15 s
    Dr->>L: offer_response accept
    L->>D: driver-events
    D->>DB: tx: offer→ACCEPTED, order OFFERED→ASSIGNED (version), INSERT trip (UNIQUE order_id)
    D->>R: start_trip.lua (OFFERED→ON_TRIP)
    D-->>Dr: offer_result ok + trip_id
    Dr->>O: trip events ARRIVING → ARRIVED → PICKED_UP → DELIVERED
    O->>R: end_trip.lua (ON_TRIP→AVAILABLE)
  else declines / no answer
    D->>DB: offer→DECLINED|TIMEOUT, order→SEARCHING, driver added to excluded_drivers
    D->>R: release_driver.lua (OFFERED→AVAILABLE)
  end
```

The full specification is in [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md). Section 8 records every implementation decision. The API is in [`docs/API.md`](docs/API.md).

## Quick start

**You need:** Docker with Compose v2 (give it ≥ 4 GB RAM), Go ≥ 1.22 with a C compiler (H3 uses cgo), Node ≥ 20, `make` and `curl`.

```bash
git clone https://github.com/parth-g04/swiftdispatch.git swiftdispatch && cd swiftdispatch
make setup          # go mod tidy (creates go.sum) + npm install. Commit the generated go.sum.

# 1. Build the road graph once (~200 MB download; ~5 min)
make osrm-prepare                      # Nagpur. For Bengaluru: CITY=bengaluru make osrm-prepare
#    (if you switch city, also change the scenario bbox/hotspots in scenarios/*.yaml)

# 2. Start everything: Postgres+PostGIS, Redis, Redpanda, OSRM, 6 services, gateway, Prometheus, Grafana
make up
curl "localhost:5000/route/v1/driving/79.08,21.14;79.05,21.17?overview=false"   # Phase 0 acceptance
make smoke                             # end-to-end API smoke test

# 3. Drive it with the simulator and watch the map
make sim-live SCENARIO=rush_hour DRIVERS=5000          # leave it running
open http://localhost:8080                             # live operations map
open http://localhost:3000                             # Grafana → SwiftDispatch dashboard
```

On the map you can switch the strategy (greedy straight-line, greedy road-ETA, batched Hungarian) and the batch window live. Watch the match rate and ETA react.

### Experiments (no Docker needed)

The offline simulator runs the real dispatch, order and pricing code in-process and deterministically:

```bash
make sim SCENARIO=rush_hour STRATEGY=hungarian     # one run → out/kpi_summary.csv
make sim-all SCENARIO=normal_day                   # all three strategies
make experiments                                   # every table in docs/RESULTS.md
```

It uses OSRM automatically when `localhost:5000` answers, and a synthetic router otherwise. On a machine without a C compiler, add `INDEX=hexgrid`.

### Useful commands

| Command | What it does |
|---|---|
| `make help` | list all targets |
| `make test` / `make test-race` | unit tests (no services needed) |
| `make test-integration` | Postgres store conformance and OSRM client tests against the running stack |
| `make test-lua` | Lua scripts against Redis |
| `make bench` | Hungarian benchmarks (n = 50/100/200) |
| `make web` | map dev server on :5173 with hot reload |
| `make up-scale` | two dispatchers with zone leases (Phase 8) |
| `make chaos` · `make invariants` · `make k6` | resilience, invariants, API load |
| `make loadtest-ingest` | 20k drivers at 1 ping / 3 s, prints ingest p99 |
| `make down` / `make clean` | stop / stop and delete volumes |

## Results

Full tables, method and commands are in [`docs/RESULTS.md`](docs/RESULTS.md). Baseline: seed 42, offline mode, synthetic router and hexgrid index. Rerun `make experiments` with OSRM up for real-road numbers.

**Dispatch strategies on identical demand** (surge off, so every strategy sees the same orders):

| Scenario | Strategy | Match rate (≤60 s) | Avg pickup ETA | p90 pickup ETA | Driver utilization |
|---|---|---|---|---|---|
| normal_day | Greedy nearest (straight line) | 81.1% | 402 s | 804 s | 59.6% |
| normal_day | Greedy nearest (road ETA) | 81.1% | 387 s | 769 s | 59.3% |
| normal_day | **Batched Hungarian (2 s window)** | **82.0%** | **384 s** | **757 s** | 59.1% |
| rush_hour | Greedy nearest (straight line) | 41.3% | 772 s | 1308 s | 80.8% |
| rush_hour | Greedy nearest (road ETA) | 43.2% | 756 s | **1252 s** | 80.2% |
| rush_hour | **Batched Hungarian (2 s window)** | **44.6%** | **723 s** | 1271 s | 80.2% |
| flash_crowd | Greedy nearest (straight line) | 43.4% | **443 s** | 829 s | 61.4% |
| flash_crowd | **Batched Hungarian (2 s window)** | **45.9%** | 448 s | **814 s** | 61.0% |

- In these runs, batched Hungarian had the best match rate in every scenario, up to +3.3 pp and −49 s average ETA in rush hour. The gains are modest and not universal: greedy still wins a few individual ETA columns. Gains grow with contention (several orders per batch competing for the same drivers).
- **Surge pricing** turns an overloaded rush hour (51 % fill without surge) into 90 % fill and ~3 minutes shorter pickups, because ~36 % of customers decline quotes at an average 1.38×. In the rain scenario surge climbs from 1.00× to 1.84× and falls back after the rain.
- **Solver cost is negligible:** batches average 2–8 orders, and the slowest solve took about 3 ms. Benchmarks: n = 100 → 0.6 ms, n = 200 → 2.4 ms.
- **To fill in on your machine:** ingest throughput and p99 for 20k drivers, two-dispatcher invariants, chaos recovery and k6 numbers. The commands are in RESULTS.md §G.

## Algorithms, explained for beginners

### 1. Finding nearby drivers: H3 hexagons
Scanning 20,000 drivers for every order is too slow. The city is divided into Uber's **H3 hexagons**: at resolution 8 each cell is about 0.7 km² (edge ≈ 0.5 km). Redis keeps one set per cell and vehicle type, `cell:{vehicle}:{cell8}`, holding the AVAILABLE drivers inside it. To find drivers near a pickup we look at the pickup's cell and its neighbours, `gridDisk(cell, k)`, for k = 1, 2, 3, 4 until at least 10 drivers turn up, then keep the 10 nearest. Hexagons are nice because all six neighbours are the same distance away, so the "rings" grow evenly in every direction (squares have diagonal neighbours that are farther).

A driver ping runs one Lua script, `move_driver.lua`, which updates the driver hash and moves the id between cell sets **atomically**. Readers never see a driver in two cells, or in none. Pings that arrive faster than Redis can absorb them are **coalesced**: only the newest location per driver is kept.

### 2. Road ETA, not straight lines
Straight-line (haversine) distance is cheap but wrong across rivers, railways and one-way streets. It is used only to pre-filter candidates. Then one OSRM `/table` request returns the real driving times for *all* candidate drivers × *all* orders in the batch. Results are cached for 30 s per (driver cell, pickup cell) pair.

### 3. Hungarian assignment
Giving each order its nearest driver one by one can be terrible overall. In the example below, greedy totals 660 s where the best plan totals 135 s:

| | Order A (first) | Order B |
|---|---|---|
| Driver 1 | 60 s | 70 s |
| Driver 2 | 65 s | 600 s |

The **Hungarian algorithm** finds the assignment with the minimum total ETA in O(n³). Subtract row and column minimums, cover the zeros with as few lines as possible, adjust by the smallest uncovered value, and repeat until a full assignment of zeros exists. Orders are batched per zone (H3 res 6) every 2 s so the algorithm has choices. Non-candidate pairs get a huge cost (big-M) and are discarded, and rectangular batches are padded to square. The implementation in [`internal/assignment`](internal/assignment/hungarian.go) is written from scratch with step-by-step comments. A full 3×3 walkthrough by hand is in [`docs/HUNGARIAN.md`](docs/HUNGARIAN.md). It is verified against brute force on 1,000 random matrices.

### 4. Surge pricing
Every 10 s, for each H3 res-7 cell (≈ 5 km²):
- demand = orders created in the last 5 minutes; supply = AVAILABLE drivers now
- both are smoothed with an **EWMA** (α = 0.3), so one spike doesn't move prices
- `ratio = demand / max(supply, 1)`; `multiplier = clamp(1 + 0.5·(ratio − 1), 1.0, 2.5)`
- **hysteresis:** the price only changes if it moves by ≥ 0.10 *and* the old price has held for ≥ 60 s (no flicker)

Fare = (base + per-km × road km + per-min × minutes) × multiplier, computed in **integer paise**. The multiplier is applied as an integer basis (125 = 1.25×), so money never touches floating point.

### 5. State machines and races
- Order: `SEARCHING → OFFERED → ASSIGNED`, `OFFERED → SEARCHING` (decline/timeout), `SEARCHING → EXPIRED` (120 s), `* → CANCELLED`
- Trip: `ACCEPTED → ARRIVING → ARRIVED → PICKED_UP → DELIVERED`, `CANCELLED` before pickup
- Every transition is a conditional `UPDATE … WHERE status = … AND version = …`. A Redis `SET NX` lock keeps a driver from receiving two offers. The database has `UNIQUE(trips.order_id)` and a partial unique index allowing one active trip per driver. Two drivers accepting the same order therefore always yields exactly one trip, which the tests check concurrently.

## Repository layout

```
swiftdispatch/
├── cmd/                  location-svc, dispatch-svc, order-svc, pricing-svc, ops-gateway, history-writer, sim
├── internal/
│   ├── assignment/       Hungarian algorithm (hand-written, O(n³)) + brute-force property tests
│   ├── dispatch/         candidates (k-ring), strategies, offer flow, engine
│   ├── orders/           order/offer/trip state machines, MemStore, service; pgstore/ (pgx); orderstest/ (conformance suite)
│   ├── pricing/          surge (EWMA, clamp, hysteresis) + fare table in paise
│   ├── fleet/            driver state semantics (in-memory twin of the Lua scripts)
│   ├── redisx/           Redis: fleet index, locks, quotes, surge, config, leases, pub/sub
│   ├── geo/ h3index/     haversine, polylines, path interpolation, Indexer (H3 / hexgrid)
│   ├── osrm/             OSRM client (route, table, nearest), ETA cache, synthetic router
│   ├── sim/              scenarios, Poisson demand, driver model, deterministic offline runner, KPIs
│   ├── ops/              live-map frames (snapshot + deltas, columnar)
│   ├── kafkax/ history/  Kafka producer/consumer, partitioned history writer
│   └── clock/ ids/ config/ httpx/ metrics/ yamlite/
├── migrations/           golang-migrate SQL
├── scripts/              lua/ (Redis scripts + tests), smoke, chaos, experiments, invariants
├── scenarios/            normal_day, rush_hour, flash_crowd, rain_event
├── web/                  React + Vite + TypeScript + deck.gl ops map, nginx gateway
├── infra/                docker-compose, osrm/prepare.sh, prometheus, grafana, k6
└── docs/                 ARCHITECTURE, RESULTS, HUNGARIAN, API
```

## Testing

| Layer | How |
|---|---|
| Algorithms | Hungarian vs brute force (1,000 matrices), greedy-pitfall case, candidate ring expansion, surge clamping/EWMA/hysteresis, fares in paise, polyline + interpolation, Poisson mean |
| State machines | every (from, to) pair for orders, trips and offers; the store conformance suite (`internal/orders/orderstest`) runs against memory **and** Postgres, including the concurrent accept race |
| Redis | `scripts/test_lua.sh`: 41 checks of every Lua script against real Redis |
| Simulator | same seed ⇒ identical KPIs, for every strategy |
| Integration | `go test -tags integration` (Postgres, OSRM); `make smoke`; `make invariants` |
| CI | GitHub Actions: gofmt, vet, race tests, offline sim, Postgres + Redis integration, web build |

## Limitations

- **Pub/sub delivery is at-most-once.** A lost offer or response ends in a 15 s timeout and re-dispatch, never an inconsistency. Redis Streams or Kafka would make it at-least-once.
- **Single Redis node.** The Lua scripts build some keys dynamically (old cell set), which Redis Cluster does not allow. Cluster mode would need hash tags per zone.
- **ETA ignores live traffic.** OSRM uses free-flow speeds. The simulator applies an hourly congestion factor to *driving*, so realized ETAs are longer than planned ones (as in reality).
- **The baseline results use the synthetic router and hexgrid** (the build machine had no Docker). Real-road numbers come from `make experiments` with OSRM running.
- **The simulator is a model:** acceptance probability, customer patience, price elasticity and traffic factors are assumptions in `scenarios/*.yaml`.
- `go.sum` is generated on first build (`make setup`). Commit it for reproducible builds.
- The OSRM Docker image is amd64-only. On Apple Silicon it runs under emulation (slower, works).
- No authentication. Driver and customer APIs are open on purpose for the demo.

## Next steps

- **ML ETA prediction:** learn a correction to OSRM ETAs from `location_history` (time of day, cell, weather).
- **Driver repositioning:** recommend idle drivers to move toward predicted demand or surge cells (the simulator already models drivers chasing surge).
- **Acceptance-aware matching:** use each driver's acceptance rate in the cost matrix (expected time-to-match, not just ETA).
- **Batching window auto-tuning** per zone based on load.
- **Pooling / multi-drop trips**, vehicle capacity constraints.
- **At-least-once messaging** (Redis Streams) and a transactional outbox for order events.

