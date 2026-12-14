# Goby

Goby is a high-performance, protocol-neutral Linux media server built around three single-responsibility planes — a `CGO_ENABLED=0` Go control and zero-copy delivery plane, isolated memory-safe Rust media (`goby-gpu-helper`, `goby-cpu-helper`, `goby-font-helper`) and search (`goby-search` / Tantivy) processes, and zero-trigger PostgreSQL 17 + multi-backend read-only media storage (POSIX / S3 / WebDAV) & content-addressed object storage — featuring first-class Native (`/api/v1`, `/admin/v1`, `/media/v1` standard Chunked CMAF for native MSE / Safari `ManagedMediaSource` streaming backed by internal `mediaframe.v1` IPC) and Emby playback compatibility, a pure-Go CMAF/fMP4 media kernel, and standalone React frontends (`web/player` and `web/admin`).

## Architecture

- [Capability-Driven Playback and Media Asset Architecture (RFC v6.0, accepted for implementation)](docs/architecture/rfc-v6-capability-driven-playback.md)
- [Production Hardening & Modularization Specification (RFC v5.0)](docs/architecture/rfc-v5-production-hardening-and-modularization.md)
- [Direct `libplacebo` GPU Video Pipeline Specification (Step 1)](docs/architecture/rfc-direct-libplacebo-pipeline.md)
- [Hot-Plane / Cold-Origin Decoupling Specification](docs/architecture/rfc-cold-origin-decoupling.md)
- [First-Principles Consolidation Specification (RFC v4.0)](docs/architecture/rfc-v4-first-principles-consolidation.md)
- [Orthogonal Convergence Specification (RFC v3.0)](docs/architecture/rfc-v3-orthogonal-convergence.md)
- [Clean-Room Architecture Specification (RFC v2.0)](docs/architecture/clean-room-architecture-rfc.md)
- [Unified 32-Byte Media Framing Protocol (`mediaframe.v1`)](docs/architecture/rfc-mediaframe-v1.md)
- [Embedded Node-Local Rust Tantivy Search & Facet Offload](docs/architecture/rfc-tantivy-search.md)
- [Clean-Room PostgreSQL 17 & Scale Benchmarks](docs/benchmarks/clean-room-scale-benchmark.md)
- [Native API v1 & MediaPlane v1 OpenAPI](docs/api/v1-openapi.yaml)
- [Admin API v1 OpenAPI](docs/api/admin-v1-openapi.yaml)

## Deployment

All backend and frontend services ship as independent, hardened rootless OCI images:

- [OCI deployment guide](deploy/oci/README.md)
- [Homogeneous single-node / HA Compose stack](deploy/oci/compose.homogeneous-ha.yaml)

## Verification

```bash
./scripts/verify-arch.sh
go test -race ./...
```

## Licensing and Notices

Third-party dependency attributions are collected in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
