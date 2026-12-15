# Library, storage and recovery

[Architecture](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Playback](playback.md)

The library is a set of logical works and presentations backed by physical evidence. A filesystem path answers where to read bytes today. It must not be the identity of a user's history, a curated edition or a shared collection. Ingest therefore reconciles evidence with existing relationships instead of regenerating the catalog from filenames on every pass.

## What is stored

| Record | Meaning | Identity that must survive |
| --- | --- | --- |
| `libraries` | Access and scan boundary, storage URI and library type | Library membership and grants across ordinary rescans |
| `catalog_items` | Movie, series, season, episode or another logical catalog entry | User history, metadata, collections, ordering and parent relationships |
| `media_versions` | A selectable presentation of one item, including edition review information | A user's explicit version choice and curated edition equivalence |
| `media_assets` | Physical evidence: library-relative path, validators, size, fingerprint, `media_revision` and technical facts | File identity across a confirmed move; revision changes when old derived data is no longer valid |
| `playable_segments` | Ordered mapping of a version to asset windows | Which portion of which file represents each part or episode |
| `media_streams`, `media_attachments`, `media_markers` | Tracks, embedded resources and timed information | Meaning within an asset or presentation, not a global stream index |
| `catalog_metadata`, `entities`, `item_entities` | Canonical fields, locks, artwork references and shared people or other entities | Curated values and all relationships affected by shared edits |
| `user_item_state`, `user_container_state` | Per-user resume, favorites, watched state and container summaries | User and logical item, independent of selected rendition |
| `collections`, `collection_entries`, `collection_shares` | Membership, order, ownership and explicit sharing | A share is not a grant to otherwise inaccessible media |

A two-disc film is one item with an ordered version containing two asset references. Playback of that version crosses the boundary on one logical timeline. Pinning one physical asset instead selects that file. Conversely, a single file containing two episodes can supply two distinct logical items through separate windows. The [segment mapping](../../internal/core/ingest/pg_repo.go) can use chapter evidence or proportional slices. A physical file's duration is not necessarily the duration of the work. See [time coordinates](playback.md#time-coordinates).

A technical version label, equal title or similar bitrate does not prove the same cut. A reviewed edition group narrows source equivalence but never bypasses timeline or track compatibility. Reconciliation preserves explicit split and merge bindings rather than reassigning them from a new filename guess.

## Reconciliation pipeline

The [scanner](../../internal/core/ingest/scanner.go) owns traversal and reconciliation. The [repository](../../internal/core/ingest/pg_repo.go) owns SQL, transaction boundaries and durable changes. [Job handlers](../../internal/core/jobs/handlers/handlers.go) resolve a library target and invoke the same scanner; there is no second importer.

1. **Establish scope.** Resolve the read-only backend and normalize the optional relative prefix. A prefix pass reconciles only the requested subtree and is not evidence about the rest of the library.
2. **Merge two ordered streams.** Walk source files in UTF-8 byte order. Load persisted rows using keyset pagination on library and `rel_path COLLATE "C"`, normally 4,096 rows at a time. Advance the database cursor up to each source path. A skipped active row is a potential absence, not an immediate deletion. Treat a non-advancing page or out-of-order walk as an error.
3. **Classify evidence.** Compare size, modification time and applicable validators. A changed strong ETag can invalidate an apparently unchanged file. Sidecars have independent evidence. A row with `jobs_revision < media_revision` still needs work even when the file has not changed.
4. **Reconcile a directory-aligned partition.** Group media and adjacent subtitle, metadata (`.nfo`) and artwork entries. Close eligible child directories as the walk advances. Compare new candidates by size, partial fingerprint and compatible path semantics; check that an active old location has disappeared before treating a copy as a move.
5. **Publish committed work.** Probe when configured or mark technical facts pending for on-demand probing. Write asset and version relationships, follow-up jobs and catalog updates in bulk batches (`UpsertBatch`) without running aggregate count queries on the hot path.
6. **Refresh library counts and decide absence at EOF.** After a clean full enumeration, apply missing-asset updates in batches of 2,048 (spilling large candidate sets via [missing_paths.go](../../internal/core/ingest/missing_paths.go)) and refresh `library_item_counts` / `container_item_counts` once at scan completion via `RefreshLibraryCounts`. Marking an asset missing preserves logical items and watch history.

### Scope and failure semantics

| Input | Work allowed | Missing-file rule |
| --- | --- | --- |
| Uninterrupted full pass | Discover, update, relocate, recover jobs and reconcile absence | Only after complete enumeration without scan errors |
| Prefix or single-file scan | Reconcile the requested subtree or file and look up potential moves | Do not infer library-wide absence |
| Trusted `ScanDelta` input | Process changed locations before explicit deletions | Confirm absence against storage |
| Interrupted or unordered traversal | Keep already committed partitions | No absence sweep from incomplete evidence |

### Metadata and derived work

Local `.nfo` sidecars and external metadata scrapers feed the [metadata service](../../internal/core/metadata), which normalizes inputs into canonical fields in PostgreSQL. Provider results and local imports respect administrator-locked fields. Artwork updates store blobs and update database references without modifying the read-only media source tree.

A library scan can enqueue follow-up jobs for sidecar import, scraping, media probing/analysis, subtitle extraction and thumbnail/BIF generation. Publication authority is more important than execution count: before publishing results, handlers verify the job lease and target `media_revision`.

## Reading without rebuilding the library

The [detail cache](../../internal/core/catalog/detail_cache.go) is a single-level sharded LRU with a safety TTL and epoch-based invalidation. It caches full static item details (`ItemDetail`) independently of user identity. Permission checks and per-user watch overlays are applied at read time so grant changes never duplicate static item facts per user. Library-local edits invalidate only the affected library; shared entity edits invalidate affected libraries.

## Storage classes

| Class | Implementations and purpose | Loss and replacement |
| --- | --- | --- |
| Source | [POSIX, S3 or WebDAV](../../internal/platform/storage) behind walk, stat, range and random-access operations | External read-only origin of media bytes. Preserve separately. |
| Blob store | [Local directory or S3](../../internal/platform/blob), keyed by content | Holds custom/fetched artwork, extracted subtitles and generated BIF/thumbnails. Back up alongside PostgreSQL. |
| Media index | Pure-Go on-demand MP4/MKV sample/keyframe index built by [internal/kernel/cmaf/indexer](../../internal/kernel/cmaf/indexer) and cached in memory/local cache | Derived accelerator; rebuilt transparently on cache miss or `media_revision` bump. |
| Delivery cache | Local 64 KiB page [block cache](../../internal/mediaplane/block_cache.go) and local [segment ring](../../internal/platform/segcache/segcache.go) with optional disk spill | Pure accelerator; safe to discard at any time. |
| Search | Local `goby-search` Tantivy index directory | Pure projection; rebuilt automatically from PostgreSQL when absent or reset. |

## Backup, restore and schema boundary

Disaster recovery uses standard operational primitives rather than a custom archive format:

1. Take a consistent PostgreSQL 17 logical dump (`pg_dump -Fc`) or filesystem snapshot alongside a snapshot of the blob directory (`GOBY_BLOB_DIR` / S3 bucket) and environment secrets (`GOBY_SIGNING_SECRET`).
2. To restore, stop `goby`, restore PostgreSQL (`pg_restore`) and the blob directory, clear derived caches (`GOBY_SEARCH_DIR`, `GOBY_SEGCACHE_DIR`), and start `goby`. Tantivy and delivery caches rebuild cleanly from committed PostgreSQL rows.

The project maintains one flattened pre-release [PG17 baseline](../../internal/platform/pg/migrations/0001_baseline.sql) rather than a legacy migration chain. See the [deployment guide](../../deploy/oci/README.md) for operational setup.
