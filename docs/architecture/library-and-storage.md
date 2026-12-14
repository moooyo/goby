# Library, storage and recovery

[Architecture](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Playback](playback.md)

The library is a set of logical works and presentations backed by physical evidence. A filesystem path answers where to read bytes today. It must not be the identity of a user's history, a curated edition or a shared collection. Ingest therefore reconciles evidence with existing relationships instead of regenerating the catalog from filenames on every pass.

## What is stored

| Record | Meaning | Identity that must survive |
| --- | --- | --- |
| `libraries` | Access and scan boundary, storage URI, type, scan checkpoint | Library membership and grants across ordinary rescans |
| `catalog_items` | Movie, series, season, episode or another logical catalog entry | User history, metadata, collections, ordering and parent relationships |
| `media_versions` | A selectable presentation of one item, including edition review information | A user's explicit version choice and curated edition equivalence |
| `media_assets` | Physical evidence: library-relative path, validators, size, fingerprint, media revision and technical facts | File identity across a confirmed move; revision changes when old derived data is no longer valid |
| `playable_segments` | Ordered mapping of a version to asset windows | Which portion of which file represents each part or episode |
| `media_streams`, `media_attachments`, `media_markers` | Tracks, embedded resources and timed information | Meaning within an asset or presentation, not a global stream index |
| `catalog_metadata`, `entities`, `item_entities` | Canonical fields, locks, artwork references and shared people or other entities | Curated values and all relationships affected by shared edits |
| `user_item_state`, `user_container_state` | Per-user resume, favorites, watched state and container summaries | User and logical item, independent of selected rendition |
| `collections`, `collection_entries`, `collection_shares` | Membership, order, ownership and explicit sharing | A share is not a grant to otherwise inaccessible media |

A two-disc film is one item with an ordered version containing two asset references. Playback of that version crosses the boundary on one logical timeline. Pinning one physical asset instead selects that file. Conversely, a single file containing two episodes can supply two distinct logical items through separate windows. The [segment mapping](../../internal/core/ingest/pg_repo.go) can use chapter evidence or proportional slices. A physical file's duration is not necessarily the duration of the work. See [time coordinates](playback.md#time-coordinates).

A technical version label, equal title or similar bitrate does not prove the same cut. A reviewed edition group narrows source equivalence but never bypasses timeline or track compatibility. Curation uses revisions to reject stale changes. Undo of the latest matching decision is not a general edit history. Reconciliation must preserve explicit split and merge bindings rather than reassigning them from a new filename guess.

## Reconciliation pipeline

The [scanner](../../internal/core/ingest/scanner.go) owns traversal and reconciliation. The [repository](../../internal/core/ingest/pg_repo.go) owns SQL, transaction boundaries and durable changes. [Handlers](../../internal/core/jobs/handlers/handlers.go) resolve a library target and run the same scanner; they do not implement another catalog importer.

1. **Establish scope.** Resolve the read-only backend and normalize the relative prefix. A full scan may load a committed `libraries.scan_cursor`. A forced full pass resets it. A prefix pass is not evidence about the rest of a library.
2. **Merge two ordered streams.** Walk source files in UTF-8 byte order. Load persisted rows using keyset pagination on library and `rel_path COLLATE "C"`, normally 4,096 rows at a time. Advance the database cursor up to each source path. A skipped active row is a potential absence, not an immediate deletion. Treat a non-advancing page or out-of-order walk as an error.
3. **Classify evidence.** Compare size, modification time and applicable validators. A changed strong ETag can invalidate an apparently unchanged file. Sidecars have independent evidence. A row with `jobs_revision < media_revision` still needs work even when the file has not changed.
4. **Reconcile a directory-aligned partition.** Group media and adjacent subtitle, metadata and artwork entries. Close eligible child directories as the walk advances. Retain parent context for season-level links or look up shared sidecars for oversized series. Compare new candidates by size, partial fingerprint and compatible path semantics; check that an active old location has disappeared before treating a copy as a move. A fingerprint is a lookup aid, not a proof of global content identity.
5. **Publish committed work.** Probe when configured or mark facts pending. Write asset and version relationships, follow-up jobs and catalog changes through the owning PG transaction. Sidecar digest changes and the work they require must agree. A committed discovery count is not a count of fully probed, indexed or playable files.
6. **Advance only a safe checkpoint.** Save a path after committing the partition and only when open ancestors have no uncommitted media, sidecars or dependent child directories. A restart can repeat work after the last durable cursor. Job keys and revision checks make repetition safe; advancing past unwritten work would lose it.
7. **Decide absence at EOF.** Only a clean, uninterrupted full enumeration may infer missing media. Filter out relocated paths. Store large candidate sets in a private temporary file and apply updates in batches of 2,048. Marking an asset missing preserves logical items and history. A failed write can leave completed batches in place; retry reconciliation rather than assuming one transaction spans the entire scan.

### Scope and failure semantics

| Input | Work allowed | Missing-file rule |
| --- | --- | --- |
| Uninterrupted full pass | Discover, update, relocate, recover jobs and reconcile absence | Only after complete enumeration without scan errors |
| Resumed full pass | Continue after a safe cursor; clear it on successful completion | Never infer absence from the suffix. A later clean full pass reconciles deletions. |
| Prefix or single-file scan | Reconcile the requested subtree or file and look up potential moves | Do not infer library-wide absence or consume the full-scan checkpoint |
| Trusted `ScanDelta` input | Process changed locations before explicit deletions | Confirm absence against storage. For a deleted virtual prefix, check persisted children; an absent S3 directory marker is insufficient. |
| Interrupted or unordered traversal | Keep already committed partitions | No absence sweep from incomplete evidence |

The [partition implementation](../../internal/core/ingest/partition.go) targets the greater of 1,024 media files and twice the write batch by default. A target is not a hard heap cap: a single directory, unresolved parent context, a large move set or an explicit input delta can still be large. The [spill file](../../internal/core/ingest/missing_paths.go) reduces candidate retention, not all memory in the scan. Cursor recovery is forward progress, not a point-in-time snapshot of a mutable filesystem. An apparently empty but successfully listed origin also requires operational scrutiny; availability monitoring is not replaced by EOF checks.

### Metadata and derived work

Local `.goby.json` is preferred over `.nfo` for adjacent metadata. The [metadata service](../../internal/core/metadata) normalizes inputs into canonical fields. Provider results and local imports respect locked values. Explicit administrator edits can change locks; artwork changes update references rather than editing source files. Exports serialize selected metadata through a codec to a separate output. Scanning, playback and backup never require writing sidecars into the source tree.

A library job can produce additional jobs for sidecar import, scraping, media analysis, subtitle extraction and media-index construction. Publication authority is more important than execution count. A retry can run twice; an expired worker must not overwrite the result of its successor. Check the applicable job lease and target revision before publishing. A blob created before a failed commit may remain orphaned for later collection. It must not become reachable merely because a helper produced it.

## Reading without rebuilding the library

A request selects the cheapest sufficient representation. The [detail cache](../../internal/core/catalog/detail_cache.go) is a shared, sharded LRU with a safety TTL and publication epochs. Its four levels share a budget; they are not four independent copies of the entire catalog.

| Level | Consumer | Avoided work |
| --- | --- | --- |
| Route | File delivery and compatible direct paths | Loading rich descriptions, tracks, chapters and attachments for every Range |
| Source | Candidate selection using source and track evidence | Loading presentation-only extras before a candidate is feasible |
| Presentation | Playback session construction | Loading unrelated rich item metadata |
| Full | General item detail | No substitution with a thinner partial record |

A richer cached entry can serve a thinner request. An older or thinner result cannot overwrite a newer invalidation or downgrade a richer representation. Permission checks and per-user overlays are evaluated separately. Grant changes must not require duplicating every static fact by user. Library-local edits should not invalidate unrelated libraries; a shared entity edit must include every affected library. The [catalog change consumers](clean-room-architecture-rfc.md#catalog-reads-and-search-visibility) separate immediate invalidation from index visibility.

## Storage classes

| Class | Implementations and purpose | Loss and replacement |
| --- | --- | --- |
| Source | [POSIX, S3 or WebDAV](../../internal/platform/storage) behind walk, stat, range and random-access operations | External source of media bytes. Preserve separately. No restore can manufacture the original movie. |
| Blob store | [Local CAS or S3](../../internal/platform/blob), keyed by content | A reference does not mean the bytes are replaceable. Required custom objects must be present; derivatives can be rebuilt only when a concrete remediation exists. |
| Media index | Precomputed sample, keyframe and timing evidence for reading supported containers | Useful for bounded access without repeatedly walking the source. Treat a miss, stale revision or pending probe explicitly. |
| Delivery cache | Node-local pages and segment ring, optional spill and [shared S3 segment tier](../../internal/platform/segcache/tiered_builder.go) | Eviction affects cost, never catalog truth. A shared tier is not the CAS backup. |
| Search | Node-private Tantivy files | Rebuild from committed catalog facts, never merge writable index directories across nodes. |

Do not conflate an S3 source, S3 CAS and S3 segment cache because they share a storage technology. They have different permissions, keys, write paths and retention policies. Keep temporary compiler, scan, GC and media-fixture space off the source tree.

### Recovery unit

A recoverable installation combines a compatible schema and binary set, the durable logical snapshot, its required referenced objects, the relevant configuration and secret material, and independently available original media. The [backup table list](../../internal/platform/backup/backup.go) is explicit. It includes account and grant data, catalog and media relationships, metadata and collections, item state, terminal receipts, rollups, policy and audit data. It excludes work queues, worker registration, active playback leases and replay logs. A restored installation must reconstruct operation rather than replaying a captured set of running processes.

| Archive | Contents and dependency |
| --- | --- |
| Full | All selected durable tables plus the referenced CAS payloads. Inspect degradation and missing rebuildable objects before using it. |
| Metadata only | Logical tables, no CAS payloads. Required content must already exist on the target. |
| Differential | A complete current logical table snapshot, newly needed CAS payloads and a list of inherited keys. Requires a verified, complete, non-degraded full base from the same dataset generation. No differential chains. |

A differential is not WAL incrementality. It saves repeated object export, not the cost of reading and verifying a full base. If the base contains A and B and the current snapshot references B and C, write C, record B as inherited and restore only B and C. Never resurrect A just because the base contains it. Keep both archives. The manifest has a 64 MiB limit; table and blob payloads stream, but reference metadata still uses memory.

### Backup, verification and restore ordering

1. Open a repeatable-read snapshot, stream table rows and accumulate referenced keys. When using a base, verify it, require matching generation and split current references into inherited and newly exported keys. Protect the keys to be read from the active CAS before releasing the database snapshot.
2. Stream payloads into the archive and record sizes, integrity digests and explicit rebuild obligations. Unpin after export. Unreferenced storage objects are not a substitute for a database-consistent snapshot.
3. The [verifier](../../internal/platform/backup/verify.go) checks archive paths, table membership, counts, integrity and combined reference coverage. A missing required object cannot be downgraded to an optional derivative. Verification of a file alone says nothing about an external metadata-only target.
4. Stop all writers. The [restorer](../../internal/platform/backup/restore.go) verifies dependencies before target mutation and places CAS objects before committing references. A database rollback cannot roll back CAS writes. Restore durable rows, stamp account changes with local transaction IDs, reset generated identity sequences and schedule required rebuilds. Establish a new dataset generation.
5. Keep traffic drained while validating representative relationships, grants, playback, history and object availability. Rebuild local indexes and start with generation-separated persistent caches. The new generation needs a new full backup. Roll back using the matching retained database, CAS and binaries, not by switching only the executable.

### Garbage collection

The production [mark phase](../../internal/platform/blob/mark_index.go) streams committed live keys in bytewise order to a private local file, using 32 bytes per key. A fixed prefix directory and bounded lookup page handle skew without a Go map proportional to every live key. Complete the mark and close database rows before walking storage. A short read, invalid mark or write failure is an error, never evidence that an object is dead.

The [sweep](../../internal/platform/blob/gc.go) preserves live keys, unexpired pins and recently written objects. Recheck protection and use applicable conditional deletion so concurrent refreshes are not treated as stale observations. Local and S3 pin readers stop collection on malformed protection data or more than 65,536 distinct live keys. A backup can legitimately exceed that budget; let it finish and retry collection. The disk-backed live set does not eliminate database sorting, temporary disk requirements, provider listing costs or the bounded pin set.

## Schema and operational boundary

The project has one flattened pre-release [PG17 baseline](../../internal/platform/pg/migrations/0001_baseline.sql), not a migration chain for every historical installation. Existing populated databases do not acquire new columns from `CREATE TABLE IF NOT EXISTS`. Do not mix older schemas, binaries or workers. In particular, edition revisions, buffering policy and transaction-stamped account state must agree across writers. Preserve the original data, rehearse any necessary conversion and restore on an isolated fresh target, verify it, and perform an offline cutover. Follow the [operator runbook](../../deploy/oci/README.md#differential-cas-backups); the admin readiness page does not execute a restore.
