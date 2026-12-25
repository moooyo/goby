#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

GOBY_E2E_PG_PORT="${GOBY_E2E_PG_PORT:-15435}"
GOBY_E2E_API_PORT="${GOBY_E2E_API_PORT:-18096}"
GOBY_E2E_PLAYER_PORT="${GOBY_E2E_PLAYER_PORT:-18080}"
GOBY_E2E_USER="${GOBY_E2E_USER:-alice}"
GOBY_E2E_PASS="${GOBY_E2E_PASS:-alice-e2e-pass}"
GOBY_E2E_LIBRARY="${GOBY_E2E_LIBRARY:-Movies}"
GOBY_E2E_ITEM="${GOBY_E2E_ITEM:-Cosmos Demo}"
GOBY_PG_IMAGE="${GOBY_PG_IMAGE:-postgres:17-bookworm}"

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/goby-browser-e2e-XXXXXX")"
MEDIA_DIR="${WORK_DIR}/media"
BLOB_DIR="${WORK_DIR}/blobs"
SEGCACHE_DIR="${WORK_DIR}/segcache"
GOBY_BIN="${WORK_DIR}/goby"
GOBY_LOG="${WORK_DIR}/goby.log"
PROXY_SCRIPT="${WORK_DIR}/player-proxy.mjs"
PROXY_LOG="${WORK_DIR}/proxy.log"
PG_CONTAINER="goby-pg17-$(basename "$WORK_DIR" | tr '[:upper:].' '[:lower:]-')"

GOBY_PID=""
PROXY_PID=""
CLEANED_UP=0

cleanup() {
  local exit_code=$?
  if [[ "$CLEANED_UP" -eq 1 ]]; then
    return
  fi
  CLEANED_UP=1

  if [[ "$exit_code" -ne 0 ]]; then
    if [[ -f "$GOBY_LOG" ]]; then
      echo "=== goby.log (tail) ===" >&2
      tail -n 60 "$GOBY_LOG" >&2 || true
    fi
    if [[ -f "$PROXY_LOG" ]]; then
      echo "=== proxy.log (tail) ===" >&2
      tail -n 60 "$PROXY_LOG" >&2 || true
    fi
  fi

  if [[ -n "$PROXY_PID" ]]; then
    kill "$PROXY_PID" 2>/dev/null || true
    wait "$PROXY_PID" 2>/dev/null || true
  fi
  if [[ -n "$GOBY_PID" ]]; then
    kill "$GOBY_PID" 2>/dev/null || true
    wait "$GOBY_PID" 2>/dev/null || true
  fi

  docker rm -f "$PG_CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK_DIR"
  exit "$exit_code"
}

trap cleanup EXIT INT TERM

for bin in docker go ffmpeg node npm curl; do
  if ! command -v "$bin" >/dev/null 2>&1; then
    echo "ERROR: required command not found in PATH: ${bin}" >&2
    exit 1
  fi
done

mkdir -p "${MEDIA_DIR}/Cosmos Demo (2025)" "$BLOB_DIR" "$SEGCACHE_DIR"

echo "==> Starting ephemeral PostgreSQL 17 (${PG_CONTAINER} on 127.0.0.1:${GOBY_E2E_PG_PORT})"
docker run -d --rm \
  --name "$PG_CONTAINER" \
  -e POSTGRES_USER=goby \
  -e POSTGRES_PASSWORD=goby-e2e-pg \
  -e POSTGRES_DB=goby \
  -p "127.0.0.1:${GOBY_E2E_PG_PORT}:5432" \
  "$GOBY_PG_IMAGE" \
  -c fsync=off \
  -c synchronous_commit=off >/dev/null

pg_ready=0
for _ in $(seq 1 45); do
  if docker exec "$PG_CONTAINER" pg_isready -U goby -d goby >/dev/null 2>&1; then
    pg_ready=1
    break
  fi
  sleep 1
done
if [[ "$pg_ready" -ne 1 ]]; then
  echo "ERROR: PostgreSQL container ${PG_CONTAINER} failed to become ready" >&2
  exit 1
fi

echo "==> Building cmd/goby"
(
  cd "$REPO_ROOT"
  go build -o "$GOBY_BIN" ./cmd/goby
)

VIDEO_WORKER_BIN="${GOBY_MEDIA_WORKER_BIN:-${REPO_ROOT}/cmd/goby-media-worker/target/release/goby-video-worker}"
CPU_WORKER_BIN="${GOBY_CPU_WORKER_BIN:-${REPO_ROOT}/cmd/goby-media-worker/target/release/goby-cpu-worker}"
if [[ ! -x "$VIDEO_WORKER_BIN" || ! -x "$CPU_WORKER_BIN" ]]; then
  if command -v cargo >/dev/null 2>&1; then
    echo "==> Building Rust media workers"
    (
      cd "${REPO_ROOT}/cmd/goby-media-worker"
      cargo build --release --locked --bins
    )
  else
    echo "ERROR: Rust workers missing (${VIDEO_WORKER_BIN}, ${CPU_WORKER_BIN}) and cargo not in PATH" >&2
    exit 1
  fi
fi

FIXTURE_PATH="${MEDIA_DIR}/Cosmos Demo (2025)/Cosmos Demo (2025).mp4"
FFMPEG_ENCODERS="$(ffmpeg -hide_banner -encoders 2>/dev/null || true)"

if echo "$FFMPEG_ENCODERS" | grep -qE '[[:space:]]libx264[[:space:]]'; then
  FIXTURE_VCODEC_ARGS=(-c:v libx264 -preset veryfast -pix_fmt yuv420p -g 48 -keyint_min 48 -sc_threshold 0)
  FIXTURE_CODEC_LABEL="h264 (libx264)"
elif echo "$FFMPEG_ENCODERS" | grep -qE '[[:space:]]libsvtav1[[:space:]]'; then
  FIXTURE_VCODEC_ARGS=(-c:v libsvtav1 -preset 12 -pix_fmt yuv420p -g 48)
  FIXTURE_CODEC_LABEL="av1 (libsvtav1)"
elif echo "$FFMPEG_ENCODERS" | grep -qE '[[:space:]]libaom-av1[[:space:]]'; then
  FIXTURE_VCODEC_ARGS=(-c:v libaom-av1 -usage realtime -cpu-used 8 -row-mt 1 -pix_fmt yuv420p -g 48)
  FIXTURE_CODEC_LABEL="av1 (libaom-av1)"
else
  echo "ERROR: ffmpeg has none of libx264, libsvtav1, or libaom-av1 available" >&2
  exit 1
fi

if [[ -z "${GOBY_E2E_TRANSCODE_VCODEC:-}" && -x "$VIDEO_WORKER_BIN" ]]; then
  PROBE_JSON="$("$VIDEO_WORKER_BIN" --probe-hw --backend software 2>/dev/null || true)"
  if [[ -n "$PROBE_JSON" ]]; then
    GOBY_E2E_TRANSCODE_VCODEC="$(printf '%s' "$PROBE_JSON" | node -e '
      const fs = require("node:fs");
      try {
        const data = JSON.parse(fs.readFileSync(0, "utf8"));
        const encs = Array.isArray(data.software_encoders)
          ? data.software_encoders.map((s) => String(s).toLowerCase())
          : [];
        if (encs.includes("av1")) process.stdout.write("av1");
        else if (encs.includes("h264")) process.stdout.write("h264");
      } catch {}
    ')"
  fi
fi

if [[ -z "${GOBY_E2E_TRANSCODE_VCODEC:-}" ]]; then
  if echo "$FFMPEG_ENCODERS" | grep -qE '[[:space:]](libsvtav1|libaom-av1)[[:space:]]'; then
    GOBY_E2E_TRANSCODE_VCODEC="av1"
  elif echo "$FFMPEG_ENCODERS" | grep -qE '[[:space:]]libx264[[:space:]]'; then
    GOBY_E2E_TRANSCODE_VCODEC="h264"
  else
    echo "ERROR: neither goby-video-worker nor ffmpeg exposes a supported software video encoder (av1/h264) for Tier 3 transcode" >&2
    exit 1
  fi
fi

if [[ -z "${GOBY_E2E_TRANSCODE_ACODEC:-}" ]]; then
  if [[ "$GOBY_E2E_TRANSCODE_VCODEC" == "av1" ]] && echo "$FFMPEG_ENCODERS" | grep -qE '[[:space:]]libopus[[:space:]]'; then
    GOBY_E2E_TRANSCODE_ACODEC="opus"
  else
    GOBY_E2E_TRANSCODE_ACODEC="aac"
  fi
fi

echo "==> Synthesizing 16s 1280x720 24fps fixture (${FIXTURE_CODEC_LABEL} + AAC, Tier 3 target=${GOBY_E2E_TRANSCODE_VCODEC}/${GOBY_E2E_TRANSCODE_ACODEC}) + EN/ZH sidecar subtitles"
ffmpeg -hide_banner -loglevel error -y \
  -f lavfi -i "testsrc2=size=1280x720:rate=24:duration=16" \
  -f lavfi -i "sine=frequency=440:sample_rate=48000:duration=16" \
  "${FIXTURE_VCODEC_ARGS[@]}" \
  -c:a aac -b:a 128k -ac 2 \
  -movflags +faststart \
  "$FIXTURE_PATH"

cat >"${MEDIA_DIR}/Cosmos Demo (2025)/Cosmos Demo (2025).en.srt" <<'EOF'
1
00:00:00,000 --> 00:00:16,000
Hello from English SRT
EOF

cat >"${MEDIA_DIR}/Cosmos Demo (2025)/Cosmos Demo (2025).zh.vtt" <<'EOF'
WEBVTT

00:00:00.000 --> 00:00:16.000
你好，中文字幕
EOF

echo "==> Starting goby server on 127.0.0.1:${GOBY_E2E_API_PORT}"
GOBY_LISTEN="127.0.0.1:${GOBY_E2E_API_PORT}" \
GOBY_MEDIA_WORKER_BIN="$VIDEO_WORKER_BIN" \
GOBY_CPU_WORKER_BIN="$CPU_WORKER_BIN" \
GOBY_DATABASE_URL="postgres://goby:goby-e2e-pg@127.0.0.1:${GOBY_E2E_PG_PORT}/goby?sslmode=disable" \
GOBY_TICKET_SECRET="goby-browser-e2e-ticket-secret-0123456789abcdef" \
GOBY_MEDIA_ROOT="$MEDIA_DIR" \
GOBY_BLOB_DIR="$BLOB_DIR" \
GOBY_SEGCACHE_SPILL_DIR="$SEGCACHE_DIR" \
GOBY_BOOTSTRAP_ADMIN_USER="$GOBY_E2E_USER" \
GOBY_BOOTSTRAP_ADMIN_PASSWORD="$GOBY_E2E_PASS" \
GOBY_BOOTSTRAP_LIBRARY_NAME="$GOBY_E2E_LIBRARY" \
GOBY_BOOTSTRAP_LIBRARY_KIND="movie" \
GOBY_BOOTSTRAP_LIBRARY_PATH="$MEDIA_DIR" \
  "$GOBY_BIN" >"$GOBY_LOG" 2>&1 &
GOBY_PID=$!

goby_ready=0
for _ in $(seq 1 30); do
  if ! kill -0 "$GOBY_PID" 2>/dev/null; then
    echo "ERROR: goby exited prematurely during startup" >&2
    exit 1
  fi
  if curl -fsS "http://127.0.0.1:${GOBY_E2E_API_PORT}/healthz" >/dev/null 2>&1; then
    goby_ready=1
    break
  fi
  sleep 1
done
if [[ "$goby_ready" -ne 1 ]]; then
  echo "ERROR: goby failed to pass /healthz within 30s" >&2
  exit 1
fi

echo "==> Building web/player"
(
  cd "${REPO_ROOT}/web"
  if [[ ! -d node_modules ]]; then
    npm ci --no-audit --no-fund
  fi
  npm --workspace @goby/player run build
)

cat >"$PROXY_SCRIPT" <<'EOF'
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';

const listenPort = Number(process.env.PROXY_PORT);
const upstreamPort = Number(process.env.UPSTREAM_PORT);
const distDir = path.resolve(process.env.DIST_DIR);

const MIME_TYPES = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'application/javascript; charset=utf-8',
  '.mjs': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.jpeg': 'image/jpeg',
  '.webp': 'image/webp',
  '.ico': 'image/x-icon',
  '.woff': 'font/woff',
  '.woff2': 'font/woff2',
  '.ttf': 'font/ttf',
  '.otf': 'font/otf',
  '.wasm': 'application/wasm',
  '.map': 'application/json; charset=utf-8',
};

function sendStaticFile(req, res, filePath, cacheControl) {
  const ext = path.extname(filePath).toLowerCase();
  const contentType = MIME_TYPES[ext] || 'application/octet-stream';
  fs.stat(filePath, (err, stat) => {
    if (err || !stat.isFile()) {
      res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
      res.end('not found\n');
      return;
    }
    res.writeHead(200, {
      'Content-Type': contentType,
      'Content-Length': stat.size,
      'Cache-Control': cacheControl,
      'X-Content-Type-Options': 'nosniff',
    });
    if (req.method === 'HEAD') {
      res.end();
      return;
    }
    const stream = fs.createReadStream(filePath);
    stream.on('error', () => {
      if (!res.headersSent) {
        res.writeHead(500);
      }
      res.end();
    });
    stream.pipe(res);
  });
}

function proxyToGoby(req, res) {
  const proxyReq = http.request(
    {
      hostname: '127.0.0.1',
      port: upstreamPort,
      path: req.url,
      method: req.method,
      // Preserve the browser-facing Host for the server's cookie origin check.
      headers: req.headers,
    },
    (proxyRes) => {
      res.writeHead(proxyRes.statusCode || 502, proxyRes.headers);
      proxyRes.pipe(res);
    },
  );
  proxyReq.on('error', (err) => {
    if (!res.headersSent) {
      res.writeHead(502, { 'Content-Type': 'text/plain; charset=utf-8' });
    }
    res.end(`upstream error: ${err.message}\n`);
  });
  req.on('aborted', () => {
    proxyReq.destroy();
  });
  req.pipe(proxyReq);
}

const server = http.createServer((req, res) => {
  const urlObj = new URL(req.url || '/', `http://127.0.0.1:${listenPort}`);
  const pathname = urlObj.pathname;

  if (pathname === '/healthz') {
    res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('ok\n');
    return;
  }

  if (
    pathname === '/api/v1' ||
    pathname.startsWith('/api/v1/') ||
    pathname === '/media/v1' ||
    pathname.startsWith('/media/v1/')
  ) {
    proxyToGoby(req, res);
    return;
  }

  if (
    pathname === '/emby' ||
    pathname.startsWith('/emby/') ||
    pathname === '/admin/v1' ||
    pathname.startsWith('/admin/v1/')
  ) {
    res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('not found\n');
    return;
  }

  let decoded;
  try {
    decoded = decodeURIComponent(pathname);
  } catch {
    res.writeHead(400, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('bad request\n');
    return;
  }

  const relPath = decoded === '/' ? 'index.html' : decoded.replace(/^\/+/, '');
  const candidate = path.resolve(distDir, relPath);
  const insideDist = candidate === distDir || candidate.startsWith(`${distDir}${path.sep}`);

  if (insideDist && fs.existsSync(candidate) && fs.statSync(candidate).isFile()) {
    const cache = pathname.startsWith('/assets/') ? 'public, max-age=31536000, immutable' : 'no-cache';
    sendStaticFile(req, res, candidate, cache);
    return;
  }

  if (pathname.startsWith('/assets/')) {
    res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
    res.end('not found\n');
    return;
  }

  sendStaticFile(req, res, path.join(distDir, 'index.html'), 'no-cache');
});

server.listen(listenPort, '127.0.0.1', () => {
  process.stdout.write(`player proxy listening on 127.0.0.1:${listenPort} -> 127.0.0.1:${upstreamPort}\n`);
});
EOF

echo "==> Starting static + /api/v1 + /media/v1 player proxy on 127.0.0.1:${GOBY_E2E_PLAYER_PORT}"
PROXY_PORT="$GOBY_E2E_PLAYER_PORT" \
UPSTREAM_PORT="$GOBY_E2E_API_PORT" \
DIST_DIR="${REPO_ROOT}/web/player/dist" \
  node "$PROXY_SCRIPT" >"$PROXY_LOG" 2>&1 &
PROXY_PID=$!

proxy_ready=0
for _ in $(seq 1 15); do
  if ! kill -0 "$PROXY_PID" 2>/dev/null; then
    echo "ERROR: player proxy exited prematurely" >&2
    exit 1
  fi
  if curl -fsS "http://127.0.0.1:${GOBY_E2E_PLAYER_PORT}/healthz" >/dev/null 2>&1; then
    proxy_ready=1
    break
  fi
  sleep 1
done
if [[ "$proxy_ready" -ne 1 ]]; then
  echo "ERROR: player proxy failed to pass /healthz within 15s" >&2
  exit 1
fi

echo "==> Running Playwright real browser playback & timeline continuity E2E suite"
(
  cd "${REPO_ROOT}/web/player"
  GOBY_PLAYER_URL="http://127.0.0.1:${GOBY_E2E_PLAYER_PORT}" \
  GOBY_E2E_USER="$GOBY_E2E_USER" \
  GOBY_E2E_PASS="$GOBY_E2E_PASS" \
  GOBY_E2E_LIBRARY="$GOBY_E2E_LIBRARY" \
  GOBY_E2E_ITEM="$GOBY_E2E_ITEM" \
  GOBY_E2E_TRANSCODE_VCODEC="$GOBY_E2E_TRANSCODE_VCODEC" \
  GOBY_E2E_TRANSCODE_ACODEC="$GOBY_E2E_TRANSCODE_ACODEC" \
    npx playwright test e2e/player-native.spec.ts e2e/playback-timeline.spec.ts
)

echo "==> Real browser playback E2E gate passed"
