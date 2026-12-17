# Goby OCI Deployment Guide

Goby runs as a single hardened rootless container (`goby`, UID/GID `10001:10001`, read-only rootfs) paired with `postgres:17-bookworm`.

## Included Artifacts

- **`deploy/oci/Dockerfile`**: Multi-arch (`linux/amd64`, `linux/arm64`) OCI image containing `goby` (`CGO_ENABLED=0`, `-tags embed_ui` with Web Player at `/` and Web Admin at `/admin/`), `goby-video-worker` (GPU/SW video CMAF), and `goby-cpu-worker` (CPU audio/media/font jobs). Catalog search runs in-process. Targets: `runtime-slim` (default, includes Vulkan loader for NVIDIA) and `runtime-gpu` (adds Mesa VA-API/Vulkan + optional `--build-arg ENABLE_INTEL_QSV=1`).
- **`deploy/oci/compose.yaml`**: Default 2-container stack (`goby` + `postgres:17`).
- **`deploy/oci/compose.{amd,intel,nvidia}-gpu.override.yaml`**: Optional local hardware transcoding overlays for AMD VA-API/Vulkan, Intel QSV/VA-API, and NVIDIA NVENC.
- **`deploy/oci/goby.env.example`**: Environment configuration template.
- **`deploy/oci/seccomp.amd.json`**: Hardened seccomp profile for rootless AMD GPU transcoding.

## Quick Start

```bash
GOBY_MEDIA_DIR=/path/to/read-only-media \
  docker compose -f deploy/oci/compose.yaml up -d --build
```

- Web Player: `http://127.0.0.1:8096/`
- Web Admin: `http://127.0.0.1:8096/admin/`
- Health check: `GET http://127.0.0.1:8096/healthz`

## Hardware Transcoding Overlays

```bash
# AMD Radeon (VA-API + Vulkan libplacebo)
GOBY_MEDIA_DIR=/path/to/media docker compose \
  -f deploy/oci/compose.yaml \
  -f deploy/oci/compose.amd-gpu.override.yaml up -d --build

# Intel Quick Sync / Arc (QSV + VA-API)
GOBY_MEDIA_DIR=/path/to/media docker compose \
  -f deploy/oci/compose.yaml \
  -f deploy/oci/compose.intel-gpu.override.yaml up -d --build

# NVIDIA (NVENC + Vulkan libplacebo)
GOBY_MEDIA_DIR=/path/to/media docker compose \
  -f deploy/oci/compose.yaml \
  -f deploy/oci/compose.nvidia-gpu.override.yaml up -d --build
```

### Direct `libplacebo` -> Vulkan Video (`GOBY_HW_BACKEND=vulkan`)

For zero-copy timeline-semaphore encoding directly from `libplacebo` into FFmpeg Vulkan Video (`h264_vulkan` / `hevc_vulkan` / `av1_vulkan`), set `GOBY_HW_BACKEND=vulkan`:

- **AMD (RADV) / Intel (ANV)**: use the `runtime-gpu` image target (e.g. `compose.amd-gpu.override.yaml` or `compose.intel-gpu.override.yaml`) with `GOBY_HW_BACKEND=vulkan`. `GOBY_HW_DEVICE` accepts either a DRM render node path (`/dev/dri/renderD128`, automatically derived via `AV_HWDEVICE_TYPE_DRM`) or a Vulkan device index (`0`).
- **NVIDIA**: use the default `runtime-slim` image target with `compose.nvidia-gpu.override.yaml` (NVIDIA container runtime with `NVIDIA_DRIVER_CAPABILITIES=compute,video,utility,graphics`), `GOBY_HW_BACKEND=vulkan`, and `GOBY_HW_DEVICE=0`.
- Startup hardware probing automatically verifies physical Vulkan Video decode/encode queues and shared-`VkDevice` `libplacebo` rendering, falling back cleanly to `software` if the driver lacks Vulkan Video queues or exposes only a software CPU ICD.

## Backup and Restore

PostgreSQL 17 (`goby-pgdata`) holds catalog records, playback state, uploaded artwork, and curated subtitles. In Compose, scraped and sidecar image originals live in the `goby-artwork` volume at `/var/lib/goby/artwork`. Back up that volume alongside the database: the catalog references those exact bytes. With `GOBY_ARTWORK_DIR` unset outside Compose (or explicitly empty in Compose), imported images also go to PostgreSQL. Do not put an artwork directory inside the disposable cache.

Stop Goby while capturing or restoring the database and artwork together. Preserve `GOBY_TICKET_SECRET` or the auto-generated `/var/cache/goby/blobs/.goby-secrets.json` separately. The rest of `goby-cache` is rebuildable.

```bash
# Backup: stop Goby and snapshot goby-artwork before restarting it.
docker compose -f deploy/oci/compose.yaml stop goby
docker compose -f deploy/oci/compose.yaml exec -T postgres \
  pg_dump -U goby -Fc goby > goby-backup.dump

# Restore: with Goby stopped, also restore the matching artwork snapshot.
docker compose -f deploy/oci/compose.yaml exec -T postgres \
  pg_restore -U goby -d goby --clean --if-exists < goby-backup.dump
docker compose -f deploy/oci/compose.yaml up -d goby
```
