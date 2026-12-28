# API reference

All endpoints are reachable through the gateway at `http://localhost:8080` (nginx in docker-compose). Each service also exposes `GET /healthz` and `GET /metrics` on its own port.

| Service | Port |
|---|---|
| location-svc | 8081 |
| dispatch-svc | 8082 |
| order-svc | 8083 |
| pricing-svc | 8084 |
| ops-gateway | 8085 |
| history-writer | 8086 |

Money is always integer **paise**, distances are meters and durations are seconds.

## Customer (order-svc)

### `POST /v1/quotes`
```bash
curl -s localhost:8080/v1/quotes -H 'Content-Type: application/json' -d '{
  "pickup": {"lat": 21.1458, "lng": 79.0882},
  "dropoff": {"lat": 21.1700, "lng": 79.0500},
  "vehicle_type": "3W"}'
```
```json
{"quote_id":"…","pickup":{…},"dropoff":{…},"pickup_cell":"8860…","surge_cell":"8760…","surge_multiplier":1.2,
 "fare":{"vehicle_type":"3W","distance_m":5321,"duration_s":742,"base_fare_paise":13240,"surge_basis":120,"fare_paise":15888},
 "created_at":"…","expires_at":"…"}
```
The quote is valid for 2 minutes and can be redeemed once. Vehicle types: `2W`, `3W`, `TRUCK_S`, `TRUCK_L`.

### `POST /v1/orders`
`{"quote_id": "…", "customer_id": 42}` → `201` with the order (`status: SEARCHING`). Returns `410` if the quote expired or was already used.

### `GET /v1/orders/{id}`
`{"order": {…}, "trip": {…}}`. The `trip` field is present once a driver has accepted.

### `POST /v1/orders/{id}/cancel`
Allowed from `SEARCHING`, `OFFERED`, or `ASSIGNED` (before pickup). Returns `409` for any other state. A pending offer is closed, and an assigned driver is released and notified.

### `GET /v1/trips/{id}`

## Drivers (location-svc)

### `POST /v1/driver/pings`
```json
{"pings": [{"driver_id": 1, "lat": 21.14, "lng": 79.08, "speed": 6.2, "ts": 1710480000000,
            "vehicle_type": "2W", "status": "AVAILABLE"}]}
```
`vehicle_type` and `status` are optional. Send them on the first ping, or to go `OFFLINE`/`AVAILABLE`. Response: `202 {"accepted": n}`.

### `WS /v1/driver/stream?driver_id=N` (or `?fleet=1` for the simulator)
Client → server:
```json
{"type":"ping","lat":21.14,"lng":79.08,"speed":5.1,"ts":1710480000000}
{"type":"pings","pings":[…]}                                  // fleet mode
{"type":"offer_response","driver_id":1,"offer_id":"…","accept":true}
{"type":"trip_event","driver_id":1,"trip_id":"…","event":"ARRIVED"}   // ARRIVING|ARRIVED|PICKED_UP|DELIVERED|CANCELLED
```
Server → client:
```json
{"type":"offer","offer_id":"…","order_id":"…","driver_id":1,"pickup":{…},"dropoff":{…},"eta_s":240,"fare":15888,"expires_at":"…"}
{"type":"offer_result","driver_id":1,"offer_id":"…","order_id":"…","ok":true,"trip_id":"…"}
{"type":"offer_cancelled","driver_id":1,"offer_id":"…","order_id":"…"}
{"type":"trip_cancelled","driver_id":1,"trip_id":"…","order_id":"…"}
```
An offer must be answered within 15 s. After that it times out and the order returns to the pool with that driver excluded.

## Operations (ops-gateway)

### `WS /v1/ops/stream`
The first frame is `type: "snapshot"`, then `type: "delta"` every second:
```json
{"type":"delta","ts":…,"drivers":{"id":[…],"lng":[…],"lat":[…],"s":[…]},"removed":[…],
 "orders":[{"id":"…","lng":…,"lat":…,"status":"SEARCHING","vt":"2W"}],
 "arcs":[{"order_id":"…","driver_id":7,"from":[lng,lat],"to":[lng,lat],"eta_s":180,"at":…}],
 "surge":[{"cell":"87…","m":1.6}],
 "kpi":{"open_orders":…,"available_drivers":…,"match_rate":…,"avg_eta_s":…,"p90_eta_s":…,…},
 "config":{"strategy":"hungarian","batch_window_ms":2000},"total_drivers":…}
```
Driver status codes: `0` AVAILABLE, `1` OFFERED, `2` ON_TRIP.

### `GET /v1/metrics/summary`
Shows the match rate (orders assigned within 60 s, over the last 15 min), average and p90 planned pickup ETA, open orders, expired and cancelled orders, and available drivers by vehicle.

### `GET | PUT /v1/config/dispatch`
```bash
curl -X PUT localhost:8080/v1/config/dispatch -H 'Content-Type: application/json' \
  -d '{"strategy":"greedy_eta","batch_window_ms":2000}'
```
`strategy` ∈ `greedy_haversine | greedy_eta | hungarian`, `batch_window_ms` ∈ [100, 30000]. dispatch-svc picks the change up within 1 s, with no restart.

### `GET /v1/ops/invariants`
`{"ok": true, "violations": []}`. These are the Phase 8 checks for double assignment.

## Pricing (pricing-svc)

### `GET /v1/surge`
Lists every res-7 cell whose multiplier is above 1.0.
