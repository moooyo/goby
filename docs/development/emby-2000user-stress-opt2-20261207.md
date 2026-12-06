# Local-disk 2,000-user & seek stress retest: Goby `7037f803` vs `40b5ff45` vs `a0dcab84` vs Emby `4.10.3.0`

Date: 2026-12-07  
Raw evidence: [emby-2000user-stress-opt2-results-20261207.json](emby-2000user-stress-opt2-results-20261207.json)  
Prior baselines: [emby-2000user-seek-stress-retest-20261207.md](emby-2000user-seek-stress-retest-20261207.md) (`40b5ff45`), [emby-2000user-seek-stress-benchmark-20261206.md](emby-2000user-seek-stress-benchmark-20261206.md) (`a0dcab84` and Emby `4.10.3.0`), [emby-local-disk-benchmark-20261206.md](emby-local-disk-benchmark-20261206.md)

## Scope and changes verified (`7037f803` / `1fe4e666`)

Measured on `homelab-pve` (`docker-gpu`) under identical 100% local `ext4` NVMe constraints (**zero NAS access**), symmetric **`8 CPU / 6 GiB`** quota (`bench-goby` `6C/4G` + `bench-goby-pg` `2C/2G`), 2,000-user database, and 100% locally generated `ffmpeg` corpus (~15.4 GiB including Phase D staging).

Key optimizations included in `7037f803`:
- **Fresh NFO batch pipelining & inline external text subtitle publication**: allowed `scanNFOPending` fresh media items into the `pgx.Batch` pipeline inside `publishFreshMediaBatch`, collapsed per-item notification journaling to 1 call per batch, hoisted the empty `sort_remove_words` check across both batch branches, and prepared/validated/inserted external text subtitles (`.srt`/`.ass`/`.vtt`) inline inside the batch publication transaction with pre-commit handle revalidation (`revalidateBatchProbeStorageWithNFO`), eliminating 1,004 separate per-item subtitle write transactions during cold scan.
- **Adaptive idle polling backoff**: combined the 4 idle task-scheduler probes into a single statement-cached `idlePollSnapshot` query with progressive backoff up to 4 s (reset immediately on wake/activity), converted `notifications.Runtime` and `adminDestinationRuntime` idle loops from fixed 500 ms tickers to 500 ms → 3 s adaptive backoff, and moved `database.Lease.watch` to 2 s with `pgx.QueryExecModeCacheStatement`.

### Methodology discovery: `docker exec psql` observer tax

The original stress runner (`a0dcab84`, `40b5ff45`, and `goby_opt2_same_runner`) polled `pg_stat_activity` via `docker exec bench-goby-pg psql` once per second inside `CgroupMonitor`. Each `docker exec` spawned a `psql` client and forked a PostgreSQL backend inside `bench-goby-pg`'s cgroup, adding **~`0.051 cores` (`~51 ms/s`) of phantom observer CPU** to PostgreSQL in every phase (while Emby had no `pgContainer` and paid `0.000 cores`).

To preserve strict apples-to-apples comparability while also reporting true production CPU, this report records **both**:
1. **`7037f803` (same runner)** — identical `CgroupMonitor` as `a0dcab84` and `40b5ff45`.
2. **`7037f803` (zero observer tax)** — reading only host `/sys/fs/cgroup` files during 30 s pure idle and Phase B (`16–96` concurrent streams).

---

## 1. Core Metric 1: Cold scan (1,004 items with `.nfo`, `poster.jpg`, `.en.srt`)

| Metric | Goby `a0dcab84` | Goby `40b5ff45` | Goby `7037f803` | Emby `4.10.3.0` | Outcome (`7037f803`) |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Foreground wall time** | `27.03 s` | `23.86 s` | **`11.05 s`** | `15.32 s` | **-59.1% vs `a0dcab84`; 1.39× faster than Emby** |
| **Full background drain** | `31.01 s` | `28.76 s` | **`15.49 s`** | `15.33 s` | **-50.1% vs `a0dcab84`; parity with Emby** |
| **Total CPU-s (Goby + PG)** | `53.84 s` (14.77 + 39.07) | `53.15 s` (16.06 + 37.10) | **`31.56 s` (12.26 + 19.31)** | `19.22 s` | **-41.4% total CPU; PG CPU cut in half (-50.6%)** |
| **Peak Anon memory** | `235.2 MiB` | `140.3 MiB` | **`131.3 MiB`** | `176.0 MiB` | **-44.2% vs `a0dcab84`; 25.4% lower than Emby** |
| **Disk writes** | `70.2 MiB` | `66.7 MiB` | **`45.5 MiB`** | `264.0 MiB` | **-35.2% vs `a0dcab84`; 5.8× less than Emby** |

Post-scan verification confirmed `SELECT count(*) FROM item_subtitles WHERE active` = **`1004`** (and **`1055`** after Phase D), matching single-item subtitle persistence identically.

---

## 2. Core Metrics 2 & 3: Pure idle & steady-state concurrent Direct Play

### Pure 30 s idle (zero observer tax)

- `bench-goby`: **`0.0007 cores`** (`0.020 s / 30 s`, `20.5 MiB` Anon)
- `bench-goby-pg`: **`0.0020 cores`** (`0.060 s / 30 s`, `99.9 MiB` Anon)
- **Combined idle CPU**: **`0.0027 cores`** (`0.080 s / 30 s`, down from `0.052 cores` when `docker exec psql` ran every second)

### Phase B steady-state playback (15 Mbps/stream, 30 s each)

| Concurrency (Agg Throughput) | `40b5ff45` (same runner) | `7037f803` (same runner) | **`7037f803` (zero observer tax)** | Emby `4.10.3.0` | `7037f803` clean vs Emby |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **16 streams (240 Mbps)** | `0.082 cores` | `0.094 cores` | **`0.041 cores`** (Goby 0.012 + PG 0.029) | `0.060 cores` | **-31.8% CPU** |
| **32 streams (482 Mbps)** | `0.111 cores` | `0.101 cores` | **`0.079 cores`** (Goby 0.025 + PG 0.054) | `0.069 cores` | `+0.010 cores` (PG progress/session writes) |
| **56 streams (844 Mbps)** | `0.146 cores` | `0.127 cores` | **`0.092 cores`** (Goby 0.038 + PG 0.053) | `0.129 cores` | **-29.1% CPU** |
| **64 streams (965 Mbps)** | `0.158 cores` | `0.138 cores` | **`0.073 cores`** (Goby 0.037 + PG 0.036) | `0.124 cores` | **-41.1% CPU** |
| **80 streams (1.21 Gbps)** | `0.135 cores` | `0.139 cores` | **`0.092 cores`** (Goby 0.041 + PG 0.051) | `0.140 cores` | **-34.5% CPU (0 errors)** |
| **96 streams (1.45 Gbps)** | `0.159 cores` | `0.147 cores` | **`0.103 cores`** (Goby 0.054 + PG 0.049) | Not run | **-26.3% below Emby 80-stream (0 errors)** |

---

## 3. Core Metric 4: Continuous seek & Phase D mixed ingest (same runner)

| Scenario | Goby `a0dcab84` | Goby `40b5ff45` | Goby `7037f803` | Emby `4.10.3.0` | Outcome |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Phase C1: 16-user clean seek** | `0.205 cores` (`1,296 ms/100sk`) | `0.191 cores` (`1,205 ms/100sk`) | **`0.185 cores` (`1,172 ms/100sk`)**, 0 err | `0.251 cores` (`1,583 ms/100sk`) | **-26.3% CPU vs Emby** |
| **Phase C1: 56-user clean seek** | `0.474 cores` (`858 ms/100sk`) | `0.431 cores` (`783 ms/100sk`) | **`0.454 cores` (`823 ms/100sk`)**, 0 err | `0.704 cores` (`1,276 ms/100sk`) | **-35.5% CPU vs Emby** |
| **Phase C2: 56-user overlap seek** | `0.500 cores` (`429: 24`) | `0.389 cores` (`713 ms/100sk`) | **`0.419 cores` (`769 ms/100sk`)**, 0 err | `0.585 cores` (`1,071 ms/100sk`) | **-28.4% CPU vs Emby** |
| **Phase C2: 64-user overlap seek** | `0.535 cores` (`429: 467`) | `0.542 cores` (`873 ms/100sk`) | **`0.453 cores` (`730 ms/100sk`)**, 0 err | `0.635 cores` (`1,020 ms/100sk`) | **-28.7% CPU vs Emby** |
| **Phase C2: 80-user overlap seek** | Blocked (>64) | `0.626 cores` (`805 ms/100sk`) | **`0.549 cores` (`706 ms/100sk`)**, 0 err | Not run | **-13.5% below Emby 64-user** |
| **Phase D: +3 GiB 4K + 50 movies + 16-user seek** | `3.29 s` fg / `5.00 s` full, `0.480 cores` | `1.86 s` fg / `3.11 s` full, `0.357 cores` | `2.02 s` fg / `3.84 s` full, `0.443 cores`, `1055` subs | `0.98 s`, `0.279 cores` | 0 seek errors, p95 `12.33 ms` |
| **Final 25 s idle Anon (2,000 users)** | `252.0 MiB` | `209.0 MiB` (8 conns) | **`193.9 MiB`** (Goby 39.2 + PG 154.7, 6 conns) | `160.2 MiB` | **-23.1% vs `a0dcab84`** |

---

## Remaining high-ROI CPU bottleneck

With pure idle PG CPU reduced to `0.0020 cores`, PostgreSQL still accounts for **48%–69% of total CPU during active Direct Play** (`0.029–0.054 cores` in Phase B) and **32%–49% of total CPU during continuous seeking** (`0.144–0.177 cores` + `15–21 MiB` WAL writes with `IO:WalSync` waits in Phase C1/C2). Next optimization target: cut per-request PG reads (`ResolveEmby` / `readMediaRevalidationFor`) and synchronous WAL commits on periodic `Sessions/Playing/Progress` updates.
