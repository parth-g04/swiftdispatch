#!/usr/bin/env bash
# Tests the Lua scripts against a real Redis (default 127.0.0.1:6379, DB 15).
# Usage: scripts/test_lua.sh [host] [port]
set -euo pipefail
HOST=${1:-127.0.0.1}
PORT=${2:-6379}
DIR="$(cd "$(dirname "$0")/lua" && pwd)"
R() { redis-cli -h "$HOST" -p "$PORT" -n 15 "$@"; }
ev() { local f=$1; shift; R --eval "$DIR/$f" "$@"; }
fail=0
check() { # name expected actual
  if [[ "$2" == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: expected '$2' got '$3'"; fail=1; fi
}
R FLUSHDB >/dev/null

# new driver comes online in cell A
check "new driver status"   "AVAILABLE" "$(ev move_driver.lua drv:1 , 1 21.1 79.1 A 3W '' 1000)"
check "indexed in A"        "1"         "$(R SISMEMBER cell:3W:A 1)"
check "online set"          "1"         "$(R SISMEMBER drivers:online 1)"
# moves to B
ev move_driver.lua drv:1 , 1 21.2 79.2 B '' '' 2000 >/dev/null
check "left A"              "0"         "$(R SISMEMBER cell:3W:A 1)"
check "joined B"            "1"         "$(R SISMEMBER cell:3W:B 1)"
check "position stored"     "21.2"      "$(R HGET drv:1 lat)"
# offer lock
check "lock ok"             "1"         "$(ev offer_lock.lua drv:1 drv:lock:1 , 1 order-1 15000)"
check "second lock fails"   "0"         "$(ev offer_lock.lua drv:1 drv:lock:1 , 1 order-2 15000)"
check "offered not indexed" "0"         "$(R SISMEMBER cell:3W:B 1)"
check "status OFFERED"      "OFFERED"   "$(R HGET drv:1 status)"
# a ping while OFFERED keeps it OFFERED and unindexed
check "ping keeps OFFERED"  "OFFERED"   "$(ev move_driver.lua drv:1 , 1 21.3 79.3 C '' '' 3000)"
check "still unindexed"     "0"         "$(R SISMEMBER cell:3W:C 1)"
# wrong order cannot release
check "foreign release"     "0"         "$(ev release_driver.lua drv:1 drv:lock:1 , 1 order-2)"
# decline releases into the current cell
check "release"             "1"         "$(ev release_driver.lua drv:1 drv:lock:1 , 1 order-1)"
check "back in C"           "1"         "$(R SISMEMBER cell:3W:C 1)"
check "lock deleted"        "0"         "$(R EXISTS drv:lock:1)"
# accept path
ev offer_lock.lua drv:1 drv:lock:1 , 1 order-3 15000 >/dev/null
check "start trip wrong order" "0"      "$(ev start_trip.lua drv:1 drv:lock:1 , 1 order-x)"
check "start trip"          "1"         "$(ev start_trip.lua drv:1 drv:lock:1 , 1 order-3)"
check "ON_TRIP"             "ON_TRIP"   "$(R HGET drv:1 status)"
check "on trip unindexed"   "0"         "$(R SISMEMBER cell:3W:C 1)"
check "lock cleared"        "0"         "$(R EXISTS drv:lock:1)"
ev move_driver.lua drv:1 , 1 21.4 79.4 D '' '' 4000 >/dev/null
check "ping keeps ON_TRIP"  "ON_TRIP"   "$(R HGET drv:1 status)"
check "end trip"            "1"         "$(ev end_trip.lua drv:1 , 1)"
check "available in D"      "1"         "$(R SISMEMBER cell:3W:D 1)"
check "end trip twice"      "0"         "$(ev end_trip.lua drv:1 , 1)"
# self-heal after an expired lock
ev offer_lock.lua drv:1 drv:lock:1 , 1 order-4 50 >/dev/null
sleep 0.2
check "self-heal"           "AVAILABLE" "$(ev move_driver.lua drv:1 , 1 21.4 79.4 D '' '' 5000)"
check "healed indexed"      "1"         "$(R SISMEMBER cell:3W:D 1)"
# going offline
check "offline"             "OFFLINE"   "$(ev move_driver.lua drv:1 , 1 21.4 79.4 D '' OFFLINE 6000)"
check "offline unindexed"   "0"         "$(R SISMEMBER cell:3W:D 1)"
check "offline not online"  "0"         "$(R SISMEMBER drivers:online 1)"
check "offline cannot lock" "0"         "$(ev offer_lock.lua drv:1 drv:lock:1 , 1 order-5 15000)"
check "back online"         "AVAILABLE" "$(ev move_driver.lua drv:1 , 1 21.4 79.4 D '' AVAILABLE 7000)"
# vehicle type change re-indexes
ev move_driver.lua drv:1 , 1 21.4 79.4 D 2W '' 8000 >/dev/null
check "vt change old set"   "0"         "$(R SISMEMBER cell:3W:D 1)"
check "vt change new set"   "1"         "$(R SISMEMBER cell:2W:D 1)"
# zone leases
check "lease acquire"       "1"         "$(R --eval "$DIR/lease.lua" zone:lease:z1 , inst-a 10000)"
check "lease other blocked" "0"         "$(R --eval "$DIR/lease.lua" zone:lease:z1 , inst-b 10000)"
check "lease renew"         "1"         "$(R --eval "$DIR/lease.lua" zone:lease:z1 , inst-a 10000)"
# surge cells
R --eval "$DIR/surge_set.lua" surge:c7 surge:cells , c7 1.40 12 5 1000 900 >/dev/null
check "surge set"           "1.40"      "$(R HGET surge:c7 multiplier)"
check "surge indexed"       "1"         "$(R SISMEMBER surge:cells c7)"
R --eval "$DIR/surge_set.lua" surge:c7 surge:cells , c7 '' >/dev/null
check "surge deleted"       "0"         "$(R EXISTS surge:c7)"
check "surge unindexed"     "0"         "$(R SISMEMBER surge:cells c7)"
R FLUSHDB >/dev/null
exit $fail
