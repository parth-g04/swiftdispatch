#!/usr/bin/env bash
# Prepare the OSRM routing graph for one city (Phase 0).
#
#   CITY=nagpur ./infra/osrm/prepare.sh        (default)
#   CITY=bengaluru ./infra/osrm/prepare.sh
#   BBOX=minLng,minLat,maxLng,maxLat REGION=western-zone ./infra/osrm/prepare.sh
#
# Steps: download the Geofabrik India zone extract -> clip to the city
# bounding box with osmium -> osrm-extract (car profile) -> osrm-partition
# -> osrm-customize (MLD). Everything runs in Docker; only curl is needed
# on the host.
#
# Disk / RAM: western-zone ≈ 200 MB download, southern-zone ≈ 520 MB.
# The clipped city graph is 50–150 MB on disk. osrm-extract of a city
# needs ~1–2 GB RAM (give Docker Desktop at least 4 GB). Apple Silicon:
# the OSRM image is amd64-only and runs under emulation (slower, works).
set -euo pipefail

CITY="${CITY:-nagpur}"
case "$CITY" in
  nagpur)    DEF_REGION="western-zone";  DEF_BBOX="78.95,21.05,79.20,21.25" ;;
  bengaluru) DEF_REGION="southern-zone"; DEF_BBOX="77.45,12.83,77.78,13.14" ;;
  *)         DEF_REGION="";              DEF_BBOX="" ;;
esac
REGION="${REGION:-$DEF_REGION}"
BBOX="${BBOX:-$DEF_BBOX}"
if [[ -z "$REGION" || -z "$BBOX" ]]; then
  echo "Unknown CITY=$CITY: set REGION (Geofabrik India zone) and BBOX" >&2
  exit 1
fi

OSRM_IMAGE="${OSRM_IMAGE:-osrm/osrm-backend:v5.27.1}"
DIR="$(cd "$(dirname "$0")" && pwd)/data"
mkdir -p "$DIR"
URL="https://download.geofabrik.de/asia/india/${REGION}-latest.osm.pbf"
SRC="$DIR/${REGION}.osm.pbf"

if [[ -f "$DIR/city.osrm.mldgr" && "${FORCE:-0}" != "1" ]]; then
  echo "OSRM data already prepared in $DIR (FORCE=1 to rebuild)."
  exit 0
fi

if [[ ! -s "$SRC" ]]; then
  echo "==> Downloading $URL"
  curl -fL --retry 3 -C - -o "$SRC.part" "$URL"
  mv "$SRC.part" "$SRC"
else
  echo "==> Using cached $SRC"
fi

echo "==> Clipping to $CITY bbox $BBOX with osmium"
docker run --rm -v "$DIR":/data debian:bookworm-slim bash -c \
  "apt-get update -qq && apt-get install -y -qq osmium-tool >/dev/null && \
   osmium extract --overwrite -b '$BBOX' '/data/${REGION}.osm.pbf' -o /data/city.osm.pbf"

echo "==> osrm-extract (car profile)"
docker run --rm -t -v "$DIR":/data "$OSRM_IMAGE" osrm-extract -p /opt/car.lua /data/city.osm.pbf
echo "==> osrm-partition"
docker run --rm -t -v "$DIR":/data "$OSRM_IMAGE" osrm-partition /data/city.osrm
echo "==> osrm-customize"
docker run --rm -t -v "$DIR":/data "$OSRM_IMAGE" osrm-customize /data/city.osrm

echo "==> Done. Start the stack with 'make up' and test:"
echo "    curl 'http://localhost:5000/route/v1/driving/79.08,21.14;79.05,21.17?overview=false'"
