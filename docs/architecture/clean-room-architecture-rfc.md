# Goby Clean-Room Architecture Specification (Final RFC)

- **Status**: Implemented & Live on `main` (Clean-Room Specification v1.3 — Post-P0–P3 Architecture)
- **Date**: 2026-12-10
- **Foundational Premise**: **Pure clean-room architecture with zero legacy code or legacy data compatibility.** No backward-compatibility shims, no legacy schema or environment-variable migrations, and no structural compromises inherited from the original monoliths. Only proven low-level kernel algorithms (pure-Go CMAF/MPEG-TS/prober, validated GPU filter matrices, hardened OCI/seccomp practices) are carried forward cleanly.

---

## 1. Strategic Positioning, Objectives & Axioms

### 1.1 Product Positioning

1. **Emby Playback & Consumption API Is First-Class**: Real-world consumer throughput, latency, and compatibility for Emby playback clients (browse, library grids, series drill-down, search, `PlaybackInfo`, Direct Play, Remux/Hybrid/Transcode streaming, subtitles, and playstate sync) are the primary optimization targets. Legacy Emby server-administration, user-management, and plugin APIs are explicitly **out of scope** — administration belongs exclusively to Goby's native `/admin/v1` and `web/admin`.
2. **Protocol-Neutral Core for Multi-Ecosystem Expansion**: Core domain models, storage schemas, and media engines remain strictly protocol-neutral so additional protocol adapters (`compat/plex`, `compat/subsonic`, DLNA, etc.) plug in cleanly without leaking protocol quirks into Core.
3. **Self-Owned Canonical Metadata + Extensible Codecs**: No runtime plugin system and no complex multi-source provenance merge database. Goby defines and owns one clean canonical metadata format (`goby.meta.v1`), while supporting extensible stateless importers and exporters (Goby native, Emby/Kodi NFO, Plex metadata, built-in scrapers, and future formats).

### 1.2 Four Core Performance North Stars (CPU Overhead > Memory Overhead)

| North Star | Target |
| --- | --- |
| **1. Large-Library Ingest, Rescan & Instant Playability** | 100k+ items, 10k+ directories; >=95% mainstream containers probed in pure Go with zero `ffprobe` forks; media becomes playable immediately after fast read-only scan while metadata/subtitle enrichment runs asynchronously. |
| **2. Large-User-Base Catalog & Playback** | Zero 4,096-user ceiling; 10k+ registered users and thousands of concurrent active users with p99 < 10ms on hot reads, zero cross-user cache invalidation storms, and immediate Read-Your-Writes on playstate transitions. |
| **3. High-Concurrency Playback Delivery** | Zero PostgreSQL RTTs and zero filesystem `Lstat` double-checks on warm media/segment delivery; 100k+ RPS single-node CMAF delivery; linear horizontal scaling across identical stateless nodes behind non-sticky L7 load balancers. |
| **4. High-Concurrency Continuous Seek Stability** | Same-session continuous scrubbing yields **zero `429 ErrBusy`**, zero disk thrashing, zero orphaned FFmpeg processes, zero redundant pre-roll decode waste during sequential playback, and sub-second TTFS for GPU and remote worker transcodes. |

### 1.3 Seven Non-Negotiable Architectural Axioms

1. **Homogeneous Stateless Server Nodes**: No `control` vs. `dataplane` role split. Every `goby` instance is identical, serving APIs, in-process MediaPlane delivery, local CQRS reads, and background jobs claimed from PostgreSQL via `FOR UPDATE SKIP LOCKED`. Single-node deployment is simply `replicas = 1`.
2. **Strict Protocol Neutrality in Core**: Zero Emby or Plex concepts (`100ns ticks`, `DeviceProfile`, JSONB `users.policy`, `MediaContainer`) inside Core packages or PostgreSQL tables. With all `compat/*` adapters disabled, Goby (`/api/v1` + `/admin/v1` + `/media/v1` + `web/player` + `web/admin`) is a 100% complete media server.
3. **Causal Consistency + Stateless Capability Tickets + Write-Through Read-Your-Writes**: No global `auth_epoch`/`catalog_epoch` sequences and no `pg_snapshot_xmin == pg_snapshot_xmax` cache fences. Hot playback delivery validates short-TTL HMAC tickets in memory against a compact event-driven revocation table.
4. **Tiered CMAF-First Media Pipeline (with Pure-Go MPEG-TS Legacy TV Fast Path)**: Four clean tiers under one media engine: Direct Play -> Pure-Go CMAF / MPEG-TS Remux (backed by persistent precomputed `goby.idx.v1` container indices) -> Demuxed Hybrid (Pure-Go Video Copy + Audio-Only Transcode) -> Progressive Chunked Deterministic-Grid CMAF Transcode (`4.0s` GOP + `500ms` progressive `moof+mdat` chunks, identical locally and on remote `goby-worker`).
5. **Four-Layer Identity / Ordering / Asset / Playable-Segment Separation**: Separate canonical media works (`catalog_items` + `catalog_item_external_ids`), switchable episode display orderings (`catalog_orderings`), physical multi-version/multi-part assets (`media_versions -> media_assets`), and logical playback windows (`playable_segments`) so multi-episode single files (`S01E01-E02`), multi-disc sets, re-ripping, path moves, and transactional lossless Merge/Split never corrupt user watch history.
6. **Read-Only Media Roots & Content-Addressed Out-of-DB Blobs**: Media directories are strictly read-only (supporting read-only ingest of local metadata/NFO, artwork, and sidecar subtitles without ever writing back). Managed artwork, precomputed `goby.idx.v1` indices, BIF previews, extracted subtitles, deduplicated ASS fonts, and exported archives live in content-addressed `BlobStore` with atomic write-before-commit and Mark-and-Sweep GC.
7. **Minimalist Hardened Runtime Preserved**: `CGO_ENABLED=0` pure Go server/worker control planes, stdlib `net/http` routing only, direct argv `exec.CommandContext` (zero shell wrappers), a memory-safe **Rust** resident GPU helper (`cmd/goby-gpu-helper`, 631 KB stripped) communicating over framed `helperwire` pipes, and rootless `read_only` OCI containers with `cap_drop: ALL` and minimal `seccomp`.

---

## 2. System Topology & Layered Dependency DAG

### 2.1 Minimalist 3-Component Runtime Topology

```text
                         +------------------------------------+
                         |   L7 Reverse Proxy / Load Balancer |
                         | (Optional soft affinity by user_id)|
                         +-----------------+------------------+
                                           |
               +---------------------------+---------------------------+
               |                                                       |
               v                                                       v
+------------------------------+                        +------------------------------+
|  goby Node 1 (Homogeneous)   |                        |  goby Node N (Homogeneous)   |
|  - compat/emby (:8096)       |                        |  - compat/emby (:8096)       |
|  - api/v1, admin, media/v1   |                        |  - api/v1, admin, media/v1   |
|  - compat/plex (:32400) opt. |                        |  - compat/plex (:32400) opt. |
|  - In-Process MediaPlane     |                        |  - In-Process MediaPlane     |
|  - Sharded CQRS Index        |                        |  - Sharded CQRS Index        |
|  - SKIP LOCKED Job Runner    |                        |  - SKIP LOCKED Job Runner    |
+------+---------------+-------+                        +-------+---------------+------+
       |               |                                        |               |
       |               +-------------------+--------------------+               |
       |                                   |                                    |
       v                                   v                                    v
+------------------+    +-----------------------------------+    +------------------------------+
|  PostgreSQL 17   |    |  Shared Storage Substrates        |    |  goby-worker Pool (Optional) |
|  - ~20 Norm Tbls |    |  - BlobStore (Local CAS / S3)     |    |  - Pure Stateless Compute    |
|  - Job Queue     |    |  - SegmentStore (RAM/NVMe / S3)   |    |  - VA-API/NVENC/QSV/Vulkan   |
|  - LISTEN/NOTIFY |    |  - Media Roots (Read-Only)        |    |  - Demux-at-Edge Chunk In    |
+------------------+    +-----------------------------------+    +------------------------------+
```

- **Single-node deployment**: PostgreSQL 17 + 1× `goby` (local CAS `BlobStore`, in-memory `SegmentStore`, local GPU/CPU transcode). Zero extra sidecars.
- **Multi-node HA deployment**: PostgreSQL 17 + N× homogeneous `goby` + S3/MinIO (`BlobStore` & `SegmentStore`) + optional M× `goby-worker` GPU pool. Zero leader single point of failure, zero control/dataplane split routing.

### 2.2 Strict Package Layering & Dependency DAG

```mermaid
flowchart TB
  subgraph Cmd["cmd/ (Thin Entrypoints & Resident GPU Engine)"]
    CG["cmd/goby"]
    CW["cmd/goby-worker"]
    GH["cmd/goby-gpu-helper (Rust/libav)"]
  end

  subgraph Edge["Edge Layer (Stateless Transport, Zero SQL, Zero Business Logic)"]
    EMBY["internal/compat/emby (First-Class Consumption)"]
    PLEX["internal/compat/plex (Pluggable)"]
    V1["internal/api/v1 (OpenAPI 3.1)"]
    ADM["internal/api/admin (/admin/v1)"]
    MP["internal/mediaplane (In-Process Service + /media/v1 + Imaging)"]
  end

  subgraph Core["Protocol-Agnostic Domain Core"]
    ID["core/identity"]
    CAT["core/catalog (Compact CQRS + Identity Graph)"]
    ING["core/ingest"]
    META["core/metadata (Canonical Format + Importers/Exporters)"]
    PLAY["core/playstate"]
    PLAN["core/playback"]
    COMP["core/compute"]
    JOBS["core/jobs"]
  end

  subgraph Kernel["Pure Media & Format Kernel (Stdlib Only)"]
    KP["kernel/probe"]
    KC["kernel/cmaf (+ goby.idx.v1)"]
    KTS["kernel/mpegts (Pure-Go TS Muxer)"]
    KF["kernel/ffmpeg"]
    KT["kernel/ticket (+ b1. Blob Tickets)"]
    KH["kernel/idcodec"]
    KM["kernel/metacodec (goby.meta.v1 / Emby NFO / Plex)"]
  end

  subgraph Platform["Infrastructure Adapters"]
    PG["platform/pg"]
    BUS["platform/bus (PG LISTEN/NOTIFY or NATS)"]
    CLU["platform/cluster (Consistent-Hash Ring + Circuit Breaker)"]
    BLOB["platform/blob (Local CAS / S3)"]
    SEG["platform/segcache (RAM / NVMe / S3 / PeerStore)"]
    SRC["platform/storage (POSIX os.Root / S3 / WebDAV)"]
  end

  CG --> EMBY & PLEX & V1 & ADM & MP & JOBS & CLU
  CW --> KF & KC & SEG & GH
  EMBY & PLEX -.->|in-process call / signed ticket| MP
  EMBY & PLEX & V1 & ADM --> ID & CAT & PLAY & PLAN
  ADM --> ING & META & JOBS
  MP --> KT & KC & KTS & COMP & SEG & SRC & BLOB
  COMP --> KF & KC & SEG & PG
  ING --> KP & CAT & SRC & JOBS & PG
  META --> KM & CAT & BLOB & SRC & JOBS & PG
  CAT & ID & PLAY & JOBS --> PG & BUS
  CAT --> BLOB
  SEG --> CLU
```

### 2.3 Enforced `internal/archlint` Guardrails

- **No SQL in Edge**: `internal/api/*`, `internal/compat/*`, and `internal/mediaplane` must never import `pgx`, `database/sql`, or `internal/platform/pg`.
- **Zero Compat Leakage**: `internal/core/*`, `internal/api/*`, and `internal/mediaplane` must never import `internal/compat/*`; compat adapters must never import each other.
- **Pure Kernel**: `internal/kernel/*` (including `kernel/metacodec`) may import only the Go standard library so media processing and metadata codecs remain pure, fast, and trivially testable.
- **Acyclic Core DAG**: `core/playback` is pure decision logic with zero DB imports; `core/ingest` never imports online scrapers; `core/playstate` never imports `core/ingest`.
- **Package Cohesion Budgets**: Fail CI if any non-test Go package exceeds **40 files** or **12,000 LOC**.
- **Contract & Frontend Purity**: Fail CI if `web/player` contains any `/emby/` reference or if generated Go/TypeScript DTOs drift from `docs/api/v1-openapi.yaml` and `docs/api/admin-v1-openapi.yaml`.

---

## 3. Data Model & Storage Substrates

### 3.1 Normalized PostgreSQL 17 Schema (23 Focused Tables, Migrations `0001`–`0004`)

All writes use standard concurrent PostgreSQL MVCC transactions. The legacy single-connection `scanOwnership` funnel and `notification_journal_state` single-row lock are permanently eliminated.

#### A. Identity, Normalized RBAC & Revocations (4 Tables)
- `users (id int64 PK, username unique, password_hash, role, disabled, max_parental_rating, blocked_tags text[], max_bitrate_bps, max_active_sessions, allow_transcode, allow_download, ui_prefs jsonb, policy_version int, created_at, updated_at)` — protocol-specific login UX preferences (such as login-picker visibility) live in `ui_prefs` rather than polluting core RBAC columns.
- `user_library_grants (user_id, library_id, PRIMARY KEY (user_id, library_id))`
- `auth_sessions (id int64 PK, user_id FK, client_name, device_id, token_hash unique, protocol, expires_at, revoked_at, last_seen_at)`
- `revocations (id bigserial PK, scope [user|session|policy], target_id int64, min_epoch int, expires_at)` — compact revocation table broadcast immediately over the event bus.

#### B. Libraries, Stable Works, Switchable Orderings, Multi-Version Assets & Playable Segments (10 Tables)
- `libraries (id int64 PK, name, kind [movie|tv|music|mixed], storage_uri, default_ordering_scheme, metadata_config jsonb, scan_cursor, updated_at)`
- `catalog_items (id int64 PK, library_id FK, kind [movie|series|season|episode|album|track|other], canonical_key unique nullable, title, sort_title, original_title, release_year, premiere_date, parental_rating, community_rating, added_at, updated_at)`
  - Stable `int64` PK encodes O(1) stack-allocated into 32-char hex IDs for Emby (`kernel/idcodec`) and serves directly as Plex `ratingKey` with zero mapping tables.
  - `user_item_state` binds exclusively to `catalog_items.id`, so replacing a 1080p file with a 4K REMUX, moving directories, re-importing metadata, or executing transactional lossless **Merge / Split** (`POST /admin/v1/items/merge`, `POST /admin/v1/items/{itemId}/split`) preserves 100% of watch history.
- `catalog_item_external_ids (item_id FK, provider, ext_id, PRIMARY KEY (item_id, provider))` — normalized O(1) lookup index (`(provider, ext_id, item_id)`) for TMDB/IMDB/TVDB/AniDB/MusicBrainz identity resolution and deduplication.
- `catalog_orderings (item_id FK, scheme [aired|dvd|absolute|custom], parent_id FK nullable, series_id FK nullable, group_num int, item_num int, PRIMARY KEY (item_id, scheme))`
  - Decouples display ordering from canonical work identity, allowing lossless switching between Aired, DVD, Absolute, and custom episode groupings.
- `media_versions (id int64 PK, item_id FK, label, is_default, created_at)` — native multi-version model mapping directly to Emby `MediaSources` and Plex `Media`.
- `media_assets (id int64 PK, version_id FK, part_index int, library_id FK, rel_path, file_size, mtime_ns, fingerprint, container, duration_ms, bitrate_bps, media_revision int, status [active|missing], probe_source [native|ffprobe], index_blob_key, index_version, UNIQUE (library_id, rel_path))` — supports multi-disc/multi-part assets and references precomputed `goby.idx.v1` container indices stored in `BlobStore` (protected by Mark-and-Sweep GC); scan writes touch only changed rows with zero JSONB TOAST churn.
- `playable_segments (version_id FK, part_index int, asset_id FK, start_ms bigint, end_ms bigint, playlist_ref text, PRIMARY KEY (version_id, part_index))` — decouples logical playable windows from physical files so multi-episode single files (`S01E01-E02.mkv`), multi-disc sets, and disc playlists share one physical `media_assets` row with exact `[start_ms, end_ms)` windows.
- `media_streams (asset_id FK, stream_index int, kind [video|audio|subtitle], codec, profile, bit_depth, chroma, width, height, color_space, color_transfer, dv_profile, channels, channel_layout, sample_rate, language, title, is_default, is_forced, is_external, blob_key, PRIMARY KEY (asset_id, stream_index))`
- `media_attachments (asset_id FK, filename, mime_type, blob_key, PRIMARY KEY (asset_id, filename))` — SHA-256 content-addressed deduplication for embedded ASS/SSA fonts across episodes.
- `media_markers (asset_id FK, kind [intro|credits|chapter|recap], start_ms, end_ms, title, source, PRIMARY KEY (asset_id, kind, start_ms))`

#### C. Collections & Playlists (3 Tables)
- `collections (id int64 PK, kind [boxset|playlist], owner_user_id FK nullable, visibility [private|shared|public], title, sort_title, overview, poster_blob_key, updated_at)`
- `collection_entries (collection_id FK, item_id FK, position int, added_at, PRIMARY KEY (collection_id, item_id, position))`
- `collection_shares (collection_id FK, user_id FK, can_edit bool, PRIMARY KEY (collection_id, user_id))`

#### D. Canonical Metadata & Entities (3 Tables)
- `catalog_metadata (item_id PK FK, format_version int, overview, tagline, studio_names text[], genres text[], tags text[], external_ids jsonb, ratings jsonb, artwork jsonb, extra jsonb, locked_fields text[], updated_at)`
  - Single canonical source of truth for rich item metadata; `locked_fields` protects admin-edited fields from being overwritten on re-import or re-scrape; `extra` holds optional domain-specific extensions without schema churn.
- `entities (id int64 PK, kind [person|genre|studio|network|tag], name, norm_name, external_ids jsonb, image_blob_key, UNIQUE (kind, norm_name))`
- `item_entities (item_id FK, entity_id FK, role, character_name, sort_order, PRIMARY KEY (item_id, entity_id, role, sort_order))`

#### E. Playstate, Distributed Job Queue & Compute Registry (3 Tables)
- `user_item_state (user_id FK, item_id FK, watched bool, position_ms bigint, play_count int, favorite bool, last_played_at timestamptz, PRIMARY KEY (user_id, item_id))`
  - Covering index `(user_id, last_played_at DESC) INCLUDE (item_id, position_ms) WHERE position_ms > 0 AND NOT watched` for instant Resume hydration.
- `jobs (id bigserial PK, kind text, resource_key text, priority smallint, state [queued|running|done|failed], payload jsonb, attempts int, max_attempts int, run_after timestamptz, lease_owner text, lease_until timestamptz, created_at, updated_at)`
  - Partial unique index `(kind, resource_key) WHERE state IN ('queued', 'running')` for natural deduplication; claimed concurrently across homogeneous `goby` nodes via `FOR UPDATE SKIP LOCKED`.
  - **PostgreSQL Workload Isolation**: Foreground API/playback traffic and background `jobs` use strictly isolated connection pools; `jobs` runners wake via `LISTEN/NOTIFY` events (no high-frequency empty polling); `compute_workers` heartbeats run at 10–15s intervals; `platform/bus` remains abstract so very large clusters can swap in NATS without changing Core.
- `compute_workers (worker_id text PK, advertise_url text, capabilities jsonb, encode_slots int, free_slots int, ewma_load real, draining bool, last_heartbeat_at timestamptz)` with `FILLFACTOR=50` for HOT updates.
- **Ephemeral Active Playback Observation vs. Protocol Remote Control**: Core (`core/playstate`) maintains only a minimal read-only active-playback observation table in memory + event bus (who is playing what, tier, position — used for concurrency enforcement and Admin observability). Bidirectional Emby remote-control signaling and device capability announcements live strictly inside `internal/compat/emby` over the event bus and never enter Core.

### 3.2 Content-Addressed BlobStore (`platform/blob`) & Safe GC

- All binary assets (original/resized artwork, BIF trickplay files, extracted subtitles, deduplicated ASS fonts, exported metadata/backup archives) are keyed by SHA-256 (`blob_key`) in local sharded directories (single-node) or S3/MinIO (HA).
- **Atomic Write Ordering**: Always write and persist the blob to `BlobStore` **before** committing its `blob_key` reference in PostgreSQL — dangling pointers are impossible.
- **Safe Garbage Collection**: Low-priority `jobs` task (`kind = 'blob_gc'`) performs periodic Mark-and-Sweep, collecting all referenced `blob_key`s from PostgreSQL and deleting only unreferenced blobs older than a **7-day grace window**. Zero real-time reference-count locks and zero risk of deleting shared fonts mid-transaction.

### 3.3 Read-Only Media Storage (`platform/storage`)

- Unified read-only interface:
  - `Walk(ctx, prefix, cursor) -> Stream[FileEntry]` (paginated streaming enumeration equally fast on POSIX and S3)
  - `Stat(ctx, relPath) -> FileInfo`
  - `OpenRange(ctx, relPath, offset, length) -> io.ReadCloser`
  - Optional push-event subscriptions (`inotify`, S3 events, webhooks).
- **POSIX Security Without Mutation-Proof Bloat**: Retain Go stdlib `os.Root` to prevent symlink escape attacks at negligible cost, while completely removing in-place write-back, lock files, `RootTopologyCapture`, and per-request double-`Lstat` checks.
- **Read-Only Local Sidecars**: Local `.goby.json`, Emby/Kodi `.nfo`, `poster.jpg`/`fanart.jpg`, and `.srt`/`.ass` sidecars are ingested read-only without ever writing back to media roots.

---

## 4. Canonical Metadata Format & Extensible Importers/Exporters (`kernel/metacodec` & `core/metadata`)

Instead of a heavyweight runtime plugin host or multi-source merge engine, Goby maintains **one clean self-owned format (`goby.meta.v1`)** and pushes all format interoperability into pure, stateless codecs:

```mermaid
flowchart LR
  subgraph Import["Stateless Importers (Decode -> Canonical)"]
    I1["Goby Native (.goby.json)"]
    I2["Emby / Kodi NFO (.nfo)"]
    I3["Plex Metadata (XML / JSON)"]
    I4["Built-in Scrapers (TMDB / MusicBrainz)"]
    I5["Future Formats ..."]
  end

  subgraph Core["Single Source of Truth"]
    CM["catalog_items + catalog_metadata (goby.meta.v1 + locked_fields) + entities"]
  end

  subgraph Export["Stateless Exporters (Canonical -> Target)"]
    E1["Goby Native Archive (.goby.meta.tar.zst)"]
    E2["Emby / Kodi NFO Bundle"]
    E3["Plex Export Bundle"]
    E4["Future Formats ..."]
  end

  I1 & I2 & I3 & I4 & I5 --> CM
  CM --> E1 & E2 & E3 & E4
```

### 4.1 Two-Stage Ingest Decoupling

1. **Stage 1 — Fast Scan & Immediate Playability (`core/ingest`)**: Concurrent per-library `Walk` compares `(rel_path, file_size, mtime_ns)` to skip unchanged files. Changed files run pure-Go `kernel/probe` (falling back to `ffprobe` only for exotic containers), match canonical work identity (grouping multi-version files under one `catalog_item`), and write `media_assets` + `media_streams`. Media is **playable immediately**.
2. **Stage 2 — Asynchronous Metadata & Asset Enrichment (`core/metadata` + `core/jobs`)**: Queues independent `jobs` to import local sidecar metadata (`.goby.json` / Emby `.nfo` / Plex metadata), run optional built-in online scrapers (TMDB, MusicBrainz), store artwork in `BlobStore`, run single-pass embedded subtitle/font extraction, and generate BIF/intro/credits markers.

### 4.2 Pure `MetadataCodec` Contracts (`kernel/metacodec`)

- **`goby.meta.v1`**: Versioned, human-readable JSON schema covering canonical work identity, display orderings, core bibliographic fields, external IDs, ratings, entities (cast/crew/genres/studios), artwork references, and optional `extra` map.
- **Stateless Importers**: Implement `Decode(r io.Reader) (CanonicalMetadata, error)` (pure stdlib in `kernel/metacodec`). Applying imported metadata into `catalog_metadata` automatically respects `locked_fields` so manual admin edits are never overwritten.
- **Stateless Exporters**: Implement `Encode(w io.Writer, doc CanonicalMetadata) error`. Exports always produce portable archives or write into an explicit export directory — **never mutating read-only media source directories**.
- **Built-in Scrapers & Admin API**: Built-in Go scrapers (TMDB, MusicBrainz, etc.) decode directly into `CanonicalMetadata` with bounded timeouts, rate limits, and image-header validation. Administrators and external automation scripts can also read/write canonical metadata directly via `/admin/v1/items/{id}/metadata` or trigger bulk import/export jobs (Goby Native, Emby NFO, Plex, or any future codec) without Core or schema changes.

---

## 5. Consistency Model, Dual-Track CQRS & Zero-Copy Emby Delivery

### 5.1 Stateless Hot-Path Auth, Scoped Blob Tickets, Unified Imaging & In-Process MediaPlane Delegation

- **1-RTT Bootstrap**: `POST /emby/Items/{id}/PlaybackInfo`, `POST /api/v1/playback/sessions`, and Plex Universal Transcode run full RBAC + `PlaybackPlanner` negotiation once and emit signed HMAC-SHA256 `CapabilityTicket` URLs (`user_id, session_id, asset_id, media_rev, policy_ver, allowed_prefix, key_epoch, exp`) with multi-epoch key rotation.
- **Per-Object Zero-Trust Blob Tickets (`b1.`)**: Wildcard `/media/v1/blobs/` session tickets are permanently eliminated. Artwork, subtitle, and font URLs carry compact, stack-allocated, zero-JSON `b1.` HMAC tickets bound to the exact `blobKey` with 1-hour bucketed expiry (preserving browser `immutable` cache hits). Replaying a ticket against another library's `blobKey` returns `403 Forbidden`, while revoked sessions return `401 Unauthorized` with zero DB RTTs.
- **Unified `mediaplane/imaging` Service (`GET /media/v1/images/{blobKey}`)**: Consolidates Emby, Plex, and Native `/api/v1` artwork resizing behind canonical width (`240..1920`) and quality (`75/85/90`) quantization buckets, two-pass area-averaging downsampling, 16-shard L1 LRU + shared `segcache` L2 persistence, and singleflight deduplication.
- **In-Process Zero-Copy Delegation**: `compat/emby` and `compat/plex` invoke `mediaplane` as an **in-process Go service** — never via HTTP 302 redirects (which break Emby TV/mobile auth headers and add RTTs). Warm media, CMAF/TS segment, subtitle, and image requests validate the HMAC ticket and local in-memory revocation table (~100ms sync via event bus), then serve directly via `sendfile(2)`, `SegmentStore`, or `BlobStore` with **zero DB RTTs and zero `Lstat` double-checks**.

### 5.2 Pointer-Free Compact CQRS, Two-Tier Shedding & Sharded Bitmap User State

Because Emby and Native consumption traffic are first-class, the per-library sharded copy-on-write CQRS index (`core/catalog`) serves **~95% of deterministic read traffic** with near-zero Go GC overhead:

1. **Zero-Pointer Flat Storage (`compact_tables.go`)**: Replaces Go map clusters inside `libraryShard` with open-addressing flat hash tables (`int64Int32Map`, `int64EulerMap`), CSR tree adjacency (`csrInt32Index`), a single read-only `stringArena` slab, a first-byte-indexed `ngramCSR` inverted index with CoW `searchDeltaOverlay`, and bounded top-K zero-alloc search ranking — shrinking a 100k-item single library to **~37.6 MiB** (`Core = 23.8 MiB`, `Search = 13.9 MiB`) with `<100` GC root pointers.
2. **Two-Tier Progressive Memory Shedding**: When a node approaches its `MaxMemoryBytes` budget, it sheds cold libraries' **Search Tier** (`ngramCSR`) first while keeping **Core Tier** (Home, standard grids, Series drill-down, Euler counts) 100% hot in RAM; only search queries for shed libraries fall back to PostgreSQL.
3. **16-Shard Bitmap User State (`bitset.go`)**: Replaces global single-mutex user state with a 16-shard LRU cache storing compact 24-byte item metadata, 4,096-bit hybrid sparse/dense **Chunked Bitsets** for O(1) `bits.OnesCount64` Euler-Tour subtree counting (~196 ns/op), and per-shard cached `watchedSeriesCache` for O(series) `NextUp` aggregation — with no 4,096-user ceiling.
4. **Long-Tail Queries**: Arbitrary multi-facet combinations (year range + codec + resolution + person + genre + watched state) and admin reports execute directly against normalized PostgreSQL 17 indexes.

### 5.3 Zero-Redundancy Projection (`ItemSummary` vs. `ItemDetail`)

- `core/catalog` separates ultra-compact **`ItemSummary`** (resident in CQRS RAM) from **`ItemDetail`** (on-demand hydration of `catalog_metadata` and `media_streams`).
- `compat/emby` inspects the request's `Fields=` parameter to pick `ItemSummary` or `ItemDetail` and streams Emby JSON directly from the compact representation — eliminating wasted joins and intermediate DTO allocations.

### 5.4 Write-Through Read-Your-Writes Playstate

- **Regular `TimeUpdate` Heartbeats**: Synchronously update the node's in-memory user playstate (guaranteeing instant `Resume`/`NextUp` accuracy on playback exit) while coalescing per `(user_id, item_id)` into 5–10s batched `UNNEST` PostgreSQL flushes.
- **Critical State Transitions (`Stopped`, `MarkPlayed`, `MarkFavorite`)**: Commit immediately to PostgreSQL, synchronously update local in-memory state, and broadcast compact deltas over the event bus to peer nodes. Optional L7 soft affinity by `user_id` ensures 100% Read-Your-Writes under normal routing with effortless failover.

---

## 6. Tiered CMAF-First Media Engine & Continuous Seek Architecture

All playback delivery runs through a single unified media engine with **four clean execution tiers**:

| Tier | Scenario | Execution Path | CPU & Latency Profile |
| --- | --- | --- | --- |
| **Tier 0: Direct Play** | Container + video + audio natively supported | Zero-DB ticket check -> `sendfile(2)` / Range from `platform/storage` | Near-zero CPU; line-rate I/O |
| **Tier 1: Pure-Go CMAF / MPEG-TS Remux** | Video + audio supported; container repackaging, multi-audio HLS, or legacy TV TS-only HLS needed | Pure-Go `kernel/cmaf` (CMAF/fMP4) or `kernel/mpegts` (zero-transcode H.264/HEVC + AAC/AC-3/E-AC-3 HLS v3 `.ts`) backed by precomputed `goby.idx.v1` indices; zero FFmpeg, zero container-header seeks on cold nodes | >49k RPS warm; <1ms cold playlist/init |
| **Tier 2: Demuxed Hybrid** *(Emby's #1 half-transcode case)* | **Video supported (H.264/HEVC/AV1), only audio incompatible (TrueHD/DTS-HD/EAC3)** | Video track served by **Tier 1 Pure-Go `kernel/cmaf` (zero FFmpeg)**; only the incompatible audio track runs lightweight Audio-Only FFmpeg/Rust helper -> AAC/Opus CMAF segments | **<5% CPU of full transcode**; instant video frame on seek |
| **Tier 3: Progressive Chunked Deterministic Transcode** | Video transcode, resize, HDR/DV tone-mapping, or subtitle burn-in required | `4.0s` steady-state GOP + `500ms` progressive `moof+mdat` chunk streaming via shared `kernel/ffmpeg` builder or memory-safe **Rust `goby-gpu-helper`** warm pool locally or on remote `goby-worker` | **42–148ms** AMD GPU seek TTFS; zero sequential pre-roll waste; 100% cross-user segment reuse |

*Protocol-Agnostic Progressive Fallback*: Clients explicitly requesting a single-stream progressive transcode from an offset reuse the exact same `kernel/ffmpeg` builder via a neutral `start_ms` parameter (Emby's `StartTimeTicks -> start_ms` translation remains strictly inside `internal/compat/emby`).

### 6.1 Precomputed Container Indices (`goby.idx.v1`) & Progressive Chunked 4.0s Grid (Tier 3)

- **Persistent Precomputed Index (`goby.idx.v1`)**: Async `build_media_index` jobs serialize compact delta-coded MP4/MKV sample/cue tables plus prebuilt CMAF `init.mp4` segments (Castagnoli CRC32C verified, anti-zip-bomb bounded) into `BlobStore`. Cold nodes serve playlists, `init.mp4`, and Demux-at-Edge byte-range schedules with **zero source-storage container seeks**, falling back silently with async self-healing if a blob is absent or corrupt.
- **0ms Deterministic VOD Manifest**: `main.m3u8` is generated deterministically in 0ms from `duration_ms` on a fixed `4.0s` steady-state GOP grid (`GOBY_TRANSCODE_GRID_MS=4000`) before spawning compute.
- **500ms Progressive Chunk Streaming + Canonical Sequence Stride**: Decoupling the `4.0s` keyframe GOP from `500ms` `moof+mdat` chunk emission (`frag_duration=500000`, `flush_packets=1`) lets `compute.Scheduler.StreamSegment`, `goby-worker`, Compute Owner routers, and `mediaplane` flush the first IDR chunk immediately over HTTP chunked / HTTP/2 streaming while committing each complete `4.0s` segment once to `segcache` upon EOF (using `ChunkedSequenceStride = 64` so `mfhd.sequence_number` is strictly monotonic and identical regardless of seek order).
- **Standard Rendition Ladder Quantization**: `core/playback` snaps arbitrary client-reported bitrates and resolutions downward onto a compact canonical rendition ladder (e.g., `1080p@8M`, `1080p@4M`, `720p@3M`, `480p@1.5M`). This guarantees `transcode_profile_hash` converges to a small set of standard buckets so cross-user segment sharing achieves high hit rates instead of fragmenting per client.
- **Zero Sequential Pre-Roll Waste & Instant Seek Preemption**: During normal sequential playback, a single continuous stream encodes forward along `4.0s` boundaries and pauses via backpressure at the lookahead watermark. Seeking outside the window immediately cancels the obsolete stream without polluting `segcache` with truncated partials and reuses the session's held compute slot (**zero `429`**).

### 6.2 Stream-Keyed Compute Owner Routing & Worker-Owned Slot Admission

- **Consistent-Hash Compute Owner (`platform/cluster` + `POST /internal/v1/compute/segment`)**: Homogeneous `goby` nodes share a 64-vnode FNV-1a consistent-hash ring with per-peer Half-Open circuit breakers. On local `segcache` miss, non-sticky L7 requests route by canonical stream key `stream:<assetID>:<mediaRev>:<profileHash>:<track>` (with `X-Goby-Compute-Hop: 1` loop prevention and zero source-media bytes on the wire) to a single primary Compute Owner node, eliminating duplicate cross-node transcodes and stalled cursors while failing over transparently to backup owners on node crash.
- **Worker-Owned Slot Leases (Zero PG Write Contention)**: Each `goby-worker` enforces its own local encode-slot semaphore as the sole admission authority, returning immediate `503` with `X-Goby-Worker-Reason: slots_busy|draining` and live `X-Goby-Worker-Free-Slots`. `compute_workers` in PostgreSQL serves purely as read-only capability/telemetry discovery, eliminating distributed PG slot-reservation contention and crash leaks; `RemoteWorkerRunner` applies dual-track backoff (`500ms` transient busy cooldown vs. `15s` unhealthy backoff) with instant failover.
- **Memory-Safe Rust Resident GPU Helper (`cmd/goby-gpu-helper`)**: Replaces legacy C11 helper code with a modular, RAII `Drop`-managed Rust binary (`bindgen` CLI against system `libav*` headers, `serde_json` wire codec, safe `VecDeque` non-blocking cancelable input queue) keeping VA-API/CUDA/QSV/Vulkan device contexts, VA-API decoder surface pools, and Vulkan `libplacebo` BT.2390 HDR10/HLG shader graphs warm across seeks (`42–148ms` verified AMD Radeon TTFS).

### 6.3 Demux-at-Edge Remote Workers (`cmd/goby-worker`)

- **No Whole-File Downloads & No Chatty FFmpeg HTTP Seeks (Mainstream 95%)**: For pure-Go indexable containers (MP4/MKV), the Compute Owner uses its cached/precomputed `goby.idx.v1` keyframe index to read only the target window byte range (1 pre-roll GOP + window GOPs) and streams a lightweight demuxed chunk directly into `goby-worker`.
- **Exotic Container Fallback (~5%)**: For containers without a pure-Go keyframe index (e.g., AVI, WMV, MPEG-TS, or cue-less MKV), the scheduler transparently falls back to local-node direct-read transcode or issues a scoped read-only HTTP Range fallback ticket to `goby-worker` so obscure media never dead-ends.
- **Pure Stateless Compute Function**: `goby-worker` executes `f(demuxed_window_stream, transcode_spec) -> cmaf_chunks` via the Rust warm pool (with transparent CLI FFmpeg fallback) and streams framed partial/final chunks back over mutual-HMAC HTTP. It holds **zero DB credentials, zero media mounts, and zero persistent state**.
- **Real Hardware Capability Matrix**: Workers execute real startup encode/decode micro-probes and register an exact `(codec, profile, bit_depth, chroma, hdr_tonemap, deinterlace)` matrix in `compute_workers` (capturing hardware realities such as AMD `radeonsi` `deinterlace_vaapi` -> Vulkan YADIF and 10-bit 4:2:0 vs. 4:2:2).

### 6.4 Single-Pass Embedded Subtitle & Font Pre-Extraction

- After scanning new assets, a low-priority `jobs` task performs **one sequential pass** over MKV containers to extract all embedded text/bitmap subtitles and ASS fonts into `BlobStore` (SHA-256 deduplicated, served with `Cache-Control: immutable`).
- If playback begins before background extraction completes, `kernel/cmaf` extracts active subtitle tracks on the fly along the playback window so first-frame startup is never blocked by a 50 GB full-file FFmpeg scan.

---

## 7. Protocol Decoupling & Pluggable Compatibility Adapters

### 7.1 Neutral `ClientCapability` Contract

`core/playback` accepts only a compact, protocol-agnostic `ClientCapability` struct (containers, video/audio/subtitle codecs, max resolution/bitrate, HDR/DV/10-bit flags, client-side ASS/PGS support). Edge adapters translate Emby `DeviceProfile`, Plex client headers, or `/api/v1` payloads into `ClientCapability`.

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

- **`internal/compat/emby` (default `:8096` — First-Class Consumption Surface)**:
  - Auth/session login, Home/Views/Latest/NextUp/Resume/Items/Seasons/Episodes/Search/Collections/Genres/People, `PlaybackInfo`, Direct Play / CMAF / Hybrid / Transcode / Subtitles / Artwork (in-process `mediaplane` delegation), `Sessions/Playing/*` playstate sync, and `/embywebsocket` live session status & remote playback commands.
  - Excludes Emby admin/plugin/server-management endpoints (handled solely by `/admin/v1`).
- **`internal/compat/plex` (default `:32400` — Pluggable Local Protocol Surface)**:
  - XML + JSON dual serialization, `MediaContainer`, `Hubs`, `ratingKey` (zero-cost direct `int64` item ID), `/:/timeline`, and Universal Transcode delegated in-process to `mediaplane`. Works out of the box with local-capable Plex clients (Infuse, VidHub, Kodi, local Plex Web).
  - Official Plex cloud OAuth / `*.plex.direct` discovery is intentionally scoped outside Core as an optional external bridge.
- **Future adapters** (`internal/compat/subsonic`, DLNA, etc.) attach via the same interface with zero Core changes.

### 7.3 Contract-First Native APIs & First-Party Frontends

- `docs/api/v1-openapi.yaml` and `docs/api/admin-v1-openapi.yaml` are the single source of truth; CI generates Go DTOs and `web/shared` TypeScript SDKs and fails on schema drift.
- `web/player` runs 100% on `/api/v1` + `/media/v1` with zero `/emby/*` coupling.
- `web/admin` is modularized by domain (Libraries, Metadata Editor & Import/Export, Users/RBAC, Workers, Observability, Logical Backups) and is the sole administrative UI.

---

## 8. Clean-Room Delivery Milestones & Anti-Second-System Gates

Because there is **zero legacy code or data compatibility requirement**, development starts from a fresh clean-room skeleton rather than refactoring the old monolith in place. To prevent "second-system effect" regressions, **real client playback tests (Emby + Native), real AMD/GPU hardware transcode verification, and the 4 core scale benchmarks serve as mandatory regression gates at every milestone**:

1. **M0 — Clean Skeleton, Strict `archlint` & Pure Kernel**:
   - Stand up the layered package DAG, strict `archlint` rules (Edge no-SQL, Core no-Compat, Kernel stdlib-only, <=40 files / <=12k LOC per package), and stdlib `kernel/{probe,cmaf,ffmpeg,ticket,idcodec,metacodec}` + hardened OCI/`seccomp.amd.json`.
2. **M1 — Normalized PG17 Schema (~20 Tables), Homogeneous Job Queue, BlobStore & Hot CQRS**:
   - Implement the ~20-table schema, `jobs` (`SKIP LOCKED`), `platform/blob` (write-before-commit + Mark-and-Sweep GC), `platform/storage` (`Walk`/`Stat`/`OpenRange` + `os.Root`), fast read-only scanner, normalized RBAC/revocations, and expanded sharded CQRS index (`ItemSummary`/`ItemDetail`, Euler-Tour counts).
   - *Gate*: Outperform current 10k cold/warm scan and 50k×2k Home/Grid/Drill-down/Search CPU benchmarks.
3. **M2 — Tiered CMAF MediaPlane, Demuxed Hybrid, Windowed Transcode & Demux-at-Edge Worker**:
   - Implement in-process `mediaplane` + `/media/v1`, Tier 0/1/2/3 execution (including Pure-Go Video Copy + Audio-Only Transcode, 4s deterministic grid with stdout backpressure, same-session seek preemption, single-pass subtitle/font pre-extraction), `SegmentStore`, `compute_workers`, and Demux-at-Edge `goby-worker`.
   - *Gate*: 100-concurrency continuous seek (local GPU + remote worker) with zero same-session `429`, zero orphaned FFmpeg, zero sequential pre-roll waste, and non-sticky L7 multi-node playback with zero `404`.
4. **M3 — Canonical Metadata Codecs, Complete Native APIs & Decoupled Frontends**:
   - Implement `goby.meta.v1` + Emby NFO / Plex / built-in scraper codecs (`kernel/metacodec` & `core/metadata`), bulk import/export archives, OpenAPI codegen for `web/shared`, and complete `web/player` + `web/admin`.
   - *Gate*: Full ingest -> instant play -> import/edit/lock/export (Goby Native, Emby NFO, Plex) loop with zero compat adapters enabled.
5. **M4 — First-Class Emby Consumption Adapter & Pluggable Plex Adapter**:
   - Deliver zero-copy, thin `compat/emby` consumption surface verified against real Emby clients and full playback/seek/subtitle/browse scale suites, followed by `compat/plex` local protocol adapter.
6. **P0–P3 Production Hardening & Architectural Evolution (Delivered on `main`)**:
   - **P0-1 / P0-2**: Persistent precomputed `goby.idx.v1` container indices (`0003` migration + Blob GC protection), per-object zero-trust `b1.` blob tickets (eliminating wildcard `/media/v1/blobs/`), and unified `mediaplane/imaging` quantized L1/L2 + singleflight service.
   - **P1-1 / P1-2**: Stream-keyed consistent-hash Compute Owner routing (`platform/cluster`), Worker-owned slot admission (zero PG write contention), pointer-free flat catalog index (`compact_tables.go`) with two-tier Search->Core shedding, 16-shard Chunked Bitset user state (`bitset.go`), and bounded top-K zero-alloc search.
   - **P2-1 / P2-2**: Progressive Chunked CMAF (`4.0s` steady-state GOP + `500ms` `moof+mdat` chunks with `ChunkedSequenceStride = 64`) and pure-Go zero-transcode MPEG-TS muxer (`kernel/mpegts`) for legacy TVs.
   - **P3-1 / P3-2**: Memory-safe **Rust** resident GPU helper (`cmd/goby-gpu-helper`, 42–148ms verified AMD Radeon TTFS), `playable_segments` multi-episode/multi-part mapping + `catalog_item_external_ids` (`0004` migration), transactional lossless `MergeItems`/`SplitVersion`, and event-driven targeted webhook ingest (`POST /admin/v1/webhooks/ingest`).
   - **Continuous Quality & Chaos Gates**: Automated perceptual video quality (SSIM/PSNR), A/V sync drift (<45ms ITU-R BT.1359), HDR10 metadata preservation (`TestMediaQualityRegressionGate`), and seeded deterministic fault-simulation chaos tests (`TestChaosDST_*`) covering mid-stream Compute Owner crashes, worker busy/draining/drop storms, event-bus partitions, and concurrent catalog eviction under `-race`.
