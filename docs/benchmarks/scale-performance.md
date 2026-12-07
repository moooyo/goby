# Scale Performance Benchmarks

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

| Metric | Baseline (`af1e3809`) | Optimized (`perf/images-subtitles-fastpath`) | Delta |
| --- | ---: | ---: | ---: |
| Throughput (`0` errors) | `455.4 rps` (`5,469` req) | **`1,107.9 rps`** (`13,298` req) | **+143.3% (2.43×)** |
| Total CPU (Goby + PG) | `3.6739 cores` | **`2.9759 cores`** | **-19.0%** |
| PostgreSQL CPU | `2.8302 cores` | **`1.7812 cores`** | **-37.1%** |
| **PG CPU per request** | `6.214 ms/req` | **`1.608 ms/req`** | **-74.1% (3.86×)** |
| `SubSRT` p50 / p95 / p99 | `8.8` / `10.2` / `11.0 ms` | **`3.6`** / **`4.4`** / **`4.8 ms`** | **-59.1% / -56.9%** |
| `SubVTT` p50 / p95 / p99 | `8.8` / `10.3` / `11.3 ms` | **`3.6`** / **`4.4`** / **`4.9 ms`** | **-59.1% / -57.3%** |

### Key Artwork & Subtitle Optimizations

- **Factored linearizable `(auth_epoch, catalog_epoch)` artwork inspection cache** (`internal/library/provider_images.go`, `internal/library/library.go`): split session auth (`sessions[tokenDigest, localPeer]` validated by `auth_epoch`) and item image descriptors (`descriptors[itemID, imageType, index]` validated by `catalog_epoch`) into `O(users + items)` maps populated only when `xmin == xmax` and pre/post epochs match, replacing multi-table joins and Go JSON policy parsing with a `0.006 ms` 2-sequence read on `99.58%` of requests.
- **Single-query repeatable-read subtitle snapshot** (`internal/library/subtitles_source.go`): collapse user policy read, item/root lookup (dropping unused `item_entities`/TV/album projection subqueries), active `item_subtitles` lookup, and media publication barrier capture into one statement-cached query per `REPEATABLE READ` transaction (`6.214` → `1.608 ms/req` PG CPU, `455.4` → `1,107.9 rps`).
