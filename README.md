# Goby

Goby is a single-instance Linux media server for Web Player, Web Admin, and third-party Emby-compatible clients. One Go server (`CGO_ENABLED=0`, with pure-Go in-process BM25/CJK/prefix search) pairs with PostgreSQL 17 and two locally managed, loopback-only Rust subprocess binaries (`goby-video-worker` GPU fault domain and `goby-cpu-worker` multiplexed lane-aware CPU/remux/audio/font worker), embedding both Web Player (`/`) and Web Admin (`/admin/`) as a unified precompressed SPA directly inside the binary.

## Architecture

- [Target architecture](docs/architecture/target-architecture.md) — simplified single-instance architecture blueprint.
- [Architecture index](docs/architecture/README.md) — runtime boundaries, storage, and playback contracts.
- [Runtime, ownership and consistency](docs/architecture/clean-room-architecture-rfc.md) — process boundaries and transaction ownership.
- [Library, storage and recovery](docs/architecture/library-and-storage.md) — 4-layer logical catalog, physical evidence, local derivative caches, and PostgreSQL backup.
- [Playback, delivery and compute](docs/architecture/playback.md) — direct play, track-independent CMAF/MSE, fixed-grid video transcode, WASM audio, and in-place seek.
- [Native and Media API](docs/api/v1-openapi.json) and [Admin API](docs/api/admin-v1-openapi.json) — OpenAPI contracts.
- [v13 benchmarks](docs/benchmarks/v13-architecture-review-hardening-and-optimization.md), [v12 benchmarks](docs/benchmarks/v12-architecture-review-hardening-and-optimization.md), [v11 benchmarks](docs/benchmarks/v11-architecture-hardening-and-optimization.md), [v9 A/B benchmarks](docs/benchmarks/v9-architecture-convergence.md), [post-simplification benchmarks](docs/benchmarks/single-instance-simplification.md), [capacity measurements](docs/benchmarks/execution-boundaries.md), and [engineering handoff](docs/handoff.md) — tested loads, execution boundaries, and v9 → v13 measurements.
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
- **Backup and restore:** Back up PostgreSQL 17 (including uploaded artwork and curated subtitles), imported artwork originals, and the signing key. The separate `goby-cache` volume is rebuildable. See the [backup procedure](deploy/oci/README.md#backup-and-restore).

## Verification

```bash
./scripts/verify-arch.sh
go test -race ./...
```

## Licensing and Notices

Third-party dependency attributions are collected in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
