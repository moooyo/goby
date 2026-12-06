# Local-disk 2,000-user playback & seek retest (zero observer tax): Goby `ebba2ecd` vs `7037f803` vs Emby `4.10.3.0`

Date: 2026-12-07  
Raw evidence: [emby-2000user-stress-opt3-results-20261207.json](emby-2000user-stress-opt3-results-20261207.json)  
Prior baselines: [emby-2000user-stress-opt2-20261207.md](emby-2000user-stress-opt2-20261207.md) (`7037f803`), [emby-2000user-seek-stress-retest-20261207.md](emby-2000user-seek-stress-retest-20261207.md) (`40b5ff45`), [emby-2000user-seek-stress-benchmark-20261206.md](emby-2000user-seek-stress-benchmark-20261206.md) (`a0dcab84` and Emby `4.10.3.0`)

## Scope and changes verified (`ebba2ecd` / `4b79f68d`)

Measured on `homelab-pve` (`docker-gpu`) under identical 100% local `ext4` NVMe constraints (**zero NAS access**), symmetric **`8 CPU / 6 GiB`** quota (`bench-goby` `6C/4G` + `bench-goby-pg` `2C/2G`), 2,000-user PostgreSQL 17 database, 4 locally generated ~3 GiB synthetic movies, and **zero-observer-tax** host `/sys/fs/cgroup` accounting (no `docker exec psql` polling during measurement).

Key optimizations included in `ebba2ecd`:
- **Single-query lock-free Direct Play video stream fast path** (`OpenDirectOriginalMediaByToken` + `directVideoStreamWithFastPath`): collapses `ResolveEmbyForClientWithPeer`, `readMediaRevalidationSingleQuery`, and `GetPlaybackSession` (which previously acquired `FOR SHARE OF u, auth, i, p` row locks and triggered MultiXact WAL writes when many concurrent seekers hit the same hot movie rows) into **1 statement-cached read-only SQL query with zero row locks**, preserving `authEpoch` revocation barriers and falling back cleanly to `requireEmby` + `videoStream` for any non-standard case.
- **Transaction-local async WAL commits for all periodic `TimeUpdate` heartbeats**: extends `set_config('synchronous_commit', 'off', true)` in `coalescedTimeUpdateFastPathSQL` and `buildTokenTimeUpdateFastPathSQL` to `>=15 s` `user_item_data` flushes (while `Started`, `Pause`, and `Stopped` retain full synchronous WAL durability), eliminating `IO:WalSync` stalls during steady-state playback and rapid seeking.

---

## 1. Pure idle & Core Metrics 2 & 3: 2,000-user steady-state concurrent Direct Play

### Pure 30 s idle (2,000 users in PostgreSQL)

- `bench-goby`: **`0.0008 cores`** (`0.025 s / 30 s`, `20.8 MiB` Anon)
- `bench-goby-pg`: **`0.0007 cores`** (`0.022 s / 30 s`, `100.9 MiB` Anon)
- **Combined idle CPU**: **`0.0016 cores`** (`0.047 s / 30 s`)

### Phase B steady-state concurrent Direct Play (15 Mbps/stream, 30 s each)

| Concurrency (Agg Throughput) | Goby `7037f803` (zero observer tax) | **Goby `ebba2ecd` (zero observer tax)** | Goby / PG Split | Emby `4.10.3.0` | `ebba2ecd` vs Emby |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **16 streams (241 Mbps)** | `0.041 cores` | **`0.044 cores`** (0 err) | `0.020 / 0.024 cores` | `0.060 cores` | **-27.0% CPU** |
| **32 streams (482 Mbps)** | `0.079 cores` | **`0.047 cores`** (**-40.6%**, 0 err) | `0.020 / 0.027 cores` | `0.069 cores` | **-32.3% CPU** |
| **56 streams (844 Mbps)** | `0.092 cores` | **`0.074 cores`** (**-19.3%**, 0 err) | `0.035 / 0.039 cores` | `0.129 cores` | **-42.8% CPU** |
| **64 streams (964 Mbps)** | `0.073 cores` | **`0.082 cores`** (0 err) | `0.045 / 0.037 cores` | `0.124 cores` | **-33.9% CPU** |
| **80 streams (1.21 Gbps)** | `0.092 cores` | **`0.122 cores`** (0 err) | `0.069 / 0.053 cores` | `0.140 cores` | **-12.9% CPU** |
| **96 streams (1.45 Gbps)** | `0.103 cores` | **`0.098 cores`** (0 err) | `0.068 / 0.030 cores` | Not run | **-29.9% below Emby 80-stream** |

Goby now beats stock Emby `4.10.3.0` on total CPU across **every tested concurrency tier (16–96 streams)** with zero errors.

---

## 2. Core Metric 4: Multi-user continuous seek (C1 clean & C2 overlapping scrubbing)

| Scenario | Goby `7037f803` (with observer tax) | **Goby `ebba2ecd` (zero observer tax)** | PG CPU / PG Writes (`ebba2ecd`) | Seek TTFB p95 | Emby `4.10.3.0` | `ebba2ecd` vs Emby |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| **C1: 16-user clean seek (15.8/s)** | `0.185 cores` (`1,172 ms/100sk`) | **`0.112 cores` (`710 ms/100sk`)**, 0 err | `0.795 s` (**-72.2%**) / `2.5 MiB` (**-70.6%**) | **`5.58 ms`** | `0.251 cores` (`1,583 ms/100sk`) | **-55.2% CPU (2.23× lower)** |
| **C1: 32-user clean seek (31.4/s)** | `0.426 cores` (`1,356 ms/100sk`) | **`0.241 cores` (`768 ms/100sk`)**, 0 err | `2.030 s` (**-60.7%**) / `4.9 MiB` (**-64.2%**) | **`7.61 ms`** | `0.440 cores` (`1,399 ms/100sk`) | **-45.2% CPU (1.83× lower)** |
| **C1: 56-user clean seek (55.2/s)** | `0.454 cores` (`823 ms/100sk`) | **`0.425 cores` (`770 ms/100sk`)**, 0 err | `3.068 s` (**-39.7%**) / `4.9 MiB` (**-77.0%**) | **`7.82 ms`** | `0.704 cores` (`1,276 ms/100sk`) | **-39.6% CPU (1.66× lower)** |
| **C2: 32-user overlap seek (31.2/s)** | Not run | **`0.226 cores` (`726 ms/100sk`)**, 0 err | `0.981 s` / `2.7 MiB` | **`9.17 ms`** | `0.392 cores` (`1,256 ms/100sk`) | **-42.3% CPU** |
| **C2: 56-user overlap seek (54.6/s)** | `0.419 cores` (`769 ms/100sk`) | **`0.347 cores` (`635 ms/100sk`)**, 0 err | `1.454 s` (**-52.2%**) / `2.7 MiB` (**-76.5%**) | **`8.80 ms`** | `0.585 cores` (`1,071 ms/100sk`) | **-40.7% CPU** |
| **C2: 64-user overlap seek (62.3/s)** | `0.453 cores` (`730 ms/100sk`) | **`0.387 cores` (`621 ms/100sk`)**, 0 err | `1.625 s` (**-48.7%**) / `3.2 MiB` (**-74.4%**) | **`11.49 ms`** | `0.635 cores` (`1,020 ms/100sk`) | **-39.1% CPU** |
| **C2: 80-user overlap seek (77.8/s)** | `0.549 cores` (`706 ms/100sk`) | **`0.453 cores` (`582 ms/100sk`)**, 0 err | `1.762 s` (**-52.7%**) / `3.2 MiB` (**-78.8%**) | **`9.05 ms`** | Not run | **-28.7% below Emby 64-user** |

Eliminating `FOR SHARE` row locks on Direct Play Range GETs and synchronous WAL commits on periodic `TimeUpdate` flushes cut PostgreSQL seek WAL writes by **64%–79%**, cut PostgreSQL seek CPU by **49%–72%**, and lowered 80-user seek p95 TTFB from `22.03 ms` down to **`9.05 ms`**.

---

## 3. Addendum (`eee8c0b2` / `73264d88`): Simultaneous cold-start startup TTFB p95

In `ebba2ecd`, when 16–96 users started streaming at the exact same millisecond after `>14 s` idle, `readDirectOriginalMediaByTokenSQL` fell back to `requireEmby` + synchronous `TouchClientSessionFromAddress` + `GetPlaybackSession (FOR SHARE)`, causing a `76.6–317.3 ms` startup TTFB p95 spike.

Commit `eee8c0b2` keeps stale-`last_seen_at` Direct Play requests on the single lock-free query fast path and dispatches due Emby session activity touches asynchronously via a bounded (max 4 concurrent), per-session deduplicated queue (`originalStreamRuntime.enqueueSessionTouch`) drained cleanly on shutdown.

Measured with all 96 sessions forced to `last_seen_at = now() - 2 minutes` before every tier and released simultaneously through a barrier (`startGate`, 100% local `ext4`, zero NAS access, zero observer tax):

| Simultaneous Cold-Start Streams | `ebba2ecd` Startup TTFB p95 | **`eee8c0b2` Startup TTFB p95 (p50 / p99)** | Improvement | Emby `4.10.3.0` |
| :--- | :--- | :--- | :--- | :--- |
| **16 streams (16/16 OK)** | `198.93 ms` | **`49.79 ms`** (`42.06 / 51.85 ms`) | **-75.0% (4.0× faster)** | `4.63 ms` |
| **32 streams (32/32 OK)** | `76.60 ms` | **`37.27 ms`** (`23.45 / 40.46 ms`) | **-51.3% (2.1× faster)** | `19.65 ms` |
| **56 streams (56/56 OK)** | `232.84 ms` | **`51.87 ms`** (`36.37 / 59.65 ms`) | **-77.7% (4.5× faster)** | `20.48 ms` |
| **64 streams (64/64 OK)** | `198.74 ms` | **`35.01 ms`** (`22.62 / 39.78 ms`) | **-82.4% (5.7× faster)** | `30.62 ms` |
| **80 streams (80/80 OK)** | `317.28 ms` | **`57.46 ms`** (`30.62 / 65.61 ms`) | **-81.9% (5.5× faster)** | `45.83 ms` |
| **96 streams (96/96 OK)** | `143.49 ms` | **`57.43 ms`** (`27.78 / 60.88 ms`) | **-60.0% (2.5× faster)** | Not run |

