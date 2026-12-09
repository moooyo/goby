# Goby OCI Deployment Guide

Goby deploys as four independently packaged, hardened rootless OCI images built directly from this repository:

- **`deploy/oci/Dockerfile`**: Homogeneous stateless `goby` server (`cmd/goby`, `CGO_ENABLED=0`, non-root `10001:10001`). Serves `/api/v1`, `/admin/v1`, `/media/v1`, optional `compat/emby` (`:8096`), and optional `compat/plex` (`:32400`).
- **`deploy/oci/Dockerfile.worker`**: Stateless Demux-at-Edge compute worker (`cmd/goby-worker`, zero DB credentials, zero media mounts).
- **`web/player/Dockerfile`**: Standalone consumer player SPA (`nginxinc/nginx-unprivileged`, non-root `101:101`, `/api/v1` + `/media/v1` only).
- **`web/admin/Dockerfile`**: Standalone administrator SPA (`nginxinc/nginx-unprivileged`, non-root `101:101`, `/admin/v1` + `/api/v1/auth` only).

## Quick Start

```bash
cp deploy/oci/goby.env.example deploy/oci/.env
chmod 600 deploy/oci/.env
# Edit deploy/oci/.env with your read-only GOBY_MEDIA_DIR and 32+ byte secrets
docker compose --env-file deploy/oci/.env -f deploy/oci/compose.homogeneous-ha.yaml up -d --build
```

- Set `GOBY_REPLICAS=1` for single-node deployments, or `GOBY_REPLICAS=2+` behind an L7 load balancer for homogeneous multi-node HA.
- For AMD VA-API hardware transcoding on Linux hosts, pass `/dev/dri/renderD128` with `deploy/oci/seccomp.amd.json` (zero extra capabilities).
