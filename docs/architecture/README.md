# Goby architecture

Goby is a single-instance self-hosted media server that serves a shared library to browsers and Emby-compatible clients. A user chooses a logical item. The server resolves which physical media can represent it, authorizes a presentation, and supplies either the original bytes or a compatible stream. The browser reports what it actually presented. A successful file read, cache fill or encode is not evidence of viewing.

This document set describes the current single-instance implementation. The [historical records](../history/README.md) explain earlier decisions; they are not additional requirements. Change the relevant chapter when behavior changes, not by appending an amendment. API field definitions belong in [Native and Media OpenAPI](../api/v1-openapi.json) and [Admin OpenAPI](../api/admin-v1-openapi.json). Operational commands belong in the [deployment guide](../../deploy/oci/README.md). Measurements and qualifications belong in [benchmark reports](../benchmarks/execution-boundaries.md).

## Reading paths

| Question | Chapter |
| --- | --- |
| What runs where, what owns which state, and how does the server recover? | [Runtime, ownership and consistency](clean-room-architecture-rfc.md) |
| How does a file become a searchable item? What is preserved on rename, deletion or restore? | [Library, storage and recovery](library-and-storage.md) |
| What is a play, where does the time come from, and who may cancel work? | [Playback, delivery and compute](playback.md) |
| What guided the single-instance convergence? | [Target architecture](target-architecture.md) |
| Which workload limits are measured and what remains open? | [v13 architecture review benchmarks](../benchmarks/v13-architecture-review-hardening-and-optimization.md), [v12 architecture review benchmarks](../benchmarks/v12-architecture-review-hardening-and-optimization.md), [v11 hardening & optimization benchmarks](../benchmarks/v11-architecture-hardening-and-optimization.md), [v9 A/B benchmarks](../benchmarks/v9-architecture-convergence.md), [post-simplification benchmarks](../benchmarks/single-instance-simplification.md), [capacity evidence](../benchmarks/execution-boundaries.md) and [engineering handoff](../handoff.md) |

## System model

```mermaid
flowchart LR
    Web["Web Player (/)"] --> Native["Native API"]
    Admin["Web Admin (/admin/)"] --> Ops["Admin API"]
    Third["Third-party clients"] --> Emby["Emby adapter"]
    Native --> Core["Catalog, identity, planning and playstate"]
    Ops --> Core
    Emby --> Core
    Core --> PG[("PostgreSQL 17 (state + JSONB media_assets + custom_blobs)")]
    Core -->|"direct CatalogDelta"| Index["In-process Go search (BM25 + CJK + prefix)"]
    Web -->|"stateless signed media requests"| Media["Media delivery"]
    Emby --> Media
    Media --> Origin[("Read-only media")]
    Media --> Blobs[("Curated blobs, imported artwork, and derivative cache")]
    Media --> Cache["Local segment cache (memfd Arena + /proc/self/fd sendfile)"]
    Media --> Scheduler["Compute scheduler (EDF + in-place OpSeek)"]
    Scheduler -->|"single-parse helperwire + SCM_RIGHTS + memfd Slab"| Worker["goby-video-worker / goby-cpu-worker"]
    Jobs["Ingest and maintenance"] --> PG
    Jobs --> Origin
    Jobs --> Blobs
    Jobs --> Worker
```

One `goby` server process owns all HTTP surfaces (including the unified multi-entry embedded Web Player and Web Admin SPA built with build-time `.gz` sidecars and served via `internal/webui` when built with `-tags embed_ui`), domain services, pure-Go BM25/CJK/prefix search (`internal/platform/search`), scheduling, and background jobs. PostgreSQL 17 is the sole durable transaction boundary and stores inlined JSONB stream/attachment/marker metadata on `media_assets` alongside curated `custom_blobs`. When `GOBY_ARTWORK_DIR` is configured, scraped and sidecar originals live in a separate persistent `LocalCAS`. Two locally managed, loopback-only Rust subprocess binaries isolate native media dependencies: `goby-video-worker` isolates GPU/FFmpeg/libplacebo/libass transcoding (unified 3-stage async pipeline with in-place `OpSeek`, recycled `AvFrame` rings, fixed-grid Tier-3 with explicit batch bounds for every backend, hybrid Vulkan/VA-API/QSV backend pairing, safe Rust `libplacebo` atlas/VA-API/QSV/CUDA/DoVi texture pools, HDR-calibrated 10-bit CPU subtitle blending + bilinear PGS scaling, and warm `ASS_Library` pooling for tracks without embedded `[Fonts]`), and `goby-cpu-worker` executes pure-Rust `#![forbid(unsafe_code)]` Tier-1 MKV/MP4 indexing & CMAF/GBRA remuxing with a single-flight LRU index cache (`mp4_demux.rs`/`mkv_demux.rs`/`demux_cache.rs`), AssetID-affinity dispatch, Arena-backed >512 KiB `BuildIndex` handoff, multi-slot concurrent `AudioSessionPool` transcoding, zero-decode HEVC/HDR10+ probing, parallel BIF generation, direct-codec image resizing, subtitle extraction, and `mmap` HarfBuzz font subsetting.

### Four decisions that shape the system

**Separate authority from projection.** PostgreSQL owns catalog relationships, grants, presentation order, progress, durable jobs, and irreplaceable curated custom assets (`custom_blobs`). Original media bytes belong to read-only storage. Local derived files (extracted subtitles, BIF, thumbnails, container index blobs), search projections, delivery metadata, and local segment caches are rebuildable accelerators. A cache cannot grant access, and deleting a cache is not a data migration.

**Separate the choice of media from its execution.** A version may span several files; a file may cover several episodes. Selecting a version is not selecting a codec. Select an equivalent source, map tracks by meaning, fix the logical window, then choose video, audio, subtitle and transport actions. Compute only the transformations the receiver needs and policy permits. The preferred plan, the worker profile actually used and the first presented frame are three different observations.

**Keep work proportional to current demand.** The frequent path is another byte range or fragment, not a full catalog load. Avoid decoding or moving unnecessary bytes first; then bound retained and in-flight memory separately. Reads may share immutable pages, viewers may share a producer, transcode output flows through shared Arena file descriptors and kernel `sendfile(2)` without copying video payloads into Go heap, and immediate playhead demand always preempts speculative prefetch. None of these imply shared file position, shared authorization or shared resume ownership.

**Recover through durable facts, not live connections.** Back up PostgreSQL and the imported artwork store together when artwork is stored outside PostgreSQL. Local derivative caches, segment spills, and the in-process search index can be discarded and rebuilt.

## Product and protocol boundaries

| Surface | Responsibilities | Not its responsibility |
| --- | --- | --- |
| [Web Player](../../web/player) | Capability discovery, navigation, tracks, direct playback, MSE/MMS, buffering, subtitles, presentation and progress | Admin operations, Emby translation, server policy decisions |
| [Web Admin](../../web/admin) | Users and grants, libraries, metadata curation, jobs, playback policy and diagnostics | Running database restores in a serving process |
| [Native API](../../internal/api/v1) | Browser-facing catalog, collections, sessions, plans and state changes | A second file reader or transcode scheduler |
| [Admin API](../../internal/api/admin) | Authorized control operations and operational views | Bypassing domain transactions or exposing arbitrary storage access |
| [Emby adapter](../../internal/compat/emby) | Map third-party identifiers, device profiles, DTOs, events and stream requests to shared `core/catalog` pushdown queries and `playback.SessionFacade` | Owning another catalog, permission model, planner or watch-history store |
| [Media plane](../../internal/mediaplane) | Validate grants and revisions, resolve the asset, serve bytes, package or request computation | Inferring completion from network activity or silently re-planning incompatible deliveries |

The first-party product is web-only. Native means Goby's own protocol, not an installed desktop or mobile application. The release OCI image embeds both React applications (`/` and `/admin/`, sharing `web/shared/primitives.css` and `modalFocusTrap.ts` while preserving `archlint` isolation) inside the single `goby` binary via `-tags embed_ui` and serves them through [internal/webui](../../internal/webui) with pooled gzip compression and immutable content-hashed assets (including hashed WASM audio modules). Shared declarative HTTP edge handling lives in [internal/api/httpedge](../../internal/api/httpedge) (`httpedge.Registry` enforcing `OpMeta.Auth` automatically via middleware with typed `HandleAuthed`/`HandleAudited` handlers, backed by pure-stdlib [internal/kernel/httputil](../../internal/kernel/httputil)), and `TestGeneratedAPIContractsInSync` keeps generated OpenAPI 3.1 JSON specs and TypeScript SDKs aligned with the live Go route registries. First-party clients do not call Emby endpoints. Compatibility work stays on the adapter side of the boundary.

## One item through the system

1. A directory-tree scan discovers a file under a library root without requiring global lexical walk ordering. The ingest transaction records the item, version, physical asset (with inlined JSONB stream/attachment/marker metadata) and applicable `playable_segments` (bulk-loaded via `UNNEST`), queues durable follow-up work and passes a typed `CatalogDelta` directly to `CatalogProjector`. Discovery can succeed while probe facts are still pending.
2. `CatalogProjector` synchronously invalidates cached item/asset details in the unified `catalog.Service`, queues incremental in-process Go search indexing (`SearchSyncer.EnqueueDelta`) from committed PostgreSQL rows, and pushes SSE refresh hints.
3. The player negotiates a playback session through the shared `playback.SessionFacade`. The selected plan fixes the source revision, timeline, allowed routes, immutable direct route claims and compatible tracks.
4. A direct reader validates the signed route claims and seeks in the original file with zero database lookups on hot Range requests (bypassing `BlockReadAheadCache` on local POSIX files in favor of the OS page cache, and sharing a lazy-initialized `ShardedSIEVE` `BlockReadAheadCache` on remote S3/WebDAV backends). A Tier-1 remux reader delegates on-demand container indexing, fMP4 remuxing, GBRA raw-audio packing, and embedded subtitle extraction to `goby-cpu-worker` (`RustRemuxEngine` + `goby-mediaframe`), writing segments directly into `segcache` `memfd` Arena FDs served via `sendfile(2)` (using direct `SCM_RIGHTS` FDs for local POSIX and a loopback nonce-protected Range proxy for remote backends). A transcode subscribes to a `compute.Scheduler`-managed `goby-video-worker` producer (checked out from `gpupool.Pool`) only on a cache miss, streaming `goby-mediaframe` output through shared Arena FDs via `sendfile(2)`; if a second viewer joins, one viewer's seek cannot invalidate the other's bytes.
5. First presentation updates durable resume state, 64×64 sharded in-memory active sessions, and the single authoritative 64-shard `playstateoverlay` live overlay. Progress is coalesced; stop commits synchronously. A lost connection leaves an expired in-memory active session, not a fabricated completion.
6. A replacement file increments `media_revision`, invalidating cached pages, container indexes and segments for that asset.

## What the architecture does not guarantee

Goby is intentionally a single-instance server. It does not implement multi-node leader election, cross-node cache coherency, or remote transcode worker fleets. A software helper test does not certify a GPU backend. Correct responses delivered too late do not establish usable capacity. Size the system against discovery and rescan, registered population and history, concurrent playback, and continuous seeking separately before mixing them.
