# Goby OCI Deployment Guide

Goby runs as a single hardened rootless container (`goby`, UID/GID `10001:10001`, read-only rootfs) paired with `postgres:17-bookworm`.

## Included Artifacts

- **`deploy/oci/Dockerfile`**: Multi-arch (`linux/amd64`, `linux/arm64`) OCI image containing `goby` (`CGO_ENABLED=0`, `-tags embed_ui` with Web Player at `/` and Web Admin at `/admin/`), `goby-video-worker` (GPU/SW video CMAF), and `goby-cpu-worker` (CPU audio/media/font jobs). Catalog search runs in-process. Targets: `runtime-slim` (default, includes Vulkan loader for NVIDIA) and `runtime-gpu` (adds Mesa VA-API/Vulkan + optional `--build-arg ENABLE_INTEL_QSV=1`).
- **`deploy/oci/compose.yaml`**: Default 2-container stack (`goby` + `postgres:17`).
- **`deploy/oci/compose.{amd,intel,nvidia}-gpu.override.yaml`**: Optional local hardware transcoding overlays for AMD VA-API/Vulkan, Intel QSV/VA-API, and NVIDIA NVENC.
- **`deploy/oci/goby.env.example`**: Environment configuration template.
- **`deploy/oci/seccomp.amd.json`**: Hardened Mesa DRM/Vulkan seccomp profile (allows `kcmp(KCMP_FILE)` for rootless AMD and Intel GPU transcoding).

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

- **AMD (RADV) / Intel (ANV)**: use the `runtime-gpu` image target (e.g. `compose.amd-gpu.override.yaml` or `compose.intel-gpu.override.yaml`) with `GOBY_HW_BACKEND=vulkan`. `GOBY_DRM_DEVICE` controls the host DRM render node passed into the container (default `/dev/dri/renderD128`), while `GOBY_HW_DEVICE` accepts either that DRM render node path or a Vulkan device index (`0`).
- **NVIDIA**: use the default `runtime-slim` image target with `compose.nvidia-gpu.override.yaml` (NVIDIA container runtime with `NVIDIA_DRIVER_CAPABILITIES=compute,video,utility,graphics`), `GOBY_HW_BACKEND=vulkan`, and `GOBY_HW_DEVICE=0`.
- Startup hardware probing automatically verifies physical Vulkan Video decode/encode queues and shared-`VkDevice` `libplacebo` rendering, falling back cleanly to `software` if the driver lacks Vulkan Video queues or exposes only a software CPU ICD.

## Backup and Restore

| Compose volume | Contents | Recovery |
| --- | --- | --- |
| `goby-pgdata` | PostgreSQL 17 catalog, accounts, playback state, uploaded artwork and curated subtitles | Restore a PostgreSQL backup. |
| `goby-artwork` | Scraped and sidecar originals at `/var/lib/goby/artwork` | Restore the snapshot that matches the PostgreSQL backup. The catalog references those exact bytes. |
| `goby-state` | Automatic ticket signing key at `/var/lib/goby/state/.goby-secrets.json` | Restore the private key file, or reuse the same externally supplied `GOBY_TICKET_SECRET`. |
| `goby-cache` | Rebuildable data at `/var/cache/goby` | Leave empty; do not back it up. |

With `GOBY_ARTWORK_DIR` unset outside Compose (or explicitly empty in Compose), imported images live in PostgreSQL. Outside Compose, setting `GOBY_AUTO_SECRETS=true` without an explicit ticket secret requires `GOBY_SECRETS_FILE` on persistent storage. Do not place that file or imported artwork inside a cache directory.

Stop Goby while capturing PostgreSQL, artwork, and signing state. Keep backups private. The following example uses the default Compose names and paths; retain the project's usual `--env-file` and project selection when using a configured deployment. Skip the signing state archive when using an explicit secret and preserve that secret separately. Back up the source media separately, if needed.

```bash
compose() { docker compose -f deploy/oci/compose.yaml "$@"; }
umask 077
compose stop goby
compose exec -T postgres pg_dump -U goby -Fc --no-owner goby > goby-backup.dump
compose run --rm --no-deps -T --entrypoint tar goby \
  -C /var/lib/goby/artwork -cf - . > goby-artwork.tar
compose run --rm --no-deps -T --entrypoint tar goby \
  -C /var/lib/goby/state -cf - .goby-secrets.json > goby-state.tar
compose up -d goby
```

Restore into a fresh stack with Goby stopped, replacing the project selection in the function above. Start only PostgreSQL, restore all three artifacts, then start Goby. Do not use `down --volumes` on a deployment to reset its cache: it would also delete the durable volumes.

```bash
compose up -d --wait postgres
compose exec -T postgres pg_restore -U goby -d goby --exit-on-error --no-owner \
  < goby-backup.dump
compose run --rm --no-deps -T --entrypoint tar goby \
  -C /var/lib/goby/artwork -xf - < goby-artwork.tar
compose run --rm --no-deps -T --entrypoint tar goby \
  -C /var/lib/goby/state -xf - < goby-state.tar
compose up -d goby
```

### Moving an existing automatic secret out of the cache

If the current deployment uses the old default file, stop Goby and move the signing state **before** starting the new image or clearing the old cache. Use the same Compose project and cache volume, remove any old `GOBY_SECRETS_FILE` override, and use the updated Compose file. Build the new image as shown (or use the equivalent prebuilt image):

```bash
compose stop goby
compose build goby
compose run --rm --no-deps -T --entrypoint sh goby -eu -c '
  old=/var/cache/goby/blobs/.goby-secrets.json
  new=/var/lib/goby/state/.goby-secrets.json
  test -s "$old"
  test ! -e "$new"
  umask 077
  cp -- "$old" "$new"
  cmp -- "$old" "$new"
'
compose up -d goby
```

This copies without overwriting an existing key. Back up the new state and verify a previously signed, unexpired image URL before discarding the old cache. Deployments already supplying `GOBY_TICKET_SECRET` or using a file outside the cache do not need to copy it.

### Disposable recovery rehearsal

Run `bash scripts/run-recovery-rehearsal.sh` from the repository root on Linux with local Docker Compose, FFmpeg, jq and curl. The drill requires a locally available `postgres:17-bookworm` image by default; set `GOBY_RECOVERY_POSTGRES_IMAGE` to use another local PostgreSQL 17 image. Pass `--image <tag>` to reuse a current locally built Goby runtime image. The drill uses synthetic local media, two isolated Compose projects and random loopback ports. It replaces the source cache volume, then restores PostgreSQL, original artwork and the signing key into a fresh project without a cache backup. Success means a saved session, favorite and catalog item survive, and an existing signed URL returns the original artwork bytes even after removal of the sidecar. The drill removes its temporary projects, volumes, files and its own image tag on exit.
