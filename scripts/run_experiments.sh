#!/usr/bin/env bash
# Runs the offline experiments recorded in docs/RESULTS.md and prints
# markdown tables stamped with commit, seed and router.
#   ./scripts/run_experiments.sh            (uses OSRM on :5000 if it answers)
#   INDEX=hexgrid ./scripts/run_experiments.sh
set -euo pipefail
cd "$(dirname "$0")/.."
INDEX=${INDEX:-h3}
OSRM=${OSRM_URL:-}
if [[ -z "$OSRM" ]] && curl -s -m 2 'http://localhost:5000/nearest/v1/driving/79.08,21.14' 2>/dev/null | grep -q '"Ok"'; then OSRM=http://localhost:5000; fi
ROUTER_FLAG=(); [[ -n "$OSRM" ]] && ROUTER_FLAG=(-osrm "$OSRM")
COMMIT=$(git rev-parse --short HEAD 2>/dev/null || echo "uncommitted")
OUT=out/experiments-$(date +%Y%m%d-%H%M%S)
mkdir -p "$OUT"
go build -o "$OUT/sim" ./cmd/sim
SIM() { "$OUT/sim" -index "$INDEX" -out "$OUT" "${ROUTER_FLAG[@]}" "$@"; }
echo "# Experiments — commit $COMMIT, router ${OSRM:-synthetic}, index $INDEX, seed 42, $(date -u +%FT%TZ)"

echo; echo "## A. Dispatch strategies, identical demand (surge off)"
for sc in normal_day rush_hour flash_crowd; do
  SIM -scenario "scenarios/$sc.yaml" -strategy all -surge=false | grep '^| [a-z]'
done

echo; echo "## B. Same scenarios with dynamic surge on (system view)"
for sc in normal_day rush_hour; do
  SIM -scenario "scenarios/$sc.yaml" -strategy all -surge=true | grep '^| [a-z]'
done

echo; echo "## C. rush_hour — Hungarian batch window sweep (surge off)"
for w in 1000 2000 5000 10000; do
  SIM -scenario scenarios/rush_hour.yaml -strategy hungarian -surge=false -batch-window-ms $w | grep '^| rush'
done

echo; echo "## D. rain_event — surge rises and falls (hungarian, surge on)"
SIM -scenario scenarios/rain_event.yaml -strategy hungarian -surge=true >/dev/null
echo "time series: $OUT/ts_rain_event_hungarian_seed42.csv"
echo; echo "KPI CSV (all runs, incl. batch sizes and solver times): $OUT/kpi_summary.csv"
