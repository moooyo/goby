# Runtime, ownership and consistency

[Architecture](README.md) · [Library and storage](library-and-storage.md) · [Playback](playback.md)

Goby runs as one Go server process backed by PostgreSQL 17 and two locally managed Rust subprocesses (`goby-search` and `goby-media-worker`). All HTTP handlers, in-process projections, compute scheduling and background jobs live in that single server process.

## Process boundaries

| Unit | Owns | Interface |
| --- | --- | --- |
| [goby](../../cmd/goby) | Configuration, dependency wiring, HTTP listener (Native, Admin, Media, Emby, embedded UI), job runner and shutdown | Public HTTP handlers, PostgreSQL pools, local subprocess supervision |
| [goby-search](../../cmd/goby-search) | Local Tantivy full-text index, query and commit operations | [Search client](../../internal/platform/search) over local Unix/loopback IPC |
| [goby-media-worker](../../cmd/goby-media-worker) | Probing, GPU/CPU video & audio transcoding, subtitle burn-in, thumbnails/BIF, marker detection and font subsetting (`--profile gpu\|cpu\|font`) | Local [helperwire](../../internal/kernel/helperwire) Unix socket, passed `in`/`out`/`arena` file descriptors (`SCM_RIGHTS`), `mediaframe.v1` stream (inline or zero-copy `FlagArenaOffset` descriptors) |
| PostgreSQL 17 | Sole transactional store for catalog, identity, playstate, curation, irreplaceable custom blobs (`custom_blobs`) and durable jobs | Foreground and background `pgxpool` pools |
| Storage backends | Read-only source media bytes and disposable local NVMe derivative cache | Read-only source interface; split `blob.Store` (`PGCustomBlobStore` + local `LocalCAS` unified for reads by `LayeredStore`) |

The server is a Go program built with `CGO_ENABLED=0` for release. Native media libraries (`libav*`, `libplacebo`, `libass`, `libharfbuzz`, `libwoff`) live strictly inside `goby-media-worker`, never inside the Go HTTP server. Software execution is a valid configuration. No external message broker or remote worker daemon is required.

### Code ownership

The [composition root](../../cmd/goby/node.go) injects repositories, policies, schedulers, helpers and typed callbacks. It does not import database drivers or execute SQL. HTTP routing and protocol translation depend on core services, not the reverse. The [kernel](../../internal/kernel) holds pure stdlib reusable formats and algorithms (including pure-Go MP4/MKV CMAF indexing in [internal/kernel/cmaf/indexer](../../internal/kernel/cmaf/indexer) and read-only `.nfo` import in [internal/kernel/metacodec](../../internal/kernel/metacodec)). The [platform](../../internal/platform) supplies PostgreSQL (including the ephemeral PG17 template-database test harness in [internal/platform/pg/pgtest](../../internal/platform/pg/pgtest)), storage, split blob stores, zero-copy segment cache, search and observability implementations. The [core](../../internal/core) owns domain rules and their corresponding PostgreSQL repositories (all six legacy hand-written in-memory database emulators have been removed). The media plane coordinates requests for bytes; it is not the catalog transaction layer.

| Domain | Decision it owns |
| --- | --- |
| `identity` | Login sessions, roles, grants, account policy and synchronous revocation state |
| `catalog`, `collections` | Item and library reads, visibility, navigation, shared collections, query projections and typed `CatalogDelta` definitions |
| `media`, `metadata` | Asset resolution (`BackendForLibrary` cache), library operations, `CatalogProjector`, canonical metadata, curation and read-only `.nfo`/provider imports |
| `ingest`, `jobs` | Concurrent directory-tree storage reconciliation, compact `seenIDSet` absence diffing, durable work descriptions, execution leases and publication of results |
| `playback` | Source equivalence, track choices, timeline, output compatibility and stateless signed grant construction; no direct database driver |
| `playstate` | Admission, single authoritative 64-shard live overlay (`overlay.go`), durable progress, watched state and user-level container rollups |
| `compute` | Producer ownership, local helper slot pool, 2-tier EDF scheduling, zero-copy Arena FD streaming and immediate seek preemption |

The [architecture checks](../../internal/archlint/clean_room_archlint_test.go) enforce dependency direction, package cohesion budgets, a thin SQL-free composition root, and database mutation rules. Do not solve a cyclic dependency with a second copy of a business rule in the adapter or handler. Pass the narrow operation needed by the caller.

## Startup and termination

The [node lifecycle](../../cmd/goby/node_lifecycle.go) separates construction from serving. At startup, the server:

1. Opens foreground and background PostgreSQL pools and runs baseline schema initialization.
2. Initializes split blob stores (`PGCustomBlobStore` for curated assets, local NVMe directory for rebuildable derivatives, and `LayeredStore` for unified reads), loads signing keys, and warms the in-memory revocation cache.
3. Wires direct typed callbacks (`media.CatalogProjector`, `identity.OnRevocation`, `playstate.OnDelta`/`OnLiveSessionChanged`, `jobs.Runner.Wake`/`OnChanged`) and starts the `goby-search` subprocess, the three isolated `goby-media-worker` pools (`VideoPool` on `--profile gpu`, `InteractiveCPUPool` and `BackgroundCPUPool` on `--profile cpu`), playstate flusher, and background job consumers.
4. Exposes the HTTP listener (default `:8096`) with `/healthz` (unauthenticated liveness/readiness check backed by PostgreSQL ping).

On shutdown, the server stops accepting HTTP requests, cancels periodic loops, lets active handlers and background jobs exit cleanly, synchronously flushes dirty playstate, and closes helper subprocesses, caches and database pools. Any interrupted durable job remains recoverable via lease expiry on restart.

## Authority and lifetime

| Fact | Authority | Derived or temporary copies | Recovery boundary |
| --- | --- | --- | --- |
| User policy, grants, account and login state | PostgreSQL | Token and revocation caches | Reload from PostgreSQL; never infer permission from cached media |
| Catalog, editions, assets, relationships, curation | PostgreSQL | Sharded item detail LRU, home views, local Tantivy index | Rebuild from committed PostgreSQL rows |
| Physical source | Read-only backend plus stored asset identity and `media_revision` | Open handles, 64 KiB pages, pure-Go container indexes | Re-resolve or rescan; a database backup does not contain the movie |
| Irreplaceable curated custom assets | PostgreSQL `custom_blobs` (`PGCustomBlobStore`) | Resized HTTP image variants | Captured automatically by PostgreSQL backups (`pgBackRest` / `pg_dump`) |
| Rebuildable derived artifacts | No independent authority | Local NVMe `GOBY_BLOB_DIR` (extracted subtitles, BIF, thumbnails, index blobs) | Safe to discard; rebuilt transparently on demand or rescan |
| Playback state and resume | `user_item_state` and `user_container_state` in PostgreSQL | Coalesced dirty progress, 64-shard `playstate` live overlay and active in-memory sessions | Flush accepted changes on clean shutdown; recover on restart from committed state |
| Work to execute | `jobs` table in PostgreSQL | Direct `Runner.Wake()` signals, helper state, partial output | Reclaim expired leases and recheck target revision before publishing |
| Delivery acceleration | No independent authority | Block cache pages, remux buffers, shared Arena FDs and local segment ring/spill | Discard and recompute freely |

## Transactions and in-process propagation

PostgreSQL is the commit point. The [baseline schema](../../internal/platform/pg/migrations/0001_baseline.sql) does not use business triggers. There is no in-process JSON event bus: writers update domain rows and enqueue durable follow-up jobs inside the owning transaction, then invoke strongly-typed in-process hooks directly with zero JSON serialization:

- **Catalog & asset mutations:** Publishers emit a typed [CatalogDelta](../../internal/core/catalog/delta.go) to [CatalogProjector](../../internal/core/media/catalog_sync.go), which executes in a deterministic three-step order: (1) synchronously invalidate asset, detail and home caches, (2) enqueue non-asset-only changes into `SearchSyncer.EnqueueDelta` (including `needsSweep` for library-wide deltas), and (3) push SSE `catalog_changed` hints. `ingest` and `metadata` remain decoupled from `catalog` via narrow callback hooks adapted in `cmd/goby/node.go`.
- **Identity revocations:** `identity.Service` synchronously updates its local token and revocation caches in-method and fires `OnRevocation` directly to the SSE hub.
- **Playstate & live sessions:** `playstate.Service` synchronously updates its authoritative 64-shard [live overlay](../../internal/core/playstate/overlay.go) (read directly by `catalog` via `LivePlaystateOverlay` without duplicating state), bumps home-cache generations, and invokes `OnDelta` / `OnLiveSessionChanged` directly to the SSE hub. Flushed progress entries stay in the bounded TTL/LRU overlay across PostgreSQL flushes so concurrent catalog reads with an older MVCC snapshot never lose Read-Your-Writes.
- **Jobs:** `jobs.Runner.Wake()` signals local worker channels directly and notifies admin SSE subscribers via `OnChanged`.

### Catalog reads and search visibility

A catalog mutation invalidates affected item details, navigation, home and user-state ID-set caches immediately without waiting for Tantivy, and notifies the [catalog search engine](../../internal/core/catalog/search_engine.go) to re-index changed item IDs from committed PostgreSQL rows. Tantivy (`goby-search`) is the sole production read engine for full-text search and all catalog grids (unfiltered, multi-facet, and watched/favorite grids via generation-fenced cached sparse user ID sets); PostgreSQL 17 serves Home shelves (`Resume`, `NextUp`, `Latest`), item details, and series/album drill-downs directly. Tantivy is a derived read projection, never the authority for user entitlements or watch state. Library access and per-user overlays apply at query time. Deleting the local Tantivy directory triggers an automatic full rebuild on startup; search and grid endpoints fail fast with `ErrSearchUnavailable` while rebuilding, while Home and detail reads remain available.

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
| Database restored from `pg_dump` / `pgBackRest` | Start server against restored PostgreSQL (which already contains `custom_blobs`); clear/rebuild local `GOBY_BLOB_DIR`, Tantivy and segment cache | Pre-restore caches remain valid without checking revision |
