# Local-disk 2,000-user & seek stress retest: Goby `40b5ff45` vs `a0dcab84` vs Emby `4.10.3.0`

Date: 2026-12-07  
Raw evidence: [emby-2000user-seek-stress-retest-results-20261207.json](emby-2000user-seek-stress-retest-results-20261207.json)  
Prior baselines: [emby-2000user-seek-stress-benchmark-20261206.md](emby-2000user-seek-stress-benchmark-20261206.md) (`a0dcab84` and Emby `4.10.3.0`), [emby-local-disk-benchmark-20261206.md](emby-local-disk-benchmark-20261206.md)

## Scope and changes verified (`40b5ff45`)

Measured on `homelab-pve` (`docker-gpu`) under identical 100% local `ext4` NVMe constraints (**zero NAS access**), symmetric **`8 CPU / 6 GiB`** quota (`bench-goby` `6C/4G` + `bench-goby-pg` `2C/2G`), 2,000-user database, and 100% locally generated `ffmpeg` corpus (~15.4 GiB including Phase D staging).

Key optimizations included in `40b5ff45`:
- Lifted all three coupled 64-slot Direct Play limits (`defaultStreamSlotLimit`, `originalMediaRetainedOwnersLimit`, `originalMediaReadDomainRegistry`) to **256**, scaled chunk-read queues to `512 / 256 / 256` (keeping disk concurrency bounded at `64 / 56 / 56`), raised `maxOriginalOwnerStreams` to **16**, and raised `mediaSourceScopedQueueLimit` to **256**.
- Collapsed `lockTaskScanRelation` from 5 round-trips into 1 statement-cached canonical-order CTE, deferred `recordNotificationJournal()` inside 16-item NFO/artwork batch loops, allowed cross-folder probe batching (`len(probes.done) >= 2`), skipped no-op `syncFreshOrdinaryNoNFOMetadata` when `sort_remove_words` is empty, skipped cold-scan guaranteed-miss lookups (`findStoredFileForRole`, `item_bitmap_subtitles`, empty `beforeProjection`, no-op NFO recovery deletes), and replaced `readVideoSeekIngestSource` with 1 lightweight cached query.
- Added statement caching to `tasks` pollers, `notifications` pollers, `RevalidateSessionAuthority`, a non-transactional fast-exit `SELECT EXISTS` in `claimAdminDelivery`, and idle skip in `notifications.Runtime.send`.

---

## 1. Core Metrics 3 & 4: Concurrent playback & continuous seek (2,000 users)

| Scenario | Goby `a0dcab84` | Goby `40b5ff45` | Emby `4.10.3.0` | Outcome |
| :--- | :--- | :--- | :--- | :--- |
| **Phase B: 80 streams (1.20 Gbps, 30 s)** | `2xx: 64, 429: 16` (`0.145 cores`) | **`2xx: 80` (0 err), `0.135 cores`** (Goby 1.55 s + PG 2.50 s) | `2xx: 80`, `0.140 cores` | **Zero 429s; beats Emby CPU** |
| **Phase B: 96 streams (1.44 Gbps, 30 s)** | Blocked (>64) | **`2xx: 96` (0 err), `0.159 cores`** (Goby 2.05 s + PG 2.73 s) | Not run | Clean 1.44 Gbps, peak Anon 381 MiB |
| **Phase C1: 16-user clean seek (15.8/s)** | `0.205 cores` (`1,296 ms/100sk`) | **`0.191 cores` (`1,205 ms/100sk`)**, 0 err | `0.251 cores` (`1,583 ms/100sk`) | **24.0% less CPU than Emby** |
| **Phase C1: 32-user clean seek (31.4/s)** | `0.331 cores` (`1,052 ms/100sk`) | **`0.289 cores` (`920 ms/100sk`)**, 0 err | `0.440 cores` (`1,399 ms/100sk`) | **-12.6% vs `a0dcab84`; 34.3% less CPU than Emby** |
| **Phase C1: 56-user clean seek (55.0/s)** | `0.474 cores` (`858 ms/100sk`) | **`0.431 cores` (`783 ms/100sk`)**, 0 err | `0.704 cores` (`1,276 ms/100sk`) | **-8.8% vs `a0dcab84`; 38.8% less CPU than Emby** |
| **Phase C2: 32-user overlap seek (31.2/s)** | `0.319 cores` (`1,025 ms/100sk`) | **`0.235 cores` (`753 ms/100sk`)**, 0 err | `0.392 cores` (`1,256 ms/100sk`) | **-26.5% vs `a0dcab84`; 40.1% less CPU than Emby** |
| **Phase C2: 56-user overlap seek (54.5/s)** | `0.500 cores`, **`429: 24` (2.1%)** | **`0.389 cores` (`713 ms/100sk`), `2xx: 1148` (0 err)** | `0.585 cores` (`1,071 ms/100sk`), 0 err | **Zero 429s; 33.5% less CPU than Emby** |
| **Phase C2: 64-user overlap seek (62.1/s)** | `0.535 cores`, **`429: 467` (27.8%)** | **`0.542 cores` (`873 ms/100sk`), `2xx: 1309` (0 err)** | `0.635 cores` (`1,020 ms/100sk`), 0 err | **Zero 429s; 14.6% less CPU than Emby** |
| **Phase C2: 80-user overlap seek (77.7/s)** | Blocked (>64) | **`0.626 cores` (`805 ms/100sk`), `2xx: 1639` (0 err)** | Not run | **80-user CPU still below Emby 64-user (`0.635`)** |

---

## 2. Core Metric 1: Cold scan & Phase D large-media incremental ingest

| Metric | Goby `a0dcab84` | Goby `40b5ff45` | Emby `4.10.3.0` | Outcome |
| :--- | :--- | :--- | :--- | :--- |
| **Cold scan wall (1,004 items)** | `27.03 s` fg / `31.01 s` full | **`23.86 s` fg / `28.76 s` full** | `15.32 s` | -11.7% fg wall |
| **Cold scan CPU-s** | `53.84 s` (Goby 14.77 + PG 39.07) | `53.15 s` (Goby 16.06 + PG **37.10**) | `19.22 s` | PG still 70% of scan CPU |
| **Cold scan peak Anon** | `235.2 MiB` | **`140.3 MiB`** | `176.0 MiB` | **-40.3%; now lower than Emby** |
| **Cold scan disk writes** | `70.2 MiB` | **`66.7 MiB`** | `264.0 MiB` | **25% of Emby write amplification** |
| **Phase D scan wall (+3 GiB 4K + 50 movies)** | `3.294 s` fg / `5.004 s` full | **`1.862 s` fg / `3.107 s` full** | `0.979 s` | **1.77x faster fg (-43.5%), 1.61x faster full** |
| **Phase D mixed CPU / scan delta CPU** | `14.848 s` / `+8.511 s` (PG 9.44 s) | **`11.035 s` / `+5.143 s` (PG 6.67 s)** | `8.635 s` / `+0.893 s` | **-39.6% incremental scan CPU**; 16-user seek 0 err (p95 `10.74 ms`) |
| **Final 25 s idle Anon (2,000 users)** | `252.0 MiB` (Goby 36.3 + PG 215.7) | **`209.0 MiB` (Goby 37.5 + PG 171.5, 8 conns)** | `160.2 MiB` | -43 MiB steady idle memory |

---

## 3. Diagnostic baseline: pure idle PG polling floor

A dedicated 15-second pure-idle window (0 active clients, 0 running tasks) measured:
- `bench-goby`: **`0.002 cores`** (`0.030 s / 15 s`)
- `bench-goby-pg`: **`0.051 cores`** (`0.761 s / 15 s`, equivalent to `1.52 s` per 30 s)

This proves the remaining 16–32-stream steady-state CPU gap in Phase B (`0.082–0.111 cores` vs Emby `0.060–0.069 cores`) is dominated by the fixed 500 ms / 1 s background polling floor (`tasks/manager`, `notifications/maintain`, `admin_delivery`, `database/lease`), rather than playback traffic itself.

## Next optimization targets

1. **Eliminate the `0.051-core` idle PG polling floor** by moving idle `tasks/manager`, `notifications`, `admin_delivery`, and `database/lease` ticks to adaptive backoff with instant `Wake()` / signal wakeup.
2. **Inline fresh external text subtitles into `publishFreshMediaBatch`** and merge the double `UPDATE items` during NFO ingest to cut remaining cold and incremental scan PG CPU.
