# RFC: Goby Clean-Room Next-Generation Architecture

- **Status**: Proposed (Reviewed & Revised)
- **Date**: 2026-12-09
- **Scope**: End-to-end backend, media engine, storage/database, multi-node HA, protocol compatibility adapters, and first-party frontend contracts.
- **Assumption**: Greenfield / clean-room redesign with **no legacy database migration requirement**; existing high-value pure-Go media kernel assets and security hardening are retained and refined.

---

## 1. Context & Motivation

Goby has already proven strong low-level performance primitives (pure-Go CMAF/fMP4 remux at >100k RPS, zero-copy VA-API `scale_vaapi` cutting 4K 10-bit transcode CPU by 92%–95%, in-memory CQRS Home/Search acceleration, and hardened rootless OCI + custom seccomp deployment).

However, an audit of the current codebase (~333k non-test Go LOC across `internal/library` [111k LOC] and `internal/server` [70.6k LOC]) reveals that a majority of total complexity is **accidental complexity** caused by six early architectural assumptions:

1. **Global linearizability applied to media serving**: Global `auth_epoch` / `catalog_epoch` triggers across ~25 tables and `pg_snapshot_xmin == pg_snapshot_xmax` promotion fences cause cross-user cache invalidation storms under high user counts and stall cache promotion during concurrent writes.
2. **SQLite single-writer model recreated on PostgreSQL**: `scanOwnership` serializes catalog writes, scheduled tasks, and settings through one hijacked PostgreSQL connection + mutex, while an Emby-shaped 103-table schema (`items` polymorphic table, large JSONB `media`/`users.policy`, PG `bytea` artwork, and single-row `notification_journal_state` lock) caps concurrency.
3. **Six fragmented streaming/transcode engines**: Feature parity diverges across `native_fmp4`, `pipe_fmp4` (software-only, bypasses `transcode.Manager`), `remote_worker` (blocking full-file batch transcode staging into 64 MiB `/tmp`), and disk-backed `generated_windows` (heavy clock/endpoint proof machinery and `429 ErrBusy` on seek).
4. **Incomplete control/dataplane split**: Remote workers register only in `goby-control` memory (invisible to `goby-dataplane`), and HLS sessions/rings remain process-local, breaking stateless L7 load balancing.
5. **Emby protocol leakage into core and first-party player**: Emby concepts (`100ns ticks`, `DeviceProfile`, JSONB `policy`, `/emby/*` paths) permeate the schema, playback planner, and `web/player`, preventing clean multi-protocol support (e.g., Plex, Subsonic).
6. **Over-broad POSIX mutation-proof machinery**: Treating media directories as simultaneously mutable in-place and requiring per-request double `Lstat` / `ffprobe` proofs adds tens of thousands of lines of maintenance burden.

---

## 2. Core Objectives & Architectural Axioms

### Performance North Stars (CPU Overhead > Memory Overhead)

1. **Large-library ingest, rescan, and startup playback**: 100k+ items, 10k+ directories, >=95% mainstream containers probed in pure Go with zero `ffprobe` forks, linear concurrent database ingest.
2. **Large user base catalog & playback**: No 4,096-user ceiling; 10k+ registered users and thousands of concurrent active users with p99 < 10ms on hot reads and zero cross-user cache thrashing.
3. **High-concurrency playback delivery**: Zero DB RTTs and zero filesystem `Lstat` double-checks on warm media/segment delivery; 100k+ RPS single-node CMAF delivery and linear horizontal scaling across replicas.
4. **High-concurrency continuous seek stability**: 100+ concurrent continuous scrubbers with zero `429 ErrBusy`, zero disk thrashing, zero orphaned FFmpeg processes, and sub-second Time-To-First-Segment (TTFS) for GPU and remote worker transcodes.

### Six Non-Negotiable Axioms

1. **Strict protocol neutrality**: Zero Emby or Plex concepts inside core domain packages or PostgreSQL tables. With all `compat/*` adapters disabled, Goby (`/api/v1` + `/admin/v1` + `/media/v1` + `web/player` + `web/admin`) is a 100% complete media server.
2. **Causal consistency + stateless capability tickets**: Replace global `auth_epoch`/`catalog_epoch` linearizability with per-library/per-user versions, short-TTL HMAC capability tickets, and a compact distributed revocation set.
3. **Two orthogonal CMAF-first media engines**: Pure-Go natural-GOP Remux and unified local/remote Deterministic Time-Grid Transcode sharing a single segment cache contract.
4. **Native Control / DataPlane / Compute separation**: Single-node deployment is simply all roles running in one process; no separate single-node vs. cluster code paths.
5. **Read-only media sources & out-of-DB blobs**: Media roots are strictly read-only (never mutated in-place); artwork, BIF thumbnails, extracted subtitles/fonts, and logical backups live in content-addressed blob storage.
6. **Hardened minimalist runtime preserved**: `CGO_ENABLED=0`, stdlib `net/http` routing only, direct argv `exec.CommandContext` (zero shell wrappers), rootless `read_only` OCI containers with `cap_drop: ALL` and minimal `seccomp`.

---

## 3. System Topology & Layered Dependency DAG

```mermaid
flowchart LR
  subgraph Clients["Clients & Ecosystems"]
    WP["web/player & Native Apps"]
    WA["web/admin"]
    CE["Emby / Jellyfin Clients"]
    CP["Plex Clients"]
    CS["Subsonic / DLNA"]
  end

  subgraph Edge["Edge Layer (Stateless, Zero SQL, Zero Business Logic)"]
    V1["internal/api/v1 (OpenAPI 3.1)"]
    ADM["internal/api/admin (/admin/v1)"]
    MP["internal/mediaplane (/media/v1)"]
    A1["internal/compat/emby (:8096)"]
    A2["internal/compat/plex (:32400)"]
    A3["internal/compat/subsonic ..."]
  end

  subgraph Core["Protocol-Agnostic Domain Core"]
    ID["core/identity (RBAC & Revocation)"]
    CAT["core/catalog (Hot CQRS + PG Query)"]
    ING["core/ingest (Read-Only Scanner & Meta)"]
    PLAY["core/playstate (Coalesced Progress)"]
    PLAN["core/playback (ClientCapability Planner)"]
    COMP["core/compute (Unified Transcode Scheduler)"]
  end

  subgraph Kernel["Pure Media Kernel (Stdlib Only)"]
    KP["kernel/probe (Pure-Go Prober)"]
    KC["kernel/cmaf (fMP4 Demux/Mux & Splitter)"]
    KF["kernel/ffmpeg (Single Argv & GPU Matrix Builder)"]
    KT["kernel/ticket (HMAC-SHA256 Capability Ticket)"]
  end

  subgraph Infra["Infrastructure & Compute"]
    WK["cmd/goby-worker (Stateless GPU/CPU Compute)"]
    SEG["platform/segcache (RAM Ring / NVMe / S3)"]
    PG["PostgreSQL 17 (Normalized MVCC)"]
    BUS["Event Bus (PG LISTEN/NOTIFY or NATS)"]
    BLOB["platform/blob (Local CAS / S3)"]
    SRC["platform/storage (Read-Only POSIX/os.Root, S3, WebDAV)"]
  end

  WP --> V1 & MP
  WA --> ADM
  CE --> A1
  CP --> A2
  CS --> A3
  A1 & A2 & A3 -.->|mint / delegate| MP
  V1 & ADM & A1 & A2 & A3 --> ID & CAT & PLAY & PLAN
  MP --> KT & KC & COMP & SEG & SRC
  COMP --> WK & KF & KC & SEG
  WK --> KF & KC & SEG
  ING --> KP & CAT & BLOB & SRC & PG
  ID & CAT & PLAY & COMP --> PG & BUS
  CAT --> BLOB
```

### Enforced Architectural Guardrails (`internal/archlint`)

To prevent structural regression back into flat god-packages:

- **No SQL in Edge**: `internal/api/*`, `internal/compat/*`, and `internal/mediaplane` must never import `pgx`, `database/sql`, or `internal/platform/pg`.
- **Zero Compat Leakage**: `internal/core/*`, `internal/api/*`, and `internal/mediaplane` must never import `internal/compat/*`; adapters must never import each other.
- **Pure Kernel**: `internal/kernel/*` may only import the Go standard library so `cmd/goby` and `cmd/goby-worker` share identical media logic with zero infrastructure coupling.
- **Package Cohesion Budgets**: Fail CI if any single non-test Go package exceeds 40 files or 12,000 LOC.
- **Frontend Decoupling & Contract Drift**: Fail CI if `web/player` references `/emby/` or if generated Go/TypeScript DTOs drift from `docs/api/v1-openapi.yaml`.

---

## 4. Data Model & Storage Architecture

### 4.1 Normalized Protocol-Agnostic PostgreSQL 17 Schema (~20 Tables)

Remove the single-connection `scanOwnership` funnel completely. All writes use standard concurrent PostgreSQL MVCC transactions with per-library scoping where needed.

- **Identity & RBAC** (replaces Emby JSONB `users.policy`):
  - `users (id int64 PK, username, password_hash, role, disabled, max_bitrate_bps, allow_transcode, allow_download, policy_version int, created_at)`
  - `user_library_grants (user_id, library_id)` — normalized many-to-many access control.
  - `auth_sessions (id, user_id, client_name, device_id, token_hash, protocol, expires_at, revoked_at)` — shared session store across Native, Emby, and Plex adapters.
  - `revocations (scope, target_id, min_epoch, expires_at)` — compact revocation table broadcast via the event bus.
- **Catalog, Multi-Version & Media Facts** (separates hot scan facts from cold text metadata and supports multi-version/multi-part media):
  - `libraries (id int64 PK, name, kind, storage_uri, scan_cursor, updated_at)`
  - `catalog_items (id int64 PK, library_id, kind, parent_id, series_id, season_num, episode_num, title, sort_title, release_year, added_at, updated_at)` — stable `int64` primary keys map directly to Plex `ratingKey` and reversibly to Emby 32-char hex IDs with zero mapping tables.
  - `catalog_metadata (item_id PK, overview, tagline, rating, external_ids jsonb, poster_blob_key, backdrop_blob_key)`
  - `media_versions (id int64 PK, item_id FK, label, is_default, created_at)` — supports multi-version movies/episodes (e.g., 4K DV REMUX + 1080p SDR) cleanly across Native, Emby `MediaSources`, and Plex `Media`.
  - `media_assets (id int64 PK, version_id FK, part_index, library_id, rel_path, file_size, mtime_ns, fingerprint, container, duration_ms, bitrate_bps, media_revision int, status)` — supports multi-part/multi-disc assets; scan updates touch only changed rows without TOAST churn.
  - `media_streams (asset_id, stream_index, kind, codec, profile, bit_depth, chroma, width, height, color_transfer, dv_profile, channels, language, title, is_default, is_external, blob_key)`
  - `media_attachments (asset_id, filename, mime_type, blob_key)` — content-addressed deduplication for embedded ASS/SSA fonts across episodes.
  - `media_markers (asset_id, kind, start_ms, end_ms, source)` — unified intro, credits, and chapter markers in milliseconds.
  - `entities (id, kind, name, norm_name)` & `item_entities (item_id, entity_id, role)`
- **Playstate & Cluster Registry**:
  - `user_item_state (user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, PRIMARY KEY (user_id, item_id))` with covering index `(user_id, last_played_at DESC) WHERE position_ms > 0`. Heartbeats are coalesced in memory per `(user_id, item_id)` and bulk-flushed via `UNNEST` every 5–10s or on Pause/Stop. No single-row `notification_journal_state` lock; notifications use lock-free async outbox/event streams.
  - `compute_workers` (regular table with `FILLFACTOR=50` for HOT updates — avoids `UNLOGGED` replica incompatibility): stores `worker_id`, `advertise_url`, probed hardware capability matrix, free slots, EWMA load, and `last_heartbeat_at`. No high-frequency transcode lease table in PostgreSQL; segment deduplication lives in `SegmentStore`.

### 4.2 Content-Addressed Blob Storage (`platform/blob`)

All binary artifacts move out of PostgreSQL into a content-addressed `BlobStore` (local sharded directory by default; S3/MinIO for multi-node HA):

- Original and resized artwork (posters, backdrops, thumbnails)
- BIF trickplay previews
- Extracted external subtitles (ASS/PGS/VTT) and deduplicated ASS fonts (SHA-256 keyed so 100 anime episodes share one copy of embedded fonts with `Cache-Control: immutable`)
- Portable logical backup archives

### 4.3 Read-Only Storage Backend (`platform/storage`)

- Abstract media access behind three read-only primitives: **`Walk(prefix)`** (paginated/streaming enumeration suitable for both POSIX and S3), **`Stat(path)`**, and **`OpenRange(path, off, len)`**, plus optional push-invalidation hooks (`inotify`, S3 events, webhooks).
- **Retain `os.Root` for POSIX security**: Keep Go's stdlib `os.Root` to prevent symlink escape attacks at negligible cost, while deleting the multi-ten-thousand-line in-place mutation/lockfile/`RootTopologyCapture`/double-`Lstat` machinery.

---

## 5. Consistency Model & Dual-Track Read Architecture

### 5.1 Stateless Media Plane Auth (`/media/v1`)

1. **1-RTT session bootstrap**: Native `/api/v1/playback/sessions` and Compat adapters perform full RBAC + `PlaybackPlanner` negotiation once at startup and mint a short-TTL (5–15 min) HMAC-SHA256 `CapabilityTicket` bound to `(user_id, session_id, asset_id, media_rev, policy_ver, allowed_prefix, exp)` with cluster-wide key-epoch rotation.
2. **Zero-DB hot delivery**: `/media/v1` verifies the ticket signature in memory and checks the local in-memory revocation set (updated within ~100ms via the event bus). Valid requests proceed directly to `sendfile(2)` Direct Play or `SegmentStore` without touching PostgreSQL or re-running `Lstat`.

### 5.2 Dual-Track Read Model (Hot CQRS + Long-Tail PostgreSQL)

To avoid rebuilding a general-purpose relational query optimizer in Go memory, reads are strictly partitioned:

- **Hot In-Memory CQRS Index (5 views covering ~90% of traffic)**:
  1. Home screen aggregation
  2. Latest additions
  3. Next Up
  4. Continue Watching / Resume
  5. Prefix & EN/CJK N-gram search
  - Sharded by `library_id` with copy-on-write incremental updates (never full-cluster rebuilds on single-library scans).
  - Per-user bitsets/pointers managed by an active-user LRU + write-through cache (no hardcoded 4,096-user limit).
- **Long-Tail Ad-Hoc Queries**: Complex multi-facet filtering (year range + codec + resolution + person + genre + watched state + custom sort) and admin reporting execute directly against the normalized PostgreSQL 17 schema.

---

## 6. Unified Media Engine: Remux vs. Deterministic Transcode & Demux-at-Edge

Resolving the physical conflict between live transcode streaming, deterministic VOD playlists, and cross-user segment reuse requires separating Remux and Transcode cleanly under one CMAF `SegmentStore`:

### 6.1 Engine A: Pure-Go Natural-GOP CMAF Remux (`kernel/cmaf`)

- Zero FFmpeg, zero disk I/O.
- Parses MKV `Cues` / MP4 `moov` into a cached keyframe index, generating an exact full-duration `main.m3u8` in <1ms and muxing `.m4s` segments on demand along source GOP boundaries.
- Supports multi-audio demuxing, Dolby Vision metadata passthrough, and client-side external ASS (`JASSUB`) / PGS / VTT delivery.

### 6.2 Engine B: Deterministic Time-Grid CMAF Transcode (`kernel/ffmpeg` + `core/compute`)

- **Deterministic VOD Grid**: Transcode playlists use a fixed time grid (e.g., 4.0s per segment), allowing `main.m3u8` to be generated deterministically in 0ms from `duration_ms` before any FFmpeg process runs.
- **Pre-Roll + Exact Boundary Alignment**: Transcoding window `[k .. k+W]` decodes from the nearest source keyframe prior to `k * 4s` (short pre-roll), trims precisely at the grid boundary, and enforces IDR alignment (`-force_key_frames`) and audio sample continuity.
- **Truly Stateless & Shareable**: Segment keys are `(asset_id, media_rev, transcode_profile_hash, seg_index)`. Sequential playback and arbitrary random seek produce bit-compatible grid segments, enabling:
  - 100% cross-user segment reuse for popular content.
  - Multi-worker parallel transcoding of different windows of the same asset.
  - Elimination of stateful server-side transcode sessions and `404 hls_not_found` across replicas.

### 6.3 Continuous Seek Governance

- **Seek Debounce (80–150ms)**: Coalesce rapid scrub events within a client session so intermediate positions never spawn FFmpeg work.
- **Strict Preemption**: A new seek target immediately cancels obsolete in-flight transcode contexts for that session and releases compute slots, eliminating `429 ErrBusy`.
- **Singleflight Segment Deduplication**: Concurrent requests for the same `(asset_id, media_rev, profile_hash, seg_index)` coalesce on one compute execution via `SegmentStore`.

### 6.4 Demux-at-Edge Remote Workers (`cmd/goby-worker`)

Rather than having remote FFmpeg issue chatty HTTP Range seeks against origin containers or download whole movies into local `/tmp`:

1. **Demux-at-Edge**: DataPlane already holds the cached container keyframe index. For a transcode window `[k .. k+W]`, DataPlane reads only the required source byte range (pre-roll GOP + window GOPs, typically a few MBs) and streams a lightweight demuxed chunk directly to the selected `goby-worker` (or local transcoder).
2. **Pure Stateless Compute Function**: `goby-worker` executes `f(demuxed_window_stream, transcode_spec) -> cmaf_segments` using the exact same `kernel/ffmpeg` builder as local nodes, writing resulting `init.mp4` and `.m4s` segments directly to `SegmentStore` (or streaming them back to the caller).
3. **Real Hardware Capability Matrix**: Workers run real startup encode/decode micro-probes and advertise a matrix of `(codec, profile, bit_depth, chroma, hdr_tonemap, deinterlace)` rather than coarse boolean flags, preventing runtime GPU failures (e.g., AMD `radeonsi` `deinterlace_vaapi` vs. Vulkan YADIF, 10-bit 4:2:0 vs. 4:2:2).

### 6.5 Shared Segment Store (`platform/segcache`)

- Single interface backed by:
  - **Single-node**: Bounded in-memory LRU ring with optional local NVMe spill.
  - **Multi-node HA**: Shared object store (S3/MinIO) or consistent-hashed DataPlane memory ring.
- Any DataPlane replica can serve cached segments behind a non-sticky L7 load balancer.

---

## 7. Protocol Decoupling & Pluggable Compatibility Adapters

### 7.1 Neutral `ClientCapability` Contract

Replace Emby's `DeviceProfile` in `core/playback` with a compact, protocol-agnostic `ClientCapability` struct (supported containers, video/audio/subtitle codecs, max resolution/bitrate, HDR/DV/10-bit flags, client-side ASS/PGS support). Every API surface translates its wire profile into `ClientCapability` before invoking `PlaybackPlanner`.

### 7.2 Pluggable `CompatAdapter` Interface

```go
type CompatAdapter interface {
    Name() string
    DefaultListenAddr() string
    Handler() http.Handler
    Start(ctx context.Context) error
    Close(ctx context.Context) error
}
```

- **`internal/compat/emby` (default `:8096`)**: Case-insensitive route canonicalization, 100ns tick conversion, Emby DTO projection, `/embywebsocket` bridge, and delegation of stream/image requests to `/media/v1`. Jellyfin clients share this base with thin dialect handling.
- **`internal/compat/plex` (default `:32400`)**:
  - **Scope clarity**: Targets the full local Plex Media Server HTTP protocol (XML + JSON dual serialization, `MediaContainer`, `Hubs`, `ratingKey`, `/:/timeline`, Universal Transcode delegation to `/media/v1`), working out of the box with local-capable Plex clients (Infuse, VidHub, Kodi, local Plex Web).
  - Official Plex apps tightly coupled to `plex.tv` cloud OAuth / `*.plex.direct` discovery are explicitly separated as an optional external discovery/auth bridge rather than leaking into Core.
- **Future adapters** (`internal/compat/subsonic`, DLNA, etc.) plug into the same Core interfaces with zero Core changes.

### 7.3 Contract-First Native API & First-Party Frontends

- `docs/api/v1-openapi.yaml` and `docs/api/admin-v1-openapi.yaml` are the single source of truth; CI generates Go DTOs and `web/shared` TypeScript SDKs and fails on drift.
- `web/player` runs 100% on `/api/v1` + `/media/v1` with zero `/emby/*` dependencies.
- `web/admin` is reorganized by domain feature modules (replacing the flat 240-file `src/` directory) and consumes generated `/admin/v1` clients.

---

## 8. Phased Implementation Plan & Anti-Second-System Guardrails

To avoid "second-system effect" regressions (losing hard-won client quirks, hardware edge cases, and performance discipline), **existing protocol integration suites, AMD/GPU real-hardware transcode checks, and the 4 core scale benchmarks serve as mandatory regression gates at every milestone**:

- **M0 — Clean Skeleton, Strict `archlint` & Pure Kernel Migration**:
  - Establish the new package layout and upgraded `archlint` rules (Edge no-SQL, Core no-Compat, Kernel stdlib-only, package size caps).
  - Port and refine proven pure assets: `kernel/cmaf` (from `internal/fmp4`), `kernel/probe`, `kernel/ticket`, `kernel/ffmpeg` (incorporating validated VA-API zero-copy & Vulkan `libplacebo` matrices), and hardened OCI + `seccomp.amd.json`.
- **M1 — Normalized PG17 Schema, BlobStore, Read-Only Scanner & Sharded CQRS**:
  - Implement the ~20-table schema, `platform/blob`, `platform/storage` (`Walk`/`Stat`/`OpenRange` + `os.Root`), concurrent per-library scanner, normalized RBAC/revocations, and 5-view sharded CQRS index.
  - *Gate*: Beat current 10k cold/warm scan and 50k×2k Home/Search CPU benchmarks.
- **M2 — Unified Media Plane, Deterministic Transcode & Demux-at-Edge Worker**:
  - Implement `/media/v1` stateless ticket auth, Remux + Deterministic Time-Grid Transcoder, Seek Debounce + Strict Preemption, `SegmentStore`, `compute_workers` PG registry, and Demux-at-Edge `goby-worker`.
  - *Gate*: 100-concurrency continuous seek (local GPU + remote worker) with zero `429`, zero orphaned FFmpeg, and non-sticky L7 multi-replica playback with zero `404`.
- **M3 — Complete `/api/v1` & `/admin/v1` + Decoupled Frontends**:
  - Complete OpenAPI 3.1 specs + codegen for `web/shared`; switch `web/player` and `web/admin` to native APIs.
  - *Gate*: Full end-to-end playback, browse, search, and admin workflows with **zero** compat adapters enabled.
- **M4 — Pluggable Emby & Plex Compatibility Adapters**:
  - Re-attach thin `compat/emby` (passing existing Emby client compatibility suite) and deliver initial `compat/plex` (Auth, Libraries/Hubs, Metadata, Universal Transcode delegation, Timeline sync) verified against real Plex-compatible clients.
