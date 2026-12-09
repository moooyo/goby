# RFC: Goby Clean-Room Next-Generation Architecture

- **Status**: Proposed (Revision 2 — Emby Playback First-Class & Extensible Metadata)
- **Date**: 2026-12-09
- **Scope**: End-to-end backend, media engine, extensible metadata subsystem, storage/database, multi-node HA, protocol compatibility adapters, and first-party frontend contracts.
- **Foundational Premise**: **Pure clean-room redesign with zero legacy code or legacy data compatibility.** No backward-compatibility shims, no legacy schema/config migrations, and no structural compromises inherited from the current `internal/library` or `internal/server` monoliths. Only proven low-level kernel algorithms (pure-Go CMAF/prober, validated GPU filter matrices, hardened OCI/seccomp knowledge) are carried forward conceptually or cleanly ported.

---

## 1. Strategic Positioning & Core Axioms

### Product Positioning

1. **Emby Playback & Consumption API Is First-Class**: Real-world consumer playback experience and throughput for Emby clients (browse, library grids, series drill-down, search, `PlaybackInfo`, Direct Play, Remux/Transcode streaming, subtitles, and playstate sync) receive top performance priority. Legacy Emby admin/management/plugin APIs are explicitly **out of scope** for Core — server administration belongs exclusively to Goby's native `/admin/v1` and `web/admin`.
2. **Protocol-Neutral Core for Multi-Ecosystem Expansion**: While Emby consumption flows are first-class in performance, Core remains strictly protocol-neutral so future adapters (e.g., Plex, Subsonic) plug in cleanly without leaking protocol quirks into the domain model.
3. **Highly Extensible Metadata Management**: Metadata ingestion, multi-source scraping, field-level priority merging, manual overrides/locks, and custom/vertical domains (movies, TV, anime, music, custom collections) are modeled as a first-class, pluggable pipeline independent of media file scanning.

### Performance North Stars (CPU Overhead > Memory Overhead)

1. **Large-library ingest, rescan, and instant playability**: 100k+ items, 10k+ directories; >=95% mainstream containers probed in pure Go with zero `ffprobe` forks; media becomes playable immediately upon fast file scan while metadata enrichment runs asynchronously.
2. **Large user base catalog & playback**: No 4,096-user ceiling; 10k+ registered users and thousands of concurrent active users with p99 < 10ms on hot reads and zero cross-user cache thrashing.
3. **High-concurrency playback delivery**: Zero DB RTTs and zero filesystem `Lstat` double-checks on warm media/segment delivery; 100k+ RPS single-node CMAF delivery and linear horizontal scaling across replicas.
4. **High-concurrency continuous seek stability**: 100+ concurrent continuous scrubbers with zero `429 ErrBusy`, zero disk thrashing, zero orphaned FFmpeg processes, zero redundant pre-roll decode waste during sequential playback, and sub-second TTFS for GPU/remote transcodes.

### Six Non-Negotiable Axioms

1. **Strict protocol neutrality in Core**: Zero Emby or Plex types inside Core or PostgreSQL (`100ns ticks`, `DeviceProfile`, JSONB `users.policy`, `MediaContainer`). With all `compat/*` disabled, Goby (`/api/v1` + `/admin/v1` + `/media/v1` + `web/player` + `web/admin`) is a 100% complete media server.
2. **Causal consistency + stateless capability tickets + Read-Your-Writes**: Replace global `auth_epoch`/`catalog_epoch` linearizability and `xmin == xmax` cache fences with per-library/per-user versions, short-TTL HMAC tickets, compact distributed revocations, and write-through active user playstate.
3. **Two orthogonal CMAF-first media engines**: Pure-Go natural-GOP Remux and unified local/remote Windowed Deterministic-Grid Transcode sharing a single `SegmentStore`.
4. **Native Control / DataPlane / Compute separation**: Single-node deployment is simply all roles running in one process; no separate single-node vs. cluster code paths.
5. **Read-only media sources & out-of-DB blobs**: Media directories are strictly read-only (supporting read-only ingest of local `.nfo`, artwork, and sidecar subtitles, but never writing back to media roots); managed artwork, BIF thumbnails, extracted subtitles/fonts, and logical backups live in content-addressed blob storage.
6. **Hardened minimalist runtime preserved**: `CGO_ENABLED=0`, stdlib `net/http` routing only, direct argv `exec.CommandContext` (zero shell wrappers), rootless `read_only` OCI containers with `cap_drop: ALL` and minimal `seccomp`.

---

## 2. System Topology & Layered Dependency DAG

```mermaid
flowchart LR
  subgraph Clients["Clients & Ecosystems"]
    CE["Emby Clients (First-Class Consumption)"]
    WP["web/player & Native Apps"]
    WA["web/admin"]
    CP["Plex / Subsonic Clients (Pluggable)"]
  end

  subgraph Edge["Edge Layer (Stateless, Zero SQL, Zero Business Logic)"]
    A1["internal/compat/emby (:8096)"]
    V1["internal/api/v1 (OpenAPI 3.1)"]
    ADM["internal/api/admin (/admin/v1)"]
    A2["internal/compat/plex (:32400)"]
    MP["internal/mediaplane (In-Process Service + /media/v1)"]
  end

  subgraph Core["Protocol-Agnostic Domain Core"]
    ID["core/identity (RBAC & Revocation)"]
    CAT["core/catalog (Hot CQRS + PG Long-Tail)"]
    ING["core/ingest (Read-Only Media Scanner)"]
    META["core/metadata (Extensible Multi-Source Engine)"]
    PLAY["core/playstate (Write-Through Progress & Live Sessions)"]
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

  CE --> A1
  WP --> V1 & MP
  WA --> ADM
  CP --> A2
  A1 & A2 -.->|in-process call / signed ticket URL| MP
  A1 & V1 & ADM & A2 --> ID & CAT & PLAY & PLAN
  ADM --> ING & META
  MP --> KT & KC & COMP & SEG & SRC
  COMP --> WK & KF & KC & SEG
  WK --> KF & KC & SEG
  ING --> KP & CAT & SRC & PG
  META --> CAT & BLOB & SRC & PG
  ID & CAT & PLAY & COMP --> PG & BUS
  CAT --> BLOB
```

### Enforced Architectural Guardrails (`internal/archlint`)

- **No SQL in Edge**: `internal/api/*`, `internal/compat/*`, and `internal/mediaplane` must never import `pgx`, `database/sql`, or `internal/platform/pg`.
- **Zero Compat Leakage**: `internal/core/*`, `internal/api/*`, and `internal/mediaplane` must never import `internal/compat/*`; compat adapters must never import each other.
- **In-Process MediaPlane Delegation**: `compat/*` adapters invoke `mediaplane` as an in-process Go service (zero HTTP 302 redirects on streams/images that break TV/mobile Emby clients) and mint stateless `?ticket=` URLs directly in `PlaybackInfo`.
- **Pure Kernel**: `internal/kernel/*` may only import the Go standard library so `cmd/goby` and `cmd/goby-worker` share identical media logic.
- **Package Cohesion Budgets**: Fail CI if any single non-test Go package exceeds 40 files or 12,000 LOC.
- **Frontend Decoupling & Contract Drift**: Fail CI if `web/player` references `/emby/` or if generated Go/TypeScript DTOs drift from OpenAPI specs.

---

## 3. Data Model & Storage Architecture

### 3.1 Normalized Protocol-Agnostic PostgreSQL 17 Schema

Remove the single-connection `scanOwnership` funnel completely. All writes use concurrent PostgreSQL MVCC transactions with per-library scoping where needed.

- **Identity & Normalized RBAC** (zero JSONB `users.policy`):
  - `users (id int64 PK, username, password_hash, role, disabled, is_hidden, max_parental_rating, blocked_tags text[], max_bitrate_bps, max_active_sessions, allow_transcode, allow_download, policy_version int, created_at)`
  - `user_library_grants (user_id, library_id)` — normalized many-to-many access control.
  - `auth_sessions (id, user_id, client_name, device_id, token_hash, protocol, expires_at, revoked_at)` — shared across Native, Emby, and Plex adapters.
  - `revocations (scope, target_id, min_epoch, expires_at)` — compact revocation set synced via the event bus.
- **Catalog, Multi-Version & Media Facts**:
  - `libraries (id int64 PK, name, kind, storage_uri, metadata_profile_id, scan_cursor, updated_at)`
  - `catalog_items (id int64 PK, library_id, kind, parent_id, series_id, season_num, episode_num, title, sort_title, original_title, release_year, premiere_date, parental_rating, community_rating, added_at, updated_at)` — stable `int64` PK maps O(1) zero-alloc to Emby 32-char hex IDs and directly to Plex `ratingKey`.
  - `media_versions (id int64 PK, item_id FK, label, is_default, created_at)` — native multi-version support (maps directly to Emby `MediaSources` and Plex `Media`).
  - `media_assets (id int64 PK, version_id FK, part_index, library_id, rel_path, file_size, mtime_ns, fingerprint, container, duration_ms, bitrate_bps, media_revision int, status)` — supports multi-part/multi-disc assets; scan updates touch only changed rows without TOAST churn.
  - `media_streams (asset_id, stream_index, kind, codec, profile, bit_depth, chroma, width, height, color_transfer, dv_profile, channels, language, title, is_default, is_external, blob_key)`
  - `media_attachments (asset_id, filename, mime_type, blob_key)` — SHA-256 content-addressed deduplication for embedded ASS/SSA fonts across episodes.
  - `media_markers (asset_id, kind, start_ms, end_ms, source)` — unified intro, credits, and chapter markers in milliseconds.
- **Collections & Playlists**:
  - `collections (id int64 PK, kind [boxset|playlist], owner_user_id, visibility, title, sort_title, overview, poster_blob_key, updated_at)`
  - `collection_entries (collection_id, item_id, position)` & `collection_shares (collection_id, user_id, can_edit)`
- **Extensible Metadata & Provenance Tables** (see Section 4 for full pipeline):
  - `metadata_records (item_id, source_id, external_id, payload jsonb, fetched_at, etag, PRIMARY KEY (item_id, source_id))` — raw normalized facts per source (`local_nfo`, `tmdb`, `tvdb`, `bangumi`, `musicbrainz`, `custom_plugin`, `manual`).
  - `metadata_overrides (item_id, field_name, value jsonb, locked bool, updated_by, updated_at)` — per-field admin edits and field locks that survive all rescans and re-scrapes.
  - `catalog_metadata_view (item_id PK, overview, tagline, genres text[], tags text[], external_ids jsonb, ratings jsonb, custom_attrs jsonb, artwork jsonb, resolved_rev int)` — materialized merged projection rebuilt deterministically from `metadata_records` + priority profile + `metadata_overrides`.
  - `entities (id, kind, name, norm_name, external_ids jsonb, image_blob_key)` & `item_entities (item_id, entity_id, role, character_name, sort_order)` — normalized People, Genres, Studios, Networks, Production Companies.
- **Playstate & Cluster Registry**:
  - `user_item_state (user_id, item_id, watched, position_ms, play_count, favorite, last_played_at, PRIMARY KEY (user_id, item_id))` with covering index `(user_id, last_played_at DESC) WHERE position_ms > 0`.
  - `compute_workers` (regular table with `FILLFACTOR=50` for HOT updates): stores `worker_id`, `advertise_url`, real probed GPU capability matrix, free slots, EWMA load, and `last_heartbeat_at`.
  - **Ephemeral live playback sessions** (`GET /emby/Sessions`, WebSocket remote control) are **not stored in PostgreSQL**; each node holds its active sessions in memory and broadcasts compact summaries over the event bus.

### 3.2 Content-Addressed Blob Storage (`platform/blob`)

All binary artifacts live outside PostgreSQL in a content-addressed `BlobStore` (local sharded directory by default; S3/MinIO for multi-node HA):

- Original and on-demand resized artwork (posters, backdrops, logos, episode thumbs, person portraits)
- BIF trickplay previews
- Extracted external subtitles (ASS/PGS/VTT) and globally deduplicated ASS fonts (`Cache-Control: immutable`)
- Portable logical backup archives

### 3.3 Read-Only Storage Backend (`platform/storage`)

- Three read-only primitives: **`Walk(prefix)`** (paginated streaming enumeration friendly to POSIX and S3), **`Stat(path)`**, and **`OpenRange(path, off, len)`**, plus optional push hooks (`inotify`, S3 events, webhooks).
- **Retain `os.Root` on POSIX**: Keep Go's stdlib `os.Root` to prevent symlink escapes at negligible cost, while dropping all in-place write-back, lockfile, and per-request double-`Lstat` mutation-proof machinery.
- **Read-only local sidecar ingest**: Local `.nfo`, `poster.jpg`/`fanart.jpg`, and sidecar `.srt/.ass` files are ingested as first-class read-only inputs (`source_id = "local_nfo"` / external streams) without ever writing back to media directories.

---

## 4. Extensible Metadata Management Architecture (`core/metadata`)

Metadata management is strictly decoupled from media file scanning (`core/ingest`) and designed for long-term extensibility across movies, TV, anime, music, and user-defined domains:

1. **Two-Stage Ingest Decoupling**:
   - Stage 1 (`core/ingest`): Fast read-only walk + pure-Go probe -> writes `media_assets`/`media_streams`/`catalog_items` -> media is **immediately playable** with filename/tag baseline metadata.
   - Stage 2 (`core/metadata`): Asynchronous job pipeline resolves external IDs, fetches source records, merges fields, downloads artwork to `BlobStore`, and updates `catalog_metadata_view` + CQRS index.
2. **Pluggable Provider Architecture (In-Process + Out-of-Process HTTP/Webhook)**:
   - Uniform `MetadataProvider` interface (`Identify`, `FetchMetadata`, `FetchArtwork`, `Search`, `Capabilities`) supporting both built-in Go providers (`local_nfo`, `tmdb`, `musicbrainz`, `opensubtitles`) and **out-of-process HTTP/JSON providers** (e.g., Bangumi, AniDB, TVDB, Douban, custom enterprise scrapers) without recompiling Goby.
   - Provider calls run through centralized rate limiting, response caching, circuit breaking, and structured diagnostics.
3. **Provenance-Tracked Multi-Source Merging & Field Locking**:
   - Each library binds to a configurable **Metadata Profile** declaring per-field source priority (e.g., `title: [manual, bangumi, tmdb, local_nfo]`, `rating: [tmdb, imdb, bangumi]`, `artwork: [manual, local_sidecar, tmdb]`, `language_fallback: ["zh-CN", "ja-JP", "en-US"]`).
   - Because raw per-source records are preserved in `metadata_records`, changing a library's priority order or adding a new provider **re-materializes `catalog_metadata_view` locally in milliseconds with zero external API re-fetches**, while `metadata_overrides` (manual edits & field locks) always win.
4. **Structured Core + Typed Extensible Attributes**:
   - Filter/sort-critical fields (`title`, `sort_title`, `premiere_date`, `parental_rating`, `community_rating`, `entities`) stay normalized for fast indexing; domain-specific extensions (anime staff/studios, multi-source ratings, custom tags, extra external IDs) live in validated `custom_attrs` / `ratings` / `external_ids` columns and pass cleanly through `/api/v1` and `/admin/v1`.

---

## 5. Consistency Model, Dual-Track CQRS & Zero-Copy Emby Projection

### 5.1 Stateless Media Plane Auth (`/media/v1` & In-Process Emby Calls)

1. **1-RTT session bootstrap**: `/api/v1/playback/sessions`, `/emby/Items/{id}/PlaybackInfo`, and Plex Universal Transcode execute full RBAC + `PlaybackPlanner` once and mint short-TTL (5–15 min) HMAC-SHA256 `CapabilityTicket` URLs (`user_id, session_id, asset_id, media_rev, policy_ver, allowed_prefix, exp`, supporting cluster key-epoch rotation).
2. **Zero-DB hot delivery**: Both `/media/v1` HTTP routes and in-process calls from `compat/emby` verify the ticket in memory and check the local revocation table (synced within ~100ms via the event bus). Valid requests hit `sendfile(2)` or `SegmentStore` directly with **zero DB queries and zero `Lstat` double-checks**.

### 5.2 Expanded Hot CQRS + Long-Tail PostgreSQL

Because Emby consumption traffic is first-class, the sharded copy-on-write CQRS index covers **~95% of deterministic Emby + Native read traffic**:

- **In-Memory Sharded CQRS Index (sharded by `library_id`, active-user LRU with no 4,096 ceiling)**:
  1. Home aggregation (`Views`, `Resume`, `NextUp`, `Latest`)
  2. Single-library standard-sort grids (`SortName`, `DateCreated`, `PremiereDate`, `CommunityRating`)
  3. Series/Season/Episode tree drill-down + **O(1) Euler-Tour `UnplayedItemCount` & `PlayedPercentage`**
  4. Prefix & EN/CJK N-gram search
- **Long-Tail Ad-Hoc Queries**: Arbitrary multi-facet combinations (year range + codec + resolution + person + genre + watched filter) and admin reports execute directly against normalized PostgreSQL 17 indexes.

### 5.3 Zero-Redundancy Projection for Emby (`ItemSummary` vs `ItemDetail`)

- `core/catalog` separates ultra-compact **`ItemSummary`** (resident in CQRS RAM) from **`ItemDetail`** (on-demand hydration of `catalog_metadata_view` and `media_streams`).
- `compat/emby` inspects the incoming `Fields=` parameter to select `ItemSummary` or `ItemDetail` and streams Emby JSON directly from the compact struct — eliminating unnecessary DB joins and intermediate DTO allocations.

### 5.4 Write-Through Read-Your-Writes for Playstate

- **Regular `TimeUpdate` heartbeats**: Update in-memory user state **synchronously** (so exiting playback immediately updates `Resume`/`NextUp`) and coalesce into 5–10s batched `UNNEST` flushes to PostgreSQL (preserving ultra-low PG CPU under 1,000+ concurrent seeks).
- **Critical state transitions** (`Stopped`, `MarkPlayed`, `MarkFavorite`): Persist immediately to PostgreSQL, update local in-memory user state synchronously, and broadcast to peer replicas via the event bus. Optional L7 soft affinity by `user_id` guarantees seamless Read-Your-Writes while allowing instant failover.
- No single-row `notification_journal_state` lock; notifications consume lock-free async event streams.

---

## 6. Unified Media Engine: Windowed Deterministic Transcode & Demux-at-Edge

### 6.1 Engine A: Pure-Go Natural-GOP CMAF Remux (`kernel/cmaf`)

- Zero FFmpeg, zero disk I/O.
- Parses MKV `Cues` / MP4 `moov` into a cached keyframe index, generating an exact full-duration `main.m3u8` in <1ms and muxing `.m4s` segments on demand along source GOP boundaries.
- Supports multi-audio demuxing, Dolby Vision passthrough, and client-side external ASS (`JASSUB`) / PGS / VTT delivery.

### 6.2 Engine B: Windowed Deterministic-Grid CMAF Transcode (`kernel/ffmpeg` + `core/compute`)

To achieve both **zero wasted pre-roll CPU on sequential playback** and **stateless, shareable, deterministic VOD playlists**:

- **Deterministic 4s VOD Grid**: `main.m3u8` is generated deterministically in 0ms from `duration_ms` on a fixed 4.0s grid.
- **Windowed Continuous-Stream Execution**:
  - During sequential playback, one FFmpeg process streams continuously forward along `-force_key_frames` 4.0s grid boundaries — **zero repeated pre-roll decoding, 100% encode efficiency**.
  - On random Seek outside the active window, the obsolete process is immediately preempted and a single short pre-roll from the nearest preceding source keyframe aligns the new target grid boundary before streaming forward again.
  - Every emitted 4s segment is stored under `(asset_id, media_rev, transcode_profile_hash, seg_index)` in `SegmentStore`, enabling **100% cross-user segment reuse** and **multi-worker parallel window transcoding** without stateful `hlsSession` pinning.
- **Thin Progressive Fallback**: Legacy Emby clients requesting progressive streams or explicit `StartTimeTicks` streams reuse the exact same `kernel/ffmpeg` builder without spawning a separate transcode engine.

### 6.3 Continuous Seek Governance

- **Seek Debounce (80–150ms)**: Coalesce rapid scrub events per playback session before dispatching compute.
- **Strict Preemption**: New seek targets immediately cancel obsolete in-flight transcodes and free compute slots, eliminating `429 ErrBusy`.
- **Singleflight Segment Deduplication**: Concurrent requests for the same segment key share one execution via `SegmentStore`.

### 6.4 Demux-at-Edge Remote Workers (`cmd/goby-worker`)

1. **Demux-at-Edge**: Using its cached container keyframe index, DataPlane reads only the target window byte range (1 pre-roll GOP + window GOPs) and streams a lightweight demuxed chunk directly to `goby-worker` (eliminating chatty FFmpeg HTTP Range seeks and whole-file `/tmp` staging).
2. **Pure Stateless Compute Function**: `goby-worker` executes `f(demuxed_window_stream, transcode_spec) -> cmaf_segments` via the shared `kernel/ffmpeg` builder and publishes segments to `SegmentStore` (or streams them back).
3. **Real Hardware Capability Matrix**: Startup micro-probes advertise an exact `(codec, profile, bit_depth, chroma, hdr_tonemap, deinterlace)` matrix rather than coarse booleans (handling nuances like AMD `radeonsi` `deinterlace_vaapi` -> Vulkan YADIF and 10-bit 4:2:0 vs 4:2:2).

### 6.5 Shared Segment Store (`platform/segcache`)

- Single interface backed by a bounded in-memory LRU ring (optional local NVMe spill) on single-node, or S3/MinIO / consistent-hashed DataPlane memory ring on HA clusters. Non-sticky L7 load balancers serve segments from any replica with zero `404 hls_not_found`.

---

## 7. Protocol Decoupling & Pluggable Compatibility Adapters

### 7.1 Neutral `ClientCapability` Contract

`core/playback` accepts only a compact, protocol-agnostic `ClientCapability` (containers, video/audio/subtitle codecs, max resolution/bitrate, HDR/DV/10-bit flags, client ASS/PGS support). Emby `DeviceProfile`, Plex profile headers, and `/api/v1` capability payloads translate into `ClientCapability` at the Edge boundary.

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

- **`internal/compat/emby` (default `:8096`, First-Class Consumption Surface)**:
  - Covers consumer login/session auth, Views/Home/Latest/NextUp/Resume/Items/Seasons/Episodes/Search/Collections/Genres/People, `PlaybackInfo`, Direct Play / HLS / Progressive / Subtitles / Images (in-process `mediaplane` delegation), `Sessions/Playing/*` playstate sync, and `/embywebsocket` live session status.
  - Explicitly omits legacy Emby server-admin/plugin endpoints (managed exclusively via `/admin/v1`).
- **`internal/compat/plex` (default `:32400`, Pluggable)**:
  - Implements the local Plex Media Server HTTP protocol (XML + JSON dual serialization, `MediaContainer`, `Hubs`, `ratingKey`, `/:/timeline`, Universal Transcode delegated to `mediaplane`), working out of the box with local-capable Plex clients (Infuse, VidHub, Kodi, local Plex Web).
  - Official Plex cloud OAuth / `*.plex.direct` discovery is kept strictly outside Core as an optional external bridge.
- **Future adapters** (`internal/compat/subsonic`, DLNA, etc.) plug into the same Core interfaces with zero Core modifications.

### 7.3 Contract-First Native API & First-Party Frontends

- `docs/api/v1-openapi.yaml` and `docs/api/admin-v1-openapi.yaml` are the single source of truth; CI generates Go DTOs and `web/shared` TypeScript SDKs and fails on drift.
- `web/player` runs 100% on `/api/v1` + `/media/v1` with zero `/emby/*` dependencies.
- `web/admin` is organized by domain feature modules and serves as the sole administration UI (including Metadata Profiles, provider plugins, field overrides/locks, and worker fleet management).

---

## 8. Clean-Room Implementation Plan & Regression Gates

Because there is **zero legacy code or data compatibility requirement**, implementation starts from a clean module skeleton rather than refactoring the old 333k-LOC monolith in place. To avoid "second-system effect" regressions, **real client playback tests (Emby + Native), real AMD/GPU hardware transcode tests, and the 4 core scale benchmarks serve as mandatory acceptance gates at every milestone**:

- **M0 — Clean Skeleton, Strict `archlint` & Pure Kernel**:
  - Stand up the layered directory tree, strict `archlint` rules, and stdlib-only `kernel/{probe,cmaf,ffmpeg,ticket}` + hardened OCI/`seccomp.amd.json`.
- **M1 — Normalized PG17 Schema, BlobStore, Fast Read-Only Scanner & Hot CQRS**:
  - Implement normalized tables, `platform/blob`, `platform/storage` (`Walk`/`Stat`/`OpenRange` + `os.Root`), concurrent per-library scanner, normalized RBAC/revocations, and expanded sharded CQRS index (`ItemSummary`/`ItemDetail`, Euler-Tour counts).
  - *Gate*: Beat current 10k cold/warm scan and 50k×2k Home/Grid/Drill-down/Search CPU benchmarks.
- **M2 — Unified Media Plane, Windowed Deterministic Transcode & Demux-at-Edge Worker**:
  - Implement in-process `mediaplane` + `/media/v1`, Pure-Go Remux, Windowed Deterministic-Grid Transcoder, Seek Debounce + Strict Preemption, `SegmentStore`, `compute_workers` PG registry, and Demux-at-Edge `goby-worker`.
  - *Gate*: 100-concurrency continuous seek (local GPU + remote worker) with zero `429`, zero orphaned FFmpeg, zero sequential pre-roll waste, and non-sticky L7 multi-replica playback with zero `404`.
- **M3 — Extensible Metadata Engine, Complete `/api/v1` & `/admin/v1`, Decoupled Frontends**:
  - Implement multi-source `core/metadata` (local NFO/sidecar + built-in & external HTTP providers + per-field priority profiles & locks), OpenAPI codegen for `web/shared`, and full `web/player` + `web/admin`.
  - *Gate*: Full ingest -> play -> async metadata scrape -> field override -> re-materialize loop with zero compat adapters enabled.
- **M4 — First-Class Emby Playback Adapter & Pluggable Plex Adapter**:
  - Deliver ultra-thin, zero-copy `compat/emby` consumption surface (verified with real Emby clients and full playback/seek/subtitle/browse scale suite) followed by `compat/plex` local protocol adapter.
