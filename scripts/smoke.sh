#!/usr/bin/env bash
# End-to-end smoke test against the running stack (make up).
set -euo pipefail
API=${1:-http://localhost:8080}
pass() { echo "ok   $1"; }
die() { echo "FAIL $1"; exit 1; }
need() { command -v "$1" >/dev/null || die "$1 is required"; }
need curl; need python3
J() { python3 -c "import sys,json; d=json.load(sys.stdin); print($1)"; }

curl -sf "http://localhost:5000/route/v1/driving/79.08,21.14;79.05,21.17?overview=false" | J "d['code']" | grep -q Ok \
  && pass "OSRM route (Phase 0 acceptance)" || die "OSRM route"

curl -sf -X POST "$API/v1/driver/pings" -H 'Content-Type: application/json' \
  -d '{"pings":[{"driver_id":900001,"lat":21.1460,"lng":79.0880,"ts":0,"vehicle_type":"3W","status":"AVAILABLE"}]}' \
  | J "d['accepted']" | grep -q 1 && pass "driver ping accepted" || die "ping"

Q=$(curl -sf -X POST "$API/v1/quotes" -H 'Content-Type: application/json' \
  -d '{"pickup":{"lat":21.1458,"lng":79.0882},"dropoff":{"lat":21.1700,"lng":79.0500},"vehicle_type":"3W"}')
QID=$(echo "$Q" | J "d['quote_id']")
FARE=$(echo "$Q" | J "d['fare']['fare_paise']")
[[ "$FARE" -gt 0 ]] && pass "quote $QID fare ${FARE} paise" || die "quote"

O=$(curl -sf -X POST "$API/v1/orders" -H 'Content-Type: application/json' -d "{\"quote_id\":\"$QID\",\"customer_id\":42}")
OID=$(echo "$O" | J "d['id']")
pass "order $OID created"
curl -s -o /dev/null -w '%{http_code}' -X POST "$API/v1/orders" -H 'Content-Type: application/json' -d "{\"quote_id\":\"$QID\"}" \
  | grep -q 410 && pass "quote cannot be reused (410)" || die "quote reuse"

sleep 3
ST=$(curl -sf "$API/v1/orders/$OID" | J "d['order']['status']")
pass "order status after 3 s: $ST"
curl -sf -X POST "$API/v1/orders/$OID/cancel" | J "d['status']" | grep -q CANCELLED && pass "cancel" || echo "note: cancel returned non-CANCELLED (order may already be assigned/picked up)"

curl -sf -X PUT "$API/v1/config/dispatch" -H 'Content-Type: application/json' -d '{"strategy":"greedy_eta"}' | J "d['strategy']" | grep -q greedy_eta \
  && pass "strategy switch" || die "config"
curl -sf -X PUT "$API/v1/config/dispatch" -H 'Content-Type: application/json' -d '{"strategy":"hungarian"}' >/dev/null
curl -s -o /dev/null -w '%{http_code}' -X PUT "$API/v1/config/dispatch" -H 'Content-Type: application/json' -d '{"strategy":"nope"}' \
  | grep -q 400 && pass "invalid strategy rejected" || die "validation"
curl -sf "$API/v1/metrics/summary" >/dev/null && pass "metrics summary"
curl -sf "$API/v1/ops/invariants" | J "d['ok']" | grep -q True && pass "invariants hold" || die "invariants"
echo "smoke test passed"
