# Library, storage and recovery

[Architecture](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Playback](playback.md)

The library is a set of logical works and presentations backed by physical evidence. A filesystem path answers where to read bytes today. It must not be the identity of a user's history, a curated edition or a shared collection. Ingest therefore reconciles evidence with existing relationships instead of regenerating the catalog from filenames on every pass.

## What is stored

| Record | Meaning | Identity that must survive |
| --- | --- | --- |
| `libraries` | Access and scan boundary, storage URI and library type | Library membership and grants across ordinary rescans |
| `catalog_items` | Movie, series, season, episode or another logical catalog entry, including 1:1 canonical metadata fields, locks, artwork references, materialized video summary columns (`primary_video_codec`, `max_video_height`, `has_hdr`), and partial `catalog_items_lib_premiere_year_idx` (`WHERE deleted_at IS NULL`) | User history, curated metadata, collections, ordering and parent relationships |
| `catalog_item_external_ids` | Normalized single-source-of-truth external provider IDs (replacing the removed `catalog_items.external_ids` JSONB column) | Provider matching and deduplication across rescans and metadata refreshes |
| `media_versions` | A selectable presentation of one item, including edition review information | A user's explicit version choice and curated edition equivalence |
| `media_assets` | Physical evidence: `COLLATE "C"` library-relative path, validators, size, fingerprint, `media_revision`, `local_ingest_revision` (indexed by partial `media_assets_probe_attention_idx`), technical facts, and inlined JSONB `streams`, `attachments`, and `markers` columns (retiring the separate `media_streams`, `media_attachments`, and `media_markers` tables) | File identity across a confirmed move; revision changes when old derived data is no longer valid |
| `playable_segments` | Ordered mapping of a version to asset windows | Which portion of which file represents each part or episode |
| `entities`, `item_entities` | Shared people, studios, genres or other entities and their item bindings | Relationships affected by shared edits |
| `user_item_state`, `user_container_state` | Per-user resume, favorites, watched state and container summaries | User and logical item, independent of selected rendition |
| `collections`, `collection_entries`, `collection_shares` | Membership, order, ownership and explicit sharing | A share is not a grant to otherwise inaccessible media |

A two-disc film is one item with an ordered version containing two asset references. Playback of that version crosses the boundary on one logical timeline. Pinning one physical asset instead selects that file. Conversely, a single file containing two episodes can supply two distinct logical items through separate windows. The [segment mapping](../../internal/core/ingest/pg_repo.go) can use chapter evidence or proportional slices. A physical file's duration is not necessarily the duration of the work. See [time coordinates](playback.md#time-coordinates).

A technical version label, equal title or similar bitrate does not prove the same cut. A reviewed edition group narrows source equivalence but never bypasses timeline or track compatibility. Reconciliation preserves explicit split and merge bindings rather than reassigning them from a new filename guess.

## Reconciliation pipeline

The [scanner](../../internal/core/ingest/scanner.go) and [directory-tree walker](../../internal/core/ingest/tree_scan.go) own traversal and reconciliation; [reconcile.go](../../internal/core/ingest/reconcile.go) owns batch matching and relocation; [pg_repo.go](../../internal/core/ingest/pg_repo.go) owns SQL, transaction boundaries and durable changes. [Job handlers](../../internal/core/jobs/handlers/handlers.go) resolve a library target and invoke the same scanner; there is no second importer.

1. **Establish scope.** Resolve the read-only backend and normalize the optional relative prefix. A prefix pass reconciles only the requested subtree and is not evidence about the rest of the library.
2. **Walk directories concurrently without global ordering.** On POSIX libraries, `POSIXBackend.WalkDirs` (backed by the unified [storage/posix.go](../../internal/platform/storage/posix.go) directory reader core) traverses directories concurrently using a bounded worker pool with `os.Root` symlink confinement, ancestor-cycle detection and pre-stat `NameFilter` pruning. Remote backends (S3, WebDAV) stream via `WalkStream`/`Walk` in any order—no global UTF-8 `COLLATE "C"` lexical ordering is required.
3. **Group by directory and batch-load existing rows.** Media entries and adjacent sidecars (subtitles, `.nfo` metadata, artwork, including TV show parent-directory sidecar inheritance into `Season` folders, matched via unified `sidecarIndex` in [sidecars.go](../../internal/core/ingest/sidecars.go)) are grouped by parent directory and reconciled in bounded batches against PostgreSQL via `LoadExistingAssetsByPaths` (reusing the `UNIQUE (library_id, rel_path)` index with zero schema changes).
4. **Classify evidence with zero WAL writes for unchanged files.** Compare size, modification time, applicable strong ETag validators and sidecar digest. Unchanged active rows are recorded directly in the compact chunked [seenIDSet](../../internal/core/ingest/seen_ids.go) bitmap (65,536 IDs per 8 KiB chunk; ~1.25 MiB for 10M files) with zero PostgreSQL writes; rows where `local_ingest_revision < media_revision` are picked up asynchronously by the background [local ingest sweeper](../../internal/core/ingest/local_ingest_sweeper.go) without inserting per-asset rows into `jobs`.
5. **Relocate moves and publish committed work.** For newly discovered paths in non-empty libraries, query `LoadRelocationCandidates` by size, fast-filter already-seen IDs via `seenIDSet`, verify via `Backend.Stat` that the old location disappeared, and relocate in place via `RelocateAssets` to preserve `asset_id` and watch history. Remaining new or modified files are probed (or marked pending) and committed in bulk batches (`UpsertBatch` / `UpsertBatchWithQueue`), storing streams/attachments/markers inline as JSONB on `media_assets` and bulk-upserting `playable_segments` via `UNNEST`.
6. **Diff absence via `seenIDSet` at EOF.** After a clean full enumeration (`prefix == ""` and zero scan errors), stream active asset IDs via keyset pagination (`LoadActiveAssetsPage`), diff against `seenIDSet`, and mark absent assets missing in batches of 2,048 (`MarkMissing`). Marking an asset missing preserves logical items and watch history; library and container item counts are computed live from indexed `catalog_items` and `catalog_orderings` rows with zero count-table write contention.

### Scope and failure semantics

| Input | Work allowed | Missing-file rule |
| --- | --- | --- |
| Uninterrupted full pass | Discover, update, relocate, recover jobs and reconcile absence (any walk order) | Only after complete enumeration without scan errors |
| Prefix or single-file scan | Reconcile the requested subtree or file and look up potential moves | Do not infer library-wide absence |
| Trusted `ScanDelta` input | Process changed locations before explicit deletions | Confirm absence against storage |
| Interrupted or errored traversal | Keep already committed directory batches | No absence sweep from incomplete evidence |

### Metadata and derived work

Local `.nfo` sidecars (via the read-only `emby_nfo` `Importer` in [internal/kernel/metacodec](../../internal/kernel/metacodec)) and external metadata scrapers feed the [metadata service](../../internal/core/metadata), which normalizes inputs into canonical fields in PostgreSQL. Provider results and local imports respect administrator-locked fields. Uploads persist in PostgreSQL `custom_blobs`. Scraped and sidecar originals go to the imported artwork store when configured, otherwise to `custom_blobs`; neither path writes to the source tree.

A library scan can enqueue follow-up jobs for sidecar import, scraping, media probing/analysis, subtitle extraction and thumbnail/BIF generation. Publication authority is more important than execution count: before publishing results, handlers verify the job lease and target `media_revision`.

### Curated stage previews and automatic media fallbacks

Place browser-ready artwork previews in the media library's reserved `.goby-previews/<catalog-item-id>/` directory for a movie, series, episode, or `other` video item. Use `theme.mp4` (theme video), `theme.mp3` (standalone theme audio), `background.mp4` (silent background preview), or `trailer.mp4` (local trailer). Any source may be omitted. For broad browser support, use a short SDR H.264 MP4 with `faststart` and optional AAC audio, below 32 MiB per clip; MP3 sources are limited to 12 MiB. Keep these assets with the source media when backing up the library.

Library scans discover these reserved files without ingesting them as catalog media items, cache their bytes into local rebuildable `DerivedBlobs` (`LocalCAS`), and persist metadata in `catalog_items.stage_previews`. Unchanged clips are skipped on subsequent rescans, and removed curated clips are pruned on clean full walks without removing background-generated previews.

Video libraries can also opt in to two revision-fenced background generators driven by `AutoMediaSweeper` and `goby-cpu-worker` (`auto_poster_enabled` and `auto_preview_enabled`, with on-demand backfill via `POST /admin/v1/libraries/{libraryId}/backfill-media`):

- **Automatic frame posters (`capture_poster`)**: Samples 3 keyframe candidates (15% / 25% / 40%, with fallbacks when dark/flat), tone-maps HDR PQ/HLG to SDR, scales down to at most 1280px, and stores one JPEG blob in the imported artwork store bound non-lockingly to unlocked empty `poster` and `backdrop` slots (propagating to parent seasons/series when empty, never overwriting real sidecar, scraped, manual, or locked artwork).
- **Automatic hover preview clips (`build_preview_clip`)**: Runs at low priority and yields immediately while live playback is active, splicing 3–4 highlight segments (or one continuous segment for clips under 30s) into a muted SDR H.264 `faststart` MP4 stored in `DerivedBlobs` as a `background` entry with `source: "generated"`. Curated `.goby-previews/` clips always take precedence over generated entries.

At browse time, `GET /api/v1/items/{itemId}/stage-previews` and `GET /media/v1/stage-previews/{itemId}/{source}/content` read exclusively from PostgreSQL and `DerivedBlobs` with zero origin storage I/O (preserving strict Hot-Plane / Cold-Origin isolation). Nothing is generated or transcoded on page load. `StageMediaPreview` renders across Home stage, Detail stage, and `PosterPreview` card hover popups: desktop motion starts muted, standalone theme audio starts only after explicit click, and playback falls back to still artwork when no eligible source plays.

## Reading without rebuilding the library

The unified [catalog.Service](../../internal/core/catalog/service.go) (serving both Native `/api/v1` and `/emby` via shared `SeriesEpisodes`, `ListFacets`, `GetItemSummaries`, and `LongTailFilter.IDs` queries) reads deterministic views directly from PostgreSQL 17, accelerated by the single-level sharded [detail cache](../../internal/core/catalog/detail_cache.go) and [home cache](../../internal/core/catalog/home_cache.go) with safety TTLs and epoch-based invalidation. Dynamic multi-facet `QueryLongTail` and `ListEntities` execute with `pgx.QueryExecModeExec` to avoid PostgreSQL backend prepared-statement cache churn, and the admin diagnostics summary (`diagnostics.querySummary` in [diagnostics.go](../../internal/core/catalog/diagnostics/diagnostics.go)) runs a single-pass conditional aggregation (`FILTER (WHERE ...)`) behind a 30s `singleflight` cache. `DetailCache` caches full static item details (`ItemDetail`) independently of user identity. Permission checks and per-user watch overlays are applied at read time—reading uncommitted and recent live progress directly from `playstate`'s single authoritative 64-shard [live overlay](../../internal/core/playstate/overlay.go) via [playstateoverlay](../../internal/kernel/playstateoverlay) (zero allocation on standard pages, retained within its bounded TTL across flushes to avoid MVCC snapshot Read-Your-Writes races). Library-local edits invalidate only the affected library via `CatalogProjector`; shared entity edits invalidate affected libraries.

## Storage classes

| Class | Implementations and purpose | Loss and replacement |
| --- | --- | --- |
| Source | [POSIX, S3 or WebDAV](../../internal/platform/storage) behind concurrent directory walk (unified `storage/posix.go` directory reader core), stat, range and random-access operations | External read-only origin of media bytes. Preserve separately. |
| Curated custom blobs | PostgreSQL `custom_blobs` TOAST table ([PGCustomBlobStore](../../internal/platform/blob/custom_pg.go)) paired with local [DiskReadThroughCache](../../internal/platform/blob/readthrough_cache.go) (256-shard in-memory LRU with zero per-hit `os.Chtimes` syscalls, pooled streaming fill, and single-flight async background eviction) served on `Pools.Background` | Holds irreplaceable user-uploaded/curated posters, backdrops, avatars and uploaded external subtitles. Backed up atomically with PostgreSQL. |
| Imported artwork originals | `LocalCAS` at `GOBY_ARTWORK_DIR` (defaults to `/var/lib/goby/artwork` in Compose) | Back up with PostgreSQL; catalog rows store content keys, not the original bytes. |
| Signing state | `GOBY_TICKET_SECRET` or the private automatic file (`GOBY_SECRETS_FILE`, in the Compose `goby-state` volume) | Preserve separately from rebuildable cache; losing it invalidates previously signed media URLs. |
| Rebuildable local derivatives | Local NVMe directory ([LocalCAS](../../internal/platform/blob/local_cas.go)), routed explicitly by `mediaplane` (`DerivedBlobs` / `BlobScopeDerived`) separately from `CustomBlobs` | Holds extracted subtitles (with authoritative `.ass-fonts.json` / `.pgs-manifest.json` sidecars built by `goby-cpu-worker`, retiring Go runtime fallback parsers), embedded ASS fonts and generated BIF/thumbnails. Safe to wipe; rebuilt automatically on demand or rescan. |
| Media index | On-demand MP4/MKV sample/keyframe index built in Rust (`goby-cpu-worker` via [RustRemuxEngine](../../internal/core/media/rust_remux.go)) and cached in process `ShardedSIEVE` (lean Go types in [internal/kernel/cmaf](../../internal/kernel/cmaf)) | Pure in-memory accelerator; rebuilt transparently on cache miss or `media_revision` bump. |
| Delivery cache | Local POSIX reads bypass `BlockReadAheadCache` directly via the OS page cache; remote S3/WebDAV origins lazily initialize the `ShardedSIEVE` 64 KiB page [BlockReadAheadCache](../../internal/mediaplane/block_cache.go), paired with the zero-copy `memfd` Arena / `sendfile(2)` [segment ring](../../internal/platform/segcache/segcache.go) | Pure accelerator; safe to discard at any time. |
| Search | Pure-Go in-process memory-resident BM25 + CJK bigram + prefix + RBAC index ([internal/platform/search](../../internal/platform/search)), directly fed by committed `CatalogDelta.ItemIDs` | Pure in-RAM projection; cold rebuilds stream committed PostgreSQL rows in <1s for 50k items with zero external subprocess or disk index state. |

## Backup, restore and schema boundary

Stop Goby while taking a matching PostgreSQL backup and snapshot of `GOBY_ARTWORK_DIR` (when configured). Preserve the signing secret separately and restore it with the matching database and artwork before starting Goby again. The entire cache volume can start empty; it owns no durable state. See the [deployment backup procedure](../../deploy/oci/README.md#backup-and-restore).

The project maintains a concise, sequential PG17 schema migration set ([internal/platform/pg/migrations](../../internal/platform/pg/migrations), starting from [0001_baseline.sql](../../internal/platform/pg/migrations/0001_baseline.sql) with additive index/feature migrations). Repository tests run in parallel against per-test isolated ephemeral PG17 databases via [internal/platform/pg/pgtest](../../internal/platform/pg/pgtest) (with end-to-end tests in [tests/e2e](../../tests/e2e) backed by [internal/testutil](../../internal/testutil)) rather than hand-written in-memory database emulators. See the [deployment guide](../../deploy/oci/README.md) for operational setup.
