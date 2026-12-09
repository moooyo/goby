# Goby OCI Deployment Guide

Goby deploys as four independently packaged, hardened rootless OCI images built directly from this repository:

- **`deploy/oci/Dockerfile`**: Homogeneous stateless `goby` server (`cmd/goby`, `CGO_ENABLED=0`, `debian:trixie-slim`, non-root `10001:10001`). Bundles FFmpeg 7.x + Mesa VA-API/Vulkan runtime and CA roots for built-in online metadata scraping (TMDB). Serves `/api/v1`, `/admin/v1`, `/media/v1`, optional `compat/emby` (`:8096`), and optional `compat/plex` (`:32400`).
- **`deploy/oci/Dockerfile.worker`**: Stateless Demux-at-Edge compute worker (`cmd/goby-worker`, `debian:trixie-slim`, zero DB credentials, zero media mounts). Bundles FFmpeg 7.x + Mesa `radeonsi` VA-API and RADV Vulkan (`libplacebo`) for zero-copy SDR transcode and 4K HDR10/HLG hardware tone-mapping. Pass `--build-arg ENABLE_INTEL_QSV=1` to include Intel `intel-media-va-driver`.
- **`web/player/Dockerfile`**: Standalone consumer player SPA (`nginxinc/nginx-unprivileged`, non-root `101:101`, `/api/v1` + `/media/v1` only).
- **`web/admin/Dockerfile`**: Standalone administrator SPA (`nginxinc/nginx-unprivileged`, non-root `101:101`, `/admin/v1` + `/api/v1/auth` only).

## Quick Start (CPU / Software)

```bash
cp deploy/oci/goby.env.example deploy/oci/.env
chmod 600 deploy/oci/.env
# Edit deploy/oci/.env with your read-only GOBY_MEDIA_DIR and 32+ byte secrets
docker compose --env-file deploy/oci/.env -f deploy/oci/compose.homogeneous-ha.yaml up -d --build
```

## Quick Start with AMD Radeon GPU Hardware Transcode

```bash
# Check host render group GID and set GOBY_RENDER_GID in deploy/oci/.env
stat -c '%g' /dev/dri/renderD128

docker compose --env-file deploy/oci/.env \
  -f deploy/oci/compose.homogeneous-ha.yaml \
  -f deploy/oci/compose.amd-gpu.override.yaml up -d --build
```

- Set `GOBY_REPLICAS=1` for single-node deployments, or `GOBY_REPLICAS=2+` behind an L7 load balancer for homogeneous multi-node HA.
- Set `GOBY_TRANSCODE_GRID_MS=2000` (default) for low-TTFS 2.0s deterministic CMAF transcode windows (`1000`–`10000` ms supported).
- Set `GOBY_S3_ENDPOINT` / `GOBY_S3_BUCKET` / credentials to enable shared S3/MinIO BlobStore CAS + L2 SegmentStore across replicas, and `GOBY_PEER_URLS` for LAN Peer-Fetch. Local L1 spillover is mounted via the `goby-segcache` volume at `/var/cache/goby/segcache`.
- Set `GOBY_TMDB_API_KEY` (v3 key or v4 Bearer token) in `.env` to enable automatic online TMDB metadata & artwork scraping for media without local NFO/sidecar files.
- The AMD GPU overlay passes `/dev/dri/renderD128` with `deploy/oci/seccomp.amd.json` (zero extra Linux capabilities, read-only rootfs), enables the resident C11 `goby-gpu-helper` warm pool (`GOBY_WORKER_WARM_POOL=true`), and persists compiled Mesa/Vulkan (`libplacebo`) shaders in the `goby-gpu-cache` volume (`/var/cache/goby-gpu`).
