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
- [Execution boundaries, role isolation and capacity measurements](docs/benchmarks/execution-boundaries.md)
- [Native API v1 & MediaPlane v1 OpenAPI](docs/api/v1-openapi.yaml)
- [Admin API v1 OpenAPI](docs/api/admin-v1-openapi.yaml)

## Deployment

All backend and frontend services ship as independent, hardened rootless OCI images:

- [OCI deployment guide](deploy/oci/README.md)
- [Homogeneous single-node / HA Compose stack](deploy/oci/compose.homogeneous-ha.yaml)

## Video buffering

In **Admin → Playback → Parallel video buffering**, set **Maximum downloads** to 2, 3 or 4 (default) per playback. Turning off parallel buffering enforces one download without forgetting the configured maximum. Both settings are persisted, audited and propagated to replicas. Active requests can finish; subsequent admissions use the new limit, including requests with an existing ticket. The concurrency counter is local to the serving node. In HA, keep the [asset-affinity route](deploy/oci/Caddyfile.example) so requests for one file reach the same node. A round-robin balancer does not provide a shared counter.

In **Player → Settings → Parallel video buffering**, choose from one (default) up to the server limit. The player uses the lower of the saved preference and the server limit. Lowering the limit takes effect for new requests; raising it restores the saved preference on the next playback. Parallelism helps when individual requests are throttled, not when the link itself is saturated. Seeking may discard extra data.

- Native direct play uses validated 2 MiB byte ranges on the same origin over HTTPS or localhost, with a Service Worker at `/goby-range-sw.js`. If the bridge is unavailable, playback can use ordinary native delivery or compatible remux without forcing a transcode.
- Independent remux video segments can download ahead. Live video encoding stays sequential in the player. Audio, initialization, subtitles and internal worker input reads do not consume the viewer's video slots.
- The controls show continuous playable seconds at the playhead and a rolling media payload rate, not the encoded bitrate. Browser-managed playback without observable bytes shows no rate. A measured stream that stops downloading drops to zero.

## Versions and recovery

An ordered multi-file version plays as one timeline in Web Player. Selecting a version keeps that timeline; selecting a physical asset pins just that file. In Admin metadata, assign the same edition group only to equivalent cuts of one item. Grouping does not override duration, track, window or playback-policy checks. A stale edit is rejected; the latest change can be undone once.

**Admin → Backup & Offline Restore** shows live readiness and generates commands, not an online restore. Run `goby verify-backup --in <archive>` before stopping writers. See the [offline runbook](deploy/oci/README.md#coordinated-backup--restore-runbook-goby-backup--goby-restore) for required CAS objects, rebuilds and rollback.

The pre-GA baseline requires `playback_buffering_policy.max_parallel_downloads` and the edition fields in `media_versions`. It does not upgrade old populated databases. Review the [schema deployment notes](docs/architecture/rfc-v6-verification.md#offline-transition-and-rollback) before deploying.

## Verification

```bash
./scripts/verify-arch.sh
go test -race ./...
```

## Licensing and Notices

Third-party dependency attributions are collected in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
