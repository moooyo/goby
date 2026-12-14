# Goby

Goby is a Linux media server for Web Player, Web Admin and third-party Emby-compatible clients. One server can manage a library, plan playback and deliver media. Larger deployments can place search, delivery, ingestion, maintenance and media compute on separate nodes. First-party clients use Goby's own APIs.

## Architecture

Start with the [current architecture](docs/architecture/README.md). It describes the running system, not a sequence of proposals.

- [Runtime, ownership and consistency](docs/architecture/clean-room-architecture-rfc.md) — roles, process boundaries, transaction ownership and recovery after missed events.
- [Library, storage and recovery](docs/architecture/library-and-storage.md) — items, editions, source reconciliation, projections, backup and garbage collection.
- [Playback, delivery and compute](docs/architecture/playback.md) — source selection, time coordinates, buffering, shared execution and progress.
- [Target architecture](docs/architecture/target-architecture.md) — simplified single-instance target blueprint (consolidation roadmap).
- [Native and Media API](docs/api/v1-openapi.yaml) and [Admin API](docs/api/admin-v1-openapi.yaml) — public contracts.
- [Capacity measurements](docs/benchmarks/execution-boundaries.md) — tested loads, regressions and qualification limits.
- [Decision archive](docs/history/README.md) — prior RFCs and verification records, for historical context only.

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

The pre-GA schema is a fresh-install baseline, not an in-place upgrade. Keep matching binaries, database and CAS together. Review the [schema and recovery boundary](docs/architecture/library-and-storage.md#schema-and-operational-boundary) before deploying to a populated installation.

## Verification

```bash
./scripts/verify-arch.sh
go test -race ./...
```

## Licensing and Notices

Third-party dependency attributions are collected in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
