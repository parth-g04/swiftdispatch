#!/usr/bin/env bash
# Phase 8 chaos test. Start the stack and a live simulation first:
#   make up && make sim-live SCENARIO=rush_hour DRIVERS=5000 SPEEDUP=1
# then run this script. It restarts redis, then dispatch-svc, and measures
# how long until assignments flow again (trips assigned in the last 10 s).
set -euo pipefail
API=${1:-http://localhost:8080}
COMPOSE="docker compose -f infra/docker-compose.yml"
assigned_recent() {
  $COMPOSE exec -T postgres psql -U swift -d swiftdispatch -tAc \
    "SELECT count(*) FROM trips WHERE assigned_at > now() - interval '10 seconds'"
}
wait_recovery() {
  local start=$(date +%s)
  for _ in $(seq 1 120); do
    n=$(assigned_recent 2>/dev/null || echo 0)
    if [[ "${n:-0}" -gt 0 ]]; then
      echo "  recovered in $(( $(date +%s) - start )) s (assignments in last 10 s: $n)"
      return 0
    fi
    sleep 1
  done
  echo "  NOT recovered after 120 s"; return 1
}
echo "baseline assignments in last 10 s: $(assigned_recent)"
echo "== restarting redis (driver locations are ephemeral; rebuilt from the next pings)"
$COMPOSE restart redis
wait_recovery
echo "== restarting dispatch-svc"
$COMPOSE restart dispatch-svc
wait_recovery
echo "== invariants"
curl -sf "$API/v1/ops/invariants"; echo
