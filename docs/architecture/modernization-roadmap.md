# Goby Architecture Modernization Roadmap

## Objective & Guiding Constraints

Goby's architecture evolution prioritizes four measurable system outcomes while keeping CPU efficiency ahead of raw memory footprint:

1. **Large-library ingest, rescan, and startup playback** (>100k items, >5k directories, minimal subprocess forks).
2. **Large-user-base catalog & playback throughput** (2k+ concurrent users with bounded PostgreSQL query fan-out).
3. **High-concurrency playback delivery** (100k+ RPS hot paths on media segments and direct streams).
4. **Concurrent continuous seek stability** (zero disk thrashing, deterministic cancellation, bounded worker memory).

All four phases preserve Goby's structural guardrails enforced by `internal/archlint`:
- Standard library `net/http` routing only (no third-party HTTP router frameworks).
- Strict package isolation (domain, container, and wire packages never import `internal/server` or `database/sql`/`pgx`).
- Direct argv subprocess execution via `exec.CommandContext` (zero shell wrappers).
- Independent deployment boundaries between backend binary, `web/admin`, and `web/player`.

---

## Target Dependency Architecture

```mermaid
flowchart TB
  subgraph Clients
    WP[web/player & Native Clients]
    WA[web/admin]
    EC[Legacy Emby Clients]
  end

  subgraph Edge["Edge & Transport Layer (internal/server split)"]
    APIV1[apiv1: /api/v1 OpenAPI 3.1]
    EMBY[embyapi: Thin Emby Adapter]
    ADMIN[adminapi: /admin/v1]
    MP[mediaplane: Stateless HLS / DirectPlay / Subtitles / ?goby_ticket]
  end

  subgraph Domain["Modular Core Domain (internal/library split)"]
    INGEST[ingest: Scanner, Spool, Pure-Go Probe]
    CATALOG[catalog: Items, Search, CQRS Read Projections]
    META[metadata: NFO, Artwork, External Providers]
    PLAY[playstate: Sessions, Resume, UserData]
  end

  subgraph Kernel["Media Kernel & Compute"]
    MEDIA[internal/media: Pure-Go Prober]
    FMP4[internal/fmp4: Pure-Go CMAF/fMP4 Muxer]
    HLSRT[internal/hlsruntime: NativeIndexCache & SegmentRing]
    XCODE[internal/transcode: Stdout-Pipe fMP4 Transcoder]
    WPROTO[internal/workerproto: HMAC-SHA256 Control & Scheduler]
    WORKER[cmd/goby-worker: Remote GPU Transcode/Analysis Pool]
  end

  subgraph Infra["State & Distribution"]
    PG[(PostgreSQL + LISTEN/NOTIFY)]
    BUS[internal/cachebus: Distributed Invalidations]
  end

  WP --> APIV1
  WP --> MP
  WA --> ADMIN
  EC --> EMBY
  EC --> MP
  EMBY -.->|thin adapter| CATALOG
  EMBY -.->|thin adapter| PLAY
  APIV1 --> CATALOG
  APIV1 --> PLAY
  APIV1 --> MP
  APIV1 --> WPROTO
  ADMIN --> INGEST
  ADMIN --> META
  ADMIN --> WPROTO

  MP --> FMP4
  MP --> HLSRT
  MP --> XCODE
  MP --> WPROTO
  INGEST --> MEDIA
  INGEST --> PG
  CATALOG --> PG
  CATALOG --> BUS
  PLAY --> PG
  PLAY --> BUS
  WPROTO --> WORKER
  PG --> BUS
```

---

## Phase 1: Media Kernel (Zero-Fork Probing & Zero-Disk fMP4 Streaming)

### Goals
Eliminate `ffprobe` startup forks on mainstream containers and remove temporary disk segment I/O from live transcode pipelines.

### Scope
- **Pure-Go prober expansion (`internal/media`)**:
  - Expand the existing pure-Go MP4/MKV metadata reader to cover WebM, FLAC, MP3, Ogg/Opus, MPEG-TS headers, chapter tables, HDR/Dolby Vision box inspection, and keyframe/cue indexes.
  - Fall back to `ffprobe` strictly for exotic containers or malformed streams; track probe source (`native` vs `ffprobe`) in ingest diagnostics.
- **Zero-disk stdout-pipe fMP4 transcoding (`internal/transcode`, `internal/hlsruntime`)**:
  - Stream fragmented MP4 (`-movflags frag_keyframe+empty_moov+default_base_moof`) directly from `ffmpeg` stdout into an in-memory `moof`/`mdat` fragment splitter backed by `internal/hlsruntime`'s bounded segment ring.
  - Unify pure-Go remux (`internal/fmp4`) and transcoded fMP4 under one CMAF segment serving interface so `mediaplane` serves both without temp-directory cleanup races or SSD write amplification.
  - Support client-side ASS (`GobyClientASSV1`) and PGS (`GobyClientPGSV1`) external delivery across both remux and stdout-pipe transcode paths to avoid video burn-in whenever possible.

### Package Dependency Shape (Phase 1)
```text
internal/fmp4        (stdlib only, io.ReaderAt / []byte)
internal/hlsruntime  (stdlib only, bounded index cache & segment ring)
internal/media       -> internal/fmp4 (optional shared box/EBML helpers)
internal/transcode   -> internal/media, internal/fmp4, internal/hlsruntime
```

### Verification Gates
- `go test ./internal/media ./internal/fmp4 ./internal/hlsruntime ./internal/transcode ./internal/archlint` passes cleanly.
- 10k-file synthetic library ingest benchmark demonstrates >=80% reduction in `ffprobe` subprocess spawns on MP4/MKV/audio fixtures.
- Concurrent continuous-seek stress test (20+ simultaneous seeks) produces zero temp segment files on disk under `native_fmp4_hls` and stdout-pipe `transcode_hls`, with bounded RSS and zero leaked `ffmpeg` child processes.

---

## Phase 2: Core Modularization & Base Slim-Down

### Goals
Break the monolithic `internal/library` and `internal/server` packages into focused domain and transport packages with enforced `archlint` boundaries, and replace heavyweight PostgreSQL physical backup/generation-swap machinery with lightweight logical export/import.

### Scope
- **Split `internal/library` into four bounded subpackages**:
  - `internal/library/ingest`: filesystem walker, identity-backed reconciliation, binary scan spool (`internal/library/spool`), probing coordination, and watch triggers.
  - `internal/library/catalog`: item persistence, hierarchy/visibility queries, search/sort (`internal/library/catalogmodel`), and path resolution (`internal/library/storagepaths`).
  - `internal/library/metadata`: NFO parsing, external provider orchestration (`internal/providers`, `internal/providerext`), artwork/BIF/intro/credits management.
  - `internal/library/playstate`: `PlaySession` lifecycle, resume position, watched/favorite flags, and remembered stream preferences.
- **Split `internal/server` into four transport subpackages**:
  - `internal/server/mediaplane`: direct stream serving, HLS v7 multi-audio/fMP4 delivery, external subtitles/attachments, `?goby_ticket` validation, and media policy admission.
  - `internal/server/apiv1`: native `/api/v1` playback bootstrap (`POST /api/v1/playback/session`), ticket issuance, capability discovery, and remote worker control endpoints.
  - `internal/server/embyapi`: Emby compatibility HTTP DTOs, namespace canonicalization, WebSocket session bridge, and Emby playback reporting.
  - `internal/server/adminapi`: `/admin/v1` operator endpoints, diagnostics, settings, scheduled tasks, and worker fleet visibility.
- **Slim down backup & recovery base**:
  - Retire coupled physical PostgreSQL basebackup/WAL generation-swap orchestration (`internal/backuppg`, `internal/recovery`, `internal/recoverydb`, `internal/recoverycontrol`) in favor of a deterministic, streaming logical export/import format (`internal/backupformat` + `internal/backupstore`) covering users, policies, playstate, manual intro/credits overrides, settings, and library roots.
  - Keep catalog media facts rebuildable from filesystem scans so backups remain compact (megabytes rather than multi-gigabyte PG physical snapshots) and portable across PostgreSQL major versions.

### Package Dependency Shape (Phase 2)
```text
internal/server/apiv1       -> catalog, playstate, mediaplane, workerproto
internal/server/embyapi     -> catalog, playstate, mediaplane
internal/server/adminapi    -> ingest, catalog, metadata, settings, workerproto
internal/server/mediaplane  -> playstate, hlsruntime, fmp4, transcode, httpcore
                               (NO imports of embyapi or adminapi)

internal/library/ingest     -> media, catalogowner, spool, storagepaths
internal/library/catalog    -> catalogmodel, storagepaths, cachebus
internal/library/metadata   -> catalog, providers, providerext, artwork
internal/library/playstate  -> catalog (read-only visibility), cachebus
```

### Verification Gates
- `internal/archlint` updated with explicit `forbiddenByPkg` rules enforcing unidirectional dependencies across all new `internal/library/*` and `internal/server/*` packages.
- Zero cross-imports between `embyapi`, `adminapi`, `apiv1`, and `mediaplane` (except `apiv1`/`embyapi` consuming `mediaplane` session/ticket APIs).
- Full logical export -> clean PostgreSQL instance -> logical import -> library rescan round-trip preserves 100% of users, credentials/policies, resume positions, watched/favorite state, and manual markers.

---

## Phase 3: CQRS Read Models & Native `/api/v1` Contract

### Goals
Eliminate expensive multi-table join fan-out on hot browse/home endpoints under 2k+ user workloads, make `docs/api/v1-openapi.yaml` the single source of truth for native clients, and thin Emby down to a pure outer protocol adapter.

### Scope
- **Event-driven CQRS flat read projections (PostgreSQL + `internal/cachebus`)**:
  - Maintain denormalized, indexed projection tables updated asynchronously (and transactionally where user-visible consistency requires it) via domain events from `ingest`, `metadata`, and `playstate`:
    - `read_home_sections`: pre-materialized Home views per library/visibility group.
    - `read_latest_items`: chronologically ordered latest additions per library root.
    - `read_next_up`: per-user next-episode pointer updated incrementally on `playstate` completion events.
    - `read_resume_items`: per-user in-progress playback queue indexed by `(user_id, last_played_at DESC)`.
    - `read_library_counts`: maintained item/movie/series/episode/audio counts per library and genre without full-table `COUNT(*)`.
    - `read_search_index`: trigram/tsvector unified search projection across titles, sort names, studios, and people.
- **OpenAPI-first `/api/v1` contract (`docs/api/v1-openapi.yaml`)**:
  - Expand `/api/v1` beyond playback (`GET /api/v1/playback/capabilities`, `POST /api/v1/playback/tickets`, `POST /api/v1/playback/session`) and workers (`/api/v1/workers/*`) to expose native browse, library, search, playstate progress, and user-preference endpoints backed directly by CQRS read models.
  - Generate strongly typed Go server DTO stubs and TypeScript client types (`web/player`) directly from `docs/api/v1-openapi.yaml` in CI, failing builds on schema drift.
- **Thin Emby outer adapter (`internal/server/embyapi`)**:
  - Route Emby endpoints (`/emby/Users/{UserId}/Items/Latest`, `/emby/Shows/NextUp`, `/emby/Users/{UserId}/Items/Resume`, `/emby/Items/Counts`, `/emby/Search/Hints`) onto the exact same CQRS read models rather than bespoke SQL queries.
  - Keep `embyapi` strictly responsible for Emby wire translation and legacy client quirks; zero business rules or duplicate SQL remain in `embyapi`.

### Verification Gates
- OpenAPI 3.1 validation and codegen drift check pass in CI against `docs/api/v1-openapi.yaml`.
- 2k-user synthetic playback + browse benchmark achieves p99 < 15ms on Home/Latest/NextUp/Resume/Counts endpoints with zero sequential scans on `items` or `user_item_data`.
- `web/player` boots playback in 1 RTT via `POST /api/v1/playback/session` (down from 4-5 Emby RTTs) with zero `api_key` query parameters on stream, HLS, or subtitle requests.
- Emby compatibility integration suite remains 100% green against the thinned `embyapi` adapter.

---

## Phase 4: Control Plane / Stateless Data Plane Split & Remote `goby-worker` Compute

### Goals
Enable horizontal scaling of the HTTP media plane and elastic offloading of CPU/GPU-heavy transcoding and media analysis onto remote `goby-worker` nodes without sacrificing authorization consistency or cache coherence.

### Scope
- **Control-plane leader election & narrow PG advisory lease**:
  - Narrow the PostgreSQL advisory lock (`internal/catalogowner` / `internal/lifecycle`) so only control-plane background duties require single-leader ownership: library scanning/reconciliation, scheduled metadata refresh, analysis job dispatch, retention sweeps, and worker lease reaping.
  - Allow N stateless API + `mediaplane` replicas to serve catalog reads, `POST /api/v1/playback/session`, Direct Play, native fMP4 remux, and HLS segment delivery concurrently without holding the global database lease.
- **Cross-node cache invalidation via PostgreSQL `LISTEN/NOTIFY`**:
  - Bridge `internal/cachebus` with PostgreSQL `LISTEN/NOTIFY` channels (`goby_catalog_rev`, `goby_auth_rev`, `goby_settings_rev`, `goby_playstate_rev`) carrying compact monotonic revision counters.
  - Ensure user disablement, session revocation, library permission changes, and media source changes invalidate auth/media-ticket caches and active stream leases across all replicas within one notification hop.
  - Support cluster-wide ephemeral signing key rotation (or DB/KMS-distributed short-lived HMAC key epochs) so `?goby_ticket` tokens issued by one replica validate cleanly on any `mediaplane` replica behind a load balancer.
- **Stateless `mediaplane` + remote `goby-worker` GPU pools (`cmd/goby-worker`, `internal/workerproto`)**:
  - Ship standalone `cmd/goby-worker` binary communicating over `internal/workerproto` (`goby.worker.v1`, mutual HMAC-SHA256 headers, ±30s skew + replay protection) via:
    - `POST /api/v1/workers/register`
    - `POST /api/v1/workers/heartbeat`
    - `DELETE /api/v1/workers/{workerId}`
  - Dispatch hardware transcode (`vaapi`, `qsv`, `nvenc`, `vulkan`, `software`) and intro/credits/BIF analysis leases using signed source-fetch tickets (`source_url` + `source_ticket`) and bounded upload URLs (`output_upload_url`) — remote workers never mount NAS shares or hold database credentials.
  - Scheduler selects workers by capability match (`RequiredBackend`, `RequiredEncoder`), free slot headroom, and EWMA load average, with automatic local fallback or lease reassignment when a worker heartbeat expires.

### Deployment Topology (Phase 4)
```text
                         +-------------------------------+
                         |   Reverse Proxy / L7 LB       |
                         +---------------+---------------+
                                         |
            +----------------------------+----------------------------+
            |                                                         |
            v                                                         v
+------------------------+                                +------------------------+
| Goby Node A (Leader)   |                                | Goby Node B (Replica)  |
| - Control Plane (Lock) |                                | - Stateless apiv1      |
| - apiv1 / embyapi      |                                | - Stateless embyapi    |
| - Stateless mediaplane |                                | - Stateless mediaplane |
+-----------+------------+                                +-----------+------------+
            |                                                         |
            +-------------------+------------------+------------------+
                                |                  |
                                v                  v
                   +---------------------+   +-------------------------------+
                   | PostgreSQL          |   | Remote goby-worker Pool       |
                   | - Catalog & CQRS    |   | - GPU Node 1 (NVENC / VAAPI)  |
                   | - Advisory Leader   |   | - GPU Node 2 (QSV / Vulkan)   |
                   | - LISTEN/NOTIFY Bus |   | - Pulls via ?goby_ticket      |
                   +---------------------+   +-------------------------------+
```

### Verification Gates
- Multi-replica test (2+ `goby` instances sharing one PostgreSQL database) verifies:
  - Exactly one leader executes scheduled scans/tasks; failover transfers leadership cleanly on SIGTERM.
  - Session revocation on Node A rejects in-flight `?goby_ticket` requests on Node B within < 500ms via `LISTEN/NOTIFY`.
  - Load-balanced `?goby_ticket` issuance on Node A is verified and served cleanly on Node B.
- Remote `goby-worker` E2E test verifies HMAC authentication, replay rejection, capability-matched job dispatch, graceful `DELETE /api/v1/workers/{workerId}` drain, and automatic lease recovery on simulated worker kill.
- High-concurrency playback benchmark confirms linear RPS scaling across stateless `mediaplane` replicas with zero PostgreSQL connection pool saturation.
