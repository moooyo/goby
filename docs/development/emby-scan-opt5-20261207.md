# Local-disk cold, warm & incremental scan retest: Goby `opt5` (`cbadba26`) vs `main` (`0349869e`) vs Emby `4.10.3.0`

Date: 2026-12-07  
Prior baselines: [emby-scan-opt4-20261207.md](emby-scan-opt4-20261207.md) (`ff17d136`), [emby-2000user-stress-opt3-20261207.md](emby-2000user-stress-opt3-20261207.md) (`ebba2ecd`), [emby-local-disk-benchmark-20261206.md](emby-local-disk-benchmark-20261206.md) (`a0dcab84` and Emby `4.10.3.0`)

## Scope and changes verified (`cbadba26` / `1212a9a9`)

Measured on `homelab-pve` under identical 100% local `ext4` constraints (**zero NAS access**), symmetric **`8 CPU / 6 GiB`** quota (Goby `6C/4G` + PostgreSQL 17 `2C/2G` with `shared_buffers=512MB`), a 1,004-item + 51-item incremental locally generated `ffmpeg` corpus (254 movies + 750 episodes, every item paired with `.nfo`, `poster.jpg`, and `.en.srt`), and **zero-observer-tax** host `/sys/fs/cgroup` accounting using a single persistent `pgx` TCP connection to verify full background drain (`meta_pending=0`, `seek_pending=0`, `task_runs_active=0`).

Key optimizations included in `cbadba26`:
- **Decoupled probe concurrency and publish batching (`scan_probe_pipeline.go`, `scan.go`)**: preserved the 6-slot `ffprobe` concurrency window (`scanProbeWindowLimit = 6`) while buffering completed fresh probes up to `scanPublishBatchLimit = 24` per write transaction (with a 50 ms stall timer when all probe slots are saturated to prevent slow probes from holding completed siblings' file descriptors), and removed premature `len(done) >= 2` drains in the scan walk loop.
- **Single-statement bulk `UNNEST` fresh media publication and bitmap-subtitle fast skip (`scan_publish_batch.go`)**: collapsed per-item `INSERT` loops inside `publishFreshMediaBatch` into 4 bulk `UNNEST` statements (`items`, `local_metadata_ingest`, `video_seek_ingest`, inline `item_subtitles`) sent in one `pgx.Batch`, deduplicated parent visibility lookups into one `ANY($1::text[])` query, and skipped redundant per-item `scanBitmapSubtitlesAttempt` `ReadDir(-1)` passes when the verified directory walk already proved zero bitmap subtitles exist.
- **Full bulk `UNNEST` NFO and artwork background ingest (`metadata_ingest_batch.go`, `metadata_ingest_task.go`)**: converted `importLocalMetadataNFOBatch` and `importLocalMetadataArtworkBatch` from per-item `pgx.Batch` loops (target locks, existing state reads, `catalog_metadata_automatic_values`, `UPDATE items` + `item_metadata_state`, `sync_catalog_item_entities`, image comparison CTEs, `item_images` deletes/upserts, post-write snapshots, and `local_metadata_ingest` retirements) to bulk `UNNEST` statements and in-memory image diffing, reducing PostgreSQL query planning time by **73%** (`3,431.9 ms → 925.7 ms` under `pg_stat_statements.track_planning = on`).
- **Batched video seek index publication (`video_seek_ingest.go`)**: grouped up to 8 prepared `video_seek_ingest` items into one owned transaction with bulk `UNNEST` locking and updating, single-batch progress reporting, and per-item rollback fallback.

---

## 1. Core Metric 1: Cold scan (1,004 items with `.nfo`, `poster.jpg`, `.en.srt`)

| Metric | Emby `4.10.3.0` | Goby `ff17d136` (`opt4`) | Goby `0349869e` (`main` baseline) | **Goby `cbadba26` (`opt5`, quiet host)** | **Goby `cbadba26` (`opt5`, concurrent host load ~3.6)** | `opt5` vs `0349869e` / Emby |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Foreground wall time** | `15.32 s` | `9.85 s` | `8.29–10.23 s` | **`2.94 s`** | **`3.97 s`** | **-52% to -65% (2.5–3× faster)** |
| **Full background drain** | `15.33 s` | `12.77 s` | `11.81–14.70 s` | **`4.15 s`** | **`5.08 s`** | **-57% to -65%; 3.0–3.7× faster than Emby** |
| **PostgreSQL CPU-s** | — | `10.42 s` | `9.74–12.33 s` | **`3.02 s`** | **`3.51 s`** | **-64% to -75% PG CPU** |
| **Goby CPU-s** | — | `11.51 s` | `10.61–10.79 s` | **`9.72 s`** | **`11.74 s`** | **-9% on quiet host** (`~7.1 s` is `ffprobe`) |
| **Total CPU-s (Goby + PG)** | `19.22 s` | `21.93 s` | `20.41–23.13 s` | **`12.75 s`** | **`15.25 s`** | **-25% to -38%; 21%–34% lower than Emby** |
| **Peak Anon memory** | `176.0 MiB` | `136.2 MiB` | `129.4–135.9 MiB` | **`127.1 MiB`** | **`135.9 MiB`** | **23%–28% lower than Emby** |
| **PG disk writes** | `264.0 MiB` (Emby total) | `27.4 MiB` | `41.0–41.1 MiB` | **`33.4 MiB`** | **`33.4 MiB`** | **-19% vs `0349869e`** |

Post-scan verification confirmed `movies=254`, `episodes=750`, `images=518`, `subs=1004`, `meta_pending=0`, and `seek_pending=0`.

---

## 2. Warm rescan & incremental scan (+51 movies)

| Scenario | Goby `0349869e` (`main` baseline) | **Goby `cbadba26` (`opt5`)** | Outcome |
| :--- | :--- | :--- | :--- |
| **Warm rescan (0 changes, 1,004 items)** | `0.42–0.85 s` wall, `0.62–0.90 s` CPU (`0.28–0.43` Goby + `0.34–0.47` PG) | **`0.42 s` wall**, **`0.58–0.65 s` CPU** (`0.26–0.30` Goby + `0.32–0.35` PG), `0.8 MiB` write | Sub-second no-op verification preserved |
| **Incremental scan (+51 movies)** | `1.42–3.30 s` full wall, `1.84–3.03 s` CPU (`0.74–1.20` Goby + `1.09–1.83` PG), `3.9 MiB` write | **`0.91–0.92 s` full wall**, **`1.24–1.25 s` CPU** (`0.68–0.69` Goby + `0.54–0.57` PG), `3.5–3.6 MiB` write | **-36% to -72% wall; -50% to -70% PG CPU** |

Post-incremental verification confirmed `movies=305`, `episodes=750`, `images=620`, `subs=1055`, `meta_pending=0`, and `seek_pending=0`.

---

## 3. All four core metrics now lead Emby `4.10.3.0` on CPU

With `opt5` merged on top of `580688af` (zero-copy `sendfile` Direct Play and epoch-cached seek/`TimeUpdate`), Goby now leads stock Emby `4.10.3.0` on total CPU across every core metric:
- **Cold scan (1,004 items)**: `12.75–15.25 s` CPU / `4.15–5.08 s` full wall vs Emby `19.22 s` CPU / `15.33 s` wall.
- **2,000-user idle & steady-state playback**: `0.0016 cores` pure idle; beats Emby across every tested concurrency tier (`16–96` Direct Play streams).
- **Multi-user continuous seek**: beats Emby by `39%–55%` CPU across `16–80` concurrent seekers with zero errors.
