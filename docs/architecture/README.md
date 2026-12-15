# Goby architecture

Goby is a single-instance self-hosted media server that serves a shared library to browsers and Emby-compatible clients. A user chooses a logical item. The server resolves which physical media can represent it, authorizes a presentation, and supplies either the original bytes or a compatible stream. The browser reports what it actually presented. A successful file read, cache fill or encode is not evidence of viewing.

This document set describes the current single-instance implementation. The [historical records](../history/README.md) explain earlier decisions; they are not additional requirements. Change the relevant chapter when behavior changes, not by appending an amendment. API field definitions belong in [Native and Media OpenAPI](../api/v1-openapi.yaml) and [Admin OpenAPI](../api/admin-v1-openapi.yaml). Operational commands belong in the [deployment guide](../../deploy/oci/README.md). Measurements and qualifications belong in [benchmark reports](../benchmarks/execution-boundaries.md).

## Reading paths

| Question | Chapter |
| --- | --- |
| What runs where, what owns which state, and how does the server recover? | [Runtime, ownership and consistency](clean-room-architecture-rfc.md) |
| How does a file become a searchable item? What is preserved on rename, deletion or restore? | [Library, storage and recovery](library-and-storage.md) |
| What is a play, where does the time come from, and who may cancel work? | [Playback, delivery and compute](playback.md) |
| What guided the single-instance convergence? | [Target architecture](target-architecture.md) |
| Which workload limits are measured and what remains open? | [Capacity evidence](../benchmarks/execution-boundaries.md) and [engineering handoff](../handoff.md) |

## System model

```mermaid
flowchart LR
    Web["Web Player (/)"] --> Native["Native API"]
    Admin["Web Admin (/admin/)"] --> Ops["Admin API"]
    Third["Third-party clients"] --> Emby["Emby adapter"]
    Native --> Core["Catalog, identity, planning and playstate"]
    Ops --> Core
    Emby --> Core
    Core --> PG[("PostgreSQL 17")]
    Core --> Index["goby-search (Tantivy)"]
    Core -->|"in-process bus"| Index
    Web -->|"authorized media requests"| Media["Media delivery"]
    Emby --> Media
    Media --> Origin[("Read-only media")]
    Media --> Blobs[("Blob store")]
    Media --> Cache["Local segment cache"]
    Media --> Scheduler["Compute scheduler"]
    Scheduler --> Worker["goby-media-worker (--profile gpu|cpu|font)"]
    Jobs["Ingest and maintenance"] --> PG
    Jobs --> Origin
    Jobs --> Blobs
    Jobs --> Worker
```

One `goby` server process owns all HTTP surfaces (including optional embedded Web Player and Web Admin SPAs built with `-tags embed_ui`), domain services, scheduling, and background jobs. PostgreSQL 17 is the sole durable transaction boundary. Two locally managed Rust subprocesses isolate native dependencies: `goby-search` owns the local Tantivy full-text index, and `goby-media-worker` (`--profile gpu|cpu|font`) isolates FFmpeg/libplacebo/libass/HarfBuzz media execution without opening network sockets.

### Four decisions that shape the system

**Separate authority from projection.** PostgreSQL owns catalog relationships, grants, presentation order, progress and durable jobs. Original media bytes belong to read-only storage. Referenced blobs may be irreplaceable even when their keys are in the database. Search, delivery metadata, on-demand container indexes and local segment caches are accelerators. A cache cannot grant access, and deleting a cache is not a data migration.

**Separate the choice of media from its execution.** A version may span several files; a file may cover several episodes. Selecting a version is not selecting a codec. Select an equivalent source, map tracks by meaning, fix the logical window, then choose video, audio, subtitle and transport actions. Compute only the transformations the receiver needs and policy permits. The preferred plan, the worker profile actually used and the first presented frame are three different observations.

**Keep work proportional to current demand.** The frequent path is another byte range or fragment, not a full catalog load. Avoid decoding or moving unnecessary bytes first; then bound retained and in-flight memory separately. Reads may share immutable pages, viewers may share a producer, and immediate playhead demand always preempts speculative prefetch. None of these imply shared file position, shared authorization or shared resume ownership.

**Recover through durable facts, not live connections.** PostgreSQL commits catalog state, playback history and durable jobs. Standard PostgreSQL (`pg_dump`/`pg_restore`) plus blob-directory snapshots provide disaster recovery. Derived caches and local Tantivy indexes rebuild cleanly from committed rows.

## Product and protocol boundaries

| Surface | Responsibilities | Not its responsibility |
| --- | --- | --- |
| [Web Player](../../web/player) | Capability discovery, navigation, tracks, direct playback, MSE/MMS, buffering, subtitles, presentation and progress | Admin operations, Emby translation, server policy decisions |
| [Web Admin](../../web/admin) | Users and grants, libraries, metadata curation, jobs, playback policy and diagnostics | Running database restores in a serving process |
| [Native API](../../internal/api/v1) | Browser-facing catalog, collections, sessions, plans and state changes | A second file reader or transcode scheduler |
| [Admin API](../../internal/api/admin) | Authorized control operations and operational views | Bypassing domain transactions or exposing arbitrary storage access |
| [Emby adapter](../../internal/compat/emby) | Map third-party identifiers, device profiles, DTOs, events and stream requests to shared services | Owning another catalog, permission model, planner or watch-history store |
| [Media plane](../../internal/mediaplane) | Validate grants and revisions, resolve the asset, serve bytes, package or request computation | Inferring completion from network activity or silently re-planning incompatible deliveries |

The first-party product is web-only. Native means Goby's own protocol, not an installed desktop or mobile application. The release OCI image embeds both React applications (`/` and `/admin/`) inside the single `goby` binary via `-tags embed_ui`. First-party clients do not call Emby endpoints. Compatibility work stays on the adapter side of the boundary.

## One item through the system

1. A scan discovers a file under a library root. The ingest transaction records the item, version, physical asset and applicable presentation segments, queues durable follow-up work and publishes an in-process catalog invalidation event. Discovery can succeed while probe facts are still pending.
2. In-process listeners invalidate cached item details immediately and trigger incremental Tantivy indexing from committed PostgreSQL rows.
3. The player negotiates a playback session. The selected plan fixes the source revision, timeline, allowed routes and compatible tracks.
4. A direct reader seeks in the original file. A remux reader builds or reuses a pure-Go MP4/MKV container index and copies selected samples into fMP4. A transcode subscribes to a local `goby-media-worker` producer only on a cache miss; if a second viewer joins, one viewer's seek cannot invalidate the other's bytes.
5. First presentation updates durable resume state. Progress is coalesced; stop commits synchronously. A lost connection leaves an expired in-memory active session, not a fabricated completion.
6. A replacement file increments `media_revision`, invalidating cached pages, container indexes and segments for that asset.

## What the architecture does not guarantee

Goby is intentionally a single-instance server. It does not implement multi-node leader election, cross-node cache coherency, or remote transcode worker fleets. A software helper test does not certify a GPU backend. Correct responses delivered too late do not establish usable capacity. Size the system against discovery and rescan, registered population and history, concurrent playback, and continuous seeking separately before mixing them.
