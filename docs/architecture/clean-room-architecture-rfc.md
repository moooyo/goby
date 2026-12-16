# Runtime, ownership and consistency

[Architecture](README.md) · [Library and storage](library-and-storage.md) · [Playback](playback.md)

Goby runs as one Go server process backed by PostgreSQL 17 and three locally managed, zero-network Rust subprocess binaries (`goby-search`, `goby-video-worker`, and `goby-cpu-worker`). All HTTP handlers, in-process projections, compute scheduling and background jobs live in that single server process.

## Process boundaries

| Unit | Owns | Interface |
| --- | --- | --- |
| [goby](../../cmd/goby) | Configuration, 4-stage dependency wiring, HTTP listener (Native, Admin, Media, Emby, embedded UI), job runner and shutdown | Public HTTP handlers, PostgreSQL pools, local subprocess supervision |
| [goby-search](../../cmd/goby-search) | Disk-backed `MmapDirectory` Tantivy full-text index (`--index-dir` / `GOBY_SEARCH_DIR`, defaulting to `<GOBY_BLOB_DIR>/search`, with atomic `goby_search_meta.json` watermark and in-RAM test fallback), query, bulk rebuild, and incremental commit operations | [Search client](../../internal/platform/search) over local Unix/loopback binary IPC |
| [goby-video-worker & goby-cpu-worker](../../cmd/goby-media-worker) | Isolated GPU/CPU video transcoding (`goby-video-worker`: unified 3-stage async loop carrying `Arc<BitmapCue>` on `DecodedFrameMsg`, safe Rust `libplacebo` RGBA/R8 atlas & VA-API texture pool in `atlas.rs`/`tex_pool.rs`, unified CPU BT.709 YUV blending in `yuv_blend.rs`) and lane-multiplexed CPU execution (`goby-cpu-worker`: Tier-1 MKV/MP4 indexing & CMAF/GBRA remux via `goby-mediaframe`, probing, audio transcoding, subtitle extraction using shared `sub_format.rs` with authoritative `.ass-fonts.json` / `.pgs-manifest.json` sidecars, thumbnails/BIF, marker detection, and zero-copy `mmap` HarfBuzz `scan_font_names` / font subsetting) | [gpupool](../../internal/kernel/gpupool) pure process supervisor (`VideoPool` + multiplexed `CPUPool`) coordinated by `compute.Scheduler`, over local [helperwire](../../internal/kernel/helperwire) Unix socket (Go↔Rust wire types code-generated from [schema.json](../../internal/kernel/helperwire/schema.json) via [gen-helperwire.go](../../scripts/gen-helperwire.go) and verified by `idl_parity_test.go`), resident 8 MiB `memfd` Slab IPC + passed `in`/`out`/`arena` file descriptors (`SCM_RIGHTS`), and `mediaframe.v1` streams (`FlagArenaOffset` descriptors) |
| PostgreSQL 17 | Sole transactional store for catalog, identity, playstate, curation, irreplaceable custom blobs (`custom_blobs`) and durable jobs | Foreground and background `pgxpool` pools |
| Storage backends | Read-only source media bytes and disposable local NVMe derivative cache | Read-only source interface (unified [storage/posix.go](../../internal/platform/storage/posix.go) directory reader core); explicit split `blob.Store` (`CustomBlobs` in PG `custom_blobs` with 256-shard LRU [DiskReadThroughCache](../../internal/platform/blob/readthrough_cache.go), `DerivedBlobs` in local `LocalCAS`) |

The server is a Go program built with `CGO_ENABLED=0` for release. Native media libraries (`libav*`, `libplacebo`, `libass`, `libharfbuzz`, `libwoff`) live strictly inside `goby-video-worker` and `goby-cpu-worker`, never inside the Go HTTP server. Software execution is a valid configuration. No external message broker or remote worker daemon is required.

### Code ownership

The [composition root](../../cmd/goby/node.go) is split into four focused builder stages that inject repositories, policies, schedulers, helpers and typed callbacks (with legacy reflection `eventbus.go` and redundant `bootstrap.go` retired). It does not import database drivers or execute SQL. HTTP routing and protocol translation—built on declarative [internal/api/httpedge](../../internal/api/httpedge) (`httpedge.Registry` enforcing `OpMeta.Auth` automatically via middleware with typed `HandleAuthed`/`HandleAudited` handlers), pure-stdlib HTTP primitives in [internal/kernel/httputil](../../internal/kernel/httputil), and embedded SPA serving with precompressed gzip + content-hashed WASM assets in [internal/webui](../../internal/webui)—depend on core services, not the reverse. The [kernel](../../internal/kernel) holds pure stdlib reusable formats and algorithms (including lean CMAF index/GBRA types and HLS manifest formatting in [internal/kernel/cmaf](../../internal/kernel/cmaf), weighted `ShardedSIEVE` caching in [internal/kernel/cache](../../internal/kernel/cache), the shared [playstateoverlay](../../internal/kernel/playstateoverlay) contract, the [helperwire](../../internal/kernel/helperwire) IDL wire types, [gpupool](../../internal/kernel/gpupool) pure worker process supervision, lean sidecar manifest types in [internal/kernel/subtitle](../../internal/kernel/subtitle) with duplicate Go ASS/SFNT/PGS runtime fallback parsers retired, and read-only `.nfo` import in [internal/kernel/metacodec](../../internal/kernel/metacodec)). The [platform](../../internal/platform) supplies PostgreSQL (including per-test isolated ephemeral PG17 databases in [internal/platform/pg/pgtest](../../internal/platform/pg/pgtest)), storage, split blob stores, zero-copy segment cache, search and observability (with OpenMetrics serialization in [internal/platform/obs/openmetrics.go](../../internal/platform/obs/openmetrics.go)). The [core](../../internal/core) owns domain rules and their corresponding PostgreSQL repositories (all legacy hand-written in-memory database emulators have been removed; non-`Node` unit tests live in owning packages while end-to-end tests live in [tests/e2e](../../tests/e2e) under `//go:build e2e` backed by [internal/testutil](../../internal/testutil)). The media plane coordinates requests for bytes; it is not the catalog transaction layer.

| Domain | Decision it owns |
| --- | --- |
| `identity` | Login sessions, roles, grants, account policy and synchronous revocation state |
| `catalog`, `collections` | Unified `catalog.Service` (shared `SeriesEpisodes`, `ListFacets`, `GetItemSummaries`, and `LongTailFilter.IDs` queries serving both `/api/v1` and `/emby`), visibility, navigation, shared collections, `playstateoverlay` read-time merge, single-pass `FILTER (WHERE ...)` diagnostics summary (`diagnostics.querySummary` behind a 30s `singleflight` cache), and typed `CatalogDelta` definitions |
| `media`, `metadata` | Asset resolution (`BackendForLibrary` cache), library operations, `CatalogProjector`, canonical metadata, curation and read-only `.nfo`/provider imports |
| `ingest`, `jobs` | Concurrent directory-tree storage reconciliation (unified `sidecarIndex`, temp-table + `pgx.CopyFrom` bulk upsert), compact `seenIDSet` absence diffing, revision-based local ingest sweeps, durable work descriptions, execution leases and publication of results |
| `playback` | Single shared `playback.SessionFacade` serving `/api/v1` and `/emby`, source equivalence, track choices, timeline, output compatibility and stateless signed grant construction; no direct database driver |
| `playstate` | Admission, 64×64 sharded active sessions, single authoritative 64-shard `playstateoverlay` (`overlay.go`), durable progress, watched state and user-level container rollups |
| `compute` | Single scheduler ownership (`compute.Scheduler` owns slot accounting, 2-tier EDF queues, warm-stream affinity, and cross-seek handle reuse; `gpupool.Pool` is a pure process supervisor), unified producer FSM, zero-copy Arena FD streaming and immediate seek preemption |

The [architecture checks](../../internal/archlint/clean_room_archlint_test.go) (running over a single cached AST walk) and [OpenAPI codegen checks](../../internal/archlint/openapi_codegen_test.go) (`TestGeneratedAPIContractsInSync`) enforce dependency direction, OpenAPI ↔ Go DTO contract sync, package cohesion budgets, a thin SQL-free composition root, and database mutation rules. Do not solve a cyclic dependency with a second copy of a business rule in the adapter or handler. Pass the narrow operation needed by the caller.

## Startup and termination

The [node lifecycle](../../cmd/goby/node_lifecycle.go) separates construction from serving. At startup, the server:

1. Opens foreground and background PostgreSQL pools and runs baseline schema initialization.
2. Initializes explicitly separated blob stores (`PGCustomBlobStore` with 256-shard LRU `DiskReadThroughCache` for curated assets, and `LocalCAS` for rebuildable local derivatives), loads signing keys, and warms the in-memory revocation cache.
3. Wires direct typed callbacks (`media.CatalogProjector`, `identity.OnRevocation`, `playstate.OnDelta`/`OnLiveSessionChanged`, `jobs.Runner.Wake`/`OnChanged`) and starts the disk-backed `MmapDirectory` `goby-search` subprocess (resuming immediately from persisted index + `goby_search_meta.json` watermark on warm restarts, or running a multi-threaded cold rebuild), the isolated `gpupool` Rust worker pools (`VideoPool` running `goby-video-worker`, and one lane-multiplexed `CPUPool` running `goby-cpu-worker` with interactive priority over background jobs), playstate flusher, local ingest revision sweeper, and background job consumers.
4. Exposes the HTTP listener (default `:8096`) with `/healthz` (unauthenticated liveness/readiness check backed by PostgreSQL ping).

On shutdown, the server stops accepting HTTP requests, cancels periodic loops, lets active handlers and background jobs exit cleanly, synchronously flushes dirty playstate, and closes helper subprocesses, caches and database pools. Any interrupted durable job remains recoverable via lease expiry on restart.

## Authority and lifetime

| Fact | Authority | Derived or temporary copies | Recovery boundary |
| --- | --- | --- | --- |
| User policy, grants, account and login state | PostgreSQL | Token and revocation caches | Reload from PostgreSQL; never infer permission from cached media |
| Catalog, editions, assets, relationships, curation | PostgreSQL | Sharded item detail cache, home views, disk-backed `MmapDirectory` Tantivy index | Warm restart resumes from disk + incremental keyset sweep; cold rebuild replays from committed PostgreSQL rows |
| Physical source | Read-only backend plus stored asset identity and `media_revision` | Open handles, 64 KiB pages, Rust-built container indexes | Re-resolve or rescan; a database backup does not contain the movie |
| Irreplaceable curated custom assets | PostgreSQL `custom_blobs` (`PGCustomBlobStore`) | Local 256-shard LRU `DiskReadThroughCache` and resized HTTP image variants | Captured automatically by PostgreSQL backups (`pgBackRest` / `pg_dump`) |
| Rebuildable derived artifacts | No independent authority | Local NVMe `GOBY_BLOB_DIR` (extracted subtitles, `.ass-fonts.json` / `.pgs-manifest.json` sidecars, BIF, thumbnails) | Safe to discard; rebuilt transparently on demand or rescan |
| Playback state and resume | `user_item_state` and `user_container_state` in PostgreSQL | Coalesced dirty progress, 64-shard `playstateoverlay` live overlay and 64×64 sharded active in-memory sessions | Flush accepted changes on clean shutdown; recover on restart from committed state |
| Work to execute | `jobs` table in PostgreSQL | Direct `Runner.Wake()` signals, helper state, partial output | Reclaim expired leases and recheck target revision before publishing |
| Delivery acceleration | No independent authority | Block cache pages, remux buffers, shared Arena FDs and local segment ring/spill | Discard and recompute freely |

## Transactions and in-process propagation

PostgreSQL is the commit point. The [baseline schema](../../internal/platform/pg/migrations/0001_baseline.sql) does not use business triggers. There is no in-process JSON event bus: writers update domain rows and enqueue durable follow-up jobs inside the owning transaction, then invoke strongly-typed in-process hooks directly with zero JSON serialization:

- **Catalog & asset mutations:** Publishers emit a typed [CatalogDelta](../../internal/core/catalog/delta.go) to [CatalogProjector](../../internal/core/media/catalog_sync.go), which executes in a deterministic three-step order: (1) synchronously invalidate asset, detail and home caches, (2) enqueue non-asset-only changes into `SearchSyncer.EnqueueDelta` (including `needsSweep` for library-wide deltas), and (3) push SSE `catalog_changed` hints. `ingest` and `metadata` remain decoupled from `catalog` via narrow callback hooks adapted in `cmd/goby/node.go`.
- **Identity revocations:** `identity.Service` synchronously updates its local token and revocation caches in-method and fires `OnRevocation` directly to the SSE hub.
- **Playstate & live sessions:** `playstate.Service` synchronously updates its 64×64 sharded active session table and authoritative 64-shard [live overlay](../../internal/core/playstate/overlay.go) (consumed directly by unified `catalog.Service` via [internal/kernel/playstateoverlay](../../internal/kernel/playstateoverlay) without duplicating state or maintaining a separate `catalog.Index`/`homeLatestCache`), bumps home-cache generations, and invokes `OnDelta` / `OnLiveSessionChanged` directly to the SSE hub. Flushed progress entries stay in the bounded TTL/LRU overlay across PostgreSQL flushes so concurrent catalog reads with an older MVCC snapshot never lose Read-Your-Writes.
- **Jobs:** `jobs.Runner.Wake()` signals local worker channels directly and notifies admin SSE subscribers via `OnChanged`.

### Catalog reads and search visibility

A catalog mutation invalidates affected item details, navigation and home caches immediately without waiting for Tantivy, and notifies the [catalog search engine](../../internal/core/catalog/search_engine.go) to re-index changed item IDs from committed PostgreSQL rows. PostgreSQL 17 is the sole authoritative engine for all deterministic catalog grids (unfiltered library browsing, multi-facet filtering, watched/favorite filters, sorting, Home shelves, item details, and series/album drill-downs) using composite, partial, and GIN indexes; dynamic multi-facet `QueryLongTail` and `ListEntities` execute with `pgx.QueryExecModeExec` to avoid backend prepared-statement cache churn. Tantivy (`goby-search`) serves strictly as a lean full-text / CJK / prefix matcher backed by a disk `MmapDirectory` (`--index-dir` / `GOBY_SEARCH_DIR`, defaulting to `<GOBY_BLOB_DIR>/search` when `GOBY_BLOB_DIR` is set, with an in-RAM fallback for tests) and an atomic persisted watermark sidecar (`goby_search_meta.json`), returning BM25-ranked `item_id`s from fast fields (zero stored summary duplication) that PostgreSQL 17 hydrates in a single primary-key lookup (`LoadItemSummariesByIDs`) with live per-user playstate overlay. On warm restarts, `goby-search` resumes serving immediately with zero search downtime and runs bounded keyset incremental sweeps (`LIMIT 2000` on `(search_updated_at, id)`). On a cold rebuild (missing or wiped index directory), it streams committed rows via a page-scoped batched CTE (`ents`, eliminating `LEFT JOIN LATERAL` N+1 queries) into non-deleting `InsertBatch` + a multi-threaded bulk writer (`>= 64 MiB` heap, released on commit); only full-text search fails fast with `ErrSearchUnavailable` during a cold rebuild, while all catalog browsing, Home, and detail reads remain available.

### Identity and policy

A login authenticates a principal. Library grants, account status, content restrictions, download and transcode policy constrain every operation. Media grants carry a narrower decision validated on every delivery request. The [identity service](../../internal/core/identity/service.go) maintains an in-memory [revocation cache](../../internal/core/identity/revocation.go) updated immediately on local account/session mutations and reconciled periodically against PostgreSQL.

The [Admin user directory](../../internal/core/identity/users_page.go) uses keyset pagination (ID cursor, or normalized username + ID cursor for case-insensitive prefix search), default 50, maximum 200, resolving library grants only for returned IDs.

## Resource ownership and failure behavior

Interactive HTTP requests and background jobs use separate PostgreSQL connection pools (`foreground` vs `background`). When live playback transcoding or media plane pressure is active (`scheduler.PlaybackPressure()`), the [job runner](../../internal/core/jobs/jobs.go) pauses claiming new background jobs while letting already running jobs finish cleanly.

| Failure | Correct response | Incorrect inference |
| --- | --- | --- |
| Search commit stalls | Continue catalog invalidation; retry or rebuild Tantivy index | A route can use an obsolete file revision until search commits |
| Helper subprocess crashes or stalls | `gpupool` sends `SIGKILL` after 250 ms cancel timeout and respawns a clean worker | Retain a poisoned helper or splice partial bytes into an existing HTTP response |
| Background job interrupted by restart | Reclaim expired lease and recheck target `media_revision` before publishing | A stale job's late result overwrites a newer revision |
| Client disappears | Expire active session and preserve last committed position | Loss of connectivity means the title was watched |
| Database restored from `pg_dump` / `pgBackRest` | Start server against restored PostgreSQL (which already contains `custom_blobs`); clear/rebuild local `GOBY_BLOB_DIR`, `GOBY_SEARCH_DIR` (if separate), and segment cache | Pre-restore caches remain valid without checking revision |
