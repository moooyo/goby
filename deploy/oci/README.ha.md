# High-Availability Control Plane, Stateless Data Plane, and Remote Worker Guide

`deploy/oci/compose.ha-dataplane.yaml` is the Phase 4 reference topology for
separating Goby's single-leader control plane, horizontally scalable stateless
data plane, and remote compute worker pool.

## Topology Roles

| Service | Role (`GOBY_NODE_ROLE`) | State & Mounts | Responsibilities |
| --- | --- | --- | --- |
| `postgres` | PostgreSQL 17 | Persistent `goby-pgdata` volume | Catalog, sessions, advisory leader lock, and cross-node `LISTEN/NOTIFY` bus. |
| `goby-control` | `control` (1 replica) | Persistent state/cache volumes + read-only `/media` | Schema migrations, library scanning, scheduled maintenance, admin API, and remote worker registry (`/api/v1/workers/*`, `/admin/v1/workers`). |
| `goby-dataplane` | `dataplane` (`deploy.replicas: 2`) | Read-only rootfs, tmpfs scratch, read-only `/media` | Stateless catalog reads, `/api/v1/playback/session`, Direct Play, native fMP4 remux, and HLS delivery behind an L7 load balancer. |
| `goby-worker` | Standalone `cmd/goby-worker` | Read-only rootfs, tmpfs scratch, **no DB, no `/media`** | Hardware/software transcoding and media analysis leases fetched over HTTP via scoped `?goby_ticket` URLs. |

All Goby services run as non-root `10001:10001` with `read_only: true`,
`cap_drop: [ALL]`, and `no-new-privileges:true`.

## Required Shared Secrets

Create a private environment file (for example, `ha.env` with mode `0600`)
before launching the stack:

```sh
cat <<EOF > ha.env
GOBY_OCI_IMAGE=sha256:<verified-goby-image-id>
GOBY_MEDIA_DIR=/path/to/read-only-media
GOBY_PUBLIC_URL=https://media.example.com
GOBY_POSTGRES_PASSWORD=$(openssl rand -hex 24)
GOBY_MEDIA_TICKET_SECRET=$(openssl rand -hex 32)
GOBY_WORKER_SHARED_SECRET=$(openssl rand -hex 32)
EOF
chmod 600 ha.env
```

- **`GOBY_MEDIA_TICKET_SECRET`** (at least 32 bytes): Shared between
  `goby-control` and every `goby-dataplane` replica so `?goby_ticket` tokens
  minted on one node verify identically on any replica behind a load balancer.
- **`GOBY_WORKER_SHARED_SECRET`** (at least 32 bytes): Shared between Goby and
  all `goby-worker` nodes to enforce mutual HMAC-SHA256 authentication with a
  ±30s clock-skew window and single-use replay protection on mutating calls.
  Workers never receive database credentials, user bearer tokens, or `api_key`
  query parameters.
- **`GOBY_POSTGRES_PASSWORD`**: Shared between `postgres`, `goby-control`, and
  `goby-dataplane` over the internal-only `goby-internal` network.

## Launching and Scaling

Build the worker image and start the stack from the repository root:

```sh
docker compose --env-file ha.env -f deploy/oci/compose.ha-dataplane.yaml up -d --build
```

### Scaling Stateless Data Plane Replicas

Place an L7 reverse proxy or load balancer (such as nginx or HAProxy with
buffering disabled for streaming routes) on the `goby-edge` network targeting
`goby-dataplane:8096` for `/emby/*` and `/api/v1/*`, and route `/admin/*` to
`goby-control:8096`. Adjust `deploy.replicas` or run:

```sh
docker compose --env-file ha.env -f deploy/oci/compose.ha-dataplane.yaml up -d --scale goby-dataplane=4
```

### Scaling Remote Workers & Optional GPU Passthrough

Remote workers are stateless and can run on dedicated compute hosts reachable
over the private network. For each additional worker, provide a unique
`GOBY_WORKER_ID` and routable `GOBY_WORKER_ADVERTISE_URL` pointing to its
`:8098` listener.

To enable VA-API hardware transcoding on a Linux GPU host, uncomment the
`devices`, `group_add`, and `LIBVA_DRIVER_NAME` lines under `goby-worker` in
`deploy/oci/compose.ha-dataplane.yaml` and set `GOBY_RENDER_GID` to the numeric
group ID of `/dev/dri/renderD128`. The worker automatically probes available
hardware backends and encoders on startup and advertises them during
`POST /api/v1/workers/register`.

## Health Checks and Graceful Drain

- **Control & Data Plane**: `GET /healthz` on port `8096` returns HTTP `200`
  when the HTTP listener is ready.
- **Worker Liveness/Readiness**: `GET /healthz` on port `8098` returns HTTP
  `200` with active slot counts while healthy, and HTTP `503` with
  `"draining": true` once `SIGTERM` initiates graceful shutdown.
- **Worker Pool Inspection**: Administrators can inspect live worker
  capabilities, reserved/active slots, and heartbeat freshness via
  `GET /admin/v1/workers`, or evict a worker via
  `DELETE /admin/v1/workers/{workerId}`.
- **Zero-Disruption Worker Shutdown**: Sending `SIGTERM` marks the worker as
  draining, unregisters it from `goby-control`, waits up to
  `GOBY_WORKER_DRAIN_TIMEOUT` for in-flight leases to finish while keeping
  artifact downloads available, and then removes temporary lease files.
