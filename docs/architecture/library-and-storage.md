# Library, storage and recovery

[Architecture](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Playback](playback.md)

The library is a set of logical works and presentations backed by physical evidence. A filesystem path answers where to read bytes today. It must not be the identity of a user's history, a curated edition or a shared collection. Ingest therefore reconciles evidence with existing relationships instead of regenerating the catalog from filenames on every pass.

## What is stored

| Record | Meaning | Identity that must survive |
| --- | --- | --- |
| `libraries` | Access and scan boundary, storage URI and library type | Library membership and grants across ordinary rescans |
| `catalog_items` | Movie, series, season, episode or another logical catalog entry, including 1:1 canonical metadata fields, locks, artwork references, and materialized video summary columns (`primary_video_codec`, `max_video_height`, `has_hdr`) | User history, curated metadata, collections, ordering and parent relationships |
| `media_versions` | A selectable presentation of one item, including edition review information | A user's explicit version choice and curated edition equivalence |
| `media_assets` | Physical evidence: library-relative path, validators, size, fingerprint, `media_revision`, `local_ingest_revision` and technical facts | File identity across a confirmed move; revision changes when old derived data is no longer valid |
| `playable_segments` | Ordered mapping of a version to asset windows | Which portion of which file represents each part or episode |
| `media_streams`, `media_attachments`, `media_markers` | Tracks, embedded resources and timed information | Meaning within an asset or presentation, not a global stream index |
| `entities`, `item_entities` | Shared people, studios, genres or other entities and their item bindings | Relationships affected by shared edits |
| `user_item_state`, `user_container_state` | Per-user resume, favorites, watched state and container summaries | User and logical item, independent of selected rendition |
| `collections`, `collection_entries`, `collection_shares` | Membership, order, ownership and explicit sharing | A share is not a grant to otherwise inaccessible media |

A two-disc film is one item with an ordered version containing two asset references. Playback of that version crosses the boundary on one logical timeline. Pinning one physical asset instead selects that file. Conversely, a single file containing two episodes can supply two distinct logical items through separate windows. The [segment mapping](../../internal/core/ingest/pg_repo.go) can use chapter evidence or proportional slices. A physical file's duration is not necessarily the duration of the work. See [time coordinates](playback.md#time-coordinates).

A technical version label, equal title or similar bitrate does not prove the same cut. A reviewed edition group narrows source equivalence but never bypasses timeline or track compatibility. Reconciliation preserves explicit split and merge bindings rather than reassigning them from a new filename guess.

## Reconciliation pipeline

The [scanner](../../internal/core/ingest/scanner.go) and [directory-tree walker](../../internal/core/ingest/tree_scan.go) own traversal and reconciliation; [reconcile.go](../../internal/core/ingest/reconcile.go) owns batch matching and relocation; [pg_repo.go](../../internal/core/ingest/pg_repo.go) owns SQL, transaction boundaries and durable changes. [Job handlers](../../internal/core/jobs/handlers/handlers.go) resolve a library target and invoke the same scanner; there is no second importer.

1. **Establish scope.** Resolve the read-only backend and normalize the optional relative prefix. A prefix pass reconciles only the requested subtree and is not evidence about the rest of the library.
2. **Walk directories concurrently without global ordering.** On POSIX libraries, `POSIXBackend.WalkDirs` traverses directories concurrently using a bounded worker pool with `os.Root` symlink confinement, ancestor-cycle detection and pre-stat `NameFilter` pruning. Remote backends (S3, WebDAV) stream via `WalkStream`/`Walk` in any order—no global UTF-8 `COLLATE "C"` lexical ordering is required.
3. **Group by directory and batch-load existing rows.** Media entries and adjacent sidecars (subtitles, `.nfo` metadata, artwork, including TV show parent-directory sidecar inheritance into `Season` folders) are grouped by parent directory and reconciled in bounded batches against PostgreSQL via `LoadExistingAssetsByPaths` (reusing the `UNIQUE (library_id, rel_path)` index with zero schema changes).
4. **Classify evidence with zero WAL writes for unchanged files.** Compare size, modification time, applicable strong ETag validators and sidecar digest. Unchanged active rows are recorded directly in the compact chunked [seenIDSet](../../internal/core/ingest/seen_ids.go) bitmap (65,536 IDs per 8 KiB chunk; ~1.25 MiB for 10M files) with zero PostgreSQL writes; rows with `jobs_revision < media_revision` still recover missing follow-up jobs.
5. **Relocate moves and publish committed work.** For newly discovered paths in non-empty libraries, query `LoadRelocationCandidates` by size, fast-filter already-seen IDs via `seenIDSet`, verify via `Backend.Stat` that the old location disappeared, and relocate in place via `RelocateAssets` to preserve `asset_id` and watch history. Remaining new or modified files are probed (or marked pending) and committed in bulk batches (`UpsertBatch` / `UpsertBatchWithQueue`).
6. **Diff absence via `seenIDSet` at EOF.** After a clean full enumeration (`prefix == ""` and zero scan errors), stream active asset IDs via keyset pagination (`LoadActiveAssetsPage`), diff against `seenIDSet`, and mark absent assets missing in batches of 2,048 (`MarkMissing`). Marking an asset missing preserves logical items and watch history; library and container item counts are computed live from indexed `catalog_items` and `catalog_orderings` rows with zero count-table write contention.

### Scope and failure semantics

| Input | Work allowed | Missing-file rule |
| --- | --- | --- |
| Uninterrupted full pass | Discover, update, relocate, recover jobs and reconcile absence (any walk order) | Only after complete enumeration without scan errors |
| Prefix or single-file scan | Reconcile the requested subtree or file and look up potential moves | Do not infer library-wide absence |
| Trusted `ScanDelta` input | Process changed locations before explicit deletions | Confirm absence against storage |
| Interrupted or errored traversal | Keep already committed directory batches | No absence sweep from incomplete evidence |

### Metadata and derived work

Local `.nfo` sidecars (via the read-only `emby_nfo` `Importer` in [internal/kernel/metacodec](../../internal/kernel/metacodec)) and external metadata scrapers feed the [metadata service](../../internal/core/metadata), which normalizes inputs into canonical fields in PostgreSQL. Provider results and local imports respect administrator-locked fields. User-uploaded and scraped curated artwork writes directly into PostgreSQL `custom_blobs` without modifying the read-only media source tree.

A library scan can enqueue follow-up jobs for sidecar import, scraping, media probing/analysis, subtitle extraction and thumbnail/BIF generation. Publication authority is more important than execution count: before publishing results, handlers verify the job lease and target `media_revision`.

## Reading without rebuilding the library

The unified [catalog.Service](../../internal/core/catalog/service.go) (which replaces the former `catalog.Index` and `homeLatestCache`) reads deterministic views directly from PostgreSQL 17, accelerated by the single-level sharded [detail cache](../../internal/core/catalog/detail_cache.go) and [home cache](../../internal/core/catalog/home_cache.go) with safety TTLs and epoch-based invalidation. `DetailCache` caches full static item details (`ItemDetail`) independently of user identity. Permission checks and per-user watch overlays are applied at read time—reading uncommitted and recent live progress directly from `playstate`'s single authoritative 64-shard [live overlay](../../internal/core/playstate/overlay.go) via [playstateoverlay](../../internal/kernel/playstateoverlay) (zero allocation on standard pages, retained within its bounded TTL across flushes to avoid MVCC snapshot Read-Your-Writes races). Library-local edits invalidate only the affected library via `CatalogProjector`; shared entity edits invalidate affected libraries.

## Storage classes

| Class | Implementations and purpose | Loss and replacement |
| --- | --- | --- |
| Source | [POSIX, S3 or WebDAV](../../internal/platform/storage) behind concurrent directory walk, stat, range and random-access operations | External read-only origin of media bytes. Preserve separately. |
| Curated custom blobs | PostgreSQL `custom_blobs` TOAST table ([PGCustomBlobStore](../../internal/platform/blob/custom_pg.go)) paired with a local disk read-through cache served on `Pools.Background` | Holds irreplaceable user-uploaded/curated posters, backdrops, avatars and uploaded external subtitles. Backed up atomically with PostgreSQL. |
| Rebuildable local derivatives | Local NVMe directory ([LocalCAS](../../internal/platform/blob/local_cas.go)), routed explicitly by `mediaplane` (`DerivedBlobs` / `BlobScopeDerived`) separately from `CustomBlobs` | Holds extracted subtitles (including precomputed PGS/ASS sidecar manifests), embedded ASS fonts and generated BIF/thumbnails. Safe to wipe; rebuilt automatically on demand or rescan. |
| Media index | On-demand MP4/MKV sample/keyframe index built in Rust (`goby-cpu-worker` via [RustRemuxEngine](../../internal/core/media/rust_remux.go)) and cached in process `ShardedSIEVE` (lean Go types in [internal/kernel/cmaf](../../internal/kernel/cmaf)) | Pure in-memory accelerator; rebuilt transparently on cache miss or `media_revision` bump. |
| Delivery cache | Local POSIX reads bypass `BlockReadAheadCache` directly via the OS page cache; remote S3/WebDAV origins lazily initialize the `ShardedSIEVE` 64 KiB page [BlockReadAheadCache](../../internal/mediaplane/block_cache.go), paired with the zero-copy `memfd` Arena / `sendfile(2)` [segment ring](../../internal/platform/segcache/segcache.go) | Pure accelerator; safe to discard at any time. |
| Search | Stateless in-RAM `goby-search` Tantivy index (zero on-disk index directory) | Pure in-memory projection; rebuilt automatically from PostgreSQL on startup. |

## Backup, restore and schema boundary

Disaster recovery uses standard PostgreSQL operational primitives rather than a custom archive format:

1. Take a consistent PostgreSQL 17 backup (`pgBackRest` WAL-incremental backup or `pg_dump -Fc`), which automatically captures 100% of authoritative state including `custom_blobs`, alongside your environment secret (`GOBY_SIGNING_SECRET`).
2. To restore, stop `goby`, restore PostgreSQL (`pgBackRest` / `pg_restore`), clear local derived directories (`GOBY_BLOB_DIR`, `GOBY_SEGCACHE_DIR`), and start `goby`. The stateless in-RAM Tantivy index, derived artifacts and delivery caches rebuild cleanly from committed PostgreSQL rows.

The project maintains one flattened pre-release [PG17 baseline](../../internal/platform/pg/migrations/0001_baseline.sql) rather than a legacy migration chain. Repository tests run against real ephemeral PG17 template databases via [internal/platform/pg/pgtest](../../internal/platform/pg/pgtest) rather than hand-written in-memory database emulators. See the [deployment guide](../../deploy/oci/README.md) for operational setup.
