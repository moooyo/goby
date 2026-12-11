#!/usr/bin/env bash
set -euo pipefail

# Reusable multi-user + multi-worker distributed stress benchmark for Goby.
# Boots an isolated PostgreSQL 17 + Goby control plane + N zero-mount remote
# goby-worker containers using local synthetic MKV fixtures (zero NAS access),
# executes 4 concurrent playback/seek/fanout phases, prints per-worker load
# balance, session affinity, and container resource usage, and cleans up on exit.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

WORKER_COUNT="${GOBY_STRESS_WORKERS:-3}"
WORKER_SLOTS="${GOBY_STRESS_WORKER_SLOTS:-4}"
MAX_POOL_SLOTS="${GOBY_STRESS_MAX_POOL_SLOTS:-16}"
MOVIE_COUNT="${GOBY_STRESS_MOVIES:-6}"
USER_COUNT="${GOBY_STRESS_USERS:-24}"
API_PORT="${GOBY_STRESS_API_PORT:-18096}"
PG_IMAGE="${GOBY_STRESS_PG_IMAGE:-postgres:17}"
WORKER_SECRET="${GOBY_STRESS_WORKER_SECRET:-fedcba9876543210fedcba9876543210}"
TICKET_SECRET="${GOBY_STRESS_TICKET_SECRET:-0123456789abcdef0123456789abcdef}"

RUN_TAG="goby-mwstress-$$"
NET="${RUN_TAG}-net"
CID_PG="${RUN_TAG}-pg"
CID_NODE="${RUN_TAG}-node"
IMG_NODE="${RUN_TAG}-node:tmp"
IMG_WORKER="${RUN_TAG}-worker:tmp"
WORK_DIR="/tmp/${RUN_TAG}"
WORKER_CIDS=()
CLEANED_UP=0

cleanup() {
  if [[ "$CLEANED_UP" -eq 1 ]]; then
    return
  fi
  CLEANED_UP=1
  if ((${#WORKER_CIDS[@]} > 0)); then
    docker rm -f "${WORKER_CIDS[@]}" >/dev/null 2>&1 || true
  fi
  docker rm -f "$CID_NODE" "$CID_PG" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  docker rmi -f "$IMG_WORKER" "$IMG_NODE" >/dev/null 2>&1 || true
  rm -rf "$WORK_DIR"
}
trap cleanup EXIT

for cmd in docker ffmpeg curl node; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "missing required tool: $cmd" >&2
    exit 1
  fi
done

mkdir -p "${WORK_DIR}/media" "${WORK_DIR}/blobs"

echo "=== 1. Building production OCI images (goby + goby-worker runtime-slim) ==="
docker build -q -f "${REPO_ROOT}/deploy/oci/Dockerfile" --target runtime-slim -t "$IMG_NODE" "$REPO_ROOT" >/dev/null
docker build -q -f "${REPO_ROOT}/deploy/oci/Dockerfile.worker" --target runtime-slim -t "$IMG_WORKER" "$REPO_ROOT" >/dev/null

echo "=== 2. Synthesizing ${MOVIE_COUNT} local 60s 1080p MPEG-4 + AAC MKV fixtures ==="
BASE_MKV="${WORK_DIR}/media/Stress Movie 01 (2025).mkv"
ffmpeg -nostdin -hide_banner -loglevel error -y \
  -f lavfi -i testsrc2=size=1920x1080:rate=24:duration=60 \
  -f lavfi -i sine=frequency=440:sample_rate=48000:duration=60 \
  -c:v mpeg4 -q:v 6 -g 48 -c:a aac -b:a 128k -ac 2 \
  "$BASE_MKV"
for ((i = 2; i <= MOVIE_COUNT; i++)); do
  printf -v num "%02d" "$i"
  cp "$BASE_MKV" "${WORK_DIR}/media/Stress Movie ${num} (2025).mkv"
done
chmod -R a+rX "${WORK_DIR}/media"
chmod 0777 "${WORK_DIR}/blobs"

echo "=== 3. Booting PG17 + Goby control plane + ${WORKER_COUNT}x goby-worker (${WORKER_SLOTS} slots each, zero media mount) ==="
docker network create "$NET" >/dev/null

docker run -d --name "$CID_PG" --network "$NET" \
  -e POSTGRES_USER=goby -e POSTGRES_PASSWORD=goby -e POSTGRES_DB=goby \
  "$PG_IMAGE" >/dev/null
for _ in $(seq 1 40); do
  docker exec "$CID_PG" pg_isready -U goby -d goby >/dev/null 2>&1 && break
  sleep 0.25
done

docker run -d --name "$CID_NODE" --network "$NET" \
  -p "127.0.0.1:${API_PORT}:8096" \
  -v "${WORK_DIR}/media:/media:ro" \
  -v "${WORK_DIR}/blobs:/blobs" \
  -e "GOBY_DATABASE_URL=postgres://goby:goby@${CID_PG}:5432/goby?sslmode=disable" \
  -e "GOBY_LISTEN_ADDR=0.0.0.0:8096" \
  -e "GOBY_INTERNAL_URL=http://${CID_NODE}:8096" \
  -e "GOBY_TICKET_SECRET=${TICKET_SECRET}" \
  -e "GOBY_WORKER_SHARED_SECRET=${WORKER_SECRET}" \
  -e "GOBY_MEDIA_ROOT=/media" \
  -e "GOBY_BLOB_DIR=/blobs" \
  -e "GOBY_BOOTSTRAP_ADMIN_USER=admin" \
  -e "GOBY_BOOTSTRAP_ADMIN_PASSWORD=admin-stress-pass" \
  -e "GOBY_BOOTSTRAP_LIBRARY_NAME=Movies" \
  -e "GOBY_BOOTSTRAP_LIBRARY_KIND=movie" \
  -e "GOBY_BOOTSTRAP_LIBRARY_PATH=/media" \
  -e "GOBY_HELPER_BIN=/usr/local/bin/goby-gpu-helper" \
  -e "GOBY_MAX_POOL_SLOTS=${MAX_POOL_SLOTS}" \
  "$IMG_NODE" >/dev/null

for _ in $(seq 1 60); do
  curl -sf "http://127.0.0.1:${API_PORT}/healthz" >/dev/null 2>&1 && break
  sleep 0.25
done

for ((w = 1; w <= WORKER_COUNT; w++)); do
  cid="${RUN_TAG}-w${w}"
  WORKER_CIDS+=("$cid")
  docker run -d --name "$cid" --network "$NET" \
    -e "GOBY_WORKER_ID=worker-w${w}" \
    -e "GOBY_WORKER_CONTROL_URL=http://${CID_NODE}:8096" \
    -e "GOBY_WORKER_LISTEN_ADDR=:8098" \
    -e "GOBY_WORKER_ADVERTISE_URL=http://${cid}:8098" \
    -e "GOBY_WORKER_SHARED_SECRET=${WORKER_SECRET}" \
    -e "GOBY_WORKER_ENCODE_SLOTS=${WORKER_SLOTS}" \
    -e "GOBY_WORKER_HEARTBEAT_INTERVAL=3s" \
    -e "GOBY_WORKER_HW_BACKEND=software" \
    -e "GOBY_WORKER_WARM_POOL=true" \
    -e "GOBY_WORKER_HELPER_BIN=/usr/local/bin/goby-gpu-helper" \
    "$IMG_WORKER" >/dev/null
done

ADMIN_TOKEN="$(
  curl -sf -X POST "http://127.0.0.1:${API_PORT}/api/v1/auth/login" \
    -H 'Content-Type: application/json' \
    -d '{"username":"admin","password":"admin-stress-pass","client_name":"stress","device_id":"adm1"}' \
    | node -e 'const d = JSON.parse(require("fs").readFileSync(0,"utf8")); console.log(d.access_token || "");'
)"

for _ in $(seq 1 40); do
  reg_cnt="$(
    curl -sf "http://127.0.0.1:${API_PORT}/admin/v1/workers" -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      | node -e 'const d = JSON.parse(require("fs").readFileSync(0,"utf8")); console.log((d.workers || []).length);'
  )"
  if [[ "$reg_cnt" -ge "$WORKER_COUNT" ]]; then
    break
  fi
  sleep 0.25
done

echo "=== 4. Scanning ${MOVIE_COUNT} movies & provisioning ${USER_COUNT} test users ==="
curl -sf -X POST "http://127.0.0.1:${API_PORT}/admin/v1/libraries/1/scan" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" >/dev/null

for _ in $(seq 1 60); do
  item_cnt="$(
    curl -sf "http://127.0.0.1:${API_PORT}/api/v1/libraries/1/items?limit=100" \
      -H "Authorization: Bearer ${ADMIN_TOKEN}" \
      | node -e 'const d = JSON.parse(require("fs").readFileSync(0,"utf8")); console.log((d.items || []).length);'
  )"
  if [[ "$item_cnt" -ge "$MOVIE_COUNT" ]]; then
    break
  fi
  sleep 0.5
done

for ((u = 1; u <= USER_COUNT; u++)); do
  curl -sf -X POST "http://127.0.0.1:${API_PORT}/admin/v1/users" \
    -H "Authorization: Bearer ${ADMIN_TOKEN}" \
    -H 'Content-Type: application/json' \
    -d "{\"username\":\"user${u}\",\"password\":\"pass-user-${u}-secret\",\"role\":\"user\",\"allow_transcode\":true,\"allowed_libraries\":[1]}" \
    >/dev/null
done

echo "=== 5. Running 4-phase multi-user distributed stress driver ==="
GOBY_STRESS_URL="http://127.0.0.1:${API_PORT}" \
GOBY_STRESS_USERS="$USER_COUNT" \
GOBY_STRESS_WORKER_CONTAINERS="$(IFS=,; echo "${WORKER_CIDS[*]}")" \
  node "${SCRIPT_DIR}/multiworker-stress-driver.mjs"

echo "=== 6. Container resource snapshot ==="
docker stats --no-stream --format "table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.MemPerc}}" \
  "$CID_PG" "$CID_NODE" "${WORKER_CIDS[@]}"
