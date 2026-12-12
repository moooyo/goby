# RFC: Embedded Node-Local Tantivy Search & Facet Offload (Route B)

- **Status**: Implemented (`main`)
- **Date**: 2026-12-12
- **Scope**: `internal/core/catalog`, `cmd/goby-search` (or resident Rust search lane), PostgreSQL 17 Schema Cleanup
- **Related**:
  - [Clean-Room Architecture Specification (RFC v2.0)](clean-room-architecture-rfc.md)
  - [`mediaframe.v1` Unified 32-Byte Structured Media Frame Protocol](rfc-mediaframe-v1.md)

---

## 1. Motivation & Problem Statement

Goby's four performance north stars prioritize **CPU headroom over memory overhead** across (1) large-library ingest/scan, (2) large-user-base playback, (3) high-concurrency playback, and (4) concurrent continuous seek scrubbing.

After retiring the v1.x Go-heap CQRS engine in Wave 3, Goby moved all catalog search and browsing directly into PostgreSQL 17. To achieve sub-millisecond reads on stock PostgreSQL without external extensions, migrations `0013`–`0018` accumulated an in-database inverted search engine:

- `catalog_items` now carries **~18 indexes** (including 4 GIN indexes) and **14 triggers** firing on writes, fanning out into 3 hand-rolled posting tables (`catalog_item_cjk_bigrams`, `catalog_item_search_tokens`, `catalog_item_genres`) and 3 counter/version tables (`library_item_counts`, `library_grid_versions`, `library_genre_counts`).
- Every ingest batch updates the hot `library_grid_versions(library_id)` row, serializing concurrent library writes and invalidating deep-pagination checkpoints.
- `internal/core/catalog/pg_repo.go` has grown past **4,100 LOC** of planner-coercion SQL (`VALUES` unroll tricks, inline `LIMIT` literals, `MATERIALIZED` GIN CTEs, `COLLATE "C"` UTF-8 prefix range synthesis, InitPlan cascades). Any query slightly outside the blessed shapes (e.g., two genres, genre + year, `BlockedTags` / `MaxParentalRating`, multi-word ASCII or 3-rune CJK queries) drops off the O(LIMIT) fast path.
- Heavy ingest, browse/search, playstate heartbeats, and job leasing all contend for the same PostgreSQL primary CPU and connection pool.

**Decision (Route B — Node-Local Embedded Tantivy):** Keep PostgreSQL 17 strictly as the **normalized transactional source of truth** (identity, RBAC, four-layer media graph, item details, hierarchies, playstate, jobs) and offload **full-text search, arbitrary multi-facet filtering, and deep sorted grid pagination** to a lightweight, node-local **Tantivy** index managed by a resident Rust subprocess over anonymous `socketpair` IPC — **zero CGO in Go, zero external search cluster containers, and zero third-party PostgreSQL extension lock-in**.

---

## 2. Architectural Boundary: `CatalogStore` vs. `CatalogSearch`

`internal/core/catalog` splits its storage dependency into two explicit interfaces:

```go
// CatalogStore owns transactional truth and primary-key / tree lookups in PostgreSQL 17.
type CatalogStore interface {
    ListLibraries(ctx context.Context) ([]LibraryView, error)
    GetItemSummariesByIDs(ctx context.Context, userID int64, ids []int64) ([]ItemSummary, error)
    GetItemDetail(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error)
    GetChildren(ctx context.Context, access UserAccess, parentID int64, scheme OrderingScheme) ([]ItemSummary, error)
    GetHomeResume(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error)
    GetHomeNextUp(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error)
    GetWatchedItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
    GetFavoriteItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
    // Sync cursor feed for the local Tantivy indexer:
    FetchIndexDeltaBatch(ctx context.Context, afterUpdatedAt time.Time, afterID int64, limit int) ([]SearchDocDelta, error)
}

// CatalogSearch owns full-text search, arbitrary multi-facet grids, and sorted pagination.
// Implementations return ordered item IDs + total count; CatalogStore hydrates the page.
type CatalogSearch interface {
    Search(ctx context.Context, access UserAccess, q string, kinds []ItemKind, limit int) ([]int64, error)
    QueryGrid(ctx context.Context, access UserAccess, f LongTailFilter, userMask *UserBitsetFilter) (ids []int64, total int, err error)
    FacetCounts(ctx context.Context, access UserAccess, libraryIDs []int64, kinds []ItemKind) (*FacetSummary, error)
}
```

### Query Execution Flow

```mermaid
flowchart LR
  REQ["API / Emby Request\n(Search / Browse / Filters)"] --> SVC["catalog.Service"]
  SVC -->|"1. Query IDs + Total\n(mmap Tantivy, 0 PG CPU)"| IDX["Local Rust goby-search\n(Tantivy mmap over socketpair fd 3)"]
  SVC -.->|"Only if Watched/Favorite filter:\nsparse user ID set"| PG["PostgreSQL 17\n(Normalized Truth Only)"]
  IDX -->|"Page of <=100 item_ids"| SVC
  SVC -->|"2. Hydrate page + playstate\n(DetailCache / PK batch fetch)"| PG
  PG -->|"Async TopicCatalogDelta\n+ (updated_at, id) cursor"| SYNC["Background Indexer\n(Batched, CPU-throttled)"]
  SYNC --> IDX
```

- **Strong Consistency Preserved Where It Matters**: Item details, playback grants, playstate transitions (Read-Your-Writes), Home Resume, Home NextUp, and parent/child episode trees continue reading PostgreSQL 17 directly.
- **Eventual Consistency Where It Is Free**: Search and faceted library grids converge within ~100–500 ms of ingest or metadata edits via batched async indexing.

---

## 3. Process Model & Zero-CGO Compliance

Goby's Go control plane is strictly `CGO_ENABLED=0`. Linking Tantivy via CGO is explicitly rejected. Instead, Goby runs a single lightweight resident Rust binary (`cmd/goby-search` -> `goby-search`, ~10–15 MiB binary, zero FFmpeg/GPU dependencies) spawned by each homogeneous `goby` node:

- **Why a Dedicated Rust Binary Instead of Merging Into `goby-gpu-helper`**:
  - `goby-gpu-helper` links system C `libav*` and GPU drivers (VA-API/CUDA/Vulkan) which can segfault on corrupt media or driver bugs and recycles helpers every 256 jobs.
  - `goby-search` is 100% pure memory-safe Rust (Tantivy + serde), never recycles, has zero GPU/FFmpeg coupling, and keeps its OS page-cache mmap warm across the node's lifetime.
- **IPC**: Reuses Goby's proven anonymous `AF_UNIX` `socketpair` on fd 3 (`cmd.ExtraFiles`) with `[4B big-endian len][JSON / compact binary]` multiplexed request/response framing (`req_id`).
- **Footprint**: For a 100,000-item library (< 1 KiB normalized document each), the on-disk Tantivy index is ~40–80 MiB total, served directly from Linux page cache (`MmapDirectory`) with ~20–50 MiB resident heap.
- **Homogeneous Multi-Node HA**: Every `goby` replica maintains its own local index directory (`$GOBY_DATA_DIR/search-index`) fed independently from PostgreSQL + `bus.TopicCatalogDelta`. No shared search cluster, no external Meilisearch/OpenSearch container, and no leader election.

---

## 4. Tantivy Document Schema & Tokenization

Each active row in `catalog_items` (joined with `catalog_metadata`, primary `media_streams` codec/resolution summary, and `item_entities` IDs) maps to one immutable Tantivy document keyed by `item_id`:

| Field | Tantivy Type | Index / Fast | Purpose |
| --- | --- | --- | --- |
| `item_id` | `u64` | `INDEXED \| FAST \| STORED` | Primary key & deterministic tie-breaker |
| `library_id` | `u64` | `INDEXED \| FAST` | Library filter & RBAC `AllowedLibraries` |
| `kind` | `u64` (enum) | `INDEXED \| FAST` | `movie`, `series`, `season`, `episode`, `album`, `track`, `other` |
| `title` | `TEXT` (`goby_fold`) | `INDEXED` (boost `3.0`) | Primary title full-text & token match |
| `original_title` | `TEXT` (`goby_fold`) | `INDEXED` (boost `2.0`) | Original title full-text match |
| `title_prefix` | `TEXT` (`goby_edge_prefix`) | `INDEXED` (boost `5.0`) | Exact & prefix title boosts matching current `COLLATE "C"` behavior |
| `title_cjk` | `TEXT` (`goby_cjk_bigram`) | `INDEXED` (boost `2.5`) | O(K) CJK bigram posting search (replaces `catalog_item_cjk_bigrams`) |
| `search_extra` | `TEXT` (`goby_fold`) | `INDEXED` (boost `1.0`) | Folded `tags`, `genres`, `release_year`, and entity names |
| `sort_title_key` | `BYTES` | `FAST` | Normalized lowercase sort key for `SortBySortTitle` |
| `name_initial` | `STRING` | `INDEXED` | First ASCII letter or `#` for `NameStartsWith` filter |
| `release_year` | `i64` | `INDEXED \| FAST` | `YearMin` / `YearMax` / `Years` facets |
| `premiere_day` | `i64` | `FAST` | Days since epoch for `SortByPremiereDate` |
| `added_at_ms` | `i64` | `FAST` | Milliseconds since epoch for `SortByAddedAt` |
| `community_rating` | `f64` | `FAST` | Scaled score for `SortByCommunityRating` |
| `parental_rating` | `i64` | `INDEXED \| FAST` | RBAC `MaxParentalRating` range filter (`<= max`) |
| `genres` | `STRING` (multi) | `INDEXED \| FAST` | Lowercased genres; arbitrary multi-genre `AND`/`OR` & facet counts |
| `tags` | `STRING` (multi) | `INDEXED \| FAST` | Lowercased tags; tag filter & RBAC `MUST_NOT BlockedTags` |
| `entity_ids` | `u64` (multi) | `INDEXED` | Actor/director/studio filtering (`LongTailFilter.EntityID`) |
| `video_codecs` | `STRING` (multi) | `INDEXED` | `LongTailFilter.Codec` filter |
| `max_height` | `i64` | `INDEXED \| FAST` | `LongTailFilter.MinHeight` / `MaxHeight` filter |

### Custom Tokenizers (Exact Parity with `internal/kernel/textfold`)

1. **`goby_fold`**: Unicode NFKC + case folding + ASCII alphanumeric word splitting (handles accents, punctuation, and case-insensitive ASCII queries cleanly).
2. **`goby_cjk_bigram`**: Emits overlapping 2-character bigrams (plus single characters for 1-char CJK queries) over non-ASCII CJK/Kana/Hangul runs — preserving the sub-millisecond CJK accuracy verified by `TestPG17CJKBigramOrderedSearchAccuracy` without PL/pgSQL regex triggers.
3. **`goby_edge_prefix`**: Emits leading prefix n-grams (lengths 1..12) of folded `title` and `original_title` so type-ahead prefix queries rank strictly ahead of mid-word matches.

---

## 5. RBAC & Per-User `Watched` / `Favorite` Filtering Without Write Amplification

**Hard Rule**: Never write per-user playstate into Tantivy. With 10,000+ users, indexing `(user_id, item_id)` state would recreate catastrophic write amplification.

1. **Static RBAC Filters (Native Boolean Query Clauses)**:
   - `AllowedLibraries`: `BooleanQuery` `Occur::Must` term set on `library_id` (skipped when `AllLibraries == true`).
   - `MaxParentalRating`: `RangeQuery` `parental_rating <= max` (`Occur::Must`).
   - `BlockedTags`: `TermSetQuery` on `tags` with `Occur::MustNot`.
   - Because all three execute natively inside Tantivy's posting lists and fast fields, restricted child/guest accounts stay just as fast as unrestricted admins.

2. **Per-User `Watched` / `Favorite` Filters (Sparse User-ID Set Injection)**:
   - For the 99% of browse/search queries where `Watched == nil && Favorite == nil`, Tantivy executes with zero user-state involvement.
   - When `Watched == true` or `Favorite == true`: Go fetches the user's sparse matching `item_id` list from PostgreSQL (or a short-lived per-user LRU invalidated by `TopicPlaystate`), and passes it to Tantivy as an `IncludeIDs` bitset/sorted slice (`Occur::Must` fast-field check).
   - When `Watched == false` (Unwatched grid): Go passes the user's sparse `watched_item_ids` as an `ExcludeIDs` sorted slice. Tantivy runs a custom `Collector` that skips matching `item_id`s from the fast field in O(1) per candidate while collecting the top `Offset + Limit` sorted docs and exact filtered `total` count.
   - Because even heavy users have watched only a fraction of a 100k-item library (typically hundreds to a few thousand items), passing a compact delta-encoded `[]int64` (~few KiB) over local `socketpair` takes microseconds and keeps write amplification at **zero**.

---

## 6. Asynchronous Synchronization & Consistency Model

### 6.1 Dual-Mechanism Sync (Event-Driven + Cursor Catch-Up)

Every `goby` node runs a single background `SearchSyncer` goroutine:

1. **Cold Start / Empty Index**:
   - Reads the persisted local checkpoint `(last_updated_at, last_item_id, schema_version)` from `$GOBY_DATA_DIR/search-index/meta.json`.
   - If missing or `schema_version` mismatches, streams active rows from PostgreSQL in 2,000-row keyset pages (`WHERE (updated_at, id) > ($1, $2) ORDER BY updated_at ASC, id ASC`), builds the Tantivy index in bulk with a single commit, and writes the checkpoint. For 100,000 items, full cold build completes in ~1–3 seconds with low background CPU.
   - While a cold rebuild is in flight (first few seconds on a brand-new node), `catalog.Service` transparently falls back to a simple, clean PostgreSQL query (no posting tables needed) so the node serves traffic immediately.

2. **Steady-State Incremental Sync**:
   - Subscribes to existing durable `bus.TopicCatalogDelta`.
   - Coalesces incoming bursts over a `200 ms` debounce window (or `1,000` dirty items during large library scans) so a 50,000-item scan produces ~50 batched Tantivy commits instead of 50,000 individual commits.
   - Pulls authoritative rows from PostgreSQL using `WHERE id = ANY($1)` (for targeted deltas) or the monotonic `(updated_at, id)` cursor (for library-wide scans or reconnects), upserting active docs and deleting rows where `deleted_at IS NOT NULL`.
   - **CPU Priority Guardrail**: During active foreground playback spikes (e.g., high `compute.Scheduler` slot utilization), the syncer automatically stretches its batch flush interval (e.g. `200ms -> 1500ms`) and caps Tantivy writer threads to `1`, ensuring background indexing never steals CPU from live transcoding or seeking.

3. **Periodic Drift Reconciliation**:
   - Every 15 minutes (or on `TopicEpochReset` after a bus gap), runs a lightweight cursor sweep `(updated_at, id) > checkpoint` plus a soft-delete/library-deletion check so no missed event can cause permanent index drift.

---

## 7. PostgreSQL 17 Schema & Code Deletions Unlocked

Once Tantivy passes CPU and accuracy gates and becomes the default `CatalogSearch` backend, a clean-room migration (`0020+`) can retire the entire hand-rolled PG search stack:

| Retired PostgreSQL Artifact | Origin | Write/CPU Overhead Eliminated |
| --- | --- | --- |
| `catalog_item_cjk_bigrams` + 2 triggers + 2 indexes | `0015` | Eliminates per-row CJK bigram posting table fan-out on ingest |
| `catalog_item_search_tokens` + 2 triggers + 2 indexes | `0018` | Eliminates per-row ASCII token posting table fan-out on ingest |
| `catalog_item_genres` + `library_genre_counts` + 5 triggers (incl. `FOR EACH ROW` delete loop) | `0018` | Eliminates genre posting fan-out and row-by-row delete amplification |
| `library_grid_versions` + 3 triggers + `gridCheckpoints` cache | `0016` | Eliminates hot-row lock serialization across concurrent library writes |
| `cjk_bigrams` column + GIN index + `goby_extract_cjk_bigrams()` regex trigger | `0013` | Eliminates PL/pgSQL regex CPU on every `catalog_items` insert/update |
| 3 trigram GIN indexes (`title`, `original_title`, `search_text`) + conditional `pg_search` BM25 probe | `0001`, `0011` | Cuts `catalog_items` index count from ~18 down to ~6 lean B-trees |
| ~2,000+ LOC of planner-coercion SQL in `internal/core/catalog/pg_repo.go` | `Step 2b–3e` | Removes inline `LIMIT` tricks, `VALUES` unrolls, InitPlan cascades, and `nextUTF8PrefixBound` |

*(Note: `user_container_state`, `container_item_counts`, and `user_item_state_resume_ordered_idx` remain in PG because they serve strongly consistent playstate, Resume, and NextUp — though moving NextUp rollup logic from the 820-line PL/pgSQL trigger in `0014` into Go `core/playstate` is recommended as a separate cleanup.)*

---

## 8. Incremental Rollout & Benchmark Verification Gates

| Phase | Deliverable | Verification Gate |
| --- | --- | --- |
| **Phase 1: Interface Split** | Split `CatalogStore` and `CatalogSearch` inside `internal/core/catalog`; keep existing PG implementation as `PGCatalogSearch`. Zero behavior change. | `go test -race ./...`, `./scripts/verify-arch.sh`. |
| **Phase 2: `cmd/goby-search` Prototype + Shadow Parity** | Build pure-Rust `goby-search` (Tantivy + `socketpair` fd 3) + Go `TantivySearch` client + `SearchSyncer` behind `GOBY_SEARCH_BACKEND=pg\|tantivy`. | Full parity suite: CJK bigram accuracy, ASCII prefix/token ranking, multi-facet `LongTailFilter` (genres + years + tags + entity + codec + height + watched/unwatched + favorite), RBAC (`AllowedLibraries`, `MaxParentalRating`, `BlockedTags`). |
| **Phase 3: `test-env` Scale & Combined CPU Benchmark** | Run existing 50k-item × 100-user catalog + ingest + concurrent playback benchmarks comparing **combined `goby` + `goby-search` + PG17 CPU** and RAM vs. `main` baseline. | Combined PG17 + Goby CPU drops during 50k ingest and concurrent browse+playback; p99 search/multi-facet grid < 5 ms; zero PG primary saturation under mixed workload. |
| **Phase 4: Default Cutover & PG Schema Diet** | Make `tantivy` the default search engine; ship clean-room PG migration dropping the retired posting tables, regex triggers, and duplicate GIN indexes; delete planner-coercion SQL from `pg_repo.go`. | Full PG17 integration suite on `test-env` (`TestPG17*`), chaos/restart cold-index rebuild test, zero regressions on all 4 core performance north stars. |
