# SwiftDispatch — Architecture Specification

## 1. Overview
```
 sim (Go): 20k virtual drivers moving along OSRM routes, Poisson order generator with hotspots
     │ driver pings (WebSocket or HTTP batch)            │ POST /v1/orders
     ▼                                                   ▼
 ┌───────────────┐   Kafka: driver-locations   ┌─────────────────┐
 │ location-svc  │ ──────────────────────────► │ history-writer  │──► Postgres (location_history, partitioned)
 │ (ingest, H3,  │                              └─────────────────┘
 │  Redis update)│
 └──────┬────────┘
        │ Redis: driver:{id} hash, h3:{res8cell} set, driver status
        ▼
 ┌───────────────┐  every 2 s per zone  ┌─────────────────┐       ┌──────────────┐
 │ dispatch-svc  │ ◄──── open orders ── │ order-svc       │──────►│ Postgres     │
 │ candidates →  │ ── offers ─────────► │ (orders, trips, │       │ orders/trips │
 │ OSRM table →  │                      │  state machine, │       └──────────────┘
 │ assignment    │                      │  pricing call)  │
 └──────┬────────┘                      └──────┬──────────┘
        │ OSRM HTTP (/table, /route)            │
        ▼                                       ▼
   osrm-backend (city.osrm)              pricing-svc (H3 surge, EWMA)  ──► Redis surge:{cell}
                                                 
 ops-gateway (WebSocket) ── aggregates driver positions (sampled), orders, surge ──► React map (deck.gl)
 Prometheus/Grafana scrape all services.
```
For simplicity in a student project, services can be **one Go module with multiple `cmd/` binaries** sharing internal packages.

## 2. Data model (PostgreSQL + PostGIS)
```sql
CREATE TABLE drivers (id BIGINT PRIMARY KEY, name TEXT, vehicle_type TEXT CHECK (vehicle_type IN ('2W','3W','TRUCK_S','TRUCK_L')), rating NUMERIC(2,1), created_at TIMESTAMPTZ DEFAULT now());
CREATE TABLE orders (
  id UUID PRIMARY KEY, customer_id BIGINT, vehicle_type TEXT,
  pickup GEOGRAPHY(POINT), dropoff GEOGRAPHY(POINT), pickup_cell TEXT,   -- H3 res 8
  status TEXT CHECK (status IN ('SEARCHING','OFFERED','ASSIGNED','EXPIRED','CANCELLED')),
  quoted_fare_paise BIGINT, surge_multiplier NUMERIC(3,2), created_at TIMESTAMPTZ, expires_at TIMESTAMPTZ, version INT DEFAULT 0);
CREATE TABLE trips (
  id UUID PRIMARY KEY, order_id UUID UNIQUE REFERENCES orders(id), driver_id BIGINT REFERENCES drivers(id),
  status TEXT CHECK (status IN ('ACCEPTED','ARRIVING','ARRIVED','PICKED_UP','DELIVERED','CANCELLED')),
  pickup_eta_s INT, assigned_at TIMESTAMPTZ, picked_up_at TIMESTAMPTZ, delivered_at TIMESTAMPTZ, strategy TEXT, version INT DEFAULT 0);
CREATE TABLE offers (id UUID PRIMARY KEY, order_id UUID, driver_id BIGINT, status TEXT CHECK (status IN ('PENDING','ACCEPTED','DECLINED','TIMEOUT')), created_at TIMESTAMPTZ, responded_at TIMESTAMPTZ);
CREATE TABLE location_history (driver_id BIGINT, ts TIMESTAMPTZ, lat DOUBLE PRECISION, lng DOUBLE PRECISION, speed_mps REAL) PARTITION BY RANGE (ts);
```
Redis keys:
- `drv:{id}` hash: lat, lng, cell8, status (OFFLINE|AVAILABLE|OFFERED|ON_TRIP), vehicle_type, updated_at
- `cell:{vehicle_type}:{cell8}` set of AVAILABLE driver ids
- `drv:lock:{id}` (offer lock, `SET NX PX 15000`)
- `surge:{cell7}` hash: multiplier, demand_ewma, supply_ewma, updated_at
- Lua script `move_driver.lua`: atomically update hash and move id between cell sets if cell or status changed.

## 3. APIs
- Driver (from simulator): `WS /v1/driver/stream` messages `{type:"ping", lat, lng, speed, ts}`, `{type:"offer_response", offer_id, accept}`; server pushes `{type:"offer", offer_id, order_id, pickup, eta_s, fare}`. Also `POST /v1/driver/pings` batch for load testing.
- Customer: `POST /v1/quotes {pickup, dropoff, vehicle_type}` → fare with surge, quote_id valid 2 min; `POST /v1/orders {quote_id}`; `GET /v1/orders/{id}`; `POST /v1/orders/{id}/cancel`.
- Ops: `WS /v1/ops/stream` (sampled driver positions at 1 Hz, orders, assignments, surge cells); `GET /v1/metrics/summary`; `PUT /v1/config/dispatch {strategy: greedy_haversine|greedy_eta|hungarian, batch_window_ms}`.

## 4. Algorithms
**Candidate generation** for order o: H3 `gridDisk(o.cell8, k)` for k = 1..4 until ≥ 10 AVAILABLE drivers of the right vehicle type; take top 10 by haversine.
**ETA matrix:** one OSRM `/table/v1/driving/{coords}?sources=..&destinations=..` call per batch (drivers × pickups), cached 30 s by (driver cell, pickup cell).
**Strategies:**
- `greedy_haversine`: orders FIFO; each takes nearest available by haversine.
- `greedy_eta`: same with OSRM ETA.
- `hungarian`: per zone (H3 res 6 parent) every `batch_window_ms`: build cost matrix C[d][o] = ETA (∞ if not candidate, use big M); pad to square; solve with Hungarian (implement yourself, O(n³), with tests vs brute force on small n); discard pairs with cost ≥ M or ETA > max_pickup_eta (15 min).
**Offer flow:** acquire `drv:lock` (NX) → set driver OFFERED → push offer → accept within 15 s → create trip (transaction on orders version + trip insert) → driver ON_TRIP; decline/timeout → release, order back to pool with `excluded_drivers` set.
**Surge (pricing-svc, every 10 s):** per res-7 cell: demand = new orders last 5 min, supply = available drivers now; EWMA α = 0.3; ratio = demand_ewma / max(supply_ewma, 1); multiplier = clamp(1 + 0.5·(ratio − 1), 1.0, 2.5) with hysteresis: change only if |new − old| ≥ 0.1 and old held ≥ 60 s. Fare = (base 50 + 12/km road distance + 1.5/min) × multiplier (paise conversions; per vehicle type table).

## 5. Simulator
- Loads OSRM; drivers start at random road nodes; AVAILABLE drivers wander (random destination routes); ON_TRIP drivers follow route to pickup then dropoff; speed from OSRM durations × traffic factor by hour.
- Orders: non-homogeneous Poisson with hotspots (markets, railway station, industrial area) and an hour-of-day curve; scenario files `scenarios/*.yaml` (normal_day, rush_hour, rain_event (speed −40%, demand +60%)).
- Driver acceptance probability 0.85, decreasing with pickup ETA.
- Runs in accelerated time (configurable speedup ×10) for experiments; fixed seed for reproducibility.
- Outputs KPI CSV per strategy: match rate (assigned within 60 s / created), pickup ETA stats, driver utilization (on-trip time / online time), cancellations.

## 6. Metrics
`sd_pings_total`, `sd_ping_ingest_seconds` histogram, `sd_available_drivers{vehicle}`, `sd_open_orders`, `sd_batch_size`, `sd_assignment_seconds` (solver time), `sd_osrm_seconds`, `sd_match_rate`, `sd_pickup_eta_seconds` histogram, `sd_surge_multiplier{cell}` (top cells only).

## 7. Layout
```
swiftdispatch/
├── cmd/ (location-svc, dispatch-svc, order-svc, pricing-svc, ops-gateway, history-writer, sim)
├── internal/ (geo, h3index, osrm, assignment (hungarian), dispatch, pricing, orders, trips, redisx, kafkax, config, metrics)
├── migrations/, scripts/lua/, scenarios/
├── web/ (React + Vite + deck.gl)
├── infra/ (docker-compose.yml, osrm/prepare.sh, prometheus, grafana)
└── docs/
```

---

## 8. Implementation notes (as built)

This section records how the specification above was implemented and every place where the code deliberately differs from it.

| Area | Implementation |
|---|---|
| Module | One Go module `swiftdispatch`, seven binaries in `cmd/`, shared code in `internal/`. |
| HTTP routing | Go 1.22 `net/http` pattern routing (`"POST /v1/orders/{id}/cancel"`) instead of chi: same features, no dependency. |
| Migrations | `migrations/000001_init.*.sql`, applied by the `migrate/migrate` container (golang-migrate CLI) in docker-compose. |
| Extra columns | `orders.excluded_drivers BIGINT[]` (drivers who declined or timed out), `orders.distance_m`, `orders.duration_s`, `offers.eta_s`. A partial unique index `trips_one_active_per_driver` makes "one active trip per driver" a database invariant. |
| UUID parameters | Passed as text and cast in SQL (`$1::text::uuid`), so pgx never has to guess how to encode a Go string as `uuid`. |
| Redis keys | As specified, plus `drivers:online` (set of non-OFFLINE ids, for the ops map), `quote:{id}` (2 min TTL), `config:dispatch` (runtime strategy), `zone:lease:{zone6}` (Phase 8), `surge:cells` (index of `surge:*`). |
| Lua scripts | `scripts/lua/`: `move_driver`, `offer_lock`, `release_driver`, `start_trip`, `end_trip`, `lease`, `surge_set`. They are embedded into the binaries (`scripts/lua/lua.go`) and tested against real Redis by `scripts/test_lua.sh` (41 checks). `move_driver` also self-heals a driver stuck in OFFERED after its lock expired. |
| Driver lock TTL | `OfferTTL + 10 s` grace, so the timeout sweep (not lock expiry) normally frees the driver. |
| Offer / trip messaging | Redis pub/sub: `driver-offers` (dispatch/order-svc → location-svc → driver WebSocket) and `driver-events` (driver → location-svc → dispatch-svc / order-svc). Delivery is at-most-once; a lost message ends in an offer timeout and re-dispatch. Handlers are idempotent because every state change is a conditional SQL update. |
| Offer result | After an accept, dispatch-svc pushes `{type:"offer_result", ok, trip_id}` to the driver, so a driver never starts a trip that lost a race. |
| Fleet WebSocket | `WS /v1/driver/stream?fleet=1` multiplexes many drivers on one connection (used by the simulator); `?driver_id=N` is the single-driver form from the spec. |
| Candidate search | `dispatch.Candidates`: k = 1..4 rings of res-8 cells; each ring's new cells are queried once (pipelined `SMEMBERS` + `HMGET`). |
| ETA cache | `osrm.ETACache`: key (driver cell8, pickup cell8), TTL 30 s, one `/table` request per batch for exactly the uncached sources × destinations. |
| Hungarian | Pairs above `max_pickup_eta` get cost BigM up front (instead of being dropped after solving), so the solver can pick a different feasible driver. |
| Greedy strategies | Run every dispatch tick (250 ms); Hungarian runs per zone every `batch_window_ms`. |
| Spatial index | `geo.Indexer` interface. Production uses H3 (`internal/h3index`, cgo). `geo.HexGrid` is a dependency-free hexagonal grid with H3-like cell sizes, used by unit tests and when cgo is unavailable (`-index hexgrid`). |
| Scenario files | Parsed by `internal/yamlite` (a small YAML subset parser) so the simulator has no third-party YAML dependency. |
| Simulator | `-mode offline`: deterministic, in-process, manual clock (one simulated second per step, as fast as the CPU allows). It runs the real dispatch engine, order state machines, fleet-lock semantics and surge tracker. This is the experiment mode (rule 2: same seed ⇒ same KPIs). `-mode live`: drives the running services over HTTP/WebSocket with an accelerated clock (`-speedup`). `-mode stub`: the Phase 1 stub receiver. |
| Price elasticity | `pricing.AbandonProbability(m) = clamp(0.5·(m−1), 0, 0.8)`. |
| Ops stream | Columnar JSON frames (`id[]`, `lng[]`, `lat[]`, `s[]`): a snapshot on connect, then 1 Hz deltas (changed drivers + removed ids). The browser copies them into `Float32Array`/`Uint8Array` binary attributes for deck.gl. |
| Zone ownership | `ZONE_LEASES=true`: each res-6 zone has a lease `zone:lease:{zone}` (Lua compare-and-set, TTL 10 s). Zones hash to a preferred instance; other instances take a zone only after its lease has been free for a full TTL (failover). |
| Gateway | nginx in the `web` container serves the map and proxies `/v1/*` to the services on `:8080`. |
