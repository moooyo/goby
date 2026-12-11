# Goby Clean-Room Architecture Specification (RFC v2.0)

- **Title**: Three Single-Responsibility Planes + Two Sources of Truth
- **Status**: Implemented Architecture — Baseline, P0 Hardening & Convergence Waves 1–5 Delivered on `main`
- **Date**: 2026-12-11
- **Foundational Premise**: **Pure clean-room architecture with zero legacy code or legacy data compatibility.** No backward-compatibility shims, no legacy schema migrations, and no structural compromises. RFC v2.0 consolidates the proven v1.x clean-room foundation by systematically eliminating every dual-track and triple-track duplication across data, compute, transport, and infrastructure.

---

## 1. Core Principle: Eliminating Multi-Track Duplication

RFC v1.x delivered a working clean-room server, but accumulated parallel implementations for the same responsibilities. RFC v2.0 converges Goby onto **Three Single-Responsibility Planes + Two Sources of Truth**:

| Concern | Legacy v1.x Multi-Track Duplication | RFC v2.0 Single-Responsibility Target | Status |
| --- | --- | --- | --- |
| **Catalog Read & Search** | 6,700+ LOC Go heap CQRS (`index.go`, `bitset.go`, `compact_tables.go`) + PG SQL fallback queries | **PostgreSQL 17 Single Source of Truth** (`user_container_rollup`, GIN `&&` tags, conditional ParadeDB `pg_search` BM25) + thin `DetailCache` & write-through playstate overlay | Delivered on `main` (Wave 3) |
| **Media Compute** | Pure-Go prober + Rust GPU helper + CLI `ffmpeg`/`ffprobe` forks | **Unified Rust Resident `goby-media-engine`** (`cmd/goby-gpu-helper`, Dual-Lane Interactive + Background; zero-fork `probe`/`extract_subs`/`build_bif`; all-vendor GPU pools, deinterlace, SIMD `resize_image`) | Delivered on `main` (Waves 2 & 4) |
| **Media IPC** | Dual Unix Domain Sockets (`--ctrl-sock` / `--data-sock`) + temp socket dirs + user-space `InputQueue` (`queue.rs`) | **Anonymous `socketpair` on fd 3** (`cmd.ExtraFiles`) + `[4B len][serde tagged JSON]` + per-job `SCM_RIGHTS` FD passing (`os.Root` `pread` / `os.Pipe`) | Delivered on `main` (Wave 2) |
| **State Synchronization** | `pg_outbox` + hand-rolled `WALBus` (`pg_wal`) + hand-rolled NATS client | **Single-node in-process dispatch**; HA multi-node **official `nats.go`** (JetStream `OrderedConsumer` + Core) or batched `PGBus` (`WALBus` deleted) | Delivered on `main` (P0 & Wave 1) |
| **Infrastructure Protocols** | Hand-rolled S3 SigV4, hand-rolled RFC 6455 WebSocket, broken OpenAPI generator | **Mature SDKs/Toolchains** (`aws-sdk-go-v2` + `feature/s3/transfermanager`, `coder/websocket`, fixed OpenAPI 3.1 codegen); **stdlib-only purity scoped strictly to `internal/kernel/*`** | Delivered on `main` (Wave 1) |
| **Client Protocols** | Native `/api/v1` + `compat/emby` + `compat/plex` | **First-class Native (`/api/v1`, `/admin/v1`, `/media/v1`) + First-class Emby (`compat/emby`)**; `compat/plex` removed from core | Delivered on `main` (Wave 1) |
| **Metadata Ecosystem** | Built-in scrapers only | **Canonical `goby.meta.v1` + `TMDBProviderAdapter` + Stateless Out-of-Process HTTP/JSON Provider Protocol (`GOBY_METADATA_PROVIDERS`) + Admin Re-ID Loop** | Delivered on `main` (Wave 5) |

### 1.1 Four Core Performance North Stars (CPU Overhead > Memory Overhead)

| North Star | Target |
| --- | --- |
| **1. Large-Library Ingest, Rescan & Instant Playability** | 100k+ items, 10k+ directories; zero CLI `ffprobe`/`ffmpeg` process-fork storms; media becomes playable immediately after fast read-only scan while indexing, metadata, BIF, and subtitle enrichment run asynchronously on the Background Lane. |
| **2. Large-User-Base Catalog & Playback** | 10k+ registered users and thousands of concurrent active users with p99 < 10ms on hot reads, O(1) transactional unplayed counts via `user_container_rollup`, zero cross-user cache invalidation storms, and immediate Read-Your-Writes on playstate transitions. |
| **3. High-Concurrency Playback Delivery** | Zero PostgreSQL RTTs and zero filesystem `Lstat` double-checks on warm media/segment delivery; 100k+ RPS single-node CMAF delivery; linear horizontal scaling across identical stateless nodes behind non-sticky L7 load balancers. |
| **4. High-Concurrency Continuous Seek Stability** | Same-session continuous scrubbing yields **zero `429 ErrBusy`**, zero disk thrashing, zero orphaned child processes, zero redundant pre-roll decode waste during sequential playback, and sub-second TTFS for local GPU and remote worker transcodes. |

### 1.2 Architectural Axioms

1. **Homogeneous Stateless Server Nodes**: No `control` vs. `dataplane` role split. Every `goby` instance is identical, serving APIs, in-process MediaPlane delivery, and background jobs claimed from PostgreSQL via `FOR UPDATE SKIP LOCKED`. Single-node deployment is `replicas = 1`.
2. **Strict Protocol Neutrality in Core**: Zero Emby concepts (`100ns ticks`, `DeviceProfile`, JSONB `users.policy`) inside Core packages or PostgreSQL tables. With `compat/emby` disabled, Goby (`/api/v1` + `/admin/v1` + `/media/v1` + `web/player` + `web/admin`) is a 100% complete media server.
3. **Decision-Bound Capability Tickets + Monotonic `auth_gen`**: Hot playback delivery validates HMAC tickets bound to explicit `PlaybackGrant` decisions (`AllowDirect`, `AllowTranscode`, `AllowDownload`, max resolution/bitrate, `MediaRevision`, `AuthGen`, `[SegmentStartMS, SegmentEndMS)`) in memory against a monotonic per-user `auth_gen` table with zero DB RTTs.
4. **Tiered Track-Decoupled CMAF/LL-HLS + Pure-Go MPEG-TS Pipeline**: Four execution tiers under one engine — Direct Play (`sendfile(2)`) -> Pure-Go CMAF / MPEG-TS Remux over precomputed `goby.idx.v2` -> Demuxed Hybrid (Pure-Go Video Copy + Audio-Only Transcode) -> Track-Decoupled Deterministic-Grid CMAF / LL-HLS `#EXT-X-PART` Transcode (`4.0s` GOP + `500ms` atomic parts).
5. **Four-Layer Identity / Ordering / Asset / Playable-Segment Separation**: Canonical works (`catalog_items` + `catalog_item_external_ids`), switchable display orderings (`catalog_orderings`), physical multi-version assets (`media_versions` decoupled from `media_assets`), and logical playback windows (`playable_segments`) keep watch history immune to re-ripping, path moves, and lossless Merge/Split.
6. **Read-Only Media Roots & Content-Addressed Out-of-DB Blobs**: Media directories are strictly read-only (`os.Root` symlink-escape protection). Managed artwork, `goby.idx.v2` indices, BIF trickplay, extracted subtitles, deduplicated ASS fonts, and exported archives live in content-addressed `BlobStore` with write-before-commit and conditional-delete Mark-and-Sweep GC.
7. **Hardened Runtime & Scoped Zero-Dependency Purity**: `CGO_ENABLED=0` Go control/delivery plane; stdlib-only purity enforced strictly inside `internal/kernel/*`; mature SDKs allowed in `internal/platform/*` and `internal/compat/*`; rootless `read_only` OCI containers with `cap_drop: ALL` and minimal `seccomp`.

---

## 2. System Topology: Three Planes + Two Sources of Truth

```mermaid
flowchart TB
  LB["L7 Reverse Proxy / Load Balancer\n(Optional soft affinity by user_id)"]

  subgraph Plane1["Plane 1 — Go Control & Zero-Copy Delivery Plane (CGO_ENABLED=0, Homogeneous Nodes)"]
    EDGE["Edge Transport\nNative /api/v1 · /admin/v1 · /media/v1\nFirst-Class compat/emby (coder/websocket)"]
    CORE["Protocol-Agnostic Domain Core\nidentity · catalog · collections · ingest\nmetadata · playstate · playback · compute · jobs"]
    MP["In-Process Zero-Copy MediaPlane\n0-DB-RTT HMAC Tickets · sendfile(2)\nPure-Go CMAF/MPEG-TS · PeerStore/TieredStore"]
    KERNEL["Pure Stdlib Media & Format Kernel (internal/kernel/*)\ncmaf (hls/stream) · mpegts · bif · ticket · reqid · idcodec · metacodec · textfold · gpupool"]
  end

  subgraph Plane2["Plane 2 — Rust Unified Resident Media Compute Plane (goby-media-engine)"]
    IPC["Anonymous socketpair (fd 3) + [4B len][serde JSON] + SCM_RIGHTS FD Passing\n(os.Root read-only pread fd | os.Pipe streaming fd)"]
    ILANE["Interactive Lane (Latency-Sensitive)\nWarm VA-API / CUDA / QSV / VideoToolbox Pools\nGPU Deinterlace · Burn-In · SIMD resize_image"]
    BLANE["Background Lane (Throughput-Isolated)\nZero-Fork Rust probe · extract_subs · build_bif"]
  end

  subgraph Plane3["Plane 3 — Two Sources of Truth & Out-of-Process Ecosystem"]
    PG["Source of Truth #1: PostgreSQL 17\nNormalized Schema · user_container_rollup\nGIN Tags · ParadeDB pg_search (BM25)\nSKIP LOCKED Jobs · playback_events · audit_logs"]
    OBJ["Source of Truth #2: Object & Segment Storage\nLocal CAS / aws-sdk-go-v2 S3 (transfermanager)\nRead-Only Media Roots (POSIX os.Root / S3)"]
    BUS["State Sync\nIn-Process (Single-Node)\nnats.go (JetStream) / Batched PGBus (HA)"]
    PROV["Out-of-Process HTTP/JSON Providers\nPOST /v1/search · /v1/metadata · /v1/subtitles/search\n(GOBY_METADATA_PROVIDERS)"]
  end

  LB --> EDGE
  EDGE --> CORE
  EDGE -.->|in-process call / signed ticket| MP
  CORE --> PG & BUS & PROV
  MP --> KERNEL & OBJ & BUS
  CORE --> KERNEL
  KERNEL <-->|fd 3 + SCM_RIGHTS| IPC
  IPC --> ILANE & BLANE
```

- **Single-node deployment**: PostgreSQL 17 + 1× `goby` (with resident `goby-media-engine`, local CAS `BlobStore`, in-memory `SegmentStore`, in-process event dispatch). Zero extra sidecars.
- **Multi-node HA deployment**: PostgreSQL 17 + N× homogeneous `goby` + S3/MinIO (`aws-sdk-go-v2`) + `nats.go` (or batched `pg_outbox`) + optional M× stateless `goby-worker` GPU nodes running the exact same `goby-media-engine`.

### 2.1 Enforced `internal/archlint` Guardrails

- **No SQL in Edge**: `internal/api/*`, `internal/compat/*`, and `internal/mediaplane` must never import `pgx`, `database/sql`, or `internal/platform/pg`.
- **Zero Compat Leakage**: `internal/core/*`, `internal/api/*`, and `internal/mediaplane` must never import `internal/compat/*`.
- **Pure Kernel**: `internal/kernel/*` imports **only the Go standard library**. External infrastructure SDKs (`pgx`, `aws-sdk-go-v2`, `coder/websocket`, `nats.go`) are confined to `internal/platform/*` and `internal/compat/*`.
- **Acyclic Core DAG & Package Budgets**: `core/playback` is pure decision logic with zero DB imports; no non-test Go package may exceed **40 files** or **12,000 LOC**.
- **Contract & Frontend Purity**: `web/player` contains zero `/emby/` references; live routes and generated TypeScript SDKs stay strictly synchronized with `docs/api/v1-openapi.yaml` and `docs/api/admin-v1-openapi.yaml`.

---

## 3. Plane 1 — Go Control & Zero-Copy Delivery Plane (`CGO_ENABLED=0`)

### 3.1 First-Class Native & Emby Consumption Surfaces

- **Native API & Frontends (Implemented on `main`)**:
  - `/api/v1` (consumption), `/admin/v1` (sole administrative control plane), and `/media/v1` (signed media/segment/image/subtitle/BIF delivery), paired with standalone React frontends `web/player` (pure-TS BIF preview & chapter markers) and `web/admin` (URL hash router + Search -> Re-Identify -> Unlock Fields metadata workflow).
  - Full-stack Collections & Playlists (`core/collections` with `private`/`shared`/`public` + `can_edit` ACL), Identity Graph Merge/Split, Targeted Webhook Ingest, O(1)-RAM streaming `goby.meta.v1` library archive export, zero-downtime live key rotation (`SIGHUP` / `POST /admin/v1/security/rotate-keys`), and OpenAPI 3.1 codegen supporting `allOf`/`oneOf`/`anyOf`/`$ref`/multi-type/`additionalProperties: false`.
- **First-Class Emby Consumption Adapter (`internal/compat/emby`, default `:8096`, Implemented on `main`)**:
  - Covers Emby auth/sessions (`/Users/Me`), Home/Views/Latest/NextUp/Resume/Items/Seasons/Episodes/Search/Music (`KindAlbum`), Entity/Taxonomy & Filter browsing (`/Genres`, `/Persons`, `/Studios`, `/Items/Filters`), Collections & Playlists, `PlaybackInfo`, Direct Play / CMAF / Hybrid / Transcode / Progressive fallback (`Static=false`) / `/Audio/{id}/stream` / Subtitles / Artwork (in-process `mediaplane` delegation), and `Sessions/Playing/*` playstate sync.
  - **Delivered (P0 & Wave 1)**: Migrated `/embywebsocket` to `coder/websocket` with live `UserDataChanged` and `LibraryChanged` push events, exposed Trickplay BIF and authenticated media Download (`AllowDownload`) routes, and added pre-catalog `b1.` ticket precheck plus chapter/marker separation.
  - Legacy Emby server-admin and plugin APIs remain permanently out of scope (handled solely by `/admin/v1`).
- **Retirement of `internal/compat/plex` (Delivered — Wave 1)**:
  - `internal/compat/plex` has been removed from core to concentrate engineering and QA on Native + Emby consumption quality. Core remains protocol-neutral so future adapters can attach cleanly if ever needed.

### 3.2 Zero-Copy Hot Delivery & Decision-Bound Security (Implemented on `main`)

- **1-RTT Decision-Bound Capability Tickets**: `PlaybackInfo` and `/api/v1/playback/sessions` evaluate RBAC + `MaxActiveSessions` + `PlaybackPlanner` once and issue HMAC-SHA256 `CapabilityTicket` URLs bound to `PlaybackGrant` (`user_id, session_id, asset_id, media_rev, policy_ver, auth_gen, allow_direct, allow_transcode, allow_download, max_w, max_h, max_bps, allowed_profile, segment_start_ms, segment_end_ms, allowed_prefix, key_epoch, exp`).
- **Zero-DB-RTT Verification**: Warm requests verify signatures via a 16,384-slot O(1) FIFO ring cache (`kernel/ticket`) against local monotonic `auth_gen` and session revocations. Artwork, subtitle, and font URLs use per-object zero-trust `b1.` blob tickets. `SessionTouch` heartbeats are async-batched; login endpoints are protected by a sharded `LoginRateLimiter`.
- **Live Key Rotation & Cross-Node Tracing**: Atomic dual-epoch key rotation covers both media ticket keys (`GOBY_TICKET_KEYS_FILE`) and internal mutual-HMAC peer/worker keys (`GOBY_WORKER_KEYS_FILE`). Pure-stdlib `kernel/reqid` propagates `X-Request-Id` end-to-end across Edge, `computeRouter`, `PeerStore`, `RemoteWorkerRunner`, `goby-worker`, and `admin_audit`. Streaming and WebSocket (`101`) traffic are isolated from API latency histograms.

### 3.3 Tiered Media Execution & Hardened Cluster Segment Cache (Implemented on `main` — P0 & Wave 1)

| Tier | Scenario | Execution Path | Profile |
| --- | --- | --- | --- |
| **Tier 0: Direct Play** | Native container + codecs | 0-DB ticket check -> POSIX `sendfile(2)` (`OpenSeekable` / `limitedReadCloser.WriteTo`) or Range read | Near-zero CPU; line-rate I/O |
| **Tier 1: Pure-Go Remux** | Codecs compatible; repackaging / multi-audio / TS HLS needed | Pure-Go `kernel/cmaf` (`cmaf`, `cmaf/hls`, `cmaf/stream`) or `kernel/mpegts` over precomputed `goby.idx.v2` + 64 MiB `mkvClusterCache`; zero FFmpeg | >70k RPS warm; <1ms cold init |
| **Tier 2: Demuxed Hybrid** | Video compatible, audio incompatible (TrueHD/DTS-HD/EAC3) | Pure-Go `kernel/cmaf` video copy + audio-only transcode via `goby-media-engine` | <5% CPU of full transcode |
| **Tier 3: Deterministic Transcode** | Video transcode, resize, HDR/DV tone-map, or subtitle burn-in | `4.0s` GOP + `500ms` atomic LL-HLS `#EXT-X-PART` parts; video/audio track-decoupled for 100% cross-language segment reuse | 42–148ms GPU seek TTFS; zero sequential pre-roll waste |

- **Modular Pure-Go CMAF Kernel**: `internal/kernel/cmaf` is split into `cmaf`, `cmaf/hls`, and `cmaf/stream`, keeping every non-test Go package comfortably under the 12,000-LOC `archlint` budget.
- **Unified `streamKey` Compute==Segment Ownership & P0-Hardened Cache**: `computeRouter` and `PeerStore` hash by the same canonical `stream:<assetID>:<mediaRev>:<profileHash>:<track>` key over a **256-vnode consistent-hash ring** with no-op `UpdatePeers` and periodic expired `cluster_nodes` pruning. `RingStore` uses 64 sharded locks with zero-copy immutable reads and per-`NodeID` async NVMe spill; `PeerStore` maintains 64 idle connections/host, fixes 4xx circuit-breaker tripping, and fans out remote `DeletePrefix`; `TieredStore` enforces monotonic delete-generation anti-resurrection guards.
- **Short-Batch Remote Workers**: `cmd/goby-worker` runs 4-segment (`16s`) short batches at full GPU speed via raw Matroska Demux-at-Edge (`goby.idx.v2` window slicing with MKV extra-cue backup), inline burn-in subtitle body preamble (4 MiB + SHA-256), immediate slot release, 50% watermark prefetch, and cross-node `ReleaseSession` preemption.

---

## 4. Plane 2 — Rust Unified Resident Media Compute Plane (`goby-media-engine`)

All heavy native media compute — interactive hardware transcoding, subtitle burn-in, cold-path SIMD image resizing, and background container analysis — converges into a single memory-safe Rust resident process (`cmd/goby-gpu-helper` -> `goby-media-engine`) bundled identically in both `goby` and `goby-worker`.

### 4.1 Zero-Copy Socketpair + `SCM_RIGHTS` IPC (Implemented on `main` — Wave 2)

```mermaid
sequenceDiagram
  participant Go as Go Control Plane (internal/kernel/gpupool)
  participant Rust as Rust goby-media-engine (fd 3 inherited)
  Note over Go,Rust: Startup: socketpair(AF_UNIX, SOCK_SEQPACKET/SOCK_STREAM) passed via cmd.ExtraFiles (fd 3)
  Go->>Rust: [4B len][serde tagged JSON: JobRequest] + SCM_RIGHTS [input_fd, output_fd]
  Note over Rust: Local file: os.Root O_RDONLY fd (direct pread random access)<br/>Streaming/Remote: os.Pipe fd (zero-copy kernel pipe)
  Rust-->>Go: [4B len][serde tagged JSON: Progress / Ready / JobResult]
  Go->>Rust: [4B len][serde tagged JSON: Cancel { job_id }] (non-blocking preemption)
```

- **Anonymous `socketpair` on fd 3 (`cmd.ExtraFiles`)**: Eliminates `--ctrl-sock`, `--data-sock`, temporary socket directories, filesystem permissions races, and user-space `InputQueue` framing (`queue.rs` deleted).
- **Per-Job `SCM_RIGHTS` FD Passing**: Go opens media files inside its `os.Root` jail and passes a read-only file descriptor directly to Rust for zero-copy `pread(2)` random access, or passes an `os.Pipe` descriptor for streaming remote/demuxed input and output.
- **Single Framed Control Channel**: Compact `[4B big-endian len][serde tagged JSON]` messages carry job descriptors, capability probes, progress, and instant non-blocking cancellation.

### 4.2 Dual-Lane Isolation (`gpupool.DualLaneEngine`, Implemented on `main` — Waves 2 & 4)

To guarantee that library scans, BIF generation, or subtitle extraction never degrade live seek TTFS, `gpupool.DualLaneEngine` strictly isolates compute into two lanes:

1. **Interactive Lane (Latency-Critical, Preemptible — Waves 2 & 4)**:
   - Warm all-vendor GPU decode/encode pools covering VA-API, CUDA/NVENC, Intel QSV (CUDA/QSV Vulkan derivation & unified decoder device refs), and Apple VideoToolbox (`h264_videotoolbox`/`hevc_videotoolbox`).
   - Hardware and safe deinterlace (`yadif_cuda`, `vpp_qsv`, `bwdif`) keyed by `source_interlaced` in the `stream_key`-scoped `AVFilterGraph` cache.
   - Configurable `gpupool.Config.AcquireWait` (default `250ms`), static embedded IDR decode micro-probing, instant same-session seek preemption, and subtitle burn-in.
   - Cold-path SIMD `resize_image` in Rust `imaging.rs` (JPEG/WebP/PNG + 64MP pixel-bomb guard) wired directly to `mediaplane/imaging.go` cache misses (feeding Go's isolated 64 MiB L1/L2 image cache).
2. **Background Lane (Throughput-Capped, Non-Blocking — Wave 2)**:
   - Zero-fork resident Rust `probe`, `extract_subs`, and `build_bif` running over `SCM_RIGHTS` FDs and verified end-to-end:
     - `probe`: Unified container/stream/HDR/Dolby Vision/chapter inspection without spawning CLI `ffprobe`.
     - `extract_subs`: Single-pass embedded text/bitmap subtitle and ASS font extraction.
     - `build_bif`: Roku BIF trickplay generation on the throughput-isolated Background Lane.

---

## 5. Plane 3 — Two Sources of Truth & Out-of-Process Ecosystem

### 5.1 Source of Truth #1: PostgreSQL 17 (Implemented on `main` — Wave 3)

**Normalized Schema (Migrations `0001`–`0011`)**:
- Core normalized tables + `v_version_playable_summary` covering identity/RBAC (`users` with monotonic `auth_gen`, `user_library_grants`, `auth_sessions`, `revocations`), four-layer catalog (`libraries`, `catalog_items`, `catalog_item_external_ids`, `catalog_orderings`, `media_versions`, `media_assets` with `sidecar_digest` & `goby.idx.v2` refs, `playable_segments`, `media_streams`, `media_attachments`, `media_markers`), collections (`collections`, `collection_entries`, `collection_shares`), canonical metadata (`catalog_metadata` with `locked_fields`, `entities`, `item_entities`), playstate (`user_item_state` with column-level timestamps), `jobs` (`SKIP LOCKED` + server-clock leases + queued-only dedup), `cluster_events`, `cluster_nodes`, and `compute_workers`.
- Dedicated PgBouncer-safe foreground/background pool (`GOBY_DATABASE_URL`) separated from the direct session pool (`GOBY_DATABASE_DIRECT_URL` for migrations, advisory locks, and `LISTEN`).

**PostgreSQL 17 Single Source of Truth (Delivered — Wave 3)**:
- **Go Heap CQRS Engine Retired**: Deleted the 6,700+ LOC Go-heap CQRS engine (`index.go`, `bitset.go`, `compact_tables.go`) and switched production `catalog.Service` directly to PostgreSQL 17 + thin `DetailCache` & write-through playstate overlay, paired with pure-stdlib `internal/kernel/textfold`.
- **Migration `0011` Safety Net & Search**:
  - `user_container_rollup`: Materialized transactional rollup table maintained in `core/playstate`, providing O(1) per-`(user_id, container_id)` unplayed counts, real `play_count`, and `last_played_at` for Series, Seasons, Albums, and Libraries.
  - Native GIN `&&` tags (with lowercase tag normalization triggers), `search_text`, and conditional ParadeDB `pg_search` BM25 index wired directly into `pg_repo.go`.
  - Lifecycle, observability, and storage schema additions: `deleted_at` soft delete, append-only `playback_events` and `audit_logs`, normalized `storage_backends` + `library_roots`, and orphan `media_assets` GC index.

### 5.2 Source of Truth #2: Object & Segment Storage (`platform/blob`, `platform/segcache`, `platform/storage`)

- **Content-Addressed `BlobStore`**: SHA-256 keyed immutable blobs (artwork, `goby.idx.v2`, BIF trickplay, extracted subtitles, deduplicated ASS fonts, metadata export archives) with atomic write-before-commit, directory `fsync`, and 7-day grace-window Mark-and-Sweep GC (`DeleteIfOlderThan`).
- **Official `aws-sdk-go-v2` + `feature/s3/transfermanager` (Implemented — Wave 1)**: Replaced the hand-rolled S3 SigV4 HTTP client across `BlobStore`, `TieredStore`, and S3 media roots — providing multipart transfers, IAM/STS role credentials, redirect-safe SigV4 signing, and native byte-range reads.
- **Read-Only Media Roots (`platform/storage`)**: Unified `Walk`/`Stat`/`OpenRange` over POSIX (`os.Root` jail + `sendfile(2)`) and S3. Sidecars (`.goby.json`, `.nfo`, artwork, `.srt`/`.ass`) are ingested read-only via `sidecar_digest` without ever mutating source directories.

### 5.3 State Synchronization (`platform/bus`)

- **Single-Node Mode**: Zero-overhead in-process memory dispatch — no database outbox polling or external broker required.
- **HA Multi-Node Mode (Implemented — P0 & Wave 1)**:
  - **Primary**: Official **`nats.go`** with JetStream `OrderedConsumer` for durable catalog/auth/playstate deltas + NATS Core for ephemeral seek preemption, active session observation, and Emby remote-control signaling.
  - **Zero-Broker Alternative**: Hardened **`PGBus`** (`cluster_events` + `<160B` `seq`-only `pg_notify` pointers, batched cursor fetch, 5k-row batched outbox cleanup, strict `W0` snapshot startup, `TopicEpochReset` gap recovery).
  - **Retired**: `WALBus` (`pg_wal` gated then retired/deleted) and the hand-rolled stdlib NATS client have been deleted.

### 5.4 Canonical Metadata & Out-of-Process HTTP/JSON Provider Protocol (Implemented on `main` — Wave 5)

Core remains strictly sandboxed (`read_only`, `cap_drop: ALL`, `seccomp`) with **zero in-process plugin execution**, and owns one canonical format (`goby.meta.v1` in `kernel/metacodec`, plus stateless Emby/Kodi NFO importers/exporters and O(1)-RAM `.tar.gz` streaming archive export).

```mermaid
flowchart LR
  CORE["Goby Core (Sandboxed)\ncore/metadata + goby.meta.v1\nTMDBProviderAdapter + NFO Codecs"]
  P1["External Metadata Provider\n(Bangumi / AniDB / Douban / Custom)"]
  P2["External Subtitle Provider\n(OpenSubtitles / Assrt / Custom)"]

  CORE -->|"POST /v1/search\nPOST /v1/metadata"| P1
  CORE -->|"POST /v1/subtitles/search"| P2
  P1 -->|"JSON -> CanonicalMetadata"| CORE
  P2 -->|"JSON + Download URL"| CORE
```

- **Stateless HTTP/JSON Contract (`GOBY_METADATA_PROVIDERS`)**: External providers run as independent containers or sidecars implementing three JSON endpoints:
  - `POST /v1/search` — candidate matching by title, year, kind, and external IDs (`tmdbid`/`imdbid`/`tvdbid`/`anidbid`).
  - `POST /v1/metadata` — returns canonical fields, external IDs, entities, and artwork URLs mapped into `goby.meta.v1` (respecting `locked_fields`).
  - `POST /v1/subtitles/search` — returns ranked subtitle candidates with language, format, and download reference.
- **Unified Provider Contracts & Built-In Baseline**: Unified `MetadataProvider` and `SubtitleProvider` contracts pair the built-in `TMDBProviderAdapter` with external HTTP providers behind bounded timeouts, circuit breakers, and strict image-header validation.
- **Admin Search -> Re-Identify -> Unlock Fields Loop**: Exposed via `/admin/v1` and wired into `web/admin` (`GET /admin/v1/metadata/providers`, `GET /admin/v1/metadata/search`, `POST /admin/v1/items/{itemId}/metadata/scrape`, `POST /admin/v1/items/{itemId}/metadata/unlock`).

---

## 6. Delivery Status: Full Convergence Delivered on `main`

All foundational milestones, P0 hardening fixes, and RFC v2.0 Convergence Waves 1–5 are implemented and delivered on `main`.

| Milestone | Status | Key Delivered Capabilities |
| --- | --- | --- |
| **Clean-Room Baseline (M0–M4, PR-P1–P3, PR-O1–O2)** | Delivered on `main` | Homogeneous `CGO_ENABLED=0` `goby` + stateless `goby-worker`; PG17 normalized schema (`0001`–`0010`) with monotonic `auth_gen` & `playable_segments`; four-tier CMAF/LL-HLS `#EXT-X-PART` + pure-Go MPEG-TS + `goby.idx.v2` + `mkvClusterCache`; 0-DB-RTT `PlaybackGrant` & `b1.` tickets with live key rotation; `X-Request-Id` tracing; Collections & Playlists; Stage-1 external-ID matching; BIF trickplay & O(1)-RAM streaming metadata export; `web/player` & `web/admin`; automated SSIM/PSNR/A-V sync quality gates & deterministic chaos tests. |
| **P0 Hardening** | Delivered on `main` | `pg_wal` gated then retired; `PGBus` batched cursor fetch & 5k-row batched outbox cleanup; 256 vnodes & no-op `UpdatePeers`; periodic expired `cluster_nodes` pruning; `PeerStore` 64 idle conns/host, 4xx circuit-breaker fix, and remote `DeletePrefix` fan-out; `TieredStore` monotonic delete-generation anti-resurrection guard; remote worker inline burn-in subtitle body preamble (4 MiB + SHA-256) & MKV extra-cue backup; Emby pre-catalog `b1.` ticket precheck & chapter/marker separation. |
| **Wave 1 — Infrastructure Debt Reduction** | Delivered on `main` | `aws-sdk-go-v2` + `feature/s3/transfermanager` replacing hand-rolled S3; official `nats.go` + JetStream `OrderedConsumer` replacing hand-rolled NATS; `WALBus` deleted; `coder/websocket` replacing hand-rolled Emby WS with live `UserDataChanged`/`LibraryChanged` push, Trickplay BIF & Download routes; `compat/plex` removed; OpenAPI 3.1 codegen fixed (`allOf`/`oneOf`/`anyOf`/`$ref`/multi-type/`additionalProperties: false`); Admin URL hash router; Player pure-TS BIF preview & chapter markers; `internal/kernel/cmaf` split into `cmaf`, `cmaf/hls`, and `cmaf/stream` (all packages comfortably under 12,000 LOC). |
| **Wave 2 — `goby-media-engine` Unified Rust Compute Plane** | Delivered on `main` | Anonymous `socketpair` fd 3 inheritance + `[4B len][serde tagged JSON]` + per-job `SCM_RIGHTS` FD passing (`os.Root` read-only `pread` / `os.Pipe`), `queue.rs` deleted; `gpupool.DualLaneEngine` isolating Interactive & Background lanes; zero-fork Rust `probe`, `extract_subs`, and `build_bif` verified end-to-end. |
| **Wave 3 — PostgreSQL 17 Single Source of Truth** | Delivered on `main` | Migration `0011` (`deleted_at` soft delete, `playback_events`, `audit_logs`, `storage_backends` + `library_roots`, orphan `media_assets` GC index, `user_container_rollup`, `search_text`, conditional ParadeDB `pg_search` BM25 index, lowercase tag normalization triggers); transactional rollup maintenance in `core/playstate`; native GIN `&&` tags & `pg_search` BM25 query path in `pg_repo.go`; 6,700+ LOC Go-heap CQRS engine (`index.go`, `bitset.go`, `compact_tables.go`) deleted and production `catalog.Service` switched to PG17 single source of truth + thin `DetailCache` & write-through playstate overlay; pure-stdlib `internal/kernel/textfold`. |
| **Wave 4 — All-Vendor GPU & Cold-Path SIMD Imaging** | Delivered on `main` | Apple VideoToolbox (`h264_videotoolbox`/`hevc_videotoolbox`), CUDA/QSV Vulkan derivation & unified decoder device refs, hardware/safe deinterlace (`yadif_cuda`, `vpp_qsv`, `bwdif`) with `source_interlaced` graph cache key; configurable `gpupool.Config.AcquireWait` (default 250ms); Rust `imaging.rs` cold-path SIMD `resize_image` (JPEG/WebP/PNG + 64MP pixel-bomb guard) wired to `mediaplane/imaging.go` cache misses. |
| **Wave 5 — Out-of-Process HTTP Provider Protocol & Admin Re-ID Loop** | Delivered on `main` | Stateless HTTP/JSON Provider protocol (`POST /v1/search`, `POST /v1/metadata`, `POST /v1/subtitles/search`, configured via `GOBY_METADATA_PROVIDERS`), unified `MetadataProvider` / `SubtitleProvider` contracts with `TMDBProviderAdapter`, and `/admin/v1` + `web/admin` Search -> Re-Identify -> Unlock Fields endpoints (`GET /admin/v1/metadata/providers`, `GET /admin/v1/metadata/search`, `POST /admin/v1/items/{itemId}/metadata/scrape`, `POST /admin/v1/items/{itemId}/metadata/unlock`). |
