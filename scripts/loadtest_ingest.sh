#!/usr/bin/env bash
# Phase 2 load test: 20,000 drivers pinging every 3 s (~6,700 pings/s) for
# 5 minutes without orders, then read ingest p99 and rate from Prometheus.
set -euo pipefail
API=${1:-http://localhost:8080}
DRIVERS=${DRIVERS:-20000}
MINUTES=${MINUTES:-5}
echo "running $DRIVERS drivers for $MINUTES min against $API ..."
timeout $((MINUTES * 60 + 60)) go run ./cmd/sim -mode live -orders=false -drivers "$DRIVERS" -duration "$MINUTES" \
  -scenario scenarios/normal_day.yaml -api "$API" -osrm http://localhost:5000 || true
q() { curl -s --get 'http://localhost:9090/api/v1/query' --data-urlencode "query=$1" | python3 -c 'import sys,json; r=json.load(sys.stdin)["data"]["result"]; print(r[0]["value"][1] if r else "n/a")'; }
echo "ingest rate (pings/s, 1m):  $(q 'sum(rate(sd_pings_total[1m]))')"
echo "ingest p99 (s, 5m):         $(q 'histogram_quantile(0.99, sum(rate(sd_ping_ingest_seconds_bucket[5m])) by (le))')"
echo "coalesced/s:                $(q 'sum(rate(sd_pings_coalesced_total[5m]))')"
echo "dropped/s:                  $(q 'sum(rate(sd_pings_dropped_total[5m]))')"
echo "Record these in docs/RESULTS.md with: commit $(git rev-parse --short HEAD 2>/dev/null || echo n/a), drivers $DRIVERS."
