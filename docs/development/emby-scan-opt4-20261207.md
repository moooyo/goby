# Local-disk cold, warm & incremental scan retest: Goby `ff17d136` vs `7037f803` vs `40b5ff45` vs `a0dcab84` vs Emby `4.10.3.0`

Date: 2026-12-07  
Raw evidence: [emby-scan-opt4-results-20261207.json](emby-scan-opt4-results-20261207.json)  
Prior baselines: [emby-2000user-stress-opt3-20261207.md](emby-2000user-stress-opt3-20261207.md) (`ebba2ecd`), [emby-2000user-stress-opt2-20261207.md](emby-2000user-stress-opt2-20261207.md) (`7037f803`), [emby-2000user-seek-stress-retest-20261207.md](emby-2000user-seek-stress-retest-20261207.md) (`40b5ff45`), [emby-local-disk-benchmark-20261206.md](emby-local-disk-benchmark-20261206.md) (`a0dcab84` and Emby `4.10.3.0`)

## Scope and changes verified (`ff17d136` / `373406a4`)

Measured on `homelab-pve` (`docker-gpu`) under identical 100% local `ext4` NVMe constraints (**zero NAS access**), symmetric **`8 CPU / 6 GiB`** quota (`bench-goby` `6C/4G` + `bench-goby-pg` `2C/2G`), the identical 1,004-item + 51-item incremental locally generated `ffmpeg` corpus (~15.4 GiB total, every item with `.nfo`, `poster.jpg`, and `.en.srt`), and **zero-observer-tax** host `/sys/fs/cgroup` accounting using a single persistent `pgx` TCP connection to verify full background drain (`meta_pending=0`, `seek_pending=0`, `task_runs_active=0`).

Key optimizations included in `ff17d136`:
- **32-item batch sizing**: raised `localMetadataIngestBatchSize` from `16` to `32` (matching `pageSize = 32` 1:1) and `localArtworkBatchMaxOpenFiles` from `64` to `128`, cutting owned transactions, scope checks, directory proof passes, notification journal flushes, and progress reports in half.
- **Full `pgx.Batch` NFO ingest pipeline (`importLocalMetadataNFOBatch`)**: replaced ~12 serial SQL round-trips and double `UPDATE items` per item with a single merged CTE (`UPDATE items` + `catalog_metadata_source_key` + `UPDATE item_metadata_state`) pipelined across all 32 items in one `pgx.Batch`, skipped no-op `sync_catalog_item_entities` when neither existing nor projected entities are present, and deduplicated parent visibility lookups and `systemevents.RecordForLibrary` to at most once per batch.
- **Full `pgx.Batch` artwork ingest pipeline (`importLocalMetadataArtworkBatch`)**: pipelined target locking, image comparison, conditional `DELETE`/`INSERT item_images` (skipping guaranteed-empty `DELETE` during cold scan), post-write catalog snapshots, and `local_metadata_ingest` retirement into 2 `pgx.Batch` round-trips, with `systemevents.RecordForLibrary` deduplicated to at most once per batch.

---

## 1. Core Metric 1: Cold scan (1,004 items with `.nfo`, `poster.jpg`, `.en.srt`)

| Metric | Goby `a0dcab84` | Goby `40b5ff45` | Goby `7037f803` | **Goby `ff17d136`** | Emby `4.10.3.0` | `ff17d136` vs `a0dcab84` / Emby |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **Foreground wall time** | `27.03 s` | `23.86 s` | `11.05 s` | **`9.85 s`** | `15.32 s` | **-63.6% vs `a0dcab84`; 1.56× faster than Emby** |
| **Full background drain** | `31.01 s` | `28.76 s` | `15.49 s` | **`12.77 s`** | `15.33 s` | **-58.8% vs `a0dcab84`; 1.20× faster than Emby** |
| **Total CPU-s (Goby + PG)** | `53.84 s` (14.77 + 39.07) | `53.15 s` (16.06 + 37.10) | `31.56 s` (12.26 + 19.31) | **`21.93 s` (11.51 + 10.42)** | `19.22 s` | **-59.3% total CPU; PG CPU -73.3% (3.75× lower)** |
| **Peak Anon memory** | `235.2 MiB` | `140.3 MiB` | `131.3 MiB` | **`136.2 MiB`** | `176.0 MiB` | **-42.1% vs `a0dcab84`; 22.6% lower than Emby** |
| **Disk writes** | `70.2 MiB` | `66.7 MiB` | `45.5 MiB` | **`27.4 MiB`** | `264.0 MiB` | **-61.0% vs `a0dcab84`; 9.64× less than Emby** |

Post-scan database verification confirmed `movies=254`, `episodes=750`, `nfos=1024`, `subs=1004`, `entities=8`, `meta_pending=0`, and `seek_pending=0`.

---

## 2. Warm rescan & incremental scan (+3 GiB 4K + 50 movies)

| Scenario | Goby `a0dcab84` (general baseline) | **Goby `ff17d136` (zero observer tax)** | Outcome |
| :--- | :--- | :--- | :--- |
| **Warm rescan (0 changes, 1,004 items)** | — | **`0.77 s` fg / `0.87 s` full**, **`0.80 s` CPU** (Goby 0.32 + PG 0.48), `0.8 MiB` write | Sub-second no-op verification |
| **Incremental scan (+51 items incl. 3 GiB 4K)** | `3.94 s` fg / `5.37 s` full, `6.34 s` CPU (Goby 1.30 + PG 5.05), `4.7 MiB` write (+50 movies) | **`1.94 s` fg / `2.85 s` full**, **`2.64 s` CPU** (Goby 1.07 + PG 1.56), **`3.2 MiB` write** | **-58.4% total CPU; PG CPU -69.0% (-46.9% full wall)** |

Post-incremental database verification confirmed `movies=305`, `episodes=750`, `nfos=1075`, `images=630`, `subs=1055`, `entities=10`, `meta_pending=0`, and `seek_pending=0`.

---

## 3. Cumulative four-round optimization summary (`a0dcab84` → `ff17d136`)

Across all four core performance metrics (CPU prioritized over memory), compared against initial baseline `a0dcab84` and stock Emby `4.10.3.0`:
- **Metric 1 (Large-media ingest & cold scan)**: cold scan full wall `31.01 s → 12.77 s` (**2.43× faster**, faster than Emby `15.33 s`), PG CPU `39.07 s → 10.42 s` (**3.75× lower**), disk writes `70.2 → 27.4 MiB` (**9.64× less than Emby**), peak Anon `235.2 → 136.2 MiB` (**22.6% lower than Emby**).
- **Metric 2 (2,000-user idle & playback baseline)**: pure 30 s idle CPU `0.0016 cores` (Goby `0.0008` + PG `0.0007`), final 25 s idle memory `252.0 → 193.9 MiB`.
- **Metric 3 (High-concurrency Direct Play)**: lifted hard 64-stream ceiling to 256; beats Emby CPU across every concurrency tier (`16–96` streams, 0 errors up to `1.45 Gbps` at `0.098 cores` — `29.9%` below Emby's 80-stream CPU).
- **Metric 4 (Multi-user continuous seek)**: eliminated 27.8% 429 cliff at 64-user overlap seek and scaled cleanly to 80 overlapping seekers (`77.8 seeks/s`, 0 errors) at `0.453 cores` (`582 ms/100sk`, p95 `9.05 ms`), using **28.7% less CPU than Emby at 64 seekers** (`0.635 cores`).
