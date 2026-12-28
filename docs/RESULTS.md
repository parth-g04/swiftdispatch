# Results

Every number here is reproducible. Run `make experiments` (or the single command listed for each table) to get the same values: the offline simulator is deterministic for a given seed, scenario, router and spatial index.

## How these numbers were produced

| | |
|---|---|
| Mode | `cmd/sim -mode offline`: the real dispatch engine, order state machines, fleet-lock semantics and surge tracker, run in-process under a manual clock (1 simulated second per step) |
| Seed | 42 |
| Scenarios | `scenarios/normal_day.yaml`, `rush_hour.yaml`, `flash_crowd.yaml`, `rain_event.yaml` (as committed) |
| Router | **synthetic** (Manhattan L-shaped routes at 6.5 m/s free-flow speed × hourly congestion factor) |
| Spatial index | **hexgrid** (dependency-free hexagons with H3-like cell sizes) |
| Commit | pre-release build, before the first git commit. Rerun `make experiments` after your first commit to stamp the hash. |
| Date | 2026-11-23 |

> **Why synthetic and hexgrid?** These baseline numbers were generated in a build environment without Docker or OSRM. With the stack running (`make osrm-prepare && make up`), `make experiments` automatically uses the real OSRM road graph and H3, and prints the same tables stamped with your commit. Record those below as a second set. Real roads (the Nag river, railway lines, one-way streets) separate straight-line distance from road ETA much more than the synthetic router does, so the gap between `greedy_haversine` and the ETA-based strategies should grow.

KPI definitions (all measured on orders created after warm-up and at least 2 min before the end):
- **Match rate**: orders accepted by a driver within 60 s of creation ÷ orders created.
- **Fill rate**: orders accepted at any time ÷ orders created. Unfilled orders expired (no match in 120 s) or were cancelled by impatient customers (patience ~ Exp(150 s)).
- **Pickup ETA**: the *realized* time from accept until the driver reaches the pickup (traffic included), not the dispatcher's estimate.
- **Driver utilization**: on-trip time (accept → delivered) ÷ online time.

---

## A. Dispatch strategies on identical demand (surge off) ⭐

`./cmd/sim -scenario scenarios/<scenario>.yaml -strategy all -surge=false -index hexgrid`

With surge off, every strategy sees exactly the same order stream (same times, places and customer patience), so this is an apples-to-apples comparison.

| Scenario | Strategy | Orders | Match rate (≤60 s) | Fill rate | Avg pickup ETA | p90 pickup ETA | Driver utilization | Expired+cancelled | Avg batch | Avg solver ms |
|---|---|---|---|---|---|---|---|---|---|---|
| normal_day | Greedy nearest (straight line) | 2343 | 81.1% | 84.5% | 402 s | 804 s | 59.6% | 418 | 2.5 | 0.001 |
| normal_day | Greedy nearest (road ETA) | 2343 | 81.1% | 84.2% | 387 s | 769 s | 59.3% | 425 | 2.4 | 0.000 |
| normal_day | **Batched Hungarian (2 s window)** | 2343 | **82.0%** | 84.4% | **384 s** | **757 s** | 59.1% | 421 | 2.4 | 0.006 |
| rush_hour | Greedy nearest (straight line) | 3200 | 41.3% | 50.9% | 772 s | 1308 s | 80.8% | 1664 | 6.8 | 0.001 |
| rush_hour | Greedy nearest (road ETA) | 3200 | 43.2% | 51.3% | 756 s | **1252 s** | 80.2% | 1655 | 7.3 | 0.000 |
| rush_hour | **Batched Hungarian (2 s window)** | 3200 | **44.6%** | 51.1% | **723 s** | 1271 s | 80.2% | 1656 | 6.3 | 0.006 |
| flash_crowd | Greedy nearest (straight line) | 1975 | 43.4% | 50.9% | **443 s** | 829 s | 61.4% | 1007 | 5.4 | 0.001 |
| flash_crowd | Greedy nearest (road ETA) | 1975 | 42.1% | 50.3% | 458 s | 829 s | 60.7% | 1020 | 5.8 | 0.000 |
| flash_crowd | **Batched Hungarian (2 s window)** | 1975 | **45.9%** | 50.0% | 448 s | **814 s** | 61.0% | 1021 | 5.0 | 0.005 |

**What this shows**
- Batched Hungarian has the **best 60-second match rate in all three scenarios**: +0.9 pp (normal day), +3.3 pp (rush hour) and +2.5 pp (flash crowd) over straight-line greedy. It also has the lowest average pickup ETA on a normal day (−18 s, −4.5 %) and in rush hour (−49 s, −6.4 %).
- The gains are real but modest, and not uniform. In the flash crowd, straight-line greedy keeps a slightly lower *average* ETA (443 s vs 448 s), and in rush hour road-ETA greedy has the best p90. Batching wins when one batch holds several orders that compete for the same drivers (avg 5–7 orders per batch in rush hour). With ~2 orders per batch on a normal day, there is little to optimize.
- On the synthetic Manhattan router, straight-line rank and road-ETA rank are nearly the same, so the two greedy variants score almost alike. Expect a larger gap on the real OSRM graph.
- Rush hour without surge is badly under-supplied (80 % utilization, about half the orders unfilled). Table B shows what surge does about that.

## B. Same scenarios with dynamic surge on (system view)

`./cmd/sim -scenario scenarios/<scenario>.yaml -strategy all -surge=true -index hexgrid`

| Scenario | Strategy | Orders placed | Quotes abandoned | Avg quoted surge | Match rate | Fill rate | Avg pickup ETA | p90 pickup ETA | Driver utilization |
|---|---|---|---|---|---|---|---|---|---|
| normal_day | Greedy (straight line) | 1972 | 391 / 3221 | 1.14× | 91.4% | 91.7% | 280 s | 563 s | 53.6% |
| normal_day | Greedy (road ETA) | 1959 | 413 / 3221 | 1.15× | 92.1% | 92.4% | 273 s | 544 s | 53.0% |
| normal_day | Batched Hungarian | 1982 | 380 / 3221 | 1.13× | 91.2% | 91.4% | 283 s | 553 s | 53.6% |
| rush_hour | Greedy (straight line) | 1723 | 1622 / 4412 | 1.38× | 88.2% | 89.4% | 566 s | 1029 s | 71.5% |
| rush_hour | Greedy (road ETA) | 1743 | 1591 / 4412 | 1.38× | 87.5% | 88.7% | 559 s | 1030 s | 72.4% |
| rush_hour | Batched Hungarian | 1730 | 1609 / 4412 | 1.38× | 88.6% | 90.3% | 561 s | 1016 s | 72.9% |

**What this shows**
- Surge is a demand valve. In rush hour about 36 % of quotes are abandoned at an average 1.38×, and in exchange the fill rate jumps from ~51 % to ~90 % and pickup ETAs drop by ~3 minutes. The customers who stay get reliable service.
- Here the order stream differs between strategies, because the dispatch outcome changes supply, supply changes surge, and surge changes demand. Strategy differences sit inside that feedback noise. Use table A to compare strategies.

## C. Batch window sweep (rush_hour, Hungarian, surge off)

`./cmd/sim -scenario scenarios/rush_hour.yaml -strategy hungarian -surge=false -batch-window-ms <w> -index hexgrid`

| Window | Match rate | Fill rate | Avg pickup ETA | p90 pickup ETA | Avg batch | Avg / max solver ms |
|---|---|---|---|---|---|---|
| 1 s | 44.7% | 50.8% | 736 s | 1242 s | 7.6 | 0.005 / 0.41 |
| 2 s | 44.6% | 51.1% | 723 s | 1271 s | 6.3 | 0.005 / 0.22 |
| 5 s | 45.0% | 50.8% | 722 s | 1245 s | 5.8 | 0.011 / 1.47 |
| 10 s | 45.9% | 51.4% | 716 s | 1227 s | 5.3 | 0.021 / 2.25 |

In a saturated market, longer windows help a little: more orders meet more freed-up drivers in one solve. The price is that each order waits up to one extra window before its offer goes out. Solver time is never the bottleneck. 1–3 s is a sensible default for a customer-facing product.

## D. Surge rises and falls (rain_event, Hungarian, surge on)

`./cmd/sim -scenario scenarios/rain_event.yaml -strategy hungarian -index hexgrid`. Rain lasts from minute 20 to 50: speed −40 %, demand +60 %. 2,000 drivers.

| Minute | Available drivers | On trip | Surging res-7 cells | Avg quoted multiplier |
|---|---|---|---|---|
| 15 | 1539 | 453 | 2 | 1.00 |
| 20 (rain starts) | 1429 | 567 | 1 | 1.00 |
| 30 | 1033 | 965 | 8 | 1.07 |
| 40 | 721 | 1272 | 14 | 1.64 |
| 50 (rain ends) | 535 | 1460 | 26 | **1.84** |
| 60 | 730 | 1269 | 25 | 1.55 |
| 80 | 1128 | 870 | 21 | 1.13 |
| 100 | 1222 | 773 | 21 | 1.30 |
| 120 | 1196 | 800 | 22 | 1.29 |

Surge climbs while the fleet drains, peaks as the rain ends, then falls back. EWMA smoothing plus hysteresis (change ≥ 0.10, hold ≥ 60 s) stops minute-to-minute flicker. It settles around 1.1–1.3 rather than 1.0 because drivers end up dispersed after the long rain trips. The scenario starts them clustered at hotspots, so the pre-rain 1.00 is partly a warm-start effect. The full time series is `out/…/ts_rain_event_hungarian_seed42.csv`.

## E. Hungarian solver benchmark

`make bench` (Intel Xeon @ 2.1 GHz, 2 vCPU, Go 1.24 toolchain, random integer costs 0–1800):

| n × n | Time per solve | Allocations |
|---|---|---|
| 50 | 0.09–0.10 ms | 7 allocs, 2.5 KB |
| 100 | 0.59–0.61 ms | 7 allocs, 5.5 KB |
| 200 | 2.3–2.5 ms | 7 allocs, 11 KB |

Doubling n multiplies the time by about 4–6×, consistent with O(n³) (8×) for small n where constant factors dominate. Correctness: `TestMatchesBruteForce` compares 1,000 random rectangular matrices (n ≤ 7, 15 % forbidden cells) with brute-force enumeration. All match.

## F. Correctness checks

| Check | Result |
|---|---|
| `go test -race ./...` (all packages except the cgo-only `internal/h3index` test) | pass |
| Order/trip/offer state machines: every (from, to) pair | pass |
| Concurrent accept race (two drivers accept the same order, 10 rounds) → exactly one trip | pass (MemStore); Postgres: `make test-integration` / CI `integration` job |
| Offline simulator determinism (same seed ⇒ identical business KPIs, all strategies) | pass |
| Redis Lua scripts against real Redis 7 (`scripts/test_lua.sh`) | 41/41 pass |
| All 43 SQL statements in `pgstore` prepared, plus a full order lifecycle executed on PostgreSQL 16 (PostGIS functions stubbed) | pass |

---

## G. To be measured on your machine (needs Docker)

### Phase 2: location ingestion, 20,000 drivers at 1 ping / 3 s
`make up && make loadtest-ingest`

| Commit | Drivers | Offered rate | Sustained ingest (pings/s) | Ingest p99 | Coalesced/s | Dropped/s |
|---|---|---|---|---|---|---|
| | 20,000 | ~6,700/s | | | | |

### Phase 4/5 on real roads (OSRM + H3)
`make osrm-prepare && make up && make experiments`. Paste tables A–D here, stamped with the printed commit.

### Phase 8: two dispatchers, chaos, k6
`make up-scale`, then in another terminal `make sim-live SCENARIO=rush_hour DRIVERS=5000`, then `make chaos`, `make invariants` and `make k6`.

| Commit | Test | Result |
|---|---|---|
| | Two dispatch-svc instances, rush_hour, invariant SQL (`make invariants`) | |
| | Redis restart: time until assignments resume | |
| | dispatch-svc restart: time until assignments resume | |
| | k6 quotes p99 / orders p99 / error rate | |
