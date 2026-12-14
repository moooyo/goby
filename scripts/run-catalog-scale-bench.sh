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

RUN_TAG="goby-scale-$$"
NET="${RUN_TAG}-net"
CID_PG="${RUN_TAG}-pg"
CID_NODE="${RUN_TAG}-node"
IMG_NODE="${RUN_TAG}-node:tmp"
WORK_DIR="/tmp/${RUN_TAG}"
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
trap cleanup EXIT

for cmd in docker go curl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "missing required tool: $cmd" >&2
    exit 1
  fi
done

mkdir -p "${WORK_DIR}/media" "${WORK_DIR}/blobs" "${WORK_DIR}/search-index" "${WORK_DIR}/segcache"
chmod 0777 "${WORK_DIR}/blobs" "${WORK_DIR}/search-index" "${WORK_DIR}/segcache"
chmod 0777 "${WORK_DIR}/blobs"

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

for _ in $(seq 1 60); do
  if docker exec "$CID_PG" psql -U goby -d goby -c "SELECT 1" >/dev/null 2>&1; then
    sleep 0.5
    docker exec "$CID_PG" psql -U goby -d goby -c "SELECT 1" >/dev/null 2>&1 && break
  fi
  sleep 0.25
done

if [[ "$BUILD_MODE" == "oci" ]]; then
  docker run -d --name "$CID_NODE" --network "$NET" \
    -p "127.0.0.1:${API_PORT}:8096" \
    -v "${WORK_DIR}/media:/media:ro" \
    -v "${WORK_DIR}/blobs:/blobs" \
    -v "${WORK_DIR}/search-index:/var/lib/goby/search-index" \
    -v "${WORK_DIR}/segcache:/var/cache/goby/segcache" \
    -e "GOBY_DATABASE_URL=postgres://goby:goby@${CID_PG}:5432/goby?sslmode=disable" \
    -e "GOBY_LISTEN=0.0.0.0:8096" \
    -e "GOBY_TICKET_SECRET=${TICKET_SECRET}" \
    -e "GOBY_METRICS_TOKEN=bench-metrics-token" \
    -e "GOBY_MEDIA_ROOT=/media" \
    -e "GOBY_BLOB_DIR=/blobs" \
    -e "GOBY_SEARCH_INDEX_DIR=/var/lib/goby/search-index" \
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
    -v "${WORK_DIR}/blobs:/blobs" \
    -e "GOBY_DATABASE_URL=postgres://goby:goby@${CID_PG}:5432/goby?sslmode=disable" \
    -e "GOBY_LISTEN=0.0.0.0:8096" \
    -e "GOBY_TICKET_SECRET=${TICKET_SECRET}" \
    -e "GOBY_MEDIA_ROOT=/media" \
    -e "GOBY_BLOB_DIR=/blobs" \
    -e "GOBY_BOOTSTRAP_ADMIN_USER=admin" \
    -e "GOBY_BOOTSTRAP_ADMIN_PASSWORD=admin-bench-pass" \
    -e "GOBY_BOOTSTRAP_LIBRARY_NAME=Movies" \
    -e "GOBY_BOOTSTRAP_LIBRARY_KIND=movie" \
    -e "GOBY_BOOTSTRAP_LIBRARY_PATH=/media" \
    "$RUNTIME_IMAGE" /usr/local/bin/goby >/dev/null
fi

for _ in $(seq 1 60); do
  curl -sf "http://127.0.0.1:${API_PORT}/healthz" >/dev/null 2>&1 && break
  sleep 0.25
done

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

INSERT INTO catalog_metadata (item_id, overview, genres, tags)
SELECT
  ci.id,
  'Synthetic scale benchmark movie #' || ci.id,
  ARRAY[CASE (ci.id % 4) WHEN 0 THEN 'Sci-Fi' WHEN 1 THEN 'Drama' WHEN 2 THEN 'Action' ELSE 'Thriller' END],
  ARRAY['bench', 'hd']
FROM catalog_items ci
ON CONFLICT (item_id) DO NOTHING;

-- W5 uses admitted viewing instances. Seed only the synthetic metadata needed
-- to negotiate those plans; no source bytes are read during this workload.
WITH versions AS (
  INSERT INTO media_versions (item_id, is_default)
  SELECT id, true FROM catalog_items ORDER BY id LIMIT 1000 RETURNING id, item_id
), assets AS (
  INSERT INTO media_assets (version_id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, probe_source)
  SELECT v.id, ci.library_id, 'bench/' || ci.id || '.mp4', 1000000, 1, 'mp4', 7200000, 'rust'
  FROM versions v JOIN catalog_items ci ON ci.id=v.item_id RETURNING id
)
INSERT INTO media_streams (asset_id, stream_index, kind, codec, width, height, bit_depth)
SELECT id, 0, 'video', 'h264', 1280, 720, 8 FROM assets;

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
  (SELECT COALESCE(MAX(search_seq), 0) FROM catalog_items) AS max_search_seq,
  (SELECT COUNT(*) FROM user_item_state) AS playstates;
SQL

if [[ "$BUILD_MODE" == "oci" ]]; then
  TARGET_OUTBOX_SEQ="$(docker exec "$CID_PG" psql -U goby -d goby -tAc "SELECT COALESCE(MAX(seq), 0) FROM search_outbox;")"
  for _ in $(seq 1 90); do
    CUR_SEQ="$(curl -sf -H "Authorization: Bearer bench-metrics-token" "http://127.0.0.1:${API_PORT}/admin/v1/metrics" | awk '/^goby_search_last_seq /{print $2}' || echo 0)"
    if [[ "${CUR_SEQ:-0}" -ge "${TARGET_OUTBOX_SEQ:-0}" && "${TARGET_OUTBOX_SEQ:-0}" -gt 0 ]]; then
      echo "Tantivy synced: goby_search_last_seq=${CUR_SEQ}/${TARGET_OUTBOX_SEQ}"
      break
    fi
    sleep 1
  done
fi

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
