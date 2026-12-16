# Goby

Goby is a single-instance Linux media server for Web Player, Web Admin, and third-party Emby-compatible clients. One Go server (`CGO_ENABLED=0`) pairs with PostgreSQL 17 and three zero-network local Rust subprocess binaries (`goby-search` disk-backed `MmapDirectory` Tantivy, `goby-video-worker` GPU fault domain, and `goby-cpu-worker` multiplexed lane-aware CPU/remux/font worker), embedding both Web Player (`/`) and Web Admin (`/admin/`) directly inside the binary.

## Architecture

- [Target architecture](docs/architecture/target-architecture.md) — simplified single-instance architecture blueprint.
- [Architecture index](docs/architecture/README.md) — runtime boundaries, storage, and playback contracts.
- [Runtime, ownership and consistency](docs/architecture/clean-room-architecture-rfc.md) — process boundaries and transaction ownership.
- [Library, storage and recovery](docs/architecture/library-and-storage.md) — 4-layer logical catalog, physical evidence, local derivative caches, and PostgreSQL backup.
- [Playback, delivery and compute](docs/architecture/playback.md) — direct play, unified track-independent CMAF/MSE, 4-coordinate timeline, client 24-bit streaming WASM audio & Canvas 2D `ImageBitmap` subtitle compositing, and 2-tier EDF compute scheduling.
- [Native and Media API](docs/api/v1-openapi.json) and [Admin API](docs/api/admin-v1-openapi.json) — OpenAPI contracts.
- [Capacity measurements](docs/benchmarks/execution-boundaries.md) — tested loads and execution boundaries.
- [Decision archive](docs/history/README.md) — historical RFCs and verification records.

## Deployment

Goby ships as a minimal 2-container rootless OCI stack (`goby` + `postgres:17`):

- [OCI deployment guide](deploy/oci/README.md)
- [2-container Compose stack](deploy/oci/compose.yaml)
- [Environment template](deploy/oci/goby.env.example)

```bash
GOBY_MEDIA_DIR=/path/to/media docker compose -f deploy/oci/compose.yaml up -d --build
```

Open Web Player at `http://127.0.0.1:8096/` and Web Admin at `http://127.0.0.1:8096/admin/`.

## Delivery and rate limiting

- **Two first-party delivery paths:** Direct HTTP File (native `<video>` HTTP Range) and Unified Track-Independent CMAF/MSE (with thin HLS `.m3u8` formatting for Emby clients and legacy Safari).
- **Server-side rate limiting:** Per-user concurrent media download caps (`GOBY_MAX_DOWNLOADS_PER_USER`) and optional token-bucket bandwidth limits (`GOBY_MAX_BANDWIDTH_MBPS_PER_USER`) are enforced in Go HTTP middleware across both `/media/v1/*` and Emby streaming routes.
- **Backup and restore:** All authoritative state lives in PostgreSQL 17 (including custom artwork in `custom_blobs`). Back up with `pgBackRest` or `pg_dump`; local derivative caches and the disk-backed Tantivy search index (`GOBY_SEARCH_DIR`, defaulting to `<GOBY_BLOB_DIR>/search`) rebuild automatically if cleared on restore.

## Verification

```bash
./scripts/verify-arch.sh
go test -race ./...
```

## Licensing and Notices

Third-party dependency attributions are collected in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
