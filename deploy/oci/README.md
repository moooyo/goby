# Goby OCI Deployment Guide

Goby deploys as four independently packaged, hardened rootless OCI images built directly from this repository:

- **`deploy/oci/Dockerfile`**: Homogeneous stateless `goby` server (`cmd/goby`, `CGO_ENABLED=0`, `debian:trixie-slim`, non-root `10001:10001`). Bundles the resident Rust `goby-gpu-helper` (`libav*`), `goby-search` (Tantivy), optional Mesa VA-API/Vulkan runtime (`runtime-gpu`), and CA roots for online metadata scraping (TMDB). Serves `/api/v1`, `/admin/v1`, `/media/v1`, and optional `compat/emby` (`:8096`).
- **`deploy/oci/Dockerfile.worker`**: Stateless Demux-at-Edge compute worker (`cmd/goby-worker`, `debian:trixie-slim`, zero DB credentials, zero media mounts). Bundles resident Rust `goby-gpu-helper` (`libav*`) + Mesa `radeonsi` VA-API and RADV Vulkan (`libplacebo`) for zero-copy SDR transcode and 4K HDR10/HLG hardware tone-mapping. Pass `--build-arg ENABLE_INTEL_QSV=1` to include Intel `intel-media-va-driver`.
- **`web/player/Dockerfile`**: Standalone consumer player SPA (`nginxinc/nginx-unprivileged`, non-root `101:101`, `/api/v1` + `/media/v1` only).
- **`web/admin/Dockerfile`**: Standalone administrator SPA (`nginxinc/nginx-unprivileged`, non-root `101:101`, `/admin/v1` + `/api/v1/auth` + `/api/v1/search` only).

## Single-Node vs. Multi-Node HA with Reverse Proxy & TLS

### Single-Node Quick Start (CPU / Software)

```bash
cp deploy/oci/goby.env.example deploy/oci/.env
chmod 600 deploy/oci/.env
# Edit deploy/oci/.env with your read-only GOBY_MEDIA_DIR and 32+ byte secrets
docker compose --env-file deploy/oci/.env -f deploy/oci/compose.homogeneous-ha.yaml up -d --build
```

By default `GOBY_REPLICAS=1` exposes `goby-player` on `127.0.0.1:8080` and `goby-admin` on `127.0.0.1:8081`.

### Multi-Node HA with Hardened Rootless Caddy TLS Ingress

For production HTTPS/TLS termination, WebSocket pass-through, `/healthz` upstream health checks, query-string log redaction, and multi-replica load balancing across `goby`, `goby-player`, and `goby-admin`:

```bash
cp deploy/oci/Caddyfile.example deploy/oci/Caddyfile
# Configure GOBY_PUBLIC_DOMAIN, GOBY_ADMIN_DOMAIN, GOBY_ACME_EMAIL,
# GOBY_CADDYFILE=./Caddyfile, and GOBY_REPLICAS=2 in deploy/oci/.env
docker compose --env-file deploy/oci/.env \
  -f deploy/oci/compose.homogeneous-ha.yaml \
  -f deploy/oci/compose.ha-proxy.override.yaml up -d --build
```

- `deploy/oci/Caddyfile.example` routes `/api/v1`, `/media/v1`, `/emby`, `/embywebsocket`, and `/healthz` on `GOBY_PUBLIC_DOMAIN` to `goby` replicas while isolating `/admin/v1` and `goby-admin` to `GOBY_ADMIN_DOMAIN`.
- `deploy/oci/compose.ha-proxy.override.yaml` runs `caddy:2-alpine` rootless (`10001:10001`, read-only rootfs, `cap_drop: [ALL]`) on container ports `8080`/`8443` mapped to host ports `80`/`443` (TCP + UDP/HTTP3).
- For shared multi-replica media storage, configure `GOBY_S3_ENDPOINT` / `GOBY_S3_BUCKET` (S3/MinIO BlobStore CAS + L2 SegmentStore) and a unique addressable `GOBY_INTERNAL_URL` per replica for dynamic PostgreSQL `cluster_nodes` peer discovery (with optional static `GOBY_PEER_URLS` merged in) to enable LAN Peer-Fetch.
- Set `GOBY_TRANSCODE_GRID_MS=4000` (default) for deterministic CMAF transcode windows (`1000`–`10000` ms supported; sub-second first chunks stream progressively over `/media/v1/assets/{assetId}/stream` `mediaframe.v1` and LL-HLS), `GOBY_SEARCH_BACKEND=tantivy` (default; `pg` fallback) for node-local embedded Rust Tantivy search (`GOBY_SEARCH_INDEX_DIR=/var/lib/goby/search-index`, mounted per-replica so each node maintains its own index and `sync.seq` cursor), `GOBY_LOG_LEVEL=info` (`debug|info|warn|error`), and optional `GOBY_TMDB_API_KEY` or `GOBY_METADATA_PROVIDERS` for online metadata scraping.

## GPU Hardware Transcode Overrides (AMD / Intel QSV / NVIDIA NVENC)

All GPU overlays keep `goby-worker` rootless (`read_only: true`, `no-new-privileges:true`), run the resident multi-session Rust `goby-gpu-helper` shared-GPU engine, and persist compiled shaders in the `goby-gpu-cache` volume (`/var/cache/goby-gpu`).

- **Phase 4 Multi-Session Shared-GPU Tuning**: `GOBY_WORKER_HELPER_SESSIONS` (on `goby-worker`) and `GOBY_HELPER_SESSIONS` (on `goby`) default to `4` (valid range `1..8`), multiplexing up to 8 concurrent transcode sessions inside each resident `goby-gpu-helper` process over a shared warm `AVHWDeviceContext` + Vulkan derivation (cutting helper OS processes and GPU device contexts by 75% vs. 1 session/process).
- **Concurrency & Queueing**: Tune `GOBY_WORKER_ENCODE_SLOTS` (per-worker advertised slots, default `4` in Compose / `2` in binary), `GOBY_MAX_POOL_SLOTS` (control-plane concurrency cap across remote workers + local pool, default `8`, range `1..4096`), and `GOBY_QUEUE_TIMEOUT` (max foreground slot wait before `503`, default `8s`, range `(0s, 60s]`).

### AMD Radeon (VA-API + RADV Vulkan `libplacebo`)

```bash
# Match GOBY_RENDER_GID in deploy/oci/.env to the host /dev/dri/renderD128 group ID
stat -c '%g' /dev/dri/renderD128

docker compose --env-file deploy/oci/.env \
  -f deploy/oci/compose.homogeneous-ha.yaml \
  -f deploy/oci/compose.amd-gpu.override.yaml up -d --build
```

Passes `/dev/dri/renderD128` confined with `deploy/oci/seccomp.amd.json` and zero extra Linux capabilities.

### Intel Quick Sync Video (QSV / OneVPL + VA-API)

```bash
stat -c '%g' /dev/dri/renderD128

docker compose --env-file deploy/oci/.env \
  -f deploy/oci/compose.homogeneous-ha.yaml \
  -f deploy/oci/compose.intel-gpu.override.yaml up -d --build
```

Builds `deploy/oci/Dockerfile.worker` with `ENABLE_INTEL_QSV=1`, sets `LIBVA_DRIVER_NAME=iHD`, and defaults `GOBY_WORKER_HW_BACKEND=qsv`.

### NVIDIA NVENC / NVDEC

Requires the NVIDIA Container Toolkit on the host:

```bash
docker compose --env-file deploy/oci/.env \
  -f deploy/oci/compose.homogeneous-ha.yaml \
  -f deploy/oci/compose.nvidia-gpu.override.yaml up -d --build
```

Reserves `GOBY_NVIDIA_GPU_COUNT` GPU(s) (`GOBY_WORKER_HW_BACKEND=nvenc`, `GOBY_NVIDIA_HW_DEVICE=0`).

## PostgreSQL 17 HA & PgBouncer Transaction Pooling

Goby separates interactive user traffic, background scan/enrichment jobs, and session-mode coordination across isolated `pgxpool` pools:

- `GOBY_PG_FG_CONNS` (default `24`): foreground API, catalog, auth, and playstate queries.
- `GOBY_PG_BG_CONNS` (default `12`): background `SKIP LOCKED` job workers, scanner ingest, and metadata enrichment.
- `GOBY_DATABASE_DIRECT_URL` (optional; defaults to `GOBY_DATABASE_URL`): dedicated session-mode PostgreSQL URL (always `SimpleProtocol=false`) used exclusively for schema migrations, `PGBus` `LISTEN`/`NOTIFY`, and session advisory locks (`pgSetupLock`, outbox cleanup).
- `GOBY_PG_SIMPLE_PROTOCOL` (default `false`): set to `true` when `GOBY_DATABASE_URL` routes through **PgBouncer in transaction pooling mode** so `pgx` disables server-side prepared statements across pooled transactions while `GOBY_DATABASE_DIRECT_URL` connects directly to PostgreSQL (or a session-mode pooler).

To connect `goby` replicas to an external PostgreSQL 17 HA cluster (e.g., Patroni + HAProxy + PgBouncer):

```env
GOBY_POSTGRES_HOST=pgbouncer.internal
GOBY_POSTGRES_PORT=6432
GOBY_POSTGRES_SSLMODE=verify-full
GOBY_DATABASE_DIRECT_URL=postgres://goby:<password>@pg-primary.internal:5432/goby?sslmode=verify-full
GOBY_PG_FG_CONNS=24
GOBY_PG_BG_CONNS=8
GOBY_PG_SIMPLE_PROTOCOL=true
```

## Pluggable Cross-Node StateStream Backends (`GOBY_BUS_BACKEND`)

Goby selects its cross-node event bus with a single environment switch (`GOBY_BUS_BACKEND`) without changing any core domain logic:

- **`pg_outbox` (default)**: Dual-channel PostgreSQL outbox v2 (`cluster_events` + tiny `<160B` `pg_notify` pointer envelopes for durable state; zero-table `pg_notify` for ephemeral signals). Zero extra infrastructure required.
- **`nats`**: Routes durable state topics (`goby.state.>`) through NATS 2.x JetStream (stream auto-provisioned idempotently, default `GOBY_STATE`) and ephemeral signals (`goby.signal.>`) through zero-persistence NATS Core:
  ```env
  GOBY_BUS_BACKEND=nats
  GOBY_NATS_URL=nats://nats.internal:4222
  GOBY_NATS_TOKEN=<shared-nats-token>
  GOBY_NATS_STREAM=GOBY_STATE
  ```

## Zero-Downtime HMAC Key Rotation & Prometheus Scraping

### Zero-Downtime Key Rotation (`GOBY_TICKET_KEYS` / `GOBY_WORKER_SHARED_KEYS`)

Both signed media capability tickets and worker HMAC control/data-plane traffic support versioned multi-epoch key rings (`<epoch>:<32B+secret>,<old_epoch>:<32B+secret>`). The highest epoch signs new tickets/requests while older epochs remain accepted during rolling upgrades:

1. Add the new epoch alongside the current key across all `goby` and `goby-worker` nodes:
   ```env
   GOBY_TICKET_KEYS=2:<new-32B-secret>,1:<old-32B-secret>
   GOBY_WORKER_SHARED_KEYS=2:<new-32B-worker-secret>,1:<old-32B-worker-secret>
   ```
2. Perform a rolling restart of all `goby` and `goby-worker` replicas.
3. Once existing ticket TTLs expire, remove epoch `1` and roll again.

### Prometheus Metrics Scraping (`GOBY_METRICS_TOKEN`)

Set a dedicated high-entropy `GOBY_METRICS_TOKEN` in `deploy/oci/.env` so Prometheus can scrape OpenMetrics (`GET /admin/v1/metrics`) without using an administrator user session:

```yaml
scrape_configs:
  - job_name: goby
    metrics_path: /admin/v1/metrics
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/secrets/goby_metrics_token
    static_configs:
      - targets: ['goby:8096']
```
