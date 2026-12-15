# Runtime, ownership and consistency

[Architecture](README.md) · [Library and storage](library-and-storage.md) · [Playback](playback.md)

Goby runs as one Go server process backed by PostgreSQL 17 and two locally managed Rust subprocesses (`goby-search` and `goby-media-worker`). All HTTP handlers, in-process projections, compute scheduling and background jobs live in that single server process.

## Process boundaries

| Unit | Owns | Interface |
| --- | --- | --- |
| [goby](../../cmd/goby) | Configuration, dependency wiring, HTTP listener (Native, Admin, Media, Emby, embedded UI), job runner and shutdown | Public HTTP handlers, PostgreSQL pools, local subprocess supervision |
| [goby-search](../../cmd/goby-search) | Local Tantivy full-text index, query and commit operations | [Search client](../../internal/platform/search) over local Unix/loopback IPC |
| [goby-media-worker](../../cmd/goby-gpu-helper) | Probing, GPU/CPU video & audio transcoding, subtitle burn-in, thumbnails/BIF, marker detection and font subsetting (`--profile gpu\|cpu\|font`) | Local [helperwire](../../internal/kernel/helperwire) Unix socket, passed file descriptors, `mediaframe.v1` stream |
| PostgreSQL 17 | Sole transactional store for catalog, identity, playstate, curation and durable jobs | Foreground and background `pgxpool` pools |
| Storage backends | Read-only source media bytes and mutable content-addressed blobs | Read-only source interface, separate blob store interface |

The server is a Go program built with `CGO_ENABLED=0` for release. Native media libraries (`libav*`, `libplacebo`, `libass`, `libharfbuzz`, `libwoff`) live strictly inside `goby-media-worker`, never inside the Go HTTP server. Software execution is a valid configuration. No external message broker or remote worker daemon is required.

### Code ownership

The [composition root](../../cmd/goby/node.go) injects repositories, policies, schedulers, helpers and callbacks. It does not import database drivers or execute SQL. HTTP routing and protocol translation depend on core services, not the reverse. The [kernel](../../internal/kernel) holds reusable formats and algorithms (including pure-Go MP4/MKV CMAF indexing in [internal/kernel/cmaf/indexer](../../internal/kernel/cmaf/indexer)). The [platform](../../internal/platform) supplies PostgreSQL, storage, blob, in-process event bus, segment cache, search and observability implementations. The [core](../../internal/core) owns domain rules and their corresponding storage operations. The media plane coordinates requests for bytes; it is not the catalog transaction layer.

| Domain | Decision it owns |
| --- | --- |
| `identity` | Login sessions, roles, grants, account policy and revocation state |
| `catalog`, `collections` | Item and library reads, visibility, navigation, shared collections, query projections and user overlays |
| `media`, `metadata` | Asset resolution, library operations, catalog invalidation, canonical metadata, curation and local `.nfo`/provider imports |
| `ingest`, `jobs` | Storage reconciliation, durable work descriptions, execution leases and publication of results |
| `playback` | Source equivalence, track choices, timeline, output compatibility and grant construction; no direct database driver |
| `playstate` | Admission, durable progress, watched state and user-level container rollups |
| `compute` | Producer ownership, local helper slot pool, 2-tier EDF scheduling and seek preemption |

The [architecture checks](../../internal/archlint/clean_room_archlint_test.go) enforce dependency direction, package cohesion budgets, a thin SQL-free composition root, and database mutation rules. Do not solve a cyclic dependency with a second copy of a business rule in the adapter or handler. Pass the narrow operation needed by the caller.

## Startup and termination

The [node lifecycle](../../cmd/goby/node_lifecycle.go) separates construction from serving. At startup, the server:

1. Opens foreground and background PostgreSQL pools and runs baseline schema initialization.
2. Loads signing keys, buffering policy, and warms the in-memory revocation cache.
3. Starts the in-process [event bus](../../internal/platform/bus), `goby-search` subprocess, the three isolated `goby-media-worker` pools (`VideoPool` on `--profile gpu`, `InteractiveCPUPool` and `BackgroundCPUPool` on `--profile cpu`), catalog synchronization, playstate flusher, and background job consumers.
4. Exposes the HTTP listener (default `:8096`) with `/healthz` and `/readyz`.

On shutdown, the server stops accepting HTTP requests, cancels periodic loops, lets active handlers and background jobs exit cleanly, flushes dirty playstate, and closes helper subprocesses, caches and database pools. Any interrupted durable job remains recoverable via lease expiry on restart.

## Authority and lifetime

| Fact | Authority | Derived or temporary copies | Recovery boundary |
| --- | --- | --- | --- |
| User policy, grants, account and login state | PostgreSQL | Token and revocation caches | Reload from PostgreSQL; never infer permission from cached media |
| Catalog, editions, assets, relationships, curation | PostgreSQL | Sharded item detail LRU, home views, local Tantivy index | Rebuild from committed PostgreSQL rows |
| Physical source | Read-only backend plus stored asset identity and `media_revision` | Open handles, 64 KiB pages, pure-Go container indexes | Re-resolve or rescan; a database backup does not contain the movie |
| Custom or generated media objects | Blob store content and committed references | Decoded, resized or locally cached variants | Back up alongside PostgreSQL; rebuild derivatives on demand |
| Playback state and resume | `user_item_state` and `user_container_state` in PostgreSQL | Coalesced dirty progress and active in-memory sessions | Flush accepted changes; recover on restart from committed state |
| Work to execute | `jobs` table in PostgreSQL | In-process wakeups, helper state, partial output | Reclaim expired leases and recheck target revision before publishing |
| Delivery acceleration | No independent authority | Block cache pages, remux buffers, local segment ring | Discard and recompute freely |

## Transactions and in-process propagation

PostgreSQL is the commit point. The [baseline schema](../../internal/platform/pg/migrations/0001_baseline.sql) does not use business triggers. Writers update domain rows and enqueue durable follow-up jobs inside the owning transaction, then publish lightweight hints on the in-process [event bus](../../internal/platform/bus/bus.go) (`TopicCatalog`, `TopicJobWakeup`, `TopicPlayback`, `TopicUserState`, `TopicRevocation`, `TopicPolicy`). Because all consumers live in the same process, invalidation is immediate and requires no `search_outbox` or `cluster_events` replication tables.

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
| Database restored from `pg_dump` | Start server against restored DB and matching blob directory; clear/rebuild Tantivy and segment cache | Pre-restore caches remain valid without checking revision |
