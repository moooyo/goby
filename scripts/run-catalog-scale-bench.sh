#!/usr/bin/env bash
set -euo pipefail

# Reusable large-catalog (default 50,000 items x 100 users x 100,000 playstate rows)
# benchmark for Goby + PostgreSQL 17.
# Boots isolated PG17 + Goby containers using purely synthetic SQL fixtures (zero
# NAS access), runs W1-W5 + substring workloads against both Native (/api/v1/*) and
# Emby-compat (/Users/*) APIs, prints container resource usage, and cleans up on exit.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

ITEM_COUNT="${GOBY_SCALE_ITEMS:-50000}"
USER_COUNT="${GOBY_SCALE_USERS:-100}"
PLAYSTATE_PER_USER="${GOBY_SCALE_PLAYSTATE_PER_USER:-1000}"
CONCURRENCY="${GOBY_SCALE_CONCURRENCY:-32}"
DURATION_SEC="${GOBY_SCALE_DURATION_SEC:-8}"
API_PORT="${GOBY_SCALE_API_PORT:-18196}"
PG_IMAGE="${GOBY_SCALE_PG_IMAGE:-postgres:17}"
RUNTIME_IMAGE="${GOBY_SCALE_RUNTIME_IMAGE:-debian:bookworm-slim}"
BUILD_MODE="${GOBY_SCALE_BUILD_MODE:-go}" # "go" (fast local linux binary) or "oci" (Dockerfile runtime-slim)
JSON_OUT="${GOBY_SCALE_JSON_OUT:-}"
TICKET_SECRET="${GOBY_SCALE_TICKET_SECRET:-0123456789abcdef0123456789abcdef}"
METRICS_TOKEN="bench-metrics-token"

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/goby-scale-XXXXXX")"
RUN_TAG="$(basename "$WORK_DIR" | tr '[:upper:].' '[:lower:]-')"
NET="${RUN_TAG}-net"
CID_PG="${RUN_TAG}-pg"
CID_NODE="${RUN_TAG}-node"
IMG_NODE="${RUN_TAG}-node:tmp"
BUILT_OCI_IMAGE=0
CLEANED_UP=0

cleanup() {
  if [[ "$CLEANED_UP" -eq 1 ]]; then
    return
  fi
  CLEANED_UP=1
  docker rm -f "$CID_NODE" "$CID_PG" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  if [[ "$BUILT_OCI_IMAGE" -eq 1 ]]; then
    docker rmi -f "$IMG_NODE" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK_DIR"
}
trap cleanup EXIT INT TERM

for cmd in docker go curl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "missing required tool: $cmd" >&2
    exit 1
  fi
done

wait_for_pg() {
  local ready=0
  for _ in $(seq 1 60); do
    if docker exec "$CID_PG" psql -U goby -d goby -c "SELECT 1" >/dev/null 2>&1; then
      sleep 0.5
      if docker exec "$CID_PG" psql -U goby -d goby -c "SELECT 1" >/dev/null 2>&1; then
        ready=1
        break
      fi
    fi
    sleep 0.25
  done
  if [[ "$ready" -ne 1 ]]; then
    echo "ERROR: PostgreSQL container ${CID_PG} failed to become ready after 60 attempts" >&2
    docker logs --tail 40 "$CID_PG" >&2 || true
    exit 1
  fi
}

wait_for_healthz() {
  local ready=0
  for _ in $(seq 1 60); do
    if curl -sf "http://127.0.0.1:${API_PORT}/healthz" >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 0.25
  done
  if [[ "$ready" -ne 1 ]]; then
    echo "ERROR: Goby container ${CID_NODE} failed /healthz readiness check after 60 attempts" >&2
    docker logs --tail 40 "$CID_NODE" >&2 || true
    exit 1
  fi
}

wait_for_search_ready() {
  local ready=0
  for _ in $(seq 1 90); do
    local val
    val="$(curl -sf -H "Authorization: Bearer ${METRICS_TOKEN}" "http://127.0.0.1:${API_PORT}/admin/v1/metrics" | awk '/^goby_search_ready /{print int($2)}' || echo 0)"
    if [[ "${val:-0}" -ge 1 ]]; then
      echo "In-process search ready: goby_search_ready=${val}"
      ready=1
      break
    fi
    sleep 1
  done
  if [[ "$ready" -ne 1 ]]; then
    echo "ERROR: in-process search failed to reach goby_search_ready >= 1 within 90s" >&2
    docker logs --tail 40 "$CID_NODE" >&2 || true
    exit 1
  fi
}

mkdir -p "${WORK_DIR}/media"
chmod 0755 "${WORK_DIR}/media"

echo "=== 1. Building Goby server (${BUILD_MODE}) and benchmark driver ==="
if [[ "$BUILD_MODE" == "oci" ]]; then
  docker build -q -f "${REPO_ROOT}/deploy/oci/Dockerfile" --target runtime-slim -t "$IMG_NODE" "$REPO_ROOT" >/dev/null
  BUILT_OCI_IMAGE=1
else
  (cd "$REPO_ROOT" && GOOS=linux CGO_ENABLED=0 go build -o "${WORK_DIR}/goby" ./cmd/goby)
fi
(cd "$REPO_ROOT" && go build -o "${WORK_DIR}/catalog-scale-driver" "${SCRIPT_DIR}/catalog-scale-driver.go")

echo "=== 2. Booting isolated PG17 + Goby containers ==="
docker network create "$NET" >/dev/null

docker run -d --name "$CID_PG" --network "$NET" \
  -e POSTGRES_USER=goby -e POSTGRES_PASSWORD=goby -e POSTGRES_DB=goby \
  "$PG_IMAGE" \
  -c shared_buffers=512MB \
  -c work_mem=16MB \
  -c effective_cache_size=2GB \
  -c max_connections=200 >/dev/null

wait_for_pg

if [[ "$BUILD_MODE" == "oci" ]]; then
  docker run -d --name "$CID_NODE" --network "$NET" \
    -p "127.0.0.1:${API_PORT}:8096" \
    -v "${WORK_DIR}/media:/media:ro" \
    --tmpfs /var/cache/goby/blobs:rw,noexec,nosuid,nodev,size=64m,uid=10001,gid=10001 \
    --tmpfs /var/cache/goby/segcache:rw,noexec,nosuid,nodev,size=64m,uid=10001,gid=10001 \
    -e "GOBY_DATABASE_URL=postgres://goby:goby@${CID_PG}:5432/goby?sslmode=disable" \
    -e "GOBY_LISTEN=0.0.0.0:8096" \
    -e "GOBY_TICKET_SECRET=${TICKET_SECRET}" \
    -e "GOBY_METRICS_TOKEN=${METRICS_TOKEN}" \
    -e "GOBY_MEDIA_ROOT=/media" \
    -e "GOBY_BLOB_DIR=/var/cache/goby/blobs" \
    -e "GOBY_SEGCACHE_SPILL_DIR=/var/cache/goby/segcache" \
    -e "GOBY_BOOTSTRAP_ADMIN_USER=admin" \
    -e "GOBY_BOOTSTRAP_ADMIN_PASSWORD=admin-bench-pass" \
    -e "GOBY_BOOTSTRAP_LIBRARY_NAME=Movies" \
    -e "GOBY_BOOTSTRAP_LIBRARY_KIND=movie" \
    -e "GOBY_BOOTSTRAP_LIBRARY_PATH=/media" \
    "$IMG_NODE" >/dev/null
else
  docker run -d --name "$CID_NODE" --network "$NET" \
    -p "127.0.0.1:${API_PORT}:8096" \
    -v "${WORK_DIR}/goby:/usr/local/bin/goby:ro" \
    -v "${WORK_DIR}/media:/media:ro" \
    --tmpfs /var/cache/goby/blobs:rw,noexec,nosuid,nodev,size=64m \
    -e "GOBY_DATABASE_URL=postgres://goby:goby@${CID_PG}:5432/goby?sslmode=disable" \
    -e "GOBY_LISTEN=0.0.0.0:8096" \
    -e "GOBY_TICKET_SECRET=${TICKET_SECRET}" \
    -e "GOBY_METRICS_TOKEN=${METRICS_TOKEN}" \
    -e "GOBY_MEDIA_ROOT=/media" \
    -e "GOBY_BLOB_DIR=/var/cache/goby/blobs" \
    -e "GOBY_BOOTSTRAP_ADMIN_USER=admin" \
    -e "GOBY_BOOTSTRAP_ADMIN_PASSWORD=admin-bench-pass" \
    -e "GOBY_BOOTSTRAP_LIBRARY_NAME=Movies" \
    -e "GOBY_BOOTSTRAP_LIBRARY_KIND=movie" \
    -e "GOBY_BOOTSTRAP_LIBRARY_PATH=/media" \
    "$RUNTIME_IMAGE" /usr/local/bin/goby >/dev/null
fi

wait_for_healthz

echo "=== 3. Seeding ${ITEM_COUNT} synthetic movies into PG17 ==="
docker exec -i "$CID_PG" psql -U goby -d goby -v ON_ERROR_STOP=1 -v item_count="$ITEM_COUNT" <<'SQL'
INSERT INTO catalog_items (
  library_id, kind, canonical_key, title, sort_title, original_title,
  release_year, community_rating, added_at, updated_at
)
SELECT
  lib.id,
  'movie',
  'scale:movie:' || g,
  CASE (g % 5)
    WHEN 0 THEN 'Cosmos Odyssey ' || lpad(g::text, 5, '0')
    WHEN 1 THEN '星际漫游 ' || lpad(g::text, 5, '0')
    WHEN 2 THEN 'Quantum Horizon ' || lpad(g::text, 5, '0')
    WHEN 3 THEN '暗夜行者 ' || lpad(g::text, 5, '0')
    ELSE 'Solaris Chronicle ' || lpad(g::text, 5, '0')
  END,
  CASE (g % 5)
    WHEN 0 THEN 'cosmos odyssey ' || lpad(g::text, 5, '0')
    WHEN 1 THEN '星际漫游 ' || lpad(g::text, 5, '0')
    WHEN 2 THEN 'quantum horizon ' || lpad(g::text, 5, '0')
    WHEN 3 THEN '暗夜行者 ' || lpad(g::text, 5, '0')
    ELSE 'solaris chronicle ' || lpad(g::text, 5, '0')
  END,
  CASE (g % 5)
    WHEN 0 THEN 'Cosmos Original ' || lpad(g::text, 5, '0')
    WHEN 1 THEN 'Interstellar Drift ' || lpad(g::text, 5, '0')
    ELSE ''
  END,
  1980 + (g % 46),
  (5.0 + (g % 50) * 0.1)::real,
  NOW() - (g || ' minutes')::interval,
  NOW()
FROM (SELECT id FROM libraries ORDER BY id LIMIT 1) AS lib
CROSS JOIN generate_series(1, :item_count) AS g;

UPDATE catalog_items ci
SET overview = 'Synthetic scale benchmark movie #' || ci.id,
    genres = ARRAY[CASE (ci.id % 4) WHEN 0 THEN 'sci-fi' WHEN 1 THEN 'drama' WHEN 2 THEN 'action' ELSE 'thriller' END],
    tags = ARRAY['bench', 'hd'],
    metadata_updated_at = NOW();

-- W5 uses admitted viewing instances. Seed only the synthetic metadata needed
-- to negotiate those plans; no source bytes are read during this workload.
WITH seeded_items AS (
  SELECT id, library_id FROM catalog_items ORDER BY id LIMIT 1000
), assets AS (
  INSERT INTO media_assets (library_id, rel_path, file_size, mtime_ns, container, duration_ms, probe_source, streams)
  SELECT library_id, 'bench/' || id || '.mp4', 1000000, 1, 'mp4', 7200000, 'rust',
         '[{"stream_index":0,"kind":"video","codec":"h264","width":1280,"height":720,"bit_depth":8}]'::jsonb
  FROM seeded_items
  RETURNING id, rel_path
), versions AS (
  INSERT INTO media_versions (item_id, is_default, duration_ms, primary_asset_id)
  SELECT s.id, true, 7200000, a.id
  FROM seeded_items s
  JOIN assets a ON a.rel_path = 'bench/' || s.id || '.mp4'
  RETURNING id, primary_asset_id
)
INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
SELECT id, 0, primary_asset_id, 0, 7200000 FROM versions;

ANALYZE;
SQL

LIB_ID="$(docker exec "$CID_PG" psql -U goby -d goby -tAc "SELECT id FROM libraries ORDER BY id LIMIT 1;")"
FIRST_ITEM_ID="$(docker exec "$CID_PG" psql -U goby -d goby -tAc "SELECT id FROM catalog_items ORDER BY id LIMIT 1;")"

echo "=== 4. Provisioning ${USER_COUNT} users and seeding $((USER_COUNT * PLAYSTATE_PER_USER)) playstate rows ==="
"${WORK_DIR}/catalog-scale-driver" \
  --mode=provision \
  --base-url="http://127.0.0.1:${API_PORT}" \
  --admin-user=admin \
  --admin-pass=admin-bench-pass \
  --users="$USER_COUNT" \
  --library-id="$LIB_ID" \
  --tokens="${WORK_DIR}/tokens.json"

docker exec -i "$CID_PG" psql -U goby -d goby -v ON_ERROR_STOP=1 -v ps_limit="$PLAYSTATE_PER_USER" <<'SQL'
INSERT INTO user_item_state (user_id, item_id, position_ms, watched, play_count, last_played_at, updated_at)
SELECT
  u.id,
  ci.id,
  (ci.id % 5000 + 1) * 1000,
  (ci.id % 3 = 0),
  1,
  NOW() - ((ci.id % 1000) || ' minutes')::interval,
  NOW()
FROM (SELECT id FROM users WHERE username LIKE 'u%') u
CROSS JOIN (SELECT id FROM catalog_items ORDER BY id LIMIT :ps_limit) ci
ON CONFLICT DO NOTHING;
ANALYZE;
SELECT
  (SELECT COUNT(*) FROM catalog_items) AS items,
  (SELECT MAX(search_updated_at) FROM catalog_items) AS max_search_updated_at,
  (SELECT COUNT(*) FROM user_item_state) AS playstates;
SQL

echo "=== 4b. Restarting Goby node so startup in-process search FullRebuild indexes seeded rows ==="
docker restart "$CID_NODE" >/dev/null
wait_for_healthz
wait_for_search_ready

echo "=== 5. Executing W1-W5 + substring scale benchmark ==="
DRIVER_ARGS=(
  --mode=bench
  --base-url="http://127.0.0.1:${API_PORT}"
  --tokens="${WORK_DIR}/tokens.json"
  --items="$ITEM_COUNT"
  --library-id="$LIB_ID"
  --first-item-id="$FIRST_ITEM_ID"
  --concurrency="$CONCURRENCY"
  --duration="$DURATION_SEC"
)
if [[ -n "$JSON_OUT" ]]; then
  DRIVER_ARGS+=(--json-out="$JSON_OUT")
fi
"${WORK_DIR}/catalog-scale-driver" "${DRIVER_ARGS[@]}"

echo "=== 6. Container resource snapshot ==="
docker stats --no-stream --format "table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.MemPerc}}" \
  "$CID_PG" "$CID_NODE"
