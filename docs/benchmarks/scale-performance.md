# Scale Performance Benchmarks

This document records reproducible scale benchmark baselines and post-optimization
measurements for Goby's core performance priorities:

1. Large-library cold scan & warm rescan (`10,000` media items + subtitles + artwork)
2. Large-catalog, large-user-base high-concurrency playback startup (`50,000` items × `2,000` users)
3. High-concurrency continuous seek (`1,000` concurrent users)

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

### Results (`2026-12-07`)

| Metric | Baseline (`9f497ed5`) | Optimized (`404f54f3`) | Delta |
| --- | ---: | ---: | ---: |
| Cold scan foreground wall (`fg`) | `35.65 s` | **`18.19 s`** | **-49.0%** |
| Cold scan full wall (incl. 5,150 background artwork) | `42.00 s` | **`21.42 s`** | **-49.0%** |
| Cold scan total CPU (Goby + PG) | `46.07 s` | **`28.08 s`** | **-39.0%** |
| Cold scan PostgreSQL CPU | `32.49 s` | **`20.44 s`** | **-37.1%** |
| Cold scan Goby CPU | `13.58 s` | **`7.64 s`** | **-43.7%** |
| Cold scan Peak Anon RAM (Goby) | `34.3 MiB` | **`34.5 MiB`** | +0.6% |
| Warm rescan wall (0 changes) | `3.52 s` | **`3.60 s`** | +2.3% |
| Warm rescan total CPU (Goby / PG) | `5.35 s` (`2.23 s` / `3.13 s`) | **`6.45 s`** (`2.33 s` / `4.12 s`) | — |

### Key PostgreSQL Deltas (`9f497ed5` → `404f54f3`)

- Single-row episode `INSERT INTO items` (`7,501` calls, `7,205 ms`) and `INSERT INTO item_subtitles` (`7,500` calls, `869 ms`) eliminated; all `10,000` media items and `10,000` inline subtitles now flow through `406` bulk `UNNEST` batches (`internal/library/scan_publish_batch.go`).
- Background `local_metadata_ingest` paging (`phase.pageSQL()`, `162` pages) dropped from `3,447 ms` (`395,448` `task_runs` scans / `414,578` `local_metadata_ingest` tuple fetches) to `< 170 ms` (`25,004` tuple fetches; `0.195 ms` per page in `EXPLAIN ANALYZE` via `LATERAL` scan on `local_metadata_ingest_scan_idx(scan_job_id, item_id)` in `internal/library/metadata_ingest_task.go`).

### Remaining Top Cold Scan PG Hotspots (`404f54f3`)

| Calls | Total Exec (ms) | Mean (ms) | Operation |
| ---: | ---: | ---: | --- |
| `406` | `4,865.8` | `11.98` | Bulk `UNNEST` `INSERT INTO items` (10,000 media rows + 10 indexes incl. GIN) |
| `12,950` | `4,296.2` | `0.33` | `AFTER INSERT` trigger `INSERT INTO item_metadata_state` |
| `2,950` | `2,221.9` | `0.75` | Folder `INSERT INTO items` (1 tx per folder) |
| `2,951` | `419.6` | `0.14` | Folder sort-name reconciliation (`syncFreshOrdinaryNoNFOMetadata`) |
| `12,950` | `296.9` | `0.02` | `AFTER INSERT` trigger `INSERT INTO theme_owner_ids` |
| `406` | `274.2` | `0.68` | Bulk `UNNEST` `INSERT INTO item_subtitles` |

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

## 3. High-Concurrency Continuous Seek (Companion Reference)

Recorded prior to the `404f54f3` pass on the same benchmark methodology (`21b2a8b6`: two-lane adaptive group-commit `TimeUpdate` batcher, bulk `UNNEST` `TouchClientSessionsBatch`, and async non-blocking 2xx access logging):

| Workload | Throughput / Concurrency | Total CPU | Latency |
| --- | --- | ---: | --- |
| Continuous Seek (`21b2a8b6`) | `1,000` concurrent users | `0.668 cores` | `0.93 ms` p99 TTFB |
