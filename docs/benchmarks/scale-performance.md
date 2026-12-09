# Scale Performance Benchmarks (Historical Legacy Baseline)

> **Historical Reference**: These measurements record the retired legacy monolith baselines used for A/B comparison against Goby's clean-room architecture (see `docs/benchmarks/clean-room-scale-benchmark.md`).

This document records reproducible scale benchmark baselines and post-optimization
measurements for Goby's core performance priorities:

1. Large-library cold scan & warm rescan (`10,000` media items + subtitles + artwork)
2. Large-catalog, large-user-base high-concurrency playback startup (`50,000` items × `2,000` users)
3. Large-catalog, large-user-base Home Screen & Search concurrency (`50,000` items × `2,000` users)
4. High-concurrency continuous seek (`1,000` concurrent users)

All numbers below were measured against real PostgreSQL 17 and local `ext4`
synthetic fixtures with cgroup v2 CPU (`cpu.stat` `usage_usec`) and anonymous
memory (`memory.stat` `anon`) accounting. No network storage mounts are touched.

---

## Test Environment & Methodology

- **Runtime**: Linux x86_64 Docker host (`--network host`), Goby backend (`CGO_ENABLED=0`, `GOBY_TRANSCODING_ENABLED=false`) + PostgreSQL `17-bookworm` (`pg_stat_statements` installed in the `postgres` maintenance database only).
- **Storage**: Local `ext4` for synthetic media fixtures, Goby state/cache/logs, and PostgreSQL data directory.
- **Accounting**:
  - Wall time measured end-to-end by benchmark harness.
  - CPU seconds / core equivalents measured directly from Docker cgroup v2 `cpu.stat` for both the Goby container and the PostgreSQL container.
  - Peak anonymous RSS sampled from Goby's cgroup v2 `memory.stat` (`anon`).
  - SQL hotspots captured via `pg_stat_statements` and `pg_stat_user_tables` (reset before each workload).

---

## 1. 10,000-Item Cold Scan & Warm Rescan

### Dataset

- **Movies library**: `2,500` Movie folders, `2,500` MKV movies, `2,500` external SRT subtitles, `5,000` local images (`poster.jpg` + `backdrop.jpg` per movie/folder).
- **TV library**: `150` Series, `300` Seasons, `7,500` MKV episodes, `7,500` external SRT subtitles, `150` series posters (`5,150` total images).
- **Totals**: `12,952` `items` rows (`7,500` Episode, `2,500` Movie, `2,500` Folder, `300` Season, `150` Series, `2` CollectionFolder), `10,000` `item_subtitles`, `5,150` `item_images`.

### Results (`2026-12-07` – `2026-12-08`)

| Metric | Baseline (`9f497ed5`) | Pass 1 (`404f54f3`) | Pass 2 (`f61a11c9`) | Pass 3 (`af1e3809`, `0096` + `0097`) | Total Delta |
| --- | ---: | ---: | ---: | ---: | ---: |
| Cold scan foreground wall (`fg`) | `35.65 s` | `18.19 s` | `10.38 s` | **`7.54 s`** | **-78.8% (4.73×)** |
| Cold scan full wall (incl. background artwork*) | `42.00 s` | `21.42 s` | `11.86 s` | **`10.70 s`** | **-74.5% (3.93×)** |
| Cold scan total CPU (Goby + PG) | `46.07 s` | `28.08 s` | `16.95 s` | **`19.40 s`** | **-57.9% (2.37×)** |
| Cold scan PostgreSQL CPU | `32.49 s` | `20.44 s` | `11.25 s` | **`10.22 s`** | **-68.5% (3.18×)** |
| Cold scan Goby CPU | `13.58 s` | `7.64 s` | `5.70 s` | `9.18 s` | -32.4% |
| Cold scan Peak Anon RAM (Goby) | `34.3 MiB` | `34.5 MiB` | `38.0 MiB` | **`44.0 MiB`** | +28.3% |
| Warm rescan wall (0 changes) | `3.52 s` | `3.60 s` | `2.62 s` | **`2.12 s`** (`2.22 s` full) | **-39.8%** |
| Warm rescan total CPU (Goby / PG) | `5.35 s` (`2.23 s` / `3.13 s`) | `6.45 s` (`2.33 s` / `4.12 s`) | `3.76 s` (`2.10 s` / `1.66 s`) | **`4.00 s`** (`2.59 s` / **`1.41 s`**) | **-25.2% (-55.0% PG)** |

*\*Pass 2 and Pass 3 ingested `10,150` `item_images` rows (`2,500` movies × poster+backdrop + `150` series posters). In Pass 3, `0096` cut bulk media `INSERT INTO items` SQL from `4,239.7 ms` (`26.83 ms/batch`) to **`1,905.1 ms`** (`12.06 ms/batch`, `-55.1%`) and folder `INSERT INTO items` SQL from `1,184.7 ms` (`7.50 ms/batch`) to **`476.9 ms`** (`3.02 ms/batch`, `-59.7%`), saving **`3,042.4 ms`** of `INSERT INTO items` SQL time end-to-end.*

### Key PostgreSQL Deltas

- **Pass 1 (`9f497ed5` → `404f54f3`)**:
  - Eliminated `7,501` single-row episode `INSERT INTO items` (`7,205 ms`) and `7,500` `INSERT INTO item_subtitles` (`869 ms`) via bulk `UNNEST` in `internal/library/scan_publish_batch.go`.
  - Eliminated `O(N^2)` `local_metadata_ingest` paging (`3,447 ms` / `414,578` tuple fetches → `117.8 ms` / `24,700` tuple fetches via `LATERAL` scan on `local_metadata_ingest_scan_idx(scan_job_id, item_id)` in `internal/library/metadata_ingest_task.go`).
- **Pass 2 (`0160b2e5` → `perf/home-search-and-coldscan-pg`)**:
  - Buffered eligible cold-scan fresh folders into bulk `UNNEST` transactions of up to `64` folders (`internal/library/scan_folder_batch.go`, `scan.go`), cutting `2,950` individual folder transactions (`2,221.9 ms`) to `158` bulk batches (`1,184.7 ms`) and eliminating `2,951` `syncFreshOrdinaryNoNFOMetadata` queries (`419.6 ms` → `0 ms`).
  - Raised cold-scan media publish batch limit (`scanPublishBatchLimit`) from `24` to `64` while keeping incremental scans at `6` (`internal/library/scan_probe_pipeline.go`), cutting media bulk transactions from `406` to `158`.
  - Eliminated redundant before/after `imageCatalogSnapshotProjection` SQL subqueries on cold-scan artwork batches with zero prior rows in `internal/library/metadata_ingest_batch.go`.

### Remaining Top Cold Scan PG Hotspots (Pass 2)

| Calls | Total Exec (ms) | Mean (ms) | Operation |
| ---: | ---: | ---: | --- |
| `158` | `4,239.7` | `26.83` | Bulk `UNNEST` `INSERT INTO items` (10,000 media rows + 10 indexes incl. GIN + triggers) |
| `158` | `1,184.7` | `7.50` | Bulk `UNNEST` `INSERT INTO items` (2,950 folder rows + triggers) |
| `158` | `233.0` | `1.47` | Bulk `UNNEST` `INSERT INTO item_subtitles` (10,000 subtitles) |
| `162` | `193.5` | `1.19` | Bulk `UNNEST` `INSERT INTO item_images` (10,150 images) |
| `197` | `128.4` | `0.65` | Bulk `UNNEST` `INSERT INTO local_metadata_ingest` |
| `162` | `117.8` | `0.73` | `local_metadata_ingest` `LATERAL` page scan (`phase.pageSQL()`) |

### Cold-Scan Trigger Optimization (`0096_statement_item_triggers.sql`, PostgreSQL 17 A/B, `2026-12-07`)

Controlled A/B on freshly migrated PostgreSQL 17 schema inserting `12,950` items (`2,950` folders + `10,000` movies with media JSONB; `80%` ASCII + `20%` Unicode/CJK titles) in `64`-row bulk batches (`203` statements) plus a `1,000`-row single-row regression check:

| Variant | `64`-row Bulk (`12,950` items) Wall / PG CPU | Bulk CPU Delta | `1`-row Single (`1,000` items) PG CPU |
| --- | ---: | ---: | ---: |
| **A**: v95 row-level `AFTER INSERT` triggers (`items_initialize_metadata_state`, `items_assign_theme_owner_id`) + full Unicode `goby_sort_fold` | `4,253.6 ms` / `4,194.6 ms` | baseline | `614.2 ms` |
| **Landed (`0096`)**: Statement-level `AFTER INSERT ... REFERENCING NEW TABLE AS new_items` triggers + self-contained ASCII fast path in `goby_sort_fold` | **`1,249.1 ms` / `1,301.5 ms`** | **`-2,893.1 ms` (-69.0%, 3.22×)** | **`567.8 ms`** (-7.6%) |
| **C**: `BEFORE INSERT` `items_media_operation_source_revision` disabled (measurement only; kept unchanged) | `1,151.8 ms` / `1,168.7 ms` | `BEFORE` trigger share: `423.1 ms` | — |

- Implemented in `internal/database/migrations/0096_statement_item_triggers.sql` with compiled recovery catalog `internal/backuppg/catalogs/schema-96-postgresql-17.json`.
- Verified with full PostgreSQL 17 integration tests across `internal/settings` (all Go 1.27.1 Unicode 17.0.0 `CaseRanges`), `internal/database`, `internal/backuppg`, and `internal/library`.

---

## 2. 50,000-Item × 2,000-User High-Concurrency Playback Startup

### Dataset

- `50,001` `items` (including `50` playable local MP4 files cycled by workers)
- `2,001` `users` (`200` active Emby sessions + `1` admin)
- `200,000` pre-seeded `user_item_data` rows
- `play_sessions` and `activity_entries` truncated before each run; `pg_stat_statements` and `pg_stat_user_tables` reset before each run.

### 2A. Burst 200 Simultaneous Startups (`2026-12-07`)

Each of `200` distinct users fires `POST /emby/Items/{id}/PlaybackInfo` → `POST /emby/Sessions/Playing` → `GET /emby/Videos/{id}/stream.mp4?Static=true` (`Range: bytes=0-65535`) simultaneously.

| Metric | Baseline (`9f497ed5`) | Optimized (`404f54f3`) | Delta |
| --- | ---: | ---: | ---: |
| Burst completion wall (`200/200` OK, `0` err) | `1.020 s` | **`0.510 s`** | **-50.0% (2.00×)** |
| Total CPU (Goby + PG) | `8.589 s` | **`3.844 s`** | **-55.2%** |
| PostgreSQL CPU | `7.611 s` | **`3.401 s`** | **-55.3%** |
| Goby CPU | `0.978 s` | **`0.443 s`** | **-54.7%** |
| `PlaybackInfo` p50 / p95 | `628.1 ms` / `965.4 ms` | **`344.4 ms` / `486.9 ms`** | **-45.2% / -49.6%** |
| `Playing` p50 / p95 | `83.2 ms` / — | **`28.2 ms` / `58.7 ms`** | **-66.1%** |
| First `Range GET` p50 / p95 | `38.4 ms` / — | **`16.0 ms` / `53.9 ms`** | **-58.3%** |
| End-to-end startup p50 / p95 | `756.2 ms` / `1005.8 ms` | **`413.4 ms` / `504.9 ms`** | **-45.3% / -49.8%** |

### 2B. Sustained High-Concurrency Startups (`100` workers × `15s`, `2026-12-07`)

Each of `100` distinct users continuously loops `PlaybackInfo` → `Playing` → `64KB Range GET` → `Stopped` (`150 ms` think time between cycles).

| Metric | Baseline (`9f497ed5`) | Optimized (`404f54f3`) | Delta |
| --- | ---: | ---: | ---: |
| Completed cycles (`0` errors) | `3,754` (`250.2 /s`) | **`8,353`** (**`556.8 /s`**) | **+122.5% (2.23×)** |
| Total CPU (Goby + PG) | `8.7382 cores` | **`4.9805 cores`** | **-43.0%** |
| PostgreSQL CPU | `7.5682 cores` | **`3.8174 cores`** | **-49.6%** |
| Goby CPU | `1.1701 cores` | **`1.1632 cores`** | -0.6% |
| **PG CPU per startup cycle** | `30.25 ms` | **`6.86 ms`** | **-77.3% (4.41×)** |
| `PlaybackInfo` p50 / p95 | `41.9 ms` / `88.0 ms` | **`6.9 ms` / `38.0 ms`** | **-83.5% / -56.8%** |
| `Playing` p50 / p95 | `32.5 ms` / `60.0 ms` | **`4.8 ms` / `20.6 ms`** | **-85.2% / -65.7%** |
| `Range GET` p50 / p95 | `2.4 ms` / `9.8 ms` | **`1.1 ms` / `6.6 ms`** | **-54.2% / -32.7%** |
| `Stopped` p50 / p95 | `161.0 ms` / `198.5 ms` | **`4.6 ms` / `23.0 ms`** | **-97.1% / -88.4%** |
| `play_sessions` Seq Scans (rows read) | `2,449` (`4,346,472`) | **`32`** (`422`) | **-99.99%** |
| `devices` Seq Scans (rows read) | `15,774` (`3,134,701`) | **`273`** (`273`) | **-99.99%** |

### Key Optimizations (`404f54f3`)

- **Notification transport guard** (`internal/notificationjournal/journal.go`): skip `goby_record_notification_source()` via `WHERE EXISTS (SELECT 1 FROM notification_transport nt WHERE nt.id = 1 AND nt.enabled)` to eliminate global `FOR SHARE` MultiXact lock contention when notifications are disabled.
- **Device lookup** (`internal/identity/application_keys.go`, `internal/library/media_source_direct_token.go`): replace `LEFT JOIN devices` with conditional scalar PK lookup (`CASE WHEN device_registry_id IS NOT NULL THEN ... END`) to prevent full-table `Seq Scan` on small `devices` tables.
- **`PlaybackInfo` fast paths** (`internal/library/play_sessions.go`, `internal/library/play_sessions_fastpath.go`): probe `play_sessions_current_source_idx` first in `refreshPreparedPlaybackFastPathSQL`, add 2-statement linearizable `tryCreatePreparedPlaybackFastPath` for fresh plays, skip redundant post-insert `UPDATE play_sessions` in `preparePlaybackMode`, and align `currentPlaySessionWithLock` equality predicates with `play_sessions_current_source_idx`.
- **`Playing` & `Stopped` fast paths** (`internal/library/play_sessions_fastpath.go`, `internal/server/playback_stop_intent.go`, `internal/server/playstate.go`): add single-batch `tryStartedFastPath` and `tryStoppedFastPath` with pipelined post-activity credential revalidation before `COMMIT`, and bypass `ReportPlaybackWithValidatedStop` when no correlated file-HLS intent is active for the auth session (eliminating queueing on the 8-connection `PlaybackControlPool`).

---

## 3. 50,000-Item × 2,000-User Home Screen & Search Concurrency

### Dataset

- `50,002` `items` (`29,000` Episode, `10,000` Movie, `10,000` Folder, `750` Season, `250` Series, `2` CollectionFolder) with varied multi-word searchable titles across `2` libraries (Movies + TV Shows)
- `10,250` `item_images` (Primary posters on all Movies & Series), `200` `catalog_entities` (Genres/Studios/People) + `20,250` `item_entities`
- `2,001` `users` (`200` active Emby sessions with valid `devices` rows), `200,971` `user_item_data` rows (in-progress Movies for `Resume` + watched Series episodes for `NextUp` + background watch history)
- `VACUUM ANALYZE` executed before benchmarks; `pg_stat_statements` and `pg_stat_user_tables` reset before each workload.

### 3A. Home Screen Concurrency (`100` workers × `15s`, `2026-12-07`)

Equal random mix across `GET /emby/Users/{UserId}/Views`, `Items/Resume?Limit=12`, `Shows/NextUp?Limit=12`, `Items/Latest?Limit=16`, and `Items?IncludeItemTypes=Movie&SortBy=SortName&Limit=24`.

| Metric | Baseline (`5831bbaf`) | Optimized (`perf/home-search-and-coldscan-pg`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors) | `253.1 rps` (`3,797` req) | **`693.6 rps`** (`10,406` req) | **+174.0% (2.74×)** |
| Total CPU (Goby + PG) | `9.8969 cores` | **`9.6039 cores`** | -3.0% |
| PostgreSQL CPU | `9.4737 cores` | **`8.5281 cores`** | -10.0% |
| **PG CPU per request** | `37.43 ms/req` | **`12.29 ms/req`** | **-67.2% (3.05×)** |
| `Views` p50 / p95 | `316.3 ms` / `401.7 ms` | **`127.9 ms` / `175.2 ms`** | **-59.6% / -56.4%** |
| `Resume` p50 / p95 | `316.4 ms` / `406.5 ms` | **`117.2 ms` / `162.9 ms`** | **-63.0% / -59.9%** |
| `NextUp` p50 / p95 | `346.3 ms` / `451.4 ms` | **`144.9 ms` / `203.3 ms`** | **-58.2% / -55.0%** |
| `Latest` p50 / p95 (SQL mean) | `633.9 ms` / `845.1 ms` (`292.13 ms`) | **`172.0 ms` / `239.8 ms`** (**`37.95 ms`**) | **-72.9% (-87.0% SQL)** |
| `BrowseMovies` p50 / p95 (page SQL) | `343.0 ms` / `447.8 ms` (`20.60 ms`) | **`129.8 ms` / `177.8 ms`** (**`0.98 ms`**) | **-62.2% (-95.2% SQL)** |
| `items` Seq Scans (rows read) | `2,324` (`115,344,174`) | **`0`** (`0`) | **-100%** |

#### Pass 2: `Latest`, `NextUp`, and `folderUserDataCountsSQL` PG CPU Reduction (`2026-12-07`, Back-to-Back A/B on Same Seeded 50k × 2k DB)

Back-to-back `100` workers × `15s` comparison between `main` (`5c779bdb`) and `perf/latest-nextup-and-trigger-eval` on the exact same `50,002`-item × `2,000`-user seeded PostgreSQL 17 instance (`10`-user full response parity verified bit-for-bit identical across `Latest`, `NextUp`, `Resume`, and `Views`):

| Metric | Pass 1 (`5c779bdb`) | Pass 2 (`perf/latest-nextup-and-trigger-eval`) | Delta vs Pass 1 |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors) | `735.3 rps` (`11,110` req) | **`1,237.7 rps`** (`18,631` req) | **+68.3% (1.68×)** |
| Total CPU (Goby + PG) | `9.0754 cores` | **`8.4683 cores`** | -6.7% |
| PostgreSQL CPU | `8.0857 cores` | **`6.9686 cores`** | -13.8% |
| **PG CPU per request** | `11.00 ms/req` | **`5.63 ms/req`** | **-48.8% (1.95×)** |
| `Latest` p50 / p95 (SQL mean) | `166.4 ms` / `201.8 ms` (`32.22 ms`) | **`87.9 ms` / `117.4 ms`** (**`12.25 ms`**) | **-47.2% (-62.0% SQL)** |
| `folderUserDataCountsSQL` SQL mean | `12.81 ms` | **`3.24 ms`** | **-74.7% (3.95×)** |
| `NextUp` p50 / p95 (SQL mean) | `141.2 ms` / `171.9 ms` (`21.34 ms`) | **`80.7 ms` / `105.6 ms`** (**`7.17 ms`**) | **-42.8% (-66.4% SQL)** |
| `Views` p50 / p95 | `119.2 ms` / `144.3 ms` | **`73.5 ms` / `96.5 ms`** | **-38.3% / -33.1%** |
| `Resume` p50 / p95 | `117.1 ms` / `142.4 ms` | **`71.6 ms` / `96.4 ms`** | **-38.9% / -32.3%** |
| `BrowseMovies` p50 / p95 | `126.3 ms` / `153.3 ms` | **`78.8 ms` / `103.5 ms`** | **-37.6% / -32.5%** |

### 3B. Search Concurrency (`100` workers × `15s`, `2026-12-07`)

Equal random mix across `GET /emby/Users/{UserId}/Items?SearchTerm=...&Recursive=true&Limit=24`, `Items?SearchTerm=...&IncludeItemTypes=Movie,Series&Recursive=true&Limit=24`, and `GET /emby/Search/Hints?SearchTerm=...&Limit=24` across 16 varied terms (3–9 chars, common words & IDs).

| Metric | Baseline (`5831bbaf`) | Optimized (`perf/home-search-and-coldscan-pg`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors) | `512.0 rps` (`7,681` req) | **`1,199.6 rps`** (`17,998` req) | **+134.3% (2.34×)** |
| Total CPU (Goby + PG) | `9.8275 cores` | **`9.3777 cores`** | -4.6% |
| PostgreSQL CPU | `8.9531 cores` | **`7.6479 cores`** | -14.6% |
| **PG CPU per request** | `17.49 ms/req` | **`6.38 ms/req`** | **-63.5% (2.74×)** |
| `ItemsSearch` p50 / p95 (SQL mean) | `244.0 ms` / `302.0 ms` (`65.31 ms`) | **`89.1 ms` / `112.9 ms`** (**`7.05 ms`**) | **-63.5% (-89.2% SQL)** |
| `MovieSeriesSearch` p50 / p95 (SQL mean) | `193.5 ms` / `230.3 ms` (`16.67 ms`) | **`84.1 ms` / `105.2 ms`** (**`4.07 ms`**) | **-56.5% (-75.6% SQL)** |
| `SearchHints` p50 / p95 (SQL mean) | `142.8 ms` / `176.4 ms` (`13.94 ms`) | **`70.8 ms` / `92.3 ms`** (**`9.07 ms`**) | **-50.4% (-34.9% SQL)** |
| `items` Seq Scans (rows read) | `3,636` (`125,784,844`) | **`0`** (`0`) | **-100%** |

### 3C. Catalog Drill-down, Detail & Genres Concurrency (`100` workers × `15s`, `2026-12-08`)

Equal random mix across `GET /emby/Shows/{SeriesId}/Seasons`, `GET /emby/Shows/{SeriesId}/Episodes?SeasonId=...&Fields=Overview,MediaSources`, `GET /emby/Users/{UserId}/Items/{ItemId}` (50% Movie / 50% Series), `GET /emby/Users/{UserId}/Items?ParentId={TVLib}&Recursive=true&IncludeItemTypes=Series&SortBy=SortName&Limit=24`, `GET /emby/Genres?Recursive=true&IncludeItemTypes=Movie,Series`, and `GET /emby/Users/{UserId}/Items?Genres=...&Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&Limit=24` on `50,002` items + `61,500` `item_entities` + `10,250` `item_images` + `2,000` users (`200,000` `user_item_data`).

| Metric | Baseline (`a59bcadc`) | Optimized (`perf/drilldown-genres-entities`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors) | `383.4 rps` (`5,822` req) | **`1,394.6 rps`** (`20,980` req) | **+263.7% (3.64×)** |
| Total CPU (Goby + PG) | `9.4240 cores` | **`7.2770 cores`** | **-22.8%** |
| PostgreSQL CPU | `8.6709 cores` | **`5.0337 cores`** | **-41.9%** |
| **PG CPU per request** | `22.62 ms/req` | **`3.61 ms/req`** | **-84.0% (6.27×)** |
| `GenresList` p50 / p95 (collage SQL) | `343.7 ms` / `458.2 ms` (`204.92 ms`) | **`59.9 ms` / `117.9 ms`** (**`0.03 ms`**) | **-82.6% (-99.99% SQL)** |
| `ItemsByGenre` p50 / p95 (SQL total) | `209.8 ms` / `276.2 ms` (`16.35 ms`) | **`69.4 ms` / `130.1 ms`** (**`4.33 ms`**) | **-66.9% (-73.5% SQL)** |
| `ShowSeasons` p50 / p95 | `254.9 ms` / `334.9 ms` | **`62.7 ms` / `123.4 ms`** | **-75.4% / -63.2%** |
| `ShowEpisodes` p50 / p95 | `260.4 ms` / `346.0 ms` | **`79.0 ms` / `143.5 ms`** | **-69.7% / -58.5%** |
| `ItemDetail` p50 / p95 | `253.8 ms` / `340.7 ms` | **`60.8 ms` / `123.9 ms`** | **-76.0% / -63.6%** |
| `BrowseSeries` p50 / p95 | `207.8 ms` / `276.6 ms` | **`72.7 ms` / `130.3 ms`** | **-65.0% / -52.9%** |
| `item_images` Seq Scans (rows read) | `2,811` (`9,628,612`) | **`0`** (`0`) | **-100%** |

### Key Home & Search Optimizations

- **`Items/Latest` bounded-prefix grouped fast path & `source_played` InitPlan** (`internal/library/latest.go`): probe top-`K` ungrouped items (`Movie`/`Video`/`MusicVideo`) and watermark-bounded `LATERAL` `Episode`/`Audio` prefixes via `items_type_created_idx`, unroll 2-hop parent/descendant walks (`p_hop1`/`p_hop2`, `win_h1`/`win_h2`) without recursive `ARRAY` allocations or `items` re-joins, and materialize `IsPlayed=false` played item IDs once into a `source_played` array InitPlan so every prefix scan and container leaf check uses an O(1) hashed `ScalarArrayOpExpr` instead of nested-loop anti-joins or thousands of `user_item_data_pkey` probes (`292.13 ms` → `32.22 ms` → `12.25 ms`).
- **Folder unplayed counts** (`internal/library/userdata_query.go`): unroll 2-hop physical folder traversal (`hop1`/`hop2` + recursive `folder_descendants` fallback only for depth > 2) and materialize `user_played` once so descendant counting performs in-memory hash probes instead of per-leaf `user_item_data_pkey` lookups (`12.81 ms` → `3.24 ms`).
- **`Shows/NextUp` standard-order cursor fast path** (`internal/library/nextup.go`): when no custom DVD/Absolute display order exists (`nextUpGlobalStandardOrderSQL`), compute `last_played_cursor` and `partial_cursor` directly on the small `history_episodes` set, unroll 2-hop `Series -> Season -> Episode` traversal without `UNION` deduplication, prune already-passed episodes during scan via tuple cursor comparison, and select the single next episode per series via `DISTINCT ON` instead of two `WindowAgg` full sorts and `array_agg` (`21.34 ms` → `7.17 ms`).
- **Single-type & `SortName` index alignment** (`internal/library/query.go`, `internal/library/item_sort.go`): emit `i.type = $N::text` for single-element `IncludeItemTypes` and `lower(i.sort_name) COLLATE "C", i.id COLLATE "C"` for default `SortName` sorting so PostgreSQL uses `items_type_sort_idx` / `items_library_sort_idx` (`20.60 ms` → `0.98 ms`).
- **`Items?SearchTerm` GIN trigram prefilter** (`internal/library/query.go`): wire `searchHintNGrams` (`goby_search_grams(i.name) @> $N::text[]`) into `itemQuerySQL` so `Items` search hits `items_name_grams_gin_idx` instead of full-table `Seq Scan` (`65.31 ms` → `7.05 ms`).
- **Linearizable `catalog_epoch`-validated Genre collage cache & artwork/entity triggers** (`0097_artwork_entity_catalog_epoch.sql`, `internal/library/collage.go`, `internal/library/entity_user_data.go`): extend lock-free `FOR EACH STATEMENT` `goby_bump_catalog_epoch()` triggers to `item_images`, `item_entities`, `catalog_entities`, `artwork_state`, `artwork_images`, `item_provider_images`, and `item_embedded_artwork`, add partial index `item_images_primary_root_idx`, and cache shareable genre collage manifests validated by `catalog_epoch` (`xmin == xmax` + pre/post epoch match) (`204.92 ms` → `0.03 ms`, `item_images` Seq Scans `2,811` → `0`).
- **Entity filter hash index alignment & single-pass count+page** (`internal/library/query.go`): match `entity.normalized_hash` (`UNIQUE (kind, normalized_hash)`) alongside `normalized_name` in `addEntityConditions`, cast `PersonIds` to `bigint[]`, include `hasEntityFilters(query)` in single-pass `count(*) OVER ()` pagination (`16.35 ms` → `4.33 ms`), and prune leaf nodes (`WHERE parent.is_folder`) in `WITH RECURSIVE descendants`.

---

## 4. High-Concurrency Continuous Seek (Companion Reference)

Recorded prior to the `404f54f3` pass on the same benchmark methodology (`21b2a8b6`: two-lane adaptive group-commit `TimeUpdate` batcher, bulk `UNNEST` `TouchClientSessionsBatch`, and async non-blocking 2xx access logging):

| Workload | Throughput / Concurrency | Total CPU | Latency |
| --- | --- | ---: | --- |
| Continuous Seek (`21b2a8b6`) | `1,000` concurrent users | `0.668 cores` | `0.93 ms` p99 TTFB |

---

## 5. High-Concurrency Artwork & External Subtitle Serving (`2026-12-08`)

Measured on the `10,000`-item scanned catalog (`10,150` real JPEG posters/backdrops + `10,000` real `.srt` sidecars on local `ext4`, `200` active Emby users, `40` hot active movies) back-to-back between `af1e3809` and `perf/images-subtitles-fastpath`.

### 5A. Artwork / Poster Serving (`100` workers × `12s`, `0` errors)

Equal random mix across `GET /emby/Items/{Id}/Images/Primary?tag=...`, `Primary?tag=...&maxWidth=400`, `Primary?tag=...` (`If-None-Match` → `304`), and `Backdrop?tag=...&maxWidth=800`.

| Metric | Baseline (`af1e3809`) | Optimized (`perf/images-subtitles-fastpath`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors, Python client-limited) | `3,806.0 rps` (`45,728` req) | **`3,952.0 rps`** (`47,481` req) | +3.8% |
| Total CPU (Goby + PG) | `1.6234 cores` | **`1.1164 cores`** | **-31.2%** |
| PostgreSQL CPU | `0.6367 cores` | **`0.1762 cores`** | **-72.3% (3.61×)** |
| **PG CPU per request** | `0.167 ms/req` | **`0.045 ms/req`** | **-73.1% (3.71×)** |
| Auth + descriptor SQL mean (`99.58%` cache hit) | `0.048 ms` | **`0.006 ms`** | **-87.5% (8.0×)** |
| `PosterOrig` / `Poster400` / `Poster304` p50 | `26.7` / `26.5` / `20.3 ms` | **`25.6`** / **`25.5`** / **`19.6 ms`** | -3.8% |

### 5B. External Subtitle Serving (`4` workers × `12s`, matching `subtitleSlots = 4`, `0` errors)

Equal random mix across `GET /emby/Videos/{Id}/mediasource_{Id}/Subtitles/{Index}/0/Stream.srt` and `Stream.vtt`.

| Metric | Baseline (`af1e3809`) | Pass 1 (`ccf43129`) | Pass 2 (`perf/subtitles-auth-sessions`) | Pass 2 vs Baseline |
| --- | ---: | ---: | ---: | ---: |
| Throughput (`0` errors) | `455.4 rps` (`5,469` req) | `1,107.9 rps` (`13,298` req) | **`1,462.7 rps`** (`17,558` req) | **+221.2% (3.21×)** |
| Total CPU (Goby + PG) | `3.6739 cores` | `2.9759 cores` | **`2.1900 cores`** | **-40.4%** |
| PostgreSQL CPU | `2.8302 cores` | `1.7812 cores` | **`1.0841 cores`** | **-61.7%** |
| **PG CPU per request** | `6.214 ms/req` | `1.608 ms/req` | **`0.741 ms/req`** | **-88.1% (8.39×)** |
| `readSubtitleSnapshotSingleSQL` mean | — | `0.199 ms` | **`0.047 ms`** | **-76.4% vs Pass 1** |
| `SubVTT` p50 / p95 / p99 | `8.8` / `10.3` / `11.3 ms` | `3.6` / `4.4` / `4.9 ms` | **`2.36`** / **`5.98`** / **`7.34 ms`** | **-73.2% p50** |

### Key Artwork & Subtitle Optimizations

- **Factored linearizable `(auth_epoch, catalog_epoch)` artwork inspection cache** (`internal/library/provider_images.go`, `internal/library/library.go`): split session auth (`sessions[tokenDigest, localPeer]` validated by `auth_epoch`) and item image descriptors (`descriptors[itemID, imageType, index]` validated by `catalog_epoch`) into `O(users + items)` maps populated only when `xmin == xmax` and pre/post epochs match, replacing multi-table joins and Go JSON policy parsing with a `0.006 ms` 2-sequence read on `99.58%` of requests.
- **Standalone sidecar fast path eliminating redundant `RevalidateMediaSourceFor` & `BEGIN/COMMIT`** (`internal/server/subtitles.go`, `internal/library/subtitles_source.go`): for standalone (`session == nil`) requests, `ReadExternalSubtitleIfPresentFor` executes `readSubtitleSnapshotSingleSQL` directly on the pool with `QueryExecModeCacheStatement` (single atomic statement, zero `BEGIN`/`COMMIT` round-trips) before and after sidecar admission, skipping the redundant `RevalidateMediaSourceFor` (3 SQL queries + extra MKV open/fstat/close) while falling back seamlessly to `RevalidateMediaSourceFor` + `ReadSubtitleFor` for embedded streams, owned/detached tracks, restricted policies, and non-ordinary items (`6.214` → `1.608` → `0.741 ms/req` PG CPU, `455.4` → `1,462.7 rps`).

---

## 6. High-Concurrency Auth, Sessions, Devices & Admin Management (`2026-12-08`)

Measured on `2,000` users, `300` registered devices, `250` active Emby sessions, `50` active `play_sessions`, `2,000` `user_activity` rows, `20,000` `activity_entries`, and `1,000` items under `100` concurrent workers × `15s` (`0` errors) across an equal random mix of `GET /emby/Sessions`, `GET /emby/Devices`, `GET /emby/Users/{Id}`, `POST /emby/Sessions/Capabilities/Full`, `GET /admin/v1/sessions`, `GET /admin/v1/devices`, `GET /admin/v1/playback/sessions`, `GET /admin/v1/users/activity?UserIds=...` (50 users), and `GET /admin/v1/activity?Limit=50`.

| Metric | Baseline (`ccf43129`) | Optimized (`perf/subtitles-auth-sessions`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors) | `886.0 rps` (`13,374` req) | **`1,265.4 rps`** (`19,076` req) | **+42.8% (1.43×)** |
| Total CPU (Goby + PG) | `7.9705 cores` | **`7.3838 cores`** | -7.4% |
| PostgreSQL CPU | `5.1160 cores` | **`4.1870 cores`** | **-18.2%** |
| **PG CPU per request** | `5.77 ms/req` | **`3.37 ms/req`** | **-41.6% (1.71×)** |
| `AdminActivity` p50 (SQL mean) | `83.1 ms` (`14.76 ms`) | **`52.1 ms`** (**`1.40 ms`**) | **-37.3% (-90.5% SQL)** |
| `CapFull` p50 (SQL mean) | `68.7 ms` (`1.82 ms`) | **`44.3 ms`** (**`0.20 ms`**) | **-35.5% (-89.0% SQL)** |
| `EmbyDevices` / `AdminDevices` p50 (SQL mean) | `73.6` / `68.2 ms` (`2.52 ms`) | **`55.9`** / **`51.6 ms`** (**`2.15 ms`**) | **-24.0% / -24.3%** |
| `EmbySessions` / `AdminPlayback` p50 | `175.1` / `203.8 ms` | **`132.4`** / **`155.4 ms`** | **-24.4% / -23.7%** |
| `EmbyUser` / `AdminSessions` / `AdminUserAct` p50 | `117.6` / `68.0` / `66.5 ms` | **`88.4`** / **`51.6`** / **`50.4 ms`** | **-24.8% / -24.1% / -24.2%** |
| `activity_entries` Seq Scans (rows read) | `1,455` (`29,121,824`) | **`0`** (`0`) | **-100%** |
| `users` / `user_activity` / `items` Seq Scans | `4,344` (`7,237,344` rows) | **`0`** (`0`) | **-100%** |

### Key Auth, Sessions, Devices & Admin Optimizations

- **64-shard exact MVCC `activity_entry_counts` & non-materialized activity pagination** (`0002_activity_counts_and_session_indexes.sql`, `internal/activity/query.go`, `internal/library/read_transactions.go`): maintain an exact, contention-free 64-shard row counter via `FOR EACH STATEMENT` `INSERT`/`DELETE`/`TRUNCATE` triggers on `activity_entries`; reference `WITH filtered AS (` once so PostgreSQL inlines it into `activity_entries_date_idx` (`LIMIT 50`) while preserving `ACCESS SHARE` table lock visibility; replace full-table `users`/`items` hash joins with bounded `LIMIT 1` PK lookups; enable `QueryExecModeCacheStatement` on `poolReadTx` (`14.76` → `1.40 ms`, `29.1M` `activity_entries` + `4.4M` `users`/`items` Seq Scan rows → `0`).
- **Single-statement Emby capability updates & pure-function capability/policy caches** (`internal/identity/client_sessions_fastpath.go`, `internal/identity/client_sessions.go`, `internal/identity/policy.go`): collapse `UpdateClientCapabilities` into one atomic CTE preserving canonical `users FOR SHARE` → `sessions FOR UPDATE` lock order and skipping redundant writes when capabilities and presence are unchanged (`1.82` → `0.20 ms`); cache deterministic `parseStoredClientCapabilitiesCached` and wire `parseRuntimePolicyCached` into `loginPolicyAllows`; add monomorphic unfiltered admin SQL for `listClientSessionsForAudience` and `QueryExecModeCacheStatement` for `GetUser`, `ListManagedSessions`, `ListUserActivity`, `listPlaybackSessions`, and `getItemsByIDFor`.
- **Typed unfiltered device eligibility & SQL simple-policy counting** (`internal/identity/device_eligibility.go`, `internal/identity/devices.go`): scan `devices_current_activity_idx` directly without sorting or `to_jsonb`/`json.Unmarshal`, evaluate strict canonical boolean user policies directly in SQL with exact credential count and byte budget forwarding (falling back to Go `loginPolicyAllows` for any custom/restricted/locked-out policy), and eliminate `user_activity` Seq Scans in `ListUserActivity` (`2.87M` rows → `0`).
- **Session & active playback indexes + zero-JSON PlayerState projection** (`0002_activity_counts_and_session_indexes.sql`, `internal/library/play_sessions.go`, `internal/server/client_sessions.go`): add `play_sessions_active_state_idx` and `sessions_created_id_idx`, rewrite `COALESCE(application_client_id, auth_session_id) = ANY(...)` into indexable union predicates, and assign `PlayerState` fields directly onto session DTOs without `json.Marshal`/`json.Unmarshal`.

---

## 7. Dedicated `EmbySessions` & `AdminPlayback` Snapshot Optimization (`2026-12-08`)

Measured on `homelab-pve` (`2,000` users, `300` devices, `250` active Emby sessions, `50` active playing sessions across `20` scanned real MKV movies on local `ext4`) under `100` concurrent workers × `15s` (`0` errors) across an equal random mix of `GET /emby/Sessions` and `GET /admin/v1/playback/sessions`.

| Metric | Baseline (`cf047b1a`) | Optimized (`perf/hls-sessions-activity-cleanup`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors) | `546.7 rps` (`8,274` req) | **`795.4 rps`** (`12,001` req) | **+45.5% (1.45×)** |
| PostgreSQL CPU | `4.2412 cores` | **`3.3233 cores`** | **-21.6%** |
| **PG CPU per request** | `7.76 ms/req` | **`4.18 ms/req`** | **-46.1% (1.86×)** |
| **App CPU per request** | `9.20 ms/req` | **`5.83 ms/req`** | **-36.6% (1.58×)** |
| `EmbySessions` p50 / p95 | `164.0` / `190.4 ms` | **`111.1`** / **`148.4 ms`** | **-32.3% / -22.1%** |
| `AdminPlayback` p50 / p95 | `189.2` / `270.4 ms` | **`131.5`** / **`175.4 ms`** | **-30.5% / -35.1%** |
| `GetNowPlayingItemsByIDFor` + `ImagesForItemsFor` SQL | `1.19` + `1.04 ms` | **`0.02 ms`** (`100%` cache hit) | **-99.1%** |

### Key `EmbySessions` & `AdminPlayback` Optimizations

- **Linearizable factored `(auth_epoch, catalog_epoch)` `nowPlayingCache` & complete catalog triggers** (`0003_catalog_epoch_nowplaying_triggers.sql`, `internal/library/now_playing_cache.go`, `internal/library/query.go`, `internal/library/images_store.go`): extend `FOR EACH STATEMENT` `goby_bump_catalog_epoch()` triggers to `item_subtitles`, `item_owned_subtitles`, `item_bitmap_subtitles`, `item_intro_state`, `item_credits_state`, `media_collections`, and `media_collection_entries`; cache unrestricted subjects, ordinary `NowPlayingItem` rows, and item artwork slices (including items with zero artwork) only when `pg_snapshot_xmin(pg_current_snapshot()) = pg_snapshot_xmax(pg_current_snapshot())` before and after loading and pre/post sequence epochs match, verified on every hit by a `0.02 ms` 2-sequence read.
- **Single-lock transport snapshot & zero-waste session DTO construction** (`internal/server/websocket.go`, `internal/server/client_sessions.go`, `internal/server/admin_playback.go`): replace `250`–`500` per-session `s.sockets.mu` lock acquisitions per request with one `clientControlTransportSet()` snapshot, skip redundant `idlePlayerStateDTO()` allocations for playing sessions, and reuse shared empty slice constants.
- **JSONB short-circuits in `listClientSessions` & `listPlaybackSessions`** (`internal/identity/client_sessions.go`, `internal/library/play_sessions.go`): bypass `jsonb_strip_nulls` for empty `{}` capability objects and short-circuit canonical unrestricted policies (`'{}'::jsonb`, `'{"EnableAllFolders": true}'::jsonb`) in SQL.

---

## 8. 100-Concurrency Live HLS Remux, CPU Transcode & AMD Radeon VA-API GPU Transcode (`2026-12-08`)

Measured on `homelab-pve` (10 CPU cores, 12 GiB RAM, AMD Radeon VA-API `/dev/dri/renderD128`, FFmpeg `9.0.1`, `20` real local `ext4` H.264/AAC 30s MKVs, `--ulimit nofile=65536:65536`, zero NAS access). Each benchmark launches `100` distinct authenticated users **simultaneously** through the full cold-start live playback path: `POST /emby/Items/{Id}/PlaybackInfo` → `GET master.m3u8` → `GET main.m3u8` → `GET seg0.ts` (Time-To-First-Segment, TTFS) → `POST /emby/Sessions/Playing/Stopped`.

| Scenario (100 simultaneous cold starts) | Success / Errors | Wall Time | TTFS p50 / p95 / max | PG CPU | App + FFmpeg CPU |
| --- | --- | ---: | --- | ---: | ---: |
| Baseline (`cf047b1a`, CPU `MaxJobs=8`, hardcoded 32 HLS slots) | `18 / 100` (`82 × 429`) | `4.70 s` | `1,303` / `4,650` / `4,661 ms` | `0.85 s` (`0.18 c`) | `22.97 s` (`4.89 c`) |
| **Optimized Live HLS Remux** (`MaxRemuxJobs=32`) | **`100 / 100`** (`0` err) | **`6.11 s`** | **`4,102` / `5,844` / `6,079 ms`** | **`8.95 s`** (`1.47 c`) | **`40.97 s`** (`6.71 c`) |
| **Optimized CPU H.264 Transcode** (`MaxJobs=8`, `Threads=2`) | **`100 / 100`** (`0` err) | **`20.74 s`** | **`11,012` / `19,828` / `20,730 ms`** | **`9.13 s`** (`0.44 c`) | **`210.89 s`** (`10.17 c`) |
| **Optimized AMD VA-API GPU Transcode** (`MaxJobs=16`, `vaapi` dec+enc) | **`100 / 100`** (`0` err) | **`15.72 s`** | **`9,430` / `14,665` / `15,671 ms`** | **`6.87 s`** (`0.44 c`) | **`63.30 s`** (`4.03 c`) |
| **Optimized AMD VA-API GPU Transcode** (`MaxJobs=32`, `vaapi` dec+enc) | **`100 / 100`** (`0` err) | **`15.46 s`** | **`9,430` / `14,638` / `15,433 ms`** | **`7.28 s`** (`0.47 c`) | **`60.31 s`** (`3.90 c`) |

### Key 100-Concurrency HLS Scalability Fixes Uncovered & Resolved

- **Lift hardcoded 32-slot HLS runtime & admission caps to align with `maxHLSSessions = 128`** (`internal/server/hls_runtime.go`, `internal/server/hls_admission.go`): previously both `hlsRuntime.slots` and `maxHLSAdmissions` were hardcoded to `32`, causing `82 / 100` simultaneous live stream startups to fail immediately with HTTP `429` despite `maxHLSSessions = 128` and open queue capacity; aligning `slots` to `maxHLSSessions * 2` (`256`) and `maxHLSAdmissions` to `maxHLSSessions` (`128`) raised success rate from `18%` to **`100%` (`0` errors)** across remux, CPU transcode, and AMD VA-API GPU transcode.
- **Decouple kernel process-retirement registry capacity from the 8-slot helper pool** (`internal/media/process_admission.go`, `internal/media/process_retirement_owner.go`, `internal/transcode/runner_linux.go`): `RunManagedProcessWithRetirement` intentionally bypasses the 8-slot `mediaProcessAdmission` helper budget for `transcode.Manager`, but `conventionalMediaOwners.entries` remained sized to `mediaProcessOwnerLimit` (`8`), causing the 9th concurrent FFmpeg job (even under default `MaxJobs=2 + MaxRemuxJobs=8 = 10`, or high-concurrency `MaxRemuxJobs=32` / `MaxJobs=16`) to fail with `ErrProcessCapacity`, race against nil `publishStop` in `runAdmittedSource`, and permanently quarantine the entire transcode cache (`503 cache_unavailable`). Raising `conventionalMediaOwnerLimit` to `256` (while keeping `mediaProcessOwnerLimit = 8` for helper probes) and guarding `publishStop != nil` eliminated the failure completely.
- **AMD Radeon VA-API GPU offloading efficiency**: true `vaapi` hardware decode + `h264_vaapi` encode (production deployments use `deploy/oci/seccomp.amd.json` permitting narrow `kcmp(KCMP_FILE)` without extra capabilities; ad-hoc Docker runs without `seccomp.amd.json` require `--cap-add SYS_PTRACE` so `libdrm-amdgpu` produces clean stderr for `ProbeHardwareEncoding`) completed all `100` concurrent live H.264 transcodes in `15.46 s` (`-25.5%` wall time vs CPU) while cutting total App + FFmpeg CPU from `210.89 s` (`10.17` saturated cores) down to **`60.31 s`** (`3.90` cores, **`-71.4%` CPU**).

---

## 9. 100-Concurrency Continuous Seek & Multi-Track HLS Audio/Subtitle Switching (`2026-12-08`)

Measured on `homelab-pve` as non-root `10001:10001` with `deploy/oci/seccomp.amd.json` (zero `CAP_SYS_PTRACE`), AMD Radeon VA-API `/dev/dri/renderD128`, `20` local `ext4` multi-track 30s MKVs (H.264 + 2 AAC audio tracks `eng`/`jpn` + 2 embedded SubRip subtitle tracks `eng`/`zho` + 2 external sidecar `.eng.srt`/`.zho.srt` files, zero NAS access).

### 9A. 100-Concurrency Continuous Seek + Random HLS Segment Jump (`100` workers × `15 s`)

Each worker continuously reports random timeline jumps (`POST /emby/Sessions/Playing/Progress`, `EventName=TimeUpdate`) paired with live random HLS segment fetches (`seg0.ts`..`seg4.ts`) across `100` active HLS playback sessions.

| Metric | Before (`fa2352b6`) | Optimized (`feat/vaapi-check-library-cleanup-hls-seek`) | Delta |
| --- | ---: | ---: | ---: |
| Total seek + segment ops (`0` errors) | `11,204` (`741.4 ops/s`) | **`22,024`** (**`1,463.3 ops/s`**) | **+97.4% (1.97×)** |
| `Progress(TimeUpdate)` p50 / p95 / p99 | `40.78` / `162.25` / `2,778.45 ms` | **`38.11`** / **`82.22`** / **`140.41 ms`** | **-94.9% p99** |
| `HLS Segment Jump` p50 / p95 / p99 | `135.45` / `192.58` / `1,088.09 ms` | **`74.29`** / **`128.70`** / **`183.17 ms`** | **-45.2% p50 / -83.2% p99** |
| PG CPU / op | `4.051 ms/op` | **`2.637 ms/op`** | **-34.9%** |
| App + FFmpeg CPU / op | `4.640 ms/op` | **`1.997 ms/op`** | **-57.0%** |

### 9B. 100-Concurrency Live Audio + Subtitle Track Switching + Mid-Stream Seek (`0 s → 12 s`)

All `100` authenticated users simultaneously start Track A (`AudioStreamIndex=1` English + English subtitle at `t=0s`), then immediately switch live to Track B (`AudioStreamIndex=2` Japanese + Chinese subtitle + seek `StartTimeTicks=120000000`) before closing Track A (exercising transient `200`-session cutover concurrency).

| Scenario (100 simultaneous 2-track switches = 200 live streams) | Success / Errors | Wall Time | Track A / Track B p50 | PG CPU | App + FFmpeg CPU |
| --- | --- | ---: | --- | ---: | ---: |
| Baseline Remux + External Subtitles (`fa2352b6`) | `30 / 100` (`67 × 429`, `3 × 503`) | `32.38 s` | `12.89 s` / `17.68 s` | `11.27 s` (`0.35 c`) | `292.18 s` (`9.02 c`) |
| **Optimized Remux + External Subtitles (`sub5 → sub6`)** | **`100 / 100`** (`0` err) | **`46.47 s`** | **`16.72 s`** / **`19.49 s`** | **`15.20 s`** (`0.33 c`) | **`404.73 s`** (`8.71 c`) |
| **Optimized Remux + Cold Embedded Subtitles (`sub3 → sub4`)** | **`100 / 100`** (`0` err, `295` preparing retries) | **`29.21 s`** | **`13.72 s`** / **`12.24 s`** | **`14.27 s`** (`0.49 c`) | **`261.10 s`** (`8.94 c`) |
| **Optimized Remux + Warm Embedded Subtitles (back-to-back 400th stream)** | **`99 / 100`** (`0` preparing retries, `100%` cache hit) | **`45.54 s`** | **`17.54 s`** / **`18.37 s`** | **`18.15 s`** (`0.40 c`) | **`418.46 s`** (`9.19 c`) |
| **Optimized AMD VA-API GPU Transcode + External Subtitles (`seccomp.amd.json`, non-root)** | **`100 / 100`** (`0` err) | **`55.20 s`** | **`19.45 s`** / **`30.76 s`** | **`14.41 s`** (`0.26 c`) | **`285.19 s`** (`5.17 c`) |

### Key Continuous Seek & Multi-Track Switch Fixes Uncovered & Resolved

- **Lift `subtitleSlots` (`4 → 128`), `maxHLSSessions` (`128 → 256`), and `subtitleExtractionQueueSize` (`8 → 64`)** (`internal/server/server.go`, `internal/server/hls_runtime.go`, `internal/subtitlecache/extraction_cache.go`): eliminated `46 × 429 subtitle_limit`, `21 × 429 RateLimitExceeded` during 100-user simultaneous Track A → Track B cutover (`200` transient sessions), and `21 × 429 subtitle_extraction_busy` on cold multi-movie embedded MKV subtitle extraction.
- **Collapse `encoding_jobs` `Create` (7 RTT → 1 RTT) and `Update` (4 RTT → 1 RTT) into single atomic CTEs** (`internal/transcode/repository.go`, `internal/transcode/manager.go`): preserves canonical lock order (`users FOR SHARE` → `sessions FOR SHARE` → `items FOR KEY SHARE` → `play_sessions FOR SHARE` → `INSERT`) and transition/ownership checks in one cached statement per call while aligning persistence timeout (`5 s → 15 s`) with `statement_timeout`, cutting `Update` latency to `0.28 ms` and eliminating `503 persistence` timeouts.
- **Prevent false-positive `database_lease_unavailable` server shutdowns under 100% FFmpeg CPU saturation** (`internal/database/lease.go`): increased the advisory-lock heartbeat probe deadline (`3 s → 10 s`) while keeping the `2 s` ticker so transient `pg_locks` LWLock spikes during multi-stream bursts do not trigger false server exits, whereas genuine backend termination still delivers immediate TCP EOF.

### 9C. 100-Concurrency Continuous Seek with Steady `AudioStreamIndex` & `SubtitleStreamIndex` Hints (`2026-12-08`)

Back-to-back A/B on `homelab-pve` (`100` concurrent workers × `15 s`, `0` errors) sending real Emby/Jellyfin continuous-seek `POST /emby/Sessions/Playing/Progress` (`EventName=TimeUpdate`, `CanSeek=true`, `PlayMethod=Transcode`, `AudioStreamIndex=1`, `SubtitleStreamIndex=3`, equal mix of `<15 s` coalesced ticks and `>=15 s` flushed timeline jumps):

| Metric (`100W × 15s`, `0` errors) | Baseline (`6f82dc2e`) | Optimized (`perf/timeupdate-batcher-and-backdrop-fix`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput | `1,129.3 rps` (`17,050` req) | **`3,384.8 rps`** (`50,842` req) | **+199.7% (3.00×)** |
| PostgreSQL CPU | `6.22 cores` (`93.84 s`) | **`0.73 cores`** (`10.99 s`) | **-88.3% (8.52×)** |
| **PG CPU per request** | `5.504 ms/req` | **`0.216 ms/req`** | **-96.1% (25.5×)** |
| **App CPU per request** | `0.991 ms/req` | **`0.286 ms/req`** | **-71.1% (3.47×)** |
| Total CPU (Goby + PG) | `7.34 cores` | **`1.70 cores`** | **-76.8% (4.32×)** |
| Latency p50 / p95 / p99 | `70.24` / `146.60` / `162.71 ms` | **`28.14`** / **`47.74`** / **`58.07 ms`** | **-59.9% / -67.4% / -64.3%** |

---

## 10. Hot-Path Redundant SQL & Lock-Contention Elimination (`2026-12-08`)

Back-to-back A/B on `homelab-pve` (`100` distinct authenticated Emby users, non-root `10001:10001` with `deploy/oci/seccomp.amd.json`, local synthetic `ext4` 720p H.264 + dual AAC MKV, PG17 with `pg_stat_statements`, `10 s` per workload, `0` errors, zero NAS access):

| Workload (`100W × 10s`, `0` errors) | Metric | Baseline (`206c028b`) | Optimized (`perf/hotpath-sql-lock-audit`) | Delta |
| --- | --- | ---: | ---: | ---: |
| **W1: Cached HLS Segment Delivery** (`hls1/.../{N}.ts`) | Throughput | `1,943.9 req/s` (`19,527` req) | **`3,104.9 req/s`** (`31,099` req) | **+59.7% (1.60×)** |
| | Latency p50 / p95 / p99 | `50.13` / `63.21` / `74.47 ms` | **`29.41`** / **`61.37`** / `81.49 ms` | **-41.3% p50** |
| | SQL calls / req | `10.13 / req` (`197,786` calls) | **`1.61 / req`** (`49,989` calls) | **-84.1%** |
| | **PG time / req** | `0.490 ms/req` (`9,575.2 ms`) | **`0.019 ms/req`** (`586.7 ms`) | **-96.1% (25.8×)** |
| **W2: Mixed HLS Segments + Steady `TimeUpdate`** | Throughput | `3,133.9 req/s` (`31,390` req) | **`4,263.0 req/s`** (`42,696` req) | **+36.0% (1.36×)** |
| | Latency p50 / p95 / p99 | `28.21` / `62.66` / `82.78 ms` | **`21.10`** / **`45.15`** / **`59.77 ms`** | **-25.2% / -27.9% / -27.8%** |
| | SQL calls / req | `5.19 / req` (`162,943` calls) | **`1.05 / req`** (`44,867` calls) | **-79.8%** |
| | **PG time / req** | `0.240 ms/req` (`7,524.8 ms`) | **`0.078 ms/req`** (`3,333.8 ms`) | **-67.5% (3.08×)** |
| **W3: Emby API Reads** (`GetItem` + `EmbySessions`) | Throughput | `2,459.5 req/s` (`24,662` req) | **`2,602.0 req/s`** (`26,076` req) | **+5.8%** |
| | Latency p50 / p95 / p99 | `40.80` / `54.58` / `64.93 ms` | **`37.61`** / **`53.02`** / **`61.17 ms`** | **-7.8% / -2.9% / -5.8%** |
| | SQL calls / req | `10.13 / req` (`249,898` calls) | **`9.20 / req`** (`239,798` calls) | **-9.2%** |
| | **PG time / req** | `0.451 ms/req` (`11,124.2 ms`) | **`0.406 ms/req`** (`10,576.7 ms`) | **-10.0%** |

### Key Hot-Path Redundancies Eliminated

- **Linearizable `auth_epoch`-verified Emby token resolution cache** (`internal/identity/emby_resolve_cache.go`, `internal/identity/application_keys.go`, `internal/identity/client_sessions.go`): replaces the per-request `WITH credential` 3-table join (`sessions` + `users` + `devices`) on ordinary Emby credentials with a bounded Clock cache promoted only via pre-query watermark + clean MVCC snapshot (`pg_snapshot_xmin = pg_snapshot_xmax`) and validated on every hit through a linearizable `runtime_invalidation_epochs_auth_epoch_seq` coalescer, while preserving `ForPlaybackControl` pool isolation and immediate invalidation on user, session, or device changes.
- **Linearizable `(auth_epoch, catalog_epoch)`-verified cached HLS segment authorization + `mediaInfoCache` reuse** (`internal/library/playback_media_verify_cache.go`, `internal/library/playback_media_authorization.go`, `internal/library/playback_media_authorization_batch.go`): eliminates `7` DB RTTs, `8` SQL statements, `4` `FOR SHARE` row locks, and raw `json.Unmarshal` of `items.media` on warm cached HLS segment delivery (`VerifyPlaybackMediaForChecked`), while retaining warm-root `Lstat` physical identity checks, in-memory policy checks, and immediate invalidation on auth/play/catalog changes (and keeping steady `TimeUpdate` heartbeats cache-friendly). Also routes cold `scanIndexedPlaybackMedia` through `mediaInfoDecodeCache`.
- **Coalesced runtime epoch checks on `EmbySessions` and `Images` caches** (`internal/library/now_playing_cache.go`, `internal/library/provider_images.go`): switched `readCurrentAuthAndCatalogEpochs` and `InspectImageByToken` from uncoalesced `QueryRow` calls to the shared linearizable `readRuntimeEpochsLinearizable` coalescer.
- **Global mutex contention removal** (`internal/library/play_sessions_fastpath.go`, `play_sessions.go`, `userdata.go`, `application_key_access.go`, `storage_library_directories.go`, `internal/server/hls_runtime.go`, `hls_playback_demand.go`, `hls_source_read_io.go`): replaced `10` exclusive `s.mu.Lock()` shutdown checks on hot playback/state paths with lock-free `s.closing.Load()`, and upgraded `hlsRuntime.mu` to `sync.RWMutex` so concurrent HLS segment lookups and playback snapshot reads run under shared `RLock`.

---

## 11. High-Concurrency `GetItem` & Home Browse SQL Consolidation (`2026-12-08`)

Back-to-back A/B on `homelab-pve` (`100` distinct authenticated Emby users, non-root `10001:10001` with `deploy/oci/seccomp.amd.json`, `20` local synthetic `ext4` movies + `1` TV show across `2` libraries, PG17 with `pg_stat_statements`, `10 s` per workload, `0` errors, zero NAS access):

| Workload (`100W × 10s`, `0` errors) | Metric | Baseline (`164c20e6`) | Optimized (`perf/browse-getitem-sql`) | Delta |
| --- | --- | ---: | ---: | ---: |
| **B1: `GetItem` Detail** (`/Users/{Id}/Items/{ItemId}`) | Throughput | `5,112.1 req/s` (`51,192` req) | **`6,005.4 req/s`** (`60,135` req) | **+17.5%** |
| | Latency p50 / p95 / p99 | `16.46` / `45.20` / `63.25 ms` | **`12.83`** / **`39.15`** / **`54.47 ms`** | **-22.1% p50** |
| | SQL calls / req | `3.33 / req` (`170,444` calls) | **`2.77 / req`** (`166,335` calls) | **-16.8%** |
| | **PG time / req** | `0.280 ms/req` (`14,346.1 ms`) | **`0.126 ms/req`** (`7,575.9 ms`) | **-55.0% (2.22×)** |
| **B2: Full Home Screen** (`Views` + `Resume` + `NextUp` + `Latest`) | Throughput | `4,935.6 req/s` (`49,436` req) | **`6,396.0 req/s`** (`64,035` req) | **+29.6% (1.30×)** |
| | Latency p50 / p95 / p99 | `16.95` / `43.89` / `60.95 ms` | **`12.15`** / **`35.77`** / **`50.49 ms`** | **-28.3% p50** |
| | SQL calls / req | `9.24 / req` (`456,645` calls) | **`3.67 / req`** (`235,327` calls) | **-60.3%** |
| | **PG time / req** | `0.374 ms/req` (`18,467.3 ms`) | **`0.140 ms/req`** (`8,976.2 ms`) | **-62.6% (2.67×)** |
| **B3: Library Views** (`/Users/{Id}/Views`) | Throughput | `4,030.4 req/s` (`40,394` req) | **`7,775.2 req/s`** (`77,841` req) | **+92.9% (1.93×)** |
| | Latency p50 | `24.37 ms` | **`9.77 ms`** | **-59.9%** |
| | SQL calls / req | `18.06 / req` (`729,704` calls) | **`2.96 / req`** (`230,714` calls) | **-83.6%** |
| | **PG time / req** | `0.464 ms/req` (`18,730.5 ms`) | **`0.048 ms/req`** (`3,745.5 ms`) | **-89.7% (9.67×)** |

### Key `GetItem` & Home Browse Optimizations

- **Fold `ItemCapabilities` into `GetItemDetailFor` + simplify `ordinaryItemSQL` predicates** (`internal/library/query.go`, `internal/library/item_capabilities.go`, `internal/server/items.go`, `images_dto.go`, `item_capabilities.go`): eliminates the duplicate `ItemCapabilitiesFor` round-trip (`5,219 ms` in B1) on `GET /emby/Users/{Id}/Items/{ItemId}` by evaluating download eligibility inline from already-read item/session/root facts and `mediaInfoCache`-decoded `Media`, and replaces redundant `directItemSQL` + extra/theme subqueries with `ordinaryItemSQL` across single-query `GetItem` and `ItemCapabilities` fast paths.
- **Single-query `ListUserLibrariesFor` + linearizable epoch-cached `ImagesForCollectionFoldersFor`** (`internal/library/query.go`, `internal/library/images_store.go`): eliminates `BEGIN`/`COMMIT` + `beginUserReadSQL` (5 auxiliary `EXISTS` subqueries) on library listing and caches collection-folder artwork/collages in `nowPlayingCache` under two-fence `(auth_epoch, catalog_epoch)` linearizable promotion (`-89.7%` PG CPU/req on `/Views`).
- **Single-query empty-state fast paths for `QueryResume` & global `NextUp`, plus `QueryLatest` parent/leaf-type folding & `mediaInfoCache` adoption** (`internal/library/userdata_query.go`, `nextup.go`, `latest.go`, `navigation.go`, `suggestions.go`, `similar.go`, `episode_playback_queue.go`): returns empty `Resume`/`NextUp` results in one cached index lookup (`user_item_data_resume_idx` / `user_item_data`), folds `QueryLatest` parent authorization with its 5-type leaf probe, and routes browse scanners through `Store.scanItem` to reuse `mediaInfoDecodeCache`.


- **Lossless track-hint group-commit batching** (`internal/library/play_sessions_fastpath.go`, `internal/library/play_sessions_batcher.go`): removed the blanket `AudioStreamIndex != nil || SubtitleStreamIndex != nil` fast-path bail-out and routed unchanged `PlayerState` + track-hint `TimeUpdate` heartbeats into the two-lane adaptive `timeUpdateBatcher`. Inside PostgreSQL, every batched row authoritatively verifies `p.player_state @> r.patch`, `(auth_epoch, catalog_epoch)`, and (when `should_flush`) exact `user_item_data.remembered_{audio,subtitle}_stream_index`, `remembered_media_source_id`, and `remembered_media_stamp` under `FOR UPDATE` on `user_item_data`; any track switch, player-state mutation, or catalog/subtitle change transparently misses its row and falls back to full `ReportPlayback` without data loss.

---

## 12. High-Concurrency `QueryLatest` & `ItemCapabilities` Linearizable Caching (`2026-12-08`)

Back-to-back A/B on `homelab-pve` (`100` concurrent workers × `12 s`, `24` local synthetic `ext4` movies, non-root `10001:10001`, PG17 with `pg_stat_statements`, `0` errors, zero NAS access):

| Workload (`100W × 12s`, `0` errors) | Metric | Baseline (`46b69260`) | Optimized (`perf/query-latest-sql`) | Delta |
| --- | --- | ---: | ---: | ---: |
| **L1: `QueryLatest`** (`/Users/{Id}/Items/Latest?Limit=16&IsPlayed=false&Fields=BasicSyncInfo,CanDelete,...`) | Throughput | `2,606.0 req/s` (`31,333` req) | **`5,762.5 req/s`** (`69,223` req) | **+121.1% (2.21×)** |
| | Latency p50 / p95 / p99 | `38.03` / `50.59` / `57.70 ms` | **`15.00`** / **`35.93`** / **`47.97 ms`** | **-60.6% p50** |
| | SQL calls / req | `7.19 / req` (`225,358` calls) | **`3.72 / req`** (`257,732` calls) | **-48.3%** |
| | **PG time / req** | `1.3972 ms/req` (`43,777.1 ms`) | **`0.0589 ms/req`** (`4,077.3 ms`) | **-95.8% (23.7×)** |
| | `QueryLatest` SQL mean | `0.5922 ms` (+ `0.108 ms` tx/probe/UD) | **`0.0453 ms`** | **-93.5% (15.5×)** |
| | `ItemCapabilitiesFor` SQL mean | `0.6933 ms` | **`0.0067 ms`** | **-99.0% (103.5×)** |
| **L2: Full Home Screen** (`Views` + `Resume` + `NextUp` + `Latest`) | Throughput | `5,586.8 req/s` (`67,112` req) | **`7,133.5 req/s`** (`85,686` req) | **+27.7% (1.28×)** |
| | Latency p50 / p95 / p99 | `14.66` / `42.74` / `59.44 ms` | **`10.88`** / **`34.37`** / **`49.17 ms`** | **-25.8% p50** |
| | SQL calls / req | `3.68 / req` (`246,661` calls) | **`2.69 / req`** (`230,200` calls) | **-26.9%** |
| | **PG time / req** | `0.3005 ms/req` (`20,164.3 ms`) | **`0.0346 ms/req`** (`2,964.4 ms`) | **-88.5% (8.68×)** |

### Key `QueryLatest` & `ItemCapabilities` Optimizations

- **Linearizable `latestShapeCache` for pure-Movie libraries** (`internal/library/latest_fastpath.go`, `internal/library/latest.go`, `internal/library/query_projection.go`): caches the top-64 newest movies per pure-Movie library only when a pre-query `catalog_epoch` watermark matches a clean MVCC snapshot (`pg_snapshot_xmin = pg_snapshot_xmax`), storing per-item `item_metadata_state.revision` values alongside the snapshot. On warm hits, `latestMoviesWarmSQL` verifies live `users` policy, `catalog_epoch`, exact `item_metadata_state.revision` via `unnest`, and aggregates live `user_item_data` in a single `0.045 ms` statement without touching `items` or detoasting `items.media`. Also specializes transactional `QueryLatest` projections to single-type columns when `singleTypeConstraint != ""` and guards `browseItemMediaColumn` with `AND i.media ? 'VideoSeekIndexes'` to avoid rebuilding JSONB when absent.
- **Linearizable `(auth_epoch, catalog_epoch)` `itemCapCache` for `ItemCapabilitiesFor`** (`internal/library/item_capabilities.go`, `internal/library/library.go`, `internal/library/store.go`): caches unrestricted non-delete actor policy snapshots (keyed by `(user_id, session_id, kind)`, verified by `auth_epoch`) and user-independent item download-eligibility facts (verified by `catalog_epoch`) promoted only on clean MVCC snapshots. On warm hits, `itemCapabilitiesWarmSQL` verifies `(auth_epoch, catalog_epoch)`, `clock_timestamp()` (for live session expiration and access-schedule enforcement), and `NOT EXISTS(SELECT 1 FROM media_deletion_operations LIMIT 1)` in `0.0067 ms` (`103.5×` faster), eliminating `items`/`users`/`sessions` scans and `32×` JSONB `items.media` detoasts per 16-item home-screen request.

---

## 13. Pure-TV `QueryLatest`, `Items` Browse/Search & Large-User-Count Playlists/Favorites (`2026-12-08`)

Back-to-back A/B on `homelab-pve` (`100` concurrent workers × `10 s`, non-root `10001:10001`, PG17 with `pg_stat_statements`, `0` errors, zero NAS access) on a large multi-user synthetic catalog: `2,000` users, `1,000` movies (multi-stream + chapters JSONB, `250` Sci-Fi genre links), `80` TV series (`160` seasons, `1,600` episodes), `10,000` playlists (`5`/user + `8` owned + `12` public + `5` shared), and `400,000+` `user_item_data` rows (`ANALYZE` before both runs):

| Workload (`100W × 10s`, `0` errors) | Metric | Baseline (`0a088142`, schema 3) | Optimized (`perf/tv-latest-browse-collections`, schema 4) | Delta |
| --- | --- | ---: | ---: | ---: |
| **T1: Pure TV `QueryLatest`** (`80` Series / `1,600` Episodes, `IsPlayed=false`) | Throughput | `236.7 req/s` (`2,411` req) | **`4,417.1 req/s`** (`44,232` req) | **+1,766.1% (18.66×)** |
| | Latency p50 / p95 / p99 | `389.46` / `608.49` / `664.70 ms` | **`19.33`** / **`46.92`** / **`63.11 ms`** | **-95.0% p50** |
| | SQL calls / req | `9.18 / req` (`22,129` calls) | **`1.90 / req`** (`84,084` calls) | **-79.3%** |
| | **PG time / req** | `61.3496 ms/req` (`147,913.8 ms`) | **`0.9636 ms/req`** (`42,620.7 ms`) | **-98.4% (63.7×)** |
| **T2: `Items` Browse & Search Mix** (Movies `DateCreated DESC` + TV Grid `SortName` + `SearchTerm` + `GenreIds`) | Throughput | `929.7 req/s` (`9,330` req) | **`1,592.0 req/s`** (`15,994` req) | **+71.2% (1.71×)** |
| | Latency p50 / p95 / p99 | `101.80` / `167.47` / `206.96 ms` | **`61.10`** / **`90.34`** / **`102.61 ms`** | **-40.0% p50** |
| | **PG time / req** | `8.0594 ms/req` (`75,194.6 ms`) | **`2.1734 ms/req`** (`34,762.0 ms`) | **-73.0% (3.71×)** |
| **T3: Large-Scale Playlists List** (`10,000` playlists / `2,000` users, non-admin) | Throughput | `452.5 req/s` (`4,591` req) | **`1,127.2 req/s`** (`11,323` req) | **+149.1% (2.49×)** |
| | Latency p50 / p95 / p99 | `217.04` / `269.62` / `294.74 ms` | **`87.40`** / **`106.00`** / **`120.54 ms`** | **-59.7% p50** |
| | **PG time / req** | `23.7904 ms/req` (`109,221.7 ms`) | **`4.4993 ms/req`** (`50,945.1 ms`) | **-81.1% (5.29×)** |
| **T4: Large-Scale Favorites List** (`400,000` `user_item_data` rows, `Filters=IsFavorite`) | Throughput | `2,775.1 req/s` (`27,807` req) | **`3,126.1 req/s`** (`31,332` req) | **+12.6%** |
| | Latency p50 / p95 / p99 | `35.25` / `52.19` / `60.44 ms` | **`31.09`** / **`47.79`** / **`55.67 ms`** | **-11.8% p50** |
| | SQL calls / req | `6.20 / req` | **`5.23 / req`** | **-15.6%** |
| | **PG time / req** | `1.2488 ms/req` (`34,724.5 ms`) | **`0.6792 ms/req`** (`21,279.4 ms`) | **-45.6% (1.84×)** |

### Key Optimizations

- **Pure-TV `latestShapeCache` (`latestTVSnapshot` + `latestTVWarmSQL`)** (`internal/library/latest_fastpath.go`, `internal/library/latest.go`): generalized `latestShapeCache` to cover pure-TV libraries (1-hop `Episode -> Series` and 2-hop `Episode -> Season -> Series`, bounded to 64 Series / 16,384 episodes with exact cutoff boundary verification), eliminating the wasted movies probe, `RepeatableRead` transaction, recursive grouped scan, and second `folderUserDataCountsSQL` traversal. Warm hits execute one single query verifying live `users` policy, `catalog_epoch`, per-Series `(item_metadata_state.revision, series_display_orders.revision)`, live Series `user_item_data`, and played IDs via one contiguous index-only scan on `user_item_data_played_idx` (`61.35 → 0.96 ms/req`, `18.66×` throughput).
- **Schema 4 browse, played, favorites, and collection indexes** (`internal/database/migrations/0004_browse_latest_collections_perf_indexes.sql`, `internal/library/item_sort.go`): added `items_library_type_created_desc_idx`, `items_type_created_desc_idx` (and dropped redundant `NULLS LAST` on `NOT NULL` `created_at`), `items_library_type_sort_idx`, covering partial indexes `user_item_data_{played,favorite,favorite_or_likes,likes}_idx` and `entity_user_data_favorite_idx`, plus `media_collections_{public,owner}_kind_idx`.
- **`Items` browse/search projection, `folderLeafCache` & statement caching** (`internal/server/items.go`, `internal/library/userdata_query.go`, `internal/library/query.go`, `internal/library/images_store.go`): enabled `MediaSummaryOnly` on list requests without stream/container fields; added linearizable `(catalog_epoch, xid8 snapXmin)` `folderLeafCache` eliminating `folderUserDataCountsSQL` (`5.94 ms`) on TV Shows/Seasons grids; preserved prepared-statement caching for entity-filtered queries and non-collection queries when collections exist (`access.withoutCollections()`); cached `series_display_orders` probes; skipped `queryCollectionItems` when `access.noCollections` is true; and extended two-fence `nowPlayingCache` image promotion to fallback TMDB/managed-artwork batches.
- **Large-user-count Playlists, Collections & Favorites** (`internal/library/query.go`, `internal/library/userdata_query.go`, `internal/library/collections_query.go`, `internal/library/collections_userdata.go`, `internal/server/collections.go`): added `visible_collections` indexed `UNION` CTE reducing Playlist/BoxSet listing from O(all users' collections) to O(caller's visible collections) (`19.39 → 1.08 ms`, `18×` faster); switched `IsFavorite`/`IsFavoriteOrLikes`/`Likes` to partial-index semi-joins with single-pass `count(*) OVER ()`; gated unused `media_collection_shares` batch queries behind `QueryProjection.CollectionSharesDisabled`; merged `queryCollectionItems` discovery+authorization into one statement; guarded `attachCatalogSubtitles` in `queryCollectionMembers` and switched `/Playlists/{Id}/Items` to `requestListQueryProjection`; and enabled `txQueryCached` on `deriveCollectionUserData`.

---

## 14. Single-Query Ordinary Browse, Playlist Summary/Image Consolidation & Leaf Write Lock Reduction (`2026-12-08`)

Back-to-back A/B on `homelab-pve` (`100` concurrent workers × `10 s`, non-root `10001:10001`, PG17 with `pg_stat_statements`, `0` errors, zero NAS access) on the same large multi-user synthetic catalog (`2,000` users, `1,000` movies, `80` TV series / `1,600` episodes, `10,000` playlists, `400,000+` `user_item_data` rows, plus `100` distinct authenticated Emby sessions for concurrent leaf writes):

| Workload (`100W × 10s`, `0` errors) | Metric | Baseline (`8c46b1be`) | Optimized (`perf/browse-playlists-write-locks`) | Delta |
| --- | --- | ---: | ---: | ---: |
| **S1: Large-Scale Playlists List** (`10,000` playlists / `2,000` users, non-admin) | Throughput | `1,105.7 req/s` (`11,162` req) | **`1,734.8 req/s`** (`17,418` req) | **+56.9% (1.57×)** |
| | Latency p50 / p95 / p99 | `83.94` / `155.10` / `179.72 ms` | **`57.08`** / **`71.94`** / **`81.02 ms`** | **-32.0% p50 / -53.6% p95** |
| | SQL calls / req | `16.08 / req` (`179,513` calls) | **`7.06 / req`** (`122,938` calls) | **-56.1%** |
| | **PG time / req** | `4.6323 ms/req` (`51,705.4 ms`) | **`2.8499 ms/req`** (`49,639.4 ms`) | **-38.5% (1.63×)** |
| **S2: Ordinary Movies/TV Browse & Search Mix** (Movies `DateCreated DESC` + TV Grid `SortName` + `SearchTerm` + `GenreIds`) | Throughput | `870.6 req/s` (`8,751` req) | **`2,352.5 req/s`** (`23,617` req) | **+170.2% (2.70×)** |
| | Latency p50 / p95 / p99 | `110.30` / `176.84` / `203.48 ms` | **`40.55`** / **`69.19`** / **`83.02 ms`** | **-63.2% p50 / -60.9% p95** |
| | SQL calls / req | `7.68 / req` (`67,220` calls) | **`1.33 / req`** (`31,436` calls) | **-82.7%** |
| | **PG time / req** | `4.5961 ms/req` (`40,220.3 ms`) | **`1.9716 ms/req`** (`46,562.9 ms`) | **-57.1% (2.33×)** |
| **S2a: Movies + TV Grids Only** (Cached-Count Single-Query Path) | Throughput | `1,661.1 req/s` (`16,674` req) | **`2,879.9 req/s`** (`28,862` req) | **+73.4% (1.73×)** |
| | Latency p50 / p95 / p99 | `56.19` / `98.03` / `146.31 ms` | **`32.83`** / **`57.12`** / **`70.25 ms`** | **-41.6% p50 / -41.7% p95** |
| | SQL calls / req | `8.67 / req` (`144,643` calls) | **`1.38 / req`** (`39,698` calls) | **-84.1%** |
| | **PG time / req** | `2.2208 ms/req` (`37,029.6 ms`) | **`1.3923 ms/req`** (`40,185.1 ms`) | **-37.3% (1.59×)** |
| **S3: 100-User Concurrent Leaf Writes** (`SetFavorite` + `SetPlayed` toggle mix) | Throughput | `278.8 req/s` (`2,871` req) | **`1,025.8 req/s`** (`10,385` req) | **+267.9% (3.68×)** |
| | Latency p50 / p95 / p99 | `354.09` / `461.06` / `504.79 ms` | **`94.67`** / **`135.13`** / **`157.67 ms`** | **-73.3% p50 / -70.7% p95** |
| | SQL calls / req | `17.72 / req` (`50,877` calls) | **`11.75 / req`** (`121,981` calls) | **-33.7%** |
| | **PG time / req** | `1.2682 ms/req` (`3,641.0 ms`) | **`0.7779 ms/req`** (`8,078.5 ms`) | **-38.7% (1.63×)** |

### Key Optimizations

- **Single-query linearizable ordinary `QueryItems` path (`tryQueryItemsSingleQuery` + `browseCatalogCache`)** (`internal/library/items_fastpath.go`, `internal/library/query.go`, `internal/library/library.go`, `internal/library/store.go`): collapses `BEGIN`, `beginUserReadSQL`, `readOrdinaryQueryParent`, `SELECT count(*)`, `selected_page`, `attachUserData`, `folderLeafWarmPlayedSQL`, and `COMMIT` into one cached pool statement (`8.67 → 1.38` SQL calls/req on grids, `7.68 → 1.33` on mixed browse/search). Promotes global `noThemes && noExtras` and unfiltered `(parentID, recursive, itemType)` `TotalRecordCount` under pre-query `catalog_epoch` watermark + clean MVCC snapshot (`pg_snapshot_xmin = pg_snapshot_xmax`), derives `Series`/`Season` folder `UserData` from `folderLeafCache` via inline `caller_played` (projected once on row 1 to avoid 50× array duplication), and uses direct-page projection on cached-count paths and `LEFT JOIN LATERAL (... LIMIT 1)` on live-count paths to prevent generic-plan `Hash Right Join` / `Seq Scan` regressions on `items` and `user_item_data`.
- **Combined playlist summary/user-data query & single-query playlist image path** (`internal/library/collections_query.go`, `internal/library/collections_userdata.go`, `internal/library/userdata_query.go`, `internal/library/images_store.go`): merges collection metadata, direct visible `ItemCount`, and derived `UserData` into one cached statement (`attachCollectionInfoAndUserData`) with a `has_subfolders` flat-collection short-circuit and per-distinct-item `LEFT JOIN user_item_data` (avoiding full per-user played scans), and removes `m.library_id = collectionLibraryID` from `fallback_needed` in `imagesForItemsSingleQuerySQL` (while preserving `EXISTS(artwork_state)` fallback and excluding collection items from `img_rows` / `nowPlayingCache`), cutting playlist listing from `16.08` to `7.06` SQL calls/req (`+56.9%` rps, `-38.5%` PG ms/req).
- **Leaf write lock-hold & scan-contention reduction** (`internal/library/userdata_authorization.go`, `internal/library/userdata.go`, `internal/library/userdata_update.go`, `internal/library/collections_userdata.go`): guards `deriveUserDataFolders` with `if item.isFolder` (eliminating two wasted `WITH RECURSIVE` scans on every leaf `SetFavoriteFor`/`SetPlayedFor`/`UpdateUserDataFor`), skips `items.media` JSONB detoasting when `!playable && !needMedia`, collapses leaf `SetFavoriteFor`/`SetPlayedFor` into single atomic `INSERT ... ON CONFLICT DO UPDATE ... RETURNING` UPSERTs, pipelines self-user `checkSelfSubjectStateWrite(..., lock=true)` into one 4-statement `pgx.Batch` preserving `users FOR SHARE` → `sessions FOR SHARE` lock ordering and fresh statement snapshots, collapses `lock=false` pre-commit rechecks into one cached `users LEFT JOIN sessions` query, and caches `beginPlayedStateWrite` probes (`3.68×` concurrent leaf write throughput, `-73.3%` p50).

---

## 15. Native In-Memory Multi-Audio Remux, Signed Media Tickets, `QueryUsers(IsHidden)` SQL Pushdown & Pipeline Microbenchmarks (`2026-12-09`)

Measured on `test-env` (`12` x86\_64 CPU cores, Linux `6.12.0`, Go `1.27.4`, local ephemeral PostgreSQL `17`, local synthetic fixtures, zero NAS access) against `main` (`69ca5691` / `2bdd396f`).

### 15A. 100-Concurrency Zero-FFmpeg Native Multi-Audio CMAF HLS + `?goby_ticket` Auth

Executed through the full `Server.Handler()` HTTP mux with HMAC-SHA256 `?goby_ticket=...` authentication, `manager == nil` (zero FFmpeg subprocesses, zero disk segment writes), and `100` distinct user sessions sharing `20` synthetic multi-audio H.264 + dual-AAC MP4 movies:

| Workload (`100` concurrent users, `0` errors) | Throughput / Success | Wall Time | Process CPU | Latency (p50 / p95 / max or p99) | Cache & FD Accounting |
| --- | --- | ---: | ---: | --- | --- |
| **100 Simultaneous Cold Starts** (`master.m3u8` → `video/main.m3u8` → `video/init.mp4` → `video/seg0.m4s` → `audio-1/seg0.m4s`) | **`100 / 100`** (`0` err) | **`13.87 ms`** | **`0.0872 s`** | p50 **`8.50 ms`** / p95 **`12.54 ms`** / max **`13.63 ms`** | `60` FD opens total (`20` cold index misses + `25` coalesced; `40` cold seg misses + `3` coalesced) |
| **100-Concurrency Warm Random Segment Jump + Multi-Audio Switch** (`3 s`, 6 demuxed video/audio segments) | **`68,442.9 req/s`** (`205,424` req, `0` err) | `3.00 s` | `17.67 s` (**`0.0860 ms/op`**) | p50 **`1.25 ms`** / p95 **`4.24 ms`** / p99 **`6.62 ms`** | `205,493` `NativeSegmentRing` hits (`0` steady-state FD opens after fill) |
| **Pure Cold `fmp4` Multi-Audio Index + `init.mp4` + `seg0.m4s`** (`200` uncached iterations) | — | — | — | **`6.15 µs` mean** | Pure Go `io.ReaderAt`, zero subprocesses |

### 15B. 2,000-User `QueryUsers(IsHidden=...)` SQL JSONB Pushdown (Real PostgreSQL 17)

Measured on `2,000` seeded users (`{}` / `{"IsHidden":false}` / `{"IsHidden":true}`) under `50` concurrent workers × `5 s` alternating `IsHidden=false` and `IsHidden=true` (`Limit=24`):

| Implementation | Go App CPU / Request | 5 s Cumulative Go CPU | Latency (p50 / p95) | Notes |
| --- | ---: | ---: | ---: | --- |
| **SQL JSONB Pushdown** (`Store.QueryUsers`, full `BEGIN` + admin check + `COMMIT`) | **`0.570 ms/req`** | **`2.89 s`** | `52.8 ms` / `74.0 ms` | Transfers only `24` rows (`O(Limit)` Go CPU/RAM), **`-79.0%` Go CPU/req (`4.76×`)** |
| **Old Go Full-Table Scan Baseline** (reads all `2,000` rows + `ProjectManagedPolicy` in Go, without admin tx) | `2.715 ms/req` | `30.87 s` | `21.8 ms` / `26.7 ms` | Scales linearly `O(N_users)` in Go CPU and allocations |

### 15C. Pipeline, Concurrency & Cache-Bus Microbenchmarks

| Subsystem | Measured Result | Previous Baseline |
| --- | --- | --- |
| **FFmpeg `inotify` segment publisher wakeup** (`internal/transcode/watch_linux.go`, `50` atomic renames) | p50 **`28.3 µs`** / p95 **`67.9 µs`** / max **`98.9 µs`** | Fixed `25 ms` ticker (`12.5 ms` expected p50, `25 ms` max; idle wakeups `40/s → 4/s`, **`-90%`**) |
| **Subtitle extraction 4-worker pool** (`internal/subtitlecache/extraction_cache.go`) | **`7.32 µs`** fast-user completion while slow source is blocked | Single worker head-of-line blocked up to `500 ms` `ErrPreparing` / `3 min` |
| **`cachebus.VersionBus` hot read** (`internal/cachebus/version_bus.go`, `5M` ops) | **`4.67 ns/op`** (**`214.2M ops/s`**) | Lock-free, zero-allocation striped atomic read |
| **`timeshift` zero-copy publish** (`internal/timeshift/storage_linux.go`, `2bdd396f`) | Per-root `cloneUnsupported` memoization + `32 MiB` `copy_file_range` chunks | Eliminates repeated `EOPNOTSUPP` `FICLONE` ioctls on `ext4`/`tmpfs` while preserving O(1) CoW reflink on `XFS`/`Btrfs` |
| **OpenMetrics scrape render** (`/admin/v1/observability/metrics`) | **`12.4 KiB`** text payload | Zero external telemetry dependencies |

### 15D. Real AMD Radeon `gfx1150` VA-API Zero-Copy (`scale_vaapi`) vs CPU Round-Trip (`homelab-pve`)

Measured on `homelab-pve` (`10` CPU cores, Linux `7.0.2-6-pve`, AMD Radeon Graphics `radeonsi`/`gfx1150`, Mesa `25.0.7`, VA-API `1.22`, FFmpeg `7.1.5` inside hardened non-root `goby/backend:latest` with `deploy/oci/seccomp.amd.json` — zero `kcmp` warnings, local synthetic fixtures only, zero NAS access). Every output verified with `ffprobe` for codec/profile/dimensions/pixel format/packet count and `SSIM`/`PSNR` against CPU `swscale`:

| Workload (Synthetic Local Media, VA-API HW Decode + Encode) | Path | Wall Time | Throughput (FPS) | Total CPU (`user+sys`) | CPU Reduction | Visual Parity (`OLD` vs `NEW`) |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| **1080p H.264 → 720p H.264** (`450` frames, 1 stream) | Old (`hwdownload+scale+hwupload`) | `0.962 s` | `467.8 fps` | `1.260 s` (`131.0%`) | — | — |
| | **New (`scale_vaapi=1280:720:nv12`)** | `1.034 s` | `435.2 fps` | **`0.290 s`** (`28.0%`) | **`-77.0%` (`4.3×` less CPU)** | `SSIM 0.9966` / `PSNR 45.16 dB` |
| **4K HEVC 10-bit → 1080p H.264 8-bit** (`300` frames, 1 stream) | Old (`hwdownload+scale+hwupload`) | `2.382 s` | `125.9 fps` | `4.520 s` (`189.8%`) | — | — |
| | **New (`scale_vaapi=1920:1080:nv12`)** | **`1.744 s`** | **`172.0 fps`** (`1.37×`) | **`0.350 s`** (`20.1%`) | **`-92.3%` (`12.9×` less CPU)** | `SSIM 0.9954` / `PSNR 45.13 dB` |
| **4K HEVC 10-bit → 1080p HEVC 10-bit** (`300` frames, 1 stream) | Old (`hwdownload+scale+hwupload`) | `2.850 s` | `105.3 fps` | `7.390 s` (`259.3%`) | — | — |
| | **New (`scale_vaapi=1920:1080:p010le`)** | **`1.478 s`** | **`203.0 fps`** (`1.93×`) | **`0.350 s`** (`23.7%`) | **`-95.3%` (`21.1×` less CPU)** | `SSIM 0.9954` / `PSNR 46.23 dB` |
| **4K HEVC 10-bit → 1080p AV1 8-bit** (`300` frames, 1 stream) | Old (`hwdownload+scale+hwupload`) | `2.453 s` | `122.3 fps` | `4.550 s` (`185.5%`) | — | — |
| | **New (`scale_vaapi=1920:1080:nv12`, `av1_vaapi`)** | **`1.451 s`** | **`206.8 fps`** (`1.69×`) | **`0.480 s`** (`33.1%`) | **`-89.5%` (`9.5×` less CPU)** | Valid `av1 Main 1920x1080 yuv420p 300f` |
| **4 Concurrent 1080p → 720p H.264** (`1,800` frames) | Old (`4×` CPU round-trip) | `3.866 s` | `465.6 fps` (`116.4/stream`) | `14.690 s` (`380.0%`) | — | — |
| | **New (`4×` zero-copy `scale_vaapi`)** | **`3.720 s`** | **`483.9 fps`** (`121.0/stream`) | **`2.900 s`** (`78.0%`) | **`-80.3%` (`5.1×` less CPU)** | — |
| **4 Concurrent 4K HEVC 10-bit → 1080p H.264** (`1,200` frames) | Old (`4×` CPU round-trip) | `8.924 s` | `134.5 fps` (`33.6/stream`) | `45.780 s` (`513.0%`) | — | — |
| | **New (`4×` zero-copy `scale_vaapi`)** | **`7.775 s`** | **`154.3 fps`** (`38.6/stream`) | **`1.920 s`** (`24.7%`) | **`-95.8%` (`23.8×` less CPU)** | — |
| **8 Concurrent 1080p → 720p H.264** (`3,600` frames) | Old (`8×` CPU round-trip) | `7.931 s` | `453.9 fps` (`56.7/stream`) | `19.350 s` (`244.0%`) | — | — |
| | **New (`8×` zero-copy `scale_vaapi`)** | **`7.792 s`** | **`462.0 fps`** (`57.8/stream`) | **`3.110 s`** (`39.9%`) | **`-83.9%` (`6.2×` less CPU)** | — |

Real hardware findings validated and incorporated from this run:

- **10-bit progressive SDR zero-copy unlock** (`internal/playback/progressive_video_filters.go`, `internal/transcode/video_filters.go`): `selectVideoProcessingHardware` previously routed 10-bit SDR (`SourceBitDepth == 10`) to `Backend: "vulkan"`, bypassing `scale_vaapi` zero-copy even without HDR tone mapping, deinterlacing, or subtitle burn-in. Routing full VA-API (`decode == "vaapi" && encode == "vaapi"`) progressive 10-bit SDR to `Backend: "vaapi"` unlocks the measured `-92.3%` to `-95.8%` CPU savings above while preserving Vulkan for HDR tone mapping, Dolby Vision, AMD deinterlacing, subtitle burn-in, and software+device paths.
- **AMD `deinterlace_vaapi` hardware confirmation**: Mesa `radeonsi` on `gfx1150` fails picture submission on `deinterlace_vaapi` (`Failed to start picture processing: 1`), confirming Goby's existing Vulkan YADIF routing for interlaced AMD sources (`progressive_video_filters.go:112`).
- **`seccomp.amd.json` validation**: Zero `os_same_file_description` `kcmp` warnings across all single-stream and concurrent runs under non-root `uid=10001`.

### 15E. Hardened OCI Closed-Loop Verification (`homelab-pve`) & `pprof` CPU Profiling (`test-env`)

#### Hardened OCI + Real AMD Radeon `gfx1150` Closed-Loop Stack (`homelab-pve`)

Verified with freshly built `goby/backend` (`-tags goby_embed_admin`, non-root `uid=10001`, `--read-only`, `--cap-drop ALL`, `deploy/oci/seccomp.amd.json`, `/dev/dri/renderD128`) + `goby/player` (non-root `uid=101`, `--read-only`, nginx reverse proxy) + PostgreSQL `17` least-privilege `NOSUPERUSER NOCREATEDB NOCREATEROLE` role against local synthetic fixtures (zero NAS access):

| Verification Step | Measured Result |
| --- | --- |
| **1. Player SPA + Embedded Admin SPA + Bundled JASSUB WASM** | `200 OK` on `/`, `/admin/`, and `/assets/jassub-worker-modern-*.wasm` (`2,198,354 B`, `application/wasm`, `public, max-age=31536000, immutable`) |
| **2. Real Library Scan** | `3 / 3` synthetic fixtures indexed (`MultiAudioDemo`, `AnimeASSDemo`, `Hevc10Bit4K`) |
| **3. `/api/v1/playback/capabilities` via Player Nginx** | `6 / 6` capabilities `true` (`NativePlaybackV1`, `DemuxedMultiAudioHLS`, `NativeFMP4Remux`, `SignedMediaTickets`, `ClientPGSExternal`, `ClientASSExternal`); caught and fixed missing `api/v1(?:/|$)` proxy route in `web/player/nginx.conf` and `web/player/vite.config.ts` |
| **4. Zero-FFmpeg Native Multi-Audio CMAF HLS + `?goby_ticket`** | `2` demuxed audio tracks, `init.mp4` (`733 B`), `seg0.m4s` (`2,115,384 B`) served with zero FFmpeg subprocesses |
| **5. `GobyClientASSV1` External `Stream.ass` + `?goby_ticket`** | Negotiated `DeliveryMethod=External` (`Stream.ass`, `621 B`, extracted in `23 ms`, video copy preserved) |
| **6a. Real AMD `gfx1150` 4K HEVC 10-bit SDR → 720p H.264 VA-API Zero-Copy** | First TS segment (`898,076 B`) delivered in **`569 ms`** (cold hardware probe + first segment) |
| **6b. 4-Concurrency 4K→720p Continuous Seek + Cancel Churn (`12` cycles)** | **`p50 = 486 ms`** / **`p95 = 491 ms`** / **`max = 493 ms`**, **`0`** software fallbacks |
| **7. Live Observability Endpoints** | OpenMetrics (`19,424 B`), `pprof/heap` (`26,829 B`), `pprof/goroutine` (`18,285 B`), `pprof/cpu?seconds=1` (`251 B`) |
| **8. Post-Storm Process & Seccomp Hygiene** | **`0`** lingering `ffmpeg` processes, **`0`** AMD `kcmp` warnings, **`0`** hardware fallbacks |

#### `pprof` CPU Profiling: Large-Library Scan & High-Concurrency Continuous Seek (`test-env`, PostgreSQL `17`)

| Workload (Local Synthetic Fixtures, Ephemeral PG 17, Zero NAS Access) | Throughput / Wall | Go Process CPU | Latency / Accounting | Top `pprof` CPU Cumulative Hotspots & SQL Findings |
| --- | --- | --- | --- | --- |
| **Large-Library Cold Scan** (`2,000` files: `1,000` movies + `1,000` episodes, in-memory `Prober`) | **`1,554.3 files/s`** (`1.287 s`, `2,000` probes) | `1.063 s` (`82.6%`) | `64`-item publish batches | `walkWithParent` (`55.88%`), `scanProbeWindow.submit` (`36.27%`), `PrimaryRootIO.run` (`31.37%`), `Syscall6` (`29.41%`), `acceptWorkBatch/flushReady` (`24.51%`) |
| **Large-Library Incremental No-Change Rescan** (same `2,000` unchanged files, `0` probes) | **`1,159.6 files/s`** (`1.725 s`, `0` probes) | `1.216 s` (`70.5%`) | **Slower than cold scan despite `0` probes** | `publishScannedMediaAttempt` (`45.28%`), `PrimaryRootIO.run` (`40.57%`), `Syscall6` (`34.91%`). `pg_stat_user_tables` shows per-item index scans even on unchanged files: `item_extra_resources` (`13,684`), `theme_reserved_paths` (`8,950`), `item_theme_resources` (`7,546`), `extra_reserved_paths` (`2,800`), `item_subtitles` (`1,643`), `item_bitmap_subtitles` (`1,643`), `managed_settings` (`1,423`) |
| **64-Concurrency Native fMP4 Continuous Random Seek + Multi-Audio Switch** (`5 s`, `64` distinct client IPs, `?goby_ticket`) | **`64,880.1 req/s`** (`324,482` total reqs; per-IP rate limiter active at ~`1,000 req/s/IP`) | `24.723 s` (**`0.0762 ms/req`**) | p50 **`0.19 ms`** / p95 **`3.27 ms`** / p99 **`4.45 ms`**; **`0`** steady-state FD opens | `serveNativeMultiAudioRequest` (`37.19%`), `requireEmbyOrMediaTicket` (`17.5%` delta; `authenticateMediaTicketRequest` `13.06%`), HTTP `middleware` (`15.65%` delta), `mallocgc` (`14.5%`) |

Key profiling takeaway: **Incremental no-change library rescans** are currently slower than cold scans (`1.725 s` vs `1.287 s` for `2,000` files) when bypassing the versioned warm-prefetch fast path (for example `ForceProbe=true`, non-versioned probers, or fallback updates), because existing items did not batch and executed redundant root-topology revalidations and per-item folder/metadata writes.

### 15F. Existing-Item Scan Batching, Folder Fast-Path on `ForceProbe`, and Zero-Allocation `?goby_ticket` + Native fMP4 Hot Path (`2026-12-09`)

Measured on `test-env` (`12` x86\_64 CPU cores, Linux `6.12.0`, Go `1.27.4`, local ephemeral PostgreSQL `17`, local synthetic fixtures, zero NAS access) against the exact same workloads before and after optimization:

| Workload (`test-env`, local synthetic fixtures, zero NAS access) | Metric | Before | After | Delta |
| --- | --- | ---: | ---: | ---: |
| **2,000-File `ForceProbe=true` Rescan** (`1,000` movies in folders + `1,000` episodes, versioned prober) | Throughput / Wall | `96.5 files/s` (`20.724 s`) | **`713.3 files/s` (`2.804 s`)** | **`7.39×` faster (`-86.5%` wall)** |
| | Go Process CPU | `9.976 s` | **`1.852 s`** | **`-81.4%` CPU (`5.39×` less)** |
| | `scan_jobs` updates / `items` idx scans | `2,010` upd / `24,445` idx | **`347` upd / `8,158` idx** | **`-82.7%` upd / `-66.6%` idx** |
| **2,000-File Versioned Warm No-Change Rescan** (`0` probes) | Throughput / Wall | `2,535.9 files/s` (`0.789 s`) | **`2,602.3 files/s` (`0.769 s`)** | **`+2.6%` (`go_cpu 0.571 s`)** |
| **64-Concurrency Native fMP4 Continuous Random Seek + Multi-Audio Switch** (`5 s`, `64` client IPs, `?goby_ticket`) | Throughput | `64,880.1 req/s` (`324,482` reqs) | **`96,328.4 req/s` (`481,695` reqs)** | **`+48.5%` (`1.48×`)** |
| | Go CPU / Request | `0.0762 ms/req` (`24.723 s`) | **`0.0417 ms/req` (`20.080 s`)** | **`-45.3%` CPU/req (`1.83×`)** |
| | Latency p50 / p95 / p99 | `0.19` / `3.27` / `4.45 ms` | **`0.06`** / **`2.42`** / **`3.34 ms`** | **`-68.4%` p50 / `-26.0%` p95** |
| **Hot `?goby_ticket` Query Extraction + `VerifyPath` Microbenchmark** (`BenchmarkMediaTicketVerifyHot`) | Latency / Allocations | HMAC-SHA256 + 2× Base64 + JSON decode + `url.ParseQuery` | **`301.7 ns/op` (`0 B/op`, `0 allocs/op`)** | **Zero heap allocations** |

Key optimizations landed:

- **Existing-item batched publication & duplicate topology revalidation removal** (`internal/library/scan_publish_existing_batch.go`, `internal/library/scan_publish_batch.go`, `internal/library/scan.go`): batched simultaneously ready existing ordinary video items (`stored.id != ""`, `!unchanged`, plain automatic metadata) into a single owned PostgreSQL transaction with batched `items` locking, batched `theme_reserved_paths`/`extra_reserved_paths` and metadata-state/auxiliary guards, bulk `unnest` `UPDATE items` + `syncExistingBulkMetadataSQL`, one shared `RootTopologyCapture.Revalidate`, and one `scan_jobs` progress write (with clean rollback fallback to single-item publication on any conflict/override/auxiliary item). Also removed the duplicate early `RootTopologyCapture.Revalidate` in `commitScannedMediaPrimaryTx` since `revalidateScannedMediaBeforeCommit` always runs before commit.
- **Unchanged non-`MusicAlbum` folder fast path during `ForceProbe=true`** (`internal/library/scan.go`, `internal/library/scan_warm_prefetch.go`): prefetches directory fingerprints and reuses `tryUnchangedFolderFastPath` for plain unchanged directories without local NFO or images during `ForceProbe=true`, while keeping file re-probing and `MusicAlbum` refresh behavior intact.
- **Task-owned scan cancellation fix** (`internal/library/task_scans.go`): included `j.cancel_requested` in `lockTaskScanRelationSingleQuerySQL` so durable cancellation flags on `scan_jobs` are always observed at progress checkpoints.
- **Zero-allocation `?goby_ticket` verification & native fMP4 hot path** (`internal/server/media_ticket.go`, `internal/server/hls_http.go`, `internal/server/hls_native_multiaudio_http.go`, `internal/hlsruntime/native_segment_ring.go`): added a bounded 16-shard × 64-entry verified-ticket cache inside `mediaTicketSigner` (enforcing live expiry & path-prefix checks on every hit), eliminated double query parsing in `requireEmbyOrMediaTicket`, replaced `url.ParseQuery`/`strings.ToLower`/`strings.Split` on the unescaped fast path with zero-allocation byte scanners, precomputed audio `segTrackMode`, added `NativeSegmentRing.Peek` to skip `openSource` and `context.AfterFunc` allocations on warm segment hits, and avoided redundant LRU pointer relinking when already MRU.

### 15G. Middleware / `beginHLS` Fast Path (>100k RPS) & 10,000-File Scale Benchmarks (`2026-12-09`)

Measured on `test-env` (`12` x86\_64 CPU cores, Linux `6.12.0`, Go `1.27.4`, local ephemeral PostgreSQL `17`, local synthetic fixtures, zero NAS access):

| Workload (`test-env`, local synthetic fixtures, zero NAS access) | Metric | Previous | After | Delta |
| --- | --- | ---: | ---: | ---: |
| **64-Concurrency Native fMP4 Continuous Random Seek** (`5 s`, `64` client IPs, `?goby_ticket`) | Throughput | `96,328.4 req/s` (`64,880.1` orig) | **`101,175.5 req/s`** (`505,944` reqs) | **`+5.0%` (`+55.9%` vs orig)** |
| | Go CPU / Request | `0.0417 ms/req` (`0.0762` orig) | **`0.0371 ms/req`** (`18.795 s`) | **`-11.0%` (`-51.3%` / `2.05×` vs orig)** |
| | Latency p50 / p95 / p99 | `0.06` / `2.42` / `3.34 ms` | **`0.04`** / **`2.33`** / **`3.37 ms`** | **`-33.3%` p50 (`-78.9%` vs orig)** |
| **10,000-File Cold Scan** (`5,000` movies in dirs + `5,000` TV episodes, `10,000` probes) | Throughput / Wall / Heap | — | **`1,771.1 files/s`** (`5.646 s`, `8.1 MiB` heap) | Linear scaling from 2k → 10k |
| **10,000-File Warm No-Change Rescan** (`0` probes) | Throughput / Wall / Heap | — | **`3,186.8 files/s`** (`3.138 s`, `26.2 MiB` heap) | `items idx=10`, `managed_settings idx=8` |
| **10,000-File 1% Incremental Delta Rescan** (`+50` new, `50` modified, `100` probes) | Throughput / Wall / Heap | — | **`2,803.2 files/s`** (`3.585 s`, `9.1 MiB` heap) | Exact `100` probes (`0` wasted on 9,950 unchanged) |
| **10,000-File `ForceProbe=true` Rescan** (`10,050` probes) | Throughput / Wall | `701.1 files/s` (`14.334 s`) | **`1,910.8 files/s` (`5.260 s`)** | **`2.73×` faster (`-63.3%` wall; `19.8×` vs `96.5` orig)** |
| | Go Process CPU / Heap | `9.143 s` / `9.5 MiB` | **`5.095 s` / `19.6 MiB`** | **`-44.3%` CPU**, **`-97.7%` `managed_settings` idx (`20,994 → 484`)** |

Key optimizations & scale observations:

- **Middleware & `beginHLS` hot-path allocation reduction** (`internal/server/server.go`, `internal/server/settings_context.go`, `internal/server/request_logging.go`, `internal/server/admin_server_policy.go`, `internal/server/hls_native_multiaudio_http.go`): cached immutable `*requestSettingsSnapshot` pointers by revision in `atomic.Pointer` (removing per-request ~500 B struct boxing), pooled `requestLogWriter` via `sync.Pool` and skipped `slog.Attr` slice construction when info logging is disabled (stack-backing `[8]slog.Attr` when enabled), pre-canonicalized static security headers, reused a package-level no-op policy releaser, and added `tryServeNativeMultiAudioArtifactFast` to serve authorized RAM-cached `init.mp4` and `NativeSegmentRing.Peek` segments without creating 2-minute runtime timers, `context.AfterFunc` watchers, or `ResponseController` deadline calls (while keeping `s.hls.enter()`, `s.hls.slots`, and authorization identical).
- **10K `ForceProbe=true` root prefetch & 64-item batching** (`internal/library/scan_warm_prefetch.go`, `internal/library/scan_state.go`, `internal/library/scan.go`, `internal/library/scan_probe_pipeline.go`, `internal/library/scan_publish_existing_batch.go`): added bounded `forceProbePrefetchRootFilesSQL` (up to `16,384` files/root with materialized flags CTE, consuming entries as scanned to bound heap), materialized flags inside `validateExistingBatchAuthorityAndState`, and enabled `scanPublishBatchLimit` (`64`) for `ForceProbe=true` scans (raising 10K `ForceProbe` from `701` to `1,911 files/s`).
- **10K reconciliation scale observation**: a single movies root with `5,000` subdirectories hits the reconciliation directory observation budget (`error_class=evidence_budget`) and conservatively retains missing catalog records rather than deleting unverified paths. Raising or streaming reconciliation evidence across >4,096 subdirectories is a clear future target for multi-ten-thousand-folder flat roots.

### 15H. >5,000-Directory Identity-Backed Reconciliation & 2,000-User Comprehensive Playback Mix (`2026-12-09`)

Measured on `test-env` (`12` x86\_64 CPU cores, Linux `6.12.0`, Go `1.27.4`, local ephemeral PostgreSQL `17`, `MaxConns=32`, local synthetic fixtures, zero NAS access):

#### Track A: >5,000-Subdirectory Reconciliation `evidence_budget` Breakthrough

| Workload (`test-env`, local ext4/tmpfs synthetic fixtures, PG 17) | Before (`directories=4096` held `*os.Root` FDs) | After (`directories=32768`, identity-backed child release, `fallbackHandles=4096`) |
| --- | --- | --- |
| **5,200-Subdirectory Flat Movie Root — Cold Scan** | `5,200` movies indexed | **`4.957 s`** (`1,049.1 files/s`, `movies=5,200`, `folders=5,200`) |
| **Delete 100 Movie Directories → Reconcile Scan** | Hit `error_class=evidence_budget` at `4,096` dirs; retained all `100` deleted movies | **`2.817 s`** (`1,810.7 files/s`), cleanly pruned all `100` movies & `100` folders (`movies=5,100`, `folders=5,100`), **`0`** `evidence_budget` warnings, O(1) held child FDs |

- **Identity-backed directory witness release** (`internal/library/scan_reconciliation_evidence.go`, `internal/library/scan_reconciliation_evidence_linux_test.go`): raised the default reconciliation directory budget from `4,096` to `32,768` while keeping held directory descriptors bounded. On filesystems supporting unprivileged `spool.DirectoryIdentity` (`name_to_handle_at` / `AT_EMPTY_PATH` on Linux `ext4`/`xfs`/`btrfs`/`tmpfs`), child directory witnesses record their kernel handle `(MountID, HandleType, HandleBytes)` including inode generation and immediately close their `*os.Root` FD; `verifyDirectory` and `PathAbsent` safely re-open and re-verify the exact kernel identity before and after absence proofs. Filesystems without handle support retain held `*os.Root` handles up to `fallbackHandles=4096` (`EMFILE`-safe).

#### Track B: 2,000-User + 100-Concurrent-Active-User Comprehensive Playback Mix

Workload: `2,000` seeded users (`400` hidden / `1,600` visible) + `20,000` `user_item_data` rows + `1,000` movies (`50` playable multi-audio MP4s) + `100` concurrent active playback users continuously executing `Browse (50/pg)` → `Resume (20k uid)` → `PlaybackInfo + Ticket` → `Native fMP4 Multi-Audio HLS (master + video playlist + init.mp4 + seg0.m4s)` → `Playing / Progress / Stopped` → `SetFavorite (25%)`, plus `4` concurrent admin workers polling `/emby/Users/Query?IsHidden=...` over `2,000` users for `10 s` (`0` errors across all runs, `/usr/bin/true` as FFmpeg proving zero FFmpeg execution):

| Metric (`10 s` sustained mix, `100` active users + `4` admin workers, `0` errors) | Baseline | After `cat_flags` MVCC Pruning | Delta |
| --- | ---: | ---: | ---: |
| **Total Throughput** | `868.9 ops/s` (`9,006` ops) | **`999.5 ops/s`** (`10,280` ops) | **`+15.0%`** |
| **Go Process CPU / Op** | `2.374 ms/op` (`21.382 s`) | **`2.276 ms/op`** (`23.397 s`) | **`-4.1%` CPU/op** |
| **Browse Items (`50/pg`)** (`rps` / `p50` / `p95` / `p99`) | `149.4` / `27.96` / `94.33` / `114.12 ms` | **`172.3`** / **`23.45`** / **`69.44`** / **`77.61 ms`** | **`+15.3%` rps, `-26.4%` p95** |
| **Resume Row (`20k uid`)** (`rps` / `p50` / `p95` / `p99`) | `149.4` / `25.46` / `66.64` / `83.91 ms` | **`172.3`** / **`22.06`** / **`51.44`** / **`69.80 ms`** | **`+15.3%` rps, `-22.8%` p95** |
| **PlaybackInfo + Ticket** (`rps` / `p50` / `p95`) | `149.4` / `228.59` / `488.32 ms` | **`172.3`** / **`201.61`** / **`401.24 ms`** | **`+15.3%` rps, `-17.8%` p95** |
| **Native fMP4 HLS Fetch (4 reqs)** (`rps` / `p50` / `p95`) | `149.4` / `216.98` / `321.94 ms` | **`172.3`** / **`192.03`** / **`288.61 ms`** | **`+15.3%` rps, `-10.4%` p95** |
| **Playing / Progress / Stop (3 reqs)** (`rps` / `p50` / `p95`) | `149.4` / `104.24` / `167.11 ms` | **`172.3`** / **`92.04`** / **`139.77 ms`** | **`+15.3%` rps, `-16.4%` p95** |
| **SetFavorite Toggle** (`rps` / `p50` / `p95`) | `38.1` / `32.87` / `59.92 ms` | **`43.3`** / **`30.73`** / **`50.74 ms`** | **`+13.6%` rps, `-15.3%` p95** |
| **Admin `QueryUsers` (`2,000` users)** (`rps` / `p50` / `p95`) | `84.0` / `43.94` / `70.25 ms` | **`94.8`** / **`39.53`** / **`63.00 ms`** | **`+12.9%` rps, `-10.3%` p95** |
| **PG `extra_reserved_paths` / `theme_reserved_paths` `idx_scan`** | `191,910` / `191,910` | **`20,848`** / **`20,848`** | **`-89.1%`** |
| **PG `item_extra_resources` `idx_scan`** | `114,662` | **`15,636`** | **`-86.4%`** |
| **PG `library_roots` `idx_scan`** | `108,046` | **`51,085`** | **`-52.7%`** |
| **PG `item_images` / `artwork_state` / `item_provider_images` `idx_scan`** | `72,750` / `65,817` / `65,000` | **Dropped below top 12 (`<24k`)** | **Short-circuited when empty** |

- **Single-statement MVCC `cat_flags AS MATERIALIZED` pruning** (`internal/library/theme_visibility.go`, `internal/library/images_store.go`, `internal/library/media_source_playback.go`, `internal/library/media_source_revalidation.go`, `internal/library/playback_media_authorization.go`, `internal/library/policy_access.go`, `internal/library/play_sessions_fastpath.go`): evaluated `EXISTS(SELECT 1 FROM ... LIMIT 1)` once per statement snapshot in a `MATERIALIZED` CTE across batch image resolution (`imagesForItemsSingleQuerySQL`), playback negotiation (`readPlaybackMediaSourceSingleQuerySQL`), media source revalidation (`readMediaRevalidationSingleQuerySQL`), playback media authorization (`indexedPlaybackMediaSQLWithPolicy` / `directSQLWithFlagsAndParameters`), and all 8 playback session fast-path SQL statements (`play_sessions_fastpath.go`). Because `cat_flags` shares the exact MVCC snapshot of the enclosing query, linearizability is strictly preserved while eliminating hundreds of thousands of redundant per-item and per-session auxiliary index probes under concurrent multi-user load.

### 15I. 50,000-Item × 2,000-User CQRS In-Memory Read Model A/B Benchmark (`2026-12-09`)

Measured back-to-back on `test-env` (`12` x86\_64 cores, Linux `6.12.0`, Go `1.27.4`, ephemeral local PostgreSQL `17.12`, `pool_max_conns=32`, local synthetic fixtures, zero NAS access) against the exact same seeded database (`50,002` items: `10,000` Movies in `10,000` Folders + `250` Series + `750` Seasons + `29,000` Episodes + `2` CollectionFolders; `10,250` `item_images`; `2,001` users with `200` active Emby sessions; `200,000` `user_item_data` rows; `VACUUM ANALYZE`) toggling `GOBY_CQRS_INDEX=false` vs `GOBY_CQRS_INDEX=true` at `100` concurrent HTTP workers × `10 s` per workload (`0` errors across every run):

- **Cold catalog warm-up (`50,000` docs, `1,992` English+CJK trigrams)**: **`336 ms`** (`VmRSS` `+71 MiB`).
- **Lazy singleflight user seeding (`200` active users from `200,000` `user_item_data` rows)**: **`47 ms`** (`200` seeds, `VmRSS` `+16 MiB`).

| Workload (`100` workers × `10 s`, `0` errors) | Metric | Baseline PG-Direct (`CQRS=off`) | CQRS In-Memory (`CQRS=on`) | Delta |
| --- | --- | ---: | ---: | ---: |
| **Emby Home Screen** (`Views`, `Resume`, `NextUp`, `Latest`) | **Throughput** | `1,513.6 rps` (`15,224` req) | **`21,204.7 rps`** (`212,114` req) | **`14.01×` (`+1,300.9%`)** |
| | **PG CPU / req** (`PG cores`) | `5.307 ms/req` (`8.032 cores`) | **`0.131 ms/req`** (`2.775 cores`) | **`-97.5%` (`40.5×` less PG CPU)** |
| | **Total CPU / req** (`Go + PG`) | `6.489 ms/req` (`9.822 cores`) | **`0.482 ms/req`** (`10.218 cores`) | **`-92.6%` (`13.5×` less total CPU)** |
| | `Latest` p50 / p95 / p99 | `63.05 / 102.82 / 155.90 ms` | **`4.37 / 8.47 / 11.93 ms`** | **`-93.1%` p50 (`14.4×`)** |
| | `NextUp` p50 / p95 / p99 | `80.33 / 122.45 / 178.47 ms` | **`4.41 / 8.51 / 12.13 ms`** | **`-94.5%` p50 (`18.2×`)** |
| | `Resume` p50 / p95 / p99 | `61.30 / 95.37 / 162.47 ms` | **`4.34 / 8.43 / 11.96 ms`** | **`-92.9%` p50 (`14.1×`)** |
| | `Views` p50 / p95 / p99 | `45.74 / 74.19 / 124.01 ms` | **`4.17 / 8.14 / 11.44 ms`** | **`-90.9%` p50 (`11.0×`)** |
| | PG `items` / `user_item_data` `idx_scan` | `2,148,917` / `137,159` | **`2,177`** / **`491`** | **`-99.90%` / `-99.64%`** |
| **Emby Search** (`SearchHints`, `ItemsSearch`, `MovieSeriesSearch`, EN + CJK) | **Throughput** | `1,909.4 rps` (`19,171` req) | **`11,117.0 rps`** (`111,253` req) | **`5.82×` (`+482.2%`)** |
| | **PG CPU / req** (`PG cores`) | `3.765 ms/req` (`7.188 cores`) | **`0.158 ms/req`** (`1.761 cores`) | **`-95.8%` (`23.8×` less PG CPU)** |
| | **Total CPU / req** (`Go + PG`) | `5.001 ms/req` (`9.548 cores`) | **`0.977 ms/req`** (`10.865 cores`) | **`-80.5%` (`5.12×` less total CPU)** |
| | `ItemsSearch` p50 / p95 / p99 | `56.09 / 83.25 / 99.82 ms` | **`8.62 / 15.13 / 18.52 ms`** | **`-84.6%` p50 (`6.5×`)** |
| | `MovieSeriesSearch` p50 / p95 / p99 | `52.09 / 78.35 / 93.35 ms` | **`8.52 / 15.10 / 18.45 ms`** | **`-83.6%` p50 (`6.1×`)** |
| | `SearchHints` p50 / p95 / p99 | `44.96 / 69.49 / 82.38 ms` | **`8.59 / 15.13 / 18.59 ms`** | **`-80.9%` p50 (`5.2×`)** |
| | PG `items` / `user_item_data` `idx_scan` | `731,660` / `305,031` | **`1,967`** / **`0`** | **`-99.73%` / `-100.0%`** |
| **Native Single-RTT `/api/v1`** (`GET /api/v1/home`, `GET /api/v1/catalog/search`) | **Throughput** | `687.3 rps` (`6,968` req) | **`15,998.3 rps`** (`160,031` req) | **`23.28×` (`+2,227.7%`)** |
| | **PG CPU / req** (`PG cores`) | `12.506 ms/req` (`8.595 cores`) | **`0.142 ms/req`** (`2.266 cores`) | **`-98.9%` (`88.1×` less PG CPU)** |
| | **Total CPU / req** (`Go + PG`) | `14.746 ms/req` (`10.135 cores`) | **`0.659 ms/req`** (`10.542 cores`) | **`-95.5%` (`22.4×` less total CPU)** |
| | `NativeHome` (4 sections, 1 RTT) p50 / p95 / p99 | `214.32 / 257.78 / 278.01 ms` | **`6.57 / 11.40 / 14.32 ms`** | **`-96.9%` p50 (`32.6×`)** |
| | `NativeSearch` p50 / p95 / p99 | `73.05 / 95.58 / 105.83 ms` | **`5.28 / 9.37 / 12.02 ms`** | **`-92.8%` p50 (`13.8×`)** |
| | PG `items` / `user_item_data` / `item_images` `idx_scan` | `2,093,248` / `231,127` / `13,104` | **`0` / `0` / `0`** | **`-100.0%`** |
| **Process Memory** | Peak `VmRSS` (`HeapInuse`) | `97.1 – 111.9 MiB` (`25.8 – 41.5 MiB`) | **`229.3 – 237.3 MiB`** (`115.6 – 135.2 MiB`) | `+~125 MiB` for 50k index + 200 users |

Key takeaway: moving Home Screen and Search off recursive PostgreSQL CTEs into Goby's lock-free `internal/catalogindex` read model with lazy singleflight user bitsets and `LISTEN/NOTIFY` coherence cut PostgreSQL CPU per request by **`23.8×` to `88.1×`**, raised end-to-end HTTP throughput by **`5.8×` to `23.3×`** with **`0` fallbacks** and **`0` errors**, and kept total memory overhead to ~`125 MiB` RSS for `50,000` indexed items + `200` active users.




