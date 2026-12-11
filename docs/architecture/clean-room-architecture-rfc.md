# Goby Clean-Room Architecture Specification (Final RFC)

- **Status**: Implemented & Live on `main` (Clean-Room Specification v1.4 — Post-Wave 0–4, Polish & Operational Hardening)
- **Date**: 2026-12-11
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
3. **Causal Consistency + Decision-Bound Capability Tickets + Monotonic `auth_gen`**: No global `auth_epoch`/`catalog_epoch` sequences and no `pg_snapshot_xmin == pg_snapshot_xmax` cache fences. Hot playback delivery validates HMAC tickets bound to explicit `PlaybackGrant` decisions (`AllowDirect`, `AllowTranscode`, `AllowDownload`, max resolution/bitrate, `MediaRevision`, `AuthGen`, `[SegmentStartMS, SegmentEndMS)`) in memory against a monotonic per-user `auth_gen` state table synchronized over a pluggable dual-channel `StateStream`.
4. **Tiered Track-Decoupled CMAF/LL-HLS Media Pipeline (with Pure-Go MPEG-TS Across Tiers)**: Four clean tiers under one media engine: Direct Play (`sendfile(2)` zero-copy) -> Pure-Go CMAF / MPEG-TS Remux (backed by persistent precomputed `goby.idx.v2` full-track indices and a bounded MKV cluster LRU) -> Demuxed Hybrid (Pure-Go Video Copy + Audio-Only Transcode via raw Matroska Demux-at-Edge) -> Track-Decoupled Deterministic-Grid CMAF / LL-HLS `#EXT-X-PART` Transcode (`4.0s` GOP + `500ms` atomic parts, sharing video segments 100% across audio tracks, identical locally and on remote `goby-worker`).
5. **Four-Layer Identity / Ordering / Asset / Playable-Segment Separation**: Separate canonical media works (`catalog_items` + `catalog_item_external_ids`), switchable episode display orderings (`catalog_orderings`), physical multi-version/multi-part assets (`media_versions` decoupled from `media_assets` via nullable `ON DELETE SET NULL`), and logical playback windows (`playable_segments`, wired end-to-end across all playback tiers) so multi-episode single files (`S01E01-E02`), multi-disc sets, re-ripping, path moves, and transactional lossless Merge/Split never corrupt user watch history.
6. **Read-Only Media Roots & Content-Addressed Out-of-DB Blobs**: Media directories are strictly read-only (supporting read-only ingest of local metadata/NFO, artwork, and sidecar subtitles tracked via `sidecar_digest` without ever writing back). Managed artwork, precomputed `goby.idx.v2` indices, extracted subtitles, deduplicated ASS fonts, and exported archives live in content-addressed `BlobStore` with atomic write-before-commit, directory `fsync`, and conditional-delete Mark-and-Sweep GC (`DeleteIfOlderThan`).
7. **Minimalist Hardened Runtime Preserved**: `CGO_ENABLED=0` pure Go server/worker control planes, stdlib `net/http` routing only, direct argv `exec.CommandContext` (zero shell wrappers), a memory-safe **Rust** resident GPU helper (`cmd/goby-gpu-helper`, bundled in both `goby` and `goby-worker` OCI images via shared stdlib `internal/kernel/gpupool`) communicating over dual Unix Domain Sockets (`--ctrl-sock` / `--data-sock`), dedicated internal peer listener isolation (`GOBY_INTERNAL_LISTEN_ADDR`), and rootless `read_only` OCI containers with `cap_drop: ALL` and minimal `seccomp`.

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
    COL["core/collections (BoxSets & Playlists + ACL)"]
    ING["core/ingest"]
    META["core/metadata (Canonical Format + Importers/Exporters)"]
    PLAY["core/playstate"]
    PLAN["core/playback"]
    COMP["core/compute"]
    JOBS["core/jobs"]
  end

  subgraph Kernel["Pure Media & Format Kernel (Stdlib Only)"]
    KP["kernel/probe"]
    KC["kernel/cmaf (+ goby.idx.v2)"]
    KTS["kernel/mpegts (Pure-Go TS Muxer)"]
    KF["kernel/ffmpeg"]
    KG["kernel/gpupool (Dual-UDS Rust Pool)"]
    KB["kernel/bif (Roku BIF Trickplay)"]
    KT["kernel/ticket (+ b1. Blob Tickets)"]
    KR["kernel/reqid (X-Request-Id Tracing)"]
    KH["kernel/idcodec"]
    KM["kernel/metacodec (goby.meta.v1 / Emby NFO / Plex)"]
  end

  subgraph Platform["Infrastructure Adapters"]
    PG["platform/pg"]
    BUS["platform/bus (StateStream: pg_outbox / pg_wal / nats)"]
    CLU["platform/cluster (Consistent-Hash Ring + PG Leases)"]
    BLOB["platform/blob (Local CAS / S3)"]
    SEG["platform/segcache (64-Shard RAM / NVMe / S3 / PeerStore)"]
    SRC["platform/storage (POSIX os.Root + sendfile(2))"]
  end

  CG --> EMBY & PLEX & V1 & ADM & MP & JOBS & CLU
  CW --> KF & KG & KC & SEG & GH & KR
  EMBY & PLEX -.->|in-process call / signed ticket| MP
  EMBY & PLEX & V1 & ADM --> ID & CAT & PLAY & PLAN & KR
  EMBY & PLEX & V1 --> COL
  ADM --> ING & META & JOBS
  MP --> KT & KC & KTS & KB & COMP & SEG & SRC & BLOB
  COMP --> KF & KG & KC & SEG & PG & KR
  ING --> KP & CAT & SRC & JOBS & PG
  META --> KM & CAT & BLOB & SRC & JOBS & PG
  CAT & COL & ID & PLAY & JOBS --> PG
  CAT & ID & PLAY & JOBS --> BUS
  CAT --> BLOB
  SEG --> CLU & KR
```

### 2.3 Enforced `internal/archlint` Guardrails

- **No SQL in Edge**: `internal/api/*`, `internal/compat/*`, and `internal/mediaplane` must never import `pgx`, `database/sql`, or `internal/platform/pg`.
- **Zero Compat Leakage**: `internal/core/*`, `internal/api/*`, and `internal/mediaplane` must never import `internal/compat/*`; compat adapters must never import each other.
- **Pure Kernel**: `internal/kernel/*` (including `kernel/metacodec`, `kernel/gpupool`, `kernel/bif`, and `kernel/reqid`) may import only the Go standard library so media processing, GPU transport, tracing, and metadata codecs remain pure, fast, and trivially testable.
- **Acyclic Core DAG**: `core/playback` is pure decision logic with zero DB imports; `core/ingest` never imports online scrapers; `core/playstate` never imports `core/ingest`.
- **Package Cohesion Budgets**: Fail verification if any non-test Go package exceeds **40 files** or **12,000 LOC**.
- **Contract & Frontend Purity**: Fail verification (`TestOpenAPIRouteCoverage`, `TestOpenAPIGeneratedSDKInSync`) if `web/player` contains any `/emby/` reference, if live routes drift from `docs/api/v1-openapi.yaml` and `docs/api/admin-v1-openapi.yaml`, or if the pure-Go zero-external-dependency OpenAPI 3.1 -> TypeScript generated SDKs (`scripts/gen-openapi-ts.go` -> `web/shared/generated/{v1Types,adminV1Types}.ts`) are out of sync.

---

## 3. Data Model & Storage Substrates

### 3.1 Normalized PostgreSQL 17 Schema (25 Focused Tables + 1 Parity View, Migrations `0001`–`0010`)

All writes use standard concurrent PostgreSQL MVCC transactions. Migrations run over a dedicated session connection (`statement_timeout = 0`, `pg_advisory_lock`) with per-migration transactions. Foreground/background pools (`GOBY_DATABASE_URL`, PgBouncer Transaction Pooling safe) are cleanly separated from the direct session pool (`GOBY_DATABASE_DIRECT_URL` for `LISTEN`, WAL logical replication, advisory locks, and migrations).

#### A. Identity, Normalized RBAC & Monotonic `auth_gen` (4 Tables)
- `users (id int64 PK, username unique, password_hash, role, disabled, max_parental_rating, blocked_tags text[], max_bitrate_bps, max_active_sessions, allow_transcode, allow_download, ui_prefs jsonb, policy_version int, auth_gen bigint, created_at, updated_at)` — `auth_gen` increments monotonically on `DisableUser`, `EnableUser`, `UpdateUserPolicy`, `ResetPassword`, `SetLibraryGrants`, and `DeleteUser`, eliminating TTL unban blind spots across HA peers and restarts; `blocked_tags` are normalized lowercase across RAM and SQL.
- `user_library_grants (user_id, library_id, PRIMARY KEY (user_id, library_id))`
- `auth_sessions (id int64 PK, user_id FK, client_name, device_id, token_hash unique, protocol, expires_at, revoked_at, last_seen_at)`
- `revocations (id bigserial PK, scope [user|session|policy], target_id int64, min_epoch int, expires_at)` — retained for single-session logout revocations while user/policy state converges monotonically via `users.auth_gen`.

#### B. Libraries, Stable Works, Switchable Orderings, Multi-Version Assets & Playable Segments (10 Tables + `v_version_playable_summary`)
- `libraries (id int64 PK, name, kind [movie|tv|music|mixed], storage_uri, default_ordering_scheme, metadata_config jsonb, scan_cursor, updated_at)`
- `catalog_items (id int64 PK, library_id FK, kind [movie|series|season|episode|album|track|other], canonical_key unique nullable, title, sort_title, original_title, release_year, premiere_date, parental_rating, community_rating, added_at, updated_at)` — paired with conditional `pg_trgm` GIN indexes (`0010`) on `title` and `original_title` for degraded/long-tail search parity.
  - Stable `int64` PK encodes O(1) stack-allocated into 32-char hex IDs for Emby (`kernel/idcodec`) and serves directly as Plex `ratingKey` with zero mapping tables.
  - `user_item_state` binds exclusively to `catalog_items.id`, so replacing a 1080p file with a 4K REMUX, moving directories, re-importing metadata, or executing transactional lossless **Merge / Split** (`POST /admin/v1/items/merge`, `POST /admin/v1/items/{itemId}/split`) preserves 100% of watch history, `catalog_orderings` parent links, `catalog_metadata`, `item_entities`, and `catalog_item_external_ids`.
- `catalog_item_external_ids (item_id FK, provider, ext_id, PRIMARY KEY (item_id, provider))` — normalized O(1) lookup index (`(provider, ext_id, item_id)`) for TMDB/IMDB/TVDB/AniDB/MusicBrainz identity resolution and deduplication.
- `catalog_orderings (item_id FK, scheme [aired|dvd|absolute|custom], parent_id FK nullable, series_id FK nullable, group_num int, item_num int, PRIMARY KEY (item_id, scheme))`
  - Decouples display ordering from canonical work identity, allowing lossless switching between Aired, DVD, Absolute, and custom episode groupings.
- `media_versions (id int64 PK, item_id FK, label, is_default, created_at)` — native multi-version model (`UNIQUE (item_id, label)`) mapping directly to Emby `MediaSources` and Plex `Media`.
- `media_assets (id int64 PK, version_id FK nullable ON DELETE SET NULL, part_index int, library_id FK, rel_path, file_size, mtime_ns, fingerprint, container, duration_ms, bitrate_bps, media_revision int, status [active|missing], probe_source [native|ffprobe], index_blob_key, index_version, sidecar_digest, UNIQUE (library_id, rel_path))` — decoupled from single-version cascade deletion (`0008`), tracks `sidecar_digest` (`0006`) to eliminate repeated rescan job storms for unchanged sidecars, and references precomputed `goby.idx.v2` full-track container indices in `BlobStore`.
- `playable_segments (version_id FK, part_index int, asset_id FK, start_ms bigint, end_ms bigint, playlist_ref text, PRIMARY KEY (version_id, part_index))` + `v_version_playable_summary` view (`0010`) — decouples logical playable windows from physical files and powers both playback windowing (`[ss, se)` in tickets across Tiers 1–3 + subtitles) and 100% RAM/SQL duration & filter parity across all 8 fallback/long-tail SQL queries.
- `media_streams (asset_id FK, stream_index int, kind [video|audio|subtitle], codec, profile, bit_depth, chroma, width, height, color_space, color_transfer, dv_profile, channels, channel_layout, sample_rate, language, title, is_default, is_forced, is_external, blob_key, PRIMARY KEY (asset_id, stream_index))`
- `media_attachments (asset_id FK, filename, mime_type, blob_key, PRIMARY KEY (asset_id, filename))` — SHA-256 content-addressed deduplication for embedded ASS/SSA fonts across episodes.
- `media_markers (asset_id FK, kind [intro|credits|chapter|recap], start_ms, end_ms, title, source, PRIMARY KEY (asset_id, kind, start_ms))`

#### C. Collections & Playlists (`core/collections`, 3 Tables)
- `collections (id int64 PK, kind [boxset|playlist], owner_user_id FK nullable, visibility [private|shared|public], title, sort_title, overview, poster_blob_key, updated_at)`
- `collection_entries (collection_id FK, item_id FK, position int, added_at, PRIMARY KEY (collection_id, item_id, position))`
- `collection_shares (collection_id FK, user_id FK, can_edit bool, PRIMARY KEY (collection_id, user_id))`
- Enforced end-to-end by `internal/core/collections` (owner/admin/shared `can_edit` ACL, atomic ordered add/remove/reorder, and share management) and exposed across `/api/v1/collections*`, Emby `/Collections` & `/Playlists`, Plex `/playlists` & `/collections`, and `web/player`.

#### D. Canonical Metadata & Entities (3 Tables)
- `catalog_metadata (item_id PK FK, format_version int, overview, tagline, studio_names text[], genres text[], tags text[], external_ids jsonb, ratings jsonb, artwork jsonb, extra jsonb, locked_fields text[], updated_at)`
  - Single canonical source of truth for rich item metadata updated atomically under `FOR UPDATE` row locks; `locked_fields` protects admin-edited fields from concurrent background imports/scrapes; `tags` are normalized lowercase (`0010`).
- `entities (id int64 PK, kind [person|genre|studio|network|tag], name, norm_name, external_ids jsonb, image_blob_key, UNIQUE (kind, norm_name))` — upserted in deterministic `(kind, norm_name)` order to eliminate concurrent worker deadlocks.
- `item_entities (item_id FK, entity_id FK, role, character_name, sort_order, PRIMARY KEY (item_id, entity_id, role, sort_order))`

#### E. Playstate, Distributed Job Queue, Event Outbox & Cluster/Compute Registries (5 Tables)
- `user_item_state (user_id FK, item_id FK, watched bool, position_ms bigint, play_count int, favorite bool, last_played_at timestamptz, position_updated_at timestamptz, watched_updated_at timestamptz, favorite_updated_at timestamptz, PRIMARY KEY (user_id, item_id))` (`0005`)
  - Column-level timestamps prevent active progress heartbeats from silently dropping concurrent `SetFavorite` or `SetWatched(false)` mutations; `UpsertProgressBatch` joins `catalog_items` to ignore deleted/merged items without FK `23503` poison-pill deadlocks.
  - Covering index `(user_id, last_played_at DESC) INCLUDE (item_id, position_ms) WHERE position_ms > 0 AND NOT watched` for instant Resume hydration.
- `jobs (id bigserial PK, kind text, resource_key text, priority smallint, state [queued|running|done|failed], payload jsonb, attempts int, max_attempts int, run_after timestamptz, lease_owner text, lease_until timestamptz, created_at, updated_at)`
  - Queued-only partial unique index `jobs_queued_dedup_idx` (`WHERE state = 'queued'`, `0005`) allows 1 follow-up rescan to queue while a scan is `running`; all leases/retries use PostgreSQL server `now()`; graceful shutdown immediately calls `Release` (`running -> queued`) and broadcasts wakeup.
- `cluster_events (seq bigserial PK, topic text, node_id text, payload jsonb, created_at timestamptz)` — transactional durable outbox for `pg_outbox` mode (arbitrary payload sizes via `<160B` `seq`-only `pg_notify` pointers, single-leader advisory-lock cleanup, strict `W0 -> snapshot -> StartFrom(W0)` startup, `TopicEpochReset` on unrecoverable gap); zero writes for ephemeral signaling topics; swappable at runtime via `GOBY_BUS_BACKEND=pg_wal|nats` (`pgoutput` logical replication or pure-stdlib NATS JetStream + NATS Core).
- `cluster_nodes (node_id text PK, internal_url text, last_heartbeat_at timestamptz, lease_until timestamptz)` (`0009`) — dynamic PG peer lease registry driving automatic `platform/cluster` ring membership without static `GOBY_PEER_URLS`.
- `compute_workers (worker_id text PK, advertise_url text, capabilities jsonb, encode_slots int, free_slots int, ewma_load real, draining bool, last_heartbeat_at timestamptz)` with `FILLFACTOR=50` for HOT updates and live dynamic encoder discovery (`serverVideoCodecProvider`).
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

1. **Stage 1 — Fast Scan & Immediate Playability (`core/ingest`)**: Concurrent per-library `Walk` compares `(rel_path, file_size, mtime_ns)` to skip unchanged files. Changed files run pure-Go `kernel/probe` (falling back to `ffprobe` only for exotic containers), parse bracketed external-ID filename/directory tags (`[tmdbid=...]`, `[imdbid=...]`, `[tvdbid=...]`, `[anidbid=...]`) for Stage-1 canonical identity matching (persisting normalized IDs transactionally into both `catalog_item_external_ids` and `catalog_metadata.external_ids` while grouping multi-version files under one `catalog_item`), and write `media_assets` + `media_streams`. Media is **playable immediately**.
2. **Stage 2 — Asynchronous Metadata & Asset Enrichment (`core/metadata` + `core/jobs`)**: Queues independent `jobs` to import local sidecar metadata (`.goby.json` / Emby `.nfo` / Plex metadata), run optional built-in online scrapers (TMDB, MusicBrainz), store artwork in `BlobStore`, run single-pass embedded subtitle/font extraction, and execute `jobs.KindMediaAnalysis` to generate Roku BIF trickplay files (`internal/kernel/bif` -> `media_attachments` as `trickplay.bif`, served via `GET /media/v1/assets/{assetId}/trickplay.bif`) alongside container chapter markers (`media_markers`).

### 4.2 Pure `MetadataCodec` Contracts (`kernel/metacodec`) & O(1)-RAM Streaming Export

- **`goby.meta.v1`**: Versioned, human-readable JSON schema covering canonical work identity, display orderings, core bibliographic fields, external IDs, ratings, entities (cast/crew/genres/studios), artwork references, and optional `extra` map.
- **Stateless Importers**: Implement `Decode(r io.Reader) (CanonicalMetadata, error)` (pure stdlib in `kernel/metacodec`). Applying imported metadata into `catalog_metadata` automatically respects `locked_fields` so manual admin edits are never overwritten.
- **Stateless Exporters & Streaming Bulk Archive Jobs**: Implement `Encode(w io.Writer, doc CanonicalMetadata) error`. Single-item and full-library exports never mutate read-only media source directories: `ExportLibraryArchive` cursor-paginates (`ListByLibraryPage`, keyset by `id > afterID`) to stream `.tar.gz` `goby.meta.v1` archives in **O(1) RAM** via `jobs.KindMetadataExport` directly into `BlobStore` (GC-protected by `jobs.payload->>'blob_key'`), triggered and downloaded through `POST /admin/v1/libraries/{libraryId}/metadata/export` and `GET /admin/v1/metadata/exports/{blobKey}`.
- **Built-in Scrapers & Admin API**: Built-in Go scrapers (TMDB, MusicBrainz, etc.) decode directly into `CanonicalMetadata` with bounded timeouts, rate limits, and image-header validation. Administrators and external automation scripts can also read/write canonical metadata directly via `/admin/v1/items/{id}/metadata` or trigger single-item/library import/export jobs without Core or schema changes.

---

## 5. Consistency Model, Dual-Track CQRS & Zero-Copy Emby Delivery

### 5.1 Decision-Bound Hot-Path Auth, Scoped Blob Tickets, Isolated Imaging & In-Process MediaPlane Delegation

- **1-RTT Decision-Bound Bootstrap & Hardened Hot-Path Auth**: `POST /emby/Items/{id}/PlaybackInfo`, `POST /api/v1/playback/sessions`, and Plex Universal Transcode run full RBAC + `PlaybackPlanner` negotiation once, enforce consistent `MaxActiveSessions` live-stream limits across all three protocols, and emit signed HMAC-SHA256 `CapabilityTicket` URLs bound to explicit `PlaybackGrant` claims (`user_id, session_id, asset_id, media_rev, policy_ver, auth_gen, allow_direct, allow_transcode, allow_download, max_w, max_h, max_bps, allowed_profile, segment_start_ms, segment_end_ms, allowed_prefix, key_epoch, exp`). Out-of-grant URL profile overrides or stale `media_rev` tickets are rejected with `403 Forbidden`. Hot-path token verification uses a 16,384-slot O(1) FIFO ring ticket cache (`kernel/ticket`), async batched `TouchSession` heartbeats (eliminating per-request `auth_sessions` DB writes), and a sharded per-IP/username `LoginRateLimiter` (`429 Too Many Requests`).
- **Zero-Downtime Live Key Rotation & Cross-Node `X-Request-Id` Tracing**: Both media ticket signing rings (`GOBY_TICKET_KEYS_FILE`) and internal mutual-HMAC peer/worker rings (`GOBY_WORKER_KEYS_FILE`) support atomic dual-epoch rotation without restarting nodes via `SIGHUP` (on `goby` and `goby-worker`) or `POST /admin/v1/security/rotate-keys`. Pure-stdlib `internal/kernel/reqid` generates/sanitizes `X-Request-Id` at the edge and propagates it across `computeRouter`, `PeerStore`, `RemoteWorkerRunner`, `goby-worker` logs, and `admin_audit` entries, while long-lived media streams and upgraded WebSockets (status `101`) are isolated from API latency histograms so streaming traffic never distorts p99 alerts.
- **Per-Object Zero-Trust Blob Tickets (`b1.`)**: Wildcard `/media/v1/blobs/` session tickets are permanently eliminated. Artwork, subtitle, and font URLs carry compact, stack-allocated, zero-JSON `b1.` HMAC tickets verified strictly BEFORE any user/catalog lookup. Replaying a ticket against another library's `blobKey` returns `403 Forbidden`, while revoked sessions or stale `auth_gen` return `401 Unauthorized` with zero DB RTTs.
- **Dedicated `mediaplane/imaging` Service (`GET /media/v1/images/{blobKey}`)**: Consolidates Emby, Plex, and Native `/api/v1` artwork resizing behind `image.DecodeConfig` 64MP pixel-bomb enforcement, canonical width/quality quantization, row-major `float32` two-pass area-averaging downsampling, 16-shard L1 LRU + **dedicated isolated 64 MiB L2 cache** (completely decoupled from video `segcache`), and singleflight deduplication.
- **In-Process Zero-Copy Delegation**: `compat/emby` and `compat/plex` invoke `mediaplane` as an **in-process Go service** — never via HTTP 302 redirects. Warm media, CMAF/LL-HLS/TS segment, subtitle, and image requests validate the HMAC ticket and local monotonic `auth_gen`/session revocation table, then serve directly via `sendfile(2)` (`POSIXBackend.OpenSeekable` / `limitedReadCloser.WriteTo`), 64-shard zero-copy `SegmentStore`, or `BlobStore` with **zero DB RTTs and zero `Lstat` double-checks**.

### 5.2 Pointer-Free Compact CQRS, Four-Tier Unified Budget, Per-Library Bitsets & Delta Overlay Compaction

Because Emby and Native consumption traffic are first-class, the per-library sharded copy-on-write CQRS index (`core/catalog`) serves **~95% of deterministic read traffic** with near-zero Go GC overhead and strict RAM bounds:

1. **Immutable `baseShard` + Readable `shardDeltaOverlay` + Auto-Compaction (`compact_tables.go`, `index.go`)**: Pointer-free flat storage (`int64Int32Map`, `int64EulerMap`, `csrInt32Index`, `stringArena`, `ngramCSR`) shrinks a 100k-item single library to **~37.6 MiB** (`Core = 23.8 MiB`, `Search = 13.9 MiB`) with `<100` GC root pointers. Incremental `ApplyDelta` updates land in O(1) inside `shardDeltaOverlay` (zero 12.8 MiB full-slice copy) and automatically compact into a clean `baseShard` upon reaching thresholds using zero-alloc UTF-8 `compareLower` sorting.
2. **Four-Tier Unified `MaxMemoryBytes` Eviction**: `MaxMemoryBytes` governs all four CQRS memory pools together (`Core + Search + UserStateCache + DetailCache`) with strict progressive eviction: `DetailCache` -> cold library `Search Tier` -> cold `UserStateCache` -> cold library `Core Tier`.
3. **Per-Library Chunked Bitset User State (`bitset.go`)**: 16-shard LRU cache storing watched items strictly in per-`(userID, libraryID)` 4,096-bit **Chunked Bitsets** (`bits.OnesCount64` Euler counting in ~190–260 ns/op; single-item `Watched` flip updates 1 bit in O(1) with zero cross-library invalidation) while `u.meta` holds ONLY active progress (`PositionMS > 0`) and favorites — with detached `context.WithoutCancel` singleflight loads and generation-guarded `Invalidate` races eliminated.
4. **Search Cliff Elimination & 100% RAM/SQL Semantic Parity**: Single-character queries use O(log N + K) `bySortTitle` binary prefix search (~6.9 µs on 100k items), fuzzy search bounds high-frequency bigrams, healthy RAM misses return authoritative `404` without DB round-trips, and all 8 PostgreSQL fallback/long-tail queries share `v_version_playable_summary`, lowercase tag semantics, `pg_trgm` indexes, and batch `Service.GetDetails` hydration (eliminating Emby's 10k cap and N+1 loops).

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
| **Tier 1: Pure-Go CMAF / MPEG-TS Remux** | Video + audio supported; container repackaging, multi-audio HLS, or legacy TV TS-only HLS needed | Pure-Go `kernel/cmaf` (CMAF/fMP4) or `kernel/mpegts` (zero-transcode H.264/HEVC + AAC/AC-3/E-AC-3 HLS v3 `.ts`) backed by precomputed `goby.idx.v2` full-track indices; zero FFmpeg, zero container-header seeks on cold nodes | >70k RPS warm; <1ms cold playlist/init |
| **Tier 2: Demuxed Hybrid** *(Emby's #1 half-transcode case)* | **Video supported (H.264/HEVC/AV1), only audio incompatible (TrueHD/DTS-HD/EAC3)** | Video track served by **Tier 1 Pure-Go `kernel/cmaf` (zero FFmpeg)**; only the incompatible audio track runs lightweight Audio-Only FFmpeg/Rust helper -> AAC/Opus CMAF segments | **<5% CPU of full transcode**; instant video frame on seek |
| **Tier 3: Progressive Chunked Deterministic Transcode** | Video transcode, resize, HDR/DV tone-mapping, or subtitle burn-in required | `4.0s` steady-state GOP + `500ms` progressive `moof+mdat` chunk streaming via shared `kernel/ffmpeg` builder or memory-safe **Rust `goby-gpu-helper`** warm pool locally or on remote `goby-worker` | **42–148ms** AMD GPU seek TTFS; zero sequential pre-roll waste; 100% cross-user segment reuse |

*Protocol-Agnostic Progressive Fallback*: Clients explicitly requesting a single-stream progressive transcode from an offset reuse the exact same `kernel/ffmpeg` builder via a neutral `start_ms` parameter (Emby's `StartTimeTicks -> start_ms` translation remains strictly inside `internal/compat/emby`).

### 6.1 Precomputed Full-Track Indices (`goby.idx.v2`), Track Decoupling & Standard LL-HLS `#EXT-X-PART`

- **Persistent Full-Track Index (`goby.idx.v2`) & MKV Cluster LRU**: Async `build_media_index` jobs serialize all video, audio (including non-CMAF TrueHD/DTS-HD/PCM/Vorbis/MP3), and embedded subtitle tracks, raw Matroska `EBML+Segment+Info+Tracks` stream headers, global maximum B-frame reorder depth (eliminating cross-segment `tfdt` overlaps), and prebuilt CMAF `init.mp4` segments into `BlobStore`. A bounded 64 MiB `mkvClusterCache` (`context.WithoutCancel` singleflight) lets Tier 1 video, multi-audio, and on-the-fly pure-Go text subtitle extraction share a single underlying storage read per cluster (eliminating >100× MKV read amplification and the 32 MiB cluster limit).
- **Full-Tier Video/Audio/Subtitle Track Decoupling**: Tier 3 splits video and audio profile tokens (`EncodeVideoProfileToken` / `EncodeAudioProfileToken`) so users watching the same video rung in different audio languages share **100% of GPU-encoded video segments** in `segcache`. All tiers emit `#EXT-X-MEDIA:TYPE=AUDIO` (honoring `IsDefault`), `#EXT-X-MEDIA:TYPE=SUBTITLES` (WebVTT HLS playlists), and support pure-Go MPEG-TS final muxing (`remux-ts`, `hybrid-ts`, `transcode-ts`) plus `[SegmentStartMS, SegmentEndMS)` `playable_segments` windowing.
- **Standard LL-HLS `#EXT-X-PART` + Anti-Truncation Guarantees**: Decoupling the `4.0s` keyframe GOP (`frag_keyframe`) from `500ms` `moof+mdat` parts lets LL-HLS clients fetch atomic `seg/{N}.{P}.m4s` parts (`Content-Length` + `immutable`) with blocking playlist reload (`_HLS_msn`/`_HLS_part`). Legacy progressive cold responses emit `Cache-Control: no-store` and abort the TCP connection (`panic(http.ErrAbortHandler)`) on mid-stream errors, backed by explicit `FlagStreamEndOK` / `FlagStreamError` terminal frames in `workerwire`.
- **Standard Rendition Ladder Quantization & Pure-Go 4K HDR Probing**: `core/playback` validates video `Profile`/`Chroma` (4:2:0 vs 4:2:2/4:4:4) and snaps arbitrary bitrates downward cleanly (including `<1.5 Mbps` caps). Pure-Go `kernel/probe` natively parses 4K HDR10 PQ, HLG, BT.2020, Dolby Vision (`dvcC`/`dvvC`), 10-bit HEVC/AV1/VP9, fragmented MP4 (`mvex`/`mehd`/`moof`), and cover-art attachments with zero `ffprobe` forks.

### 6.2 Unified `streamKey` Compute==Segment Ownership, Dynamic Leases & Homogeneous Rust GPU Pool

- **Unified `streamKey` Ownership & Dynamic PG Peer Leases (`platform/cluster` + `platform/segcache`)**: Both `computeRouter` and `PeerStore` hash by the identical canonical `stream:<assetID>:<mediaRev>:<profileHash>:<track>` key so **Compute Owner == Segment Owner** (zero redundant LAN copies, backup-owner failover, half-open circuit timeout). Homogeneous replicas auto-register and expire via PostgreSQL `cluster_nodes` leases (`0009`), eliminating static `GOBY_PEER_URLS`. `RingStore` uses **64 sharded locks**, zero-copy immutable `[]byte` reads, background async NVMe spill isolated by `NodeID`, and async S3 write-through in `TieredStore`.
- **Short-Batch Remote Workers & Cross-Node Stop (`core/compute`)**: Remote `goby-worker` jobs run in 4-segment (`16s`) short batches at full GPU speed and release encode slots immediately (zero 30s backpressure slot pinning when a client pauses), while `Scheduler` prefetches the next batch asynchronously at the 50% watermark and broadcasts `ReleaseSession` stops across nodes over ephemeral `bus.TopicSeekPreempt`.
- **Homogeneous Memory-Safe Rust GPU Pool (`internal/kernel/gpupool` + `cmd/goby-gpu-helper`)**: Shared pure-stdlib `gpupool` runs identically in both single-node `goby` (`deploy/oci/Dockerfile`) and remote `goby-worker` (`deploy/oci/Dockerfile.worker`) over **dual Unix Domain Sockets** (`--ctrl-sock` for instant non-blocking cancel, `--data-sock` for bulk media). Hardware device contexts, shader caches, and surface pools stay warm across jobs while `AVFilterGraph` reuse is strictly scoped to matching `stream_key`s (`42–150ms` verified AMD Radeon 4K HDR10 seek TTFS). Static embedded IDR bitstreams power decode micro-probing across H.264/HEVC/AV1/VP9/MPEG-2 alongside driver feature-matrix probing (`ScaleCUDA`, `ScaleQSV`, `VAAPIVulkanReverseHWMap`).

### 6.3 Raw-Container Demux-at-Edge Remote Workers (`cmd/goby-worker`)

- **Raw Matroska Window Slicing (100% Codec & Subtitle Coverage)**: Using `goby.idx.v2`, the Compute Owner streams native Matroska windows (`EBML+Segment+Info+Tracks` + target Cluster byte ranges, `input_format = "matroska"`) directly into `goby-worker` with zero re-muxing — covering TrueHD, DTS-HD, PCM, Vorbis, MP3, PGS, and ASS in Tier 2 and Tier 3 alike, while inline text subtitle payloads (`<= 4 MiB`) enable remote text burn-in with seek-accurate PTS shifting.
- **Exotic Container Fallback**: Containers without a pure-Go keyframe index fall back transparently to local direct-read or scoped read-only HTTP Range tickets (`protocol_whitelist=http,https,tcp,tls`).
- **Pure Stateless Compute Function**: `goby-worker` holds **zero DB credentials, zero media mounts, and zero persistent state**, dynamically advertising real hardware capabilities to `PlaybackPlanner` via `serverVideoCodecProvider` with zero restart required.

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
  - Auth/session login (`/Users/Me`), Home/Views/Latest/NextUp/Resume/Items/Seasons/Episodes/Search/`KindAlbum` music, full Entity/Taxonomy & Filter browsing (`/Genres`, `/Persons`, `/Studios`, `/Items/Filters`, actor/entity portraits), full Collections & Playlists (`/Collections`, `/Playlists`), `PlaybackInfo`, Direct Play / CMAF / Hybrid / Transcode / Progressive fallback (`Static=false`) / `/Audio/{id}/stream` / Subtitles / Artwork (in-process `mediaplane` delegation), `Sessions/Playing/*` playstate sync, and `/embywebsocket` live session status & remote playback commands (with bounded 16,384-entry / 24h TTL `remoteCaps` hygiene and cross-node logout cleanup).
  - Excludes Emby admin/plugin/server-management endpoints (handled solely by `/admin/v1`).
- **`internal/compat/plex` (default `:32400` — Pluggable Local Protocol Surface)**:
  - XML + JSON dual serialization, `MediaContainer`, `Hubs`, `/recentlyAdded`, `/onDeck`, `KindAlbum` music browsing, `/playlists` & `/collections`, `ratingKey` (zero-cost direct `int64` item ID), `/:/timeline`, and Universal Transcode (including `/file.<ext>` progressive transcode) delegated in-process to `mediaplane`. Works out of the box with local-capable Plex clients (Infuse, VidHub, Kodi, local Plex Web).
  - Official Plex cloud OAuth / `*.plex.direct` discovery is intentionally scoped outside Core as an optional external bridge.
- **Future adapters** (`internal/compat/subsonic`, DLNA, etc.) attach via the same interface with zero Core changes.

### 7.3 Contract-First Native APIs & First-Party Frontends

- `docs/api/v1-openapi.yaml` and `docs/api/admin-v1-openapi.yaml` are the single source of truth; Goby's pure-Go zero-external-dependency generator (`internal/archlint/openapi_gen.go` + `scripts/gen-openapi-ts.go`) emits `web/shared/generated/{v1Types,adminV1Types}.ts` and `TestOpenAPIRouteCoverage` + `TestOpenAPIGeneratedSDKInSync` fail verification on any route or schema drift.
- `web/player` runs 100% on `/api/v1` + `/media/v1` with zero `/emby/*` coupling and zero legacy artifacts, supporting Home, Library, Detail, Watch (LL-HLS / CMAF), Search, and full Collections & Playlists management (`CollectionsPage` + Detail "Add to List") with reload-safe navigation hydration.
- `web/admin` is modularized by domain (Libraries, Targeted Webhook Ingest, Identity Graph Merge/Split, Metadata Editor & Streaming Library Export, Users/RBAC, Workers, Observability) and is the sole administrative UI.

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
7. **Wave 0–4 First-Principles Architectural Overhaul (Delivered on `main`, Migrations `0005`–`0010`)**:
   - **Wave 0 (Security, Truncation & Data-Integrity Hardening)**: `workerwire` terminal frames (`FlagStreamEndOK`/`FlagStreamError`) + cold `no-store`/`ErrAbortHandler` truncation guard, `PlaybackGrant`-bound asset tickets + `MediaRevision` enforcement, dedicated `GOBY_INTERNAL_LISTEN_ADDR` & header-first HMAC auth, 64MP imaging pixel-bomb cap, Playstate `JOIN catalog_items` anti-poison-pill + column timestamps (`0005`), PG server-clock `jobs` with queued-only dedup & graceful `Release`, conditional-delete Blob GC (`DeleteIfOlderThan`) + dir `fsync`, `sidecar_digest` (`0006`) anti-rescan-storm, `FOR UPDATE` transactional metadata + deterministic entity ordering, per-`NodeID` `segcache` spill isolation, `/healthz` PG readiness, `runtime/metrics` scrape, WebSocket `Origin`/deadline hardening, and Admin UI 204 `enableUser` fix.
   - **Wave 1 (Media & Event-Stream Foundations)**: `goby.idx.v2` full-track index (non-CMAF audio + subtitles + raw MKV headers + global B-frame reorder depth, removing 32 MiB cluster cap), raw Matroska Demux-at-Edge, 64 MiB `mkvClusterCache`, live pure-Go MKV text subtitle extraction; `GOBY_DATABASE_DIRECT_URL` PgBouncer session split, dual-channel `PGBus` (`seq`-only `pg_notify` lifting 7.5 KB cap + `PublishTx` + zero-table ephemeral signaling + locked `W0` startup + `TopicEpochReset`), and monotonic `users.auth_gen` (`0007`).
   - **Wave 2 (Core Refactor)**: Full-tier video/audio track decoupling (eliminating Tier 3 `Track: "muxed"`), `hybrid-ts`/`transcode-ts` pure-Go MPEG-TS, `#EXT-X-MEDIA:TYPE=SUBTITLES` WebVTT HLS endpoints, `media_assets` cascade decoupling (`0008`) + end-to-end `[ss, se)` `playable_segments` windowing, seek-accurate subtitle burn-in; shared `internal/kernel/gpupool` dual Unix Domain Socket Rust warm pool in both `goby` & `goby-worker` with `stream_key`-scoped `AVFilterGraph` reuse & static IDR decode probes; 4-tier unified CQRS memory budget, per-library Chunked Bitset `userStateCache`, `baseShard + shardDeltaOverlay` auto-compaction, and O(log N + K) 1-char / bounded fuzzy search.
   - **Wave 3 (Cluster Convergence & RAM/SQL Parity)**: Short-batch (4-segment) remote workers with 50% watermark prefetch & cross-node `ReleaseSession`, unified `streamKey` Compute==Segment ownership with backup failover, dynamic PG `cluster_nodes` leases (`0009`) + live `serverVideoCodecProvider`, 64-shard zero-copy `RingStore` + async spill/S3 write-through, isolated 64 MiB `imaging` cache; `0010` `v_version_playable_summary` + `pg_trgm` + lowercase tag parity across all 8 fallback/long-tail SQL queries, authoritative healthy-RAM 404, full `MergeItems`/`SplitVersion` closure removing `InvalidateAllUsers()`, and batch `GetDetails` Emby de-N+1.
   - **Wave 4 (Standard LL-HLS, Pure-Go 4K HDR Probe & Pluggable `StateStream`)**: RFC 8216bis LL-HLS `#EXT-X-PART` atomic 500ms parts + blocking reload, native pure-Go 4K HDR10/HLG/Dolby Vision/10-bit/fMP4 probing (`ProbedFallback = 0`), POSIX `sendfile(2)` zero-copy restoration (`OpenSeekable` + `limitedReadCloser.WriteTo`), and zero-external-dependency pluggable `StateStream` backends (`pg_outbox`, PG17 `pgoutput` logical replication `pg_wal`, and stdlib NATS 2.x JetStream + Core `nats`).
8. **Post-Wave Polish & Operational Hardening (`PR-P1/P2/P3` & `PR-O1/O2`, Delivered on `main`)**:
   - **PR-P1 (Hot-Path Auth, Legacy Cleanup & Compat Gap Closure)**: Removed 60 obsolete legacy `web/player` files; upgraded `kernel/ticket` validation cache to a 16,384-slot O(1) ring; decoupled `TouchSession` into async batched DB writes; added sharded `LoginRateLimiter` (`429`); unified `MaxActiveSessions` live-stream enforcement across Native/Emby/Plex; closed Emby (`Static=false` progressive fallback, `/Audio/{id}/stream`, `KindAlbum`, `/Genres`, `/Persons`, `/Studios`, `/Items/Filters`, `/Users/Me`, actor/entity portraits) and Plex (`/file.<ext>`, `KindAlbum`, `/recentlyAdded`, `/onDeck`) consumption gaps.
   - **PR-P2 (Full-Stack Collections & Playlists)**: Implemented `internal/core/collections` (`private`/`shared`/`public` + `can_edit` ACL, atomic reorder/add/remove) wired through 10 `/api/v1/collections*` endpoints, Emby `/Collections` & `/Playlists`, Plex `/playlists` & `/collections`, and `web/player` `CollectionsPage` + Detail "Add to List".
   - **PR-P3 (Pure-Go OpenAPI Codegen & Admin/Player UI Parity)**: Built a zero-external-dependency OpenAPI 3.1 -> TypeScript generator (`internal/archlint/openapi_gen.go` + `scripts/gen-openapi-ts.go`) enforced by `TestOpenAPIGeneratedSDKInSync`; added Identity Graph Merge/Split and Targeted Webhook Ingest panels in `web/admin`; fixed `web/player` reload top-nav `views` hydration.
   - **PR-O1 (Live Key Rotation, Cross-Node Tracing & Observability Hygiene)**: Added zero-downtime live ticket/worker key rotation (`GOBY_TICKET_KEYS_FILE`/`GOBY_WORKER_KEYS_FILE`, `SIGHUP` on `goby` & `goby-worker`, `POST /admin/v1/security/rotate-keys`); added stdlib `internal/kernel/reqid` `X-Request-Id` tracing across Edge -> `computeRouter` -> `PeerStore` -> `RemoteWorkerRunner` -> `goby-worker`; separated streaming & WebSocket (`101`) requests from API latency histograms; bounded Emby WS `remoteCaps` (16,384 cap, 24h TTL, cross-node logout cleanup).
   - **PR-O2 (External-ID Ingest, BIF Trickplay Analysis & O(1)-RAM Metadata Export)**: Added Stage-1 `[tmdbid=...]`/`[imdbid=...]`/`[tvdbid=...]`/`[anidbid=...]` canonical matching with dual-table persistence (`catalog_item_external_ids` + `catalog_metadata.external_ids`); built pure-Go `internal/kernel/bif` + `jobs.KindMediaAnalysis` (BIF trickplay in `media_attachments` + container chapters in `media_markers`) and `GET /media/v1/assets/{assetId}/trickplay.bif`; built O(1)-RAM cursor-paginated `ExportLibraryArchive` (`ListByLibraryPage`) + `jobs.KindMetadataExport` (Blob GC protected) + `POST /admin/v1/libraries/{libraryId}/metadata/export` and `GET /admin/v1/metadata/exports/{blobKey}`.
