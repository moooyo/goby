# Local-disk 2,000-user & multi-user continuous seek stress benchmark: Goby (`a0dcab84`) vs stock Emby (`4.10.3.0`)

Date: 2026-12-06  
Raw evidence: [emby-2000user-seek-stress-benchmark-results-20261206.json](emby-2000user-seek-stress-benchmark-results-20261206.json)  
Companion general baseline: [emby-local-disk-benchmark-20261206.md](emby-local-disk-benchmark-20261206.md)

## Focus and priorities

This stress baseline targets Goby's four core performance priorities (with **CPU overhead prioritized over memory overhead**):

1. Large-media ingest, scan, and playback CPU and memory overhead.
2. Playback CPU and memory overhead under a large user base (2,000 users).
3. High-concurrency multi-user playback CPU and memory overhead (16 to 80 distinct users).
4. Multi-user continuous seek scrubbing CPU and memory overhead (clean cancel-then-seek and overlapping scrubbing).

## Environment and methodology

- **Host**: `homelab-pve` (`docker-gpu`), 10 vCPUs, 12 GiB RAM, Proxmox unprivileged LXC (cgroup v2), local NVMe `ext4` (`/dev/mapper/pve-vm--110--disk--0`), **zero NAS mount access**.
- **Symmetric quotas & serial execution**: `bench-goby` (`6 CPU / 4 GiB`) + `bench-goby-pg` (`2 CPU / 2 GiB`) = **`8 CPU / 6 GiB`** vs `bench-emby` (`4.10.3.0`, **`8 CPU / 6 GiB`**). All Goby figures are combined Goby + PostgreSQL 17 totals alongside per-container breakdowns.
- **100% locally generated corpus (~15.4 GiB including Phase D staging)**:
  - 4 large synthetic movies (~12 GiB total: 4K MP4, 1080p MKV, 1080p MP4, 720p MKV) + 250 scale movies (109 MiB) + 20 TV series / 750 episodes (320 MiB), all with local NFO, poster, and `.en.srt`.
  - Phase D incremental delta: 1 new 3.0 GiB 4K MP4 + 50 new scale movies (22 MiB), moved in/out via same-filesystem rename.
- **User model & harness**: Static Go `linux/amd64` HTTP keep-alive client (`MaxIdleConnsPerHost=512`) over `127.0.0.1` with unique `DeviceId` and unique RFC 1918 `X-Forwarded-For` per user (`GOBY_TRUSTED_PROXIES="127.0.0.1/32,172.16.0.0/12,10.0.0.0/8"`). Both servers were seeded via standard HTTP APIs from 16 users up to **2,000 users** (200 authenticated active sessions with devices and playback history). Page cache was evicted with `posix_fadvise(POSIX_FADV_DONTNEED)` before cold scan, Phase A1, Phase A2, every Phase C1 tier, and Phase D new large media.

---

## Executive summary

- **Continuous seek CPU advantage (Core Metric 4)**: Under clean multi-user continuous seek (C1, 0 errors), **Goby + PG17 uses 18%–33% less combined CPU than stock Emby** across all concurrency levels (56 users / 55.2 seeks/s / 1.91 Gbps: **0.474 cores** vs Emby **0.704 cores**).
- **Hard concurrency ceiling at `streamSlots = 64` (Core Metrics 3 & 4)**: Goby's fixed process-wide 64-slot limit (`internal/server/server.go`) rejects 16 of 80 concurrent streams (`HTTP 429`) in Phase B (while Emby serves 80/80 at 0.140 cores) and causes **2.1% HTTP 429 at 56 overlapping seekers** and **27.8% HTTP 429 at 64 overlapping seekers** in Phase C2 (Emby 0 errors).
- **Large-media + incremental scan CPU gap (Core Metric 1)**: Adding one 3.0 GiB 4K movie + 50 scale movies during 16-user continuous seek costs Goby **+8.51 CPU-s** above the seek baseline (**74% in PostgreSQL**, `5.00 s` full drain) vs Emby's **+0.89 CPU-s** (`0.98 s`), a **9.5x** ingest CPU gap, though foreground seeking remained error-free on both.
- **Large user-table stability (Core Metric 2)**: Scaling from 16 to 2,000 users caused **zero CPU regression and zero idle memory growth** on Goby (`255.4 -> 255.3 MiB`).

---

## Phase A: Large user-count control experiment (Core Metric 2)

Identical foreground load: 16 distinct users streaming at 20 Mbps for 20 s + 5 random 2 MiB seeks + `Sessions/Playing/Progress` (`2xx: 96`, 0 errors on all runs).

| Stage | Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | Notes |
| :--- | :--- | :--- | :--- | :--- |
| **A1 (16-user DB)** | Total CPU (cores / s) | `0.139 cores` / `2.825 s` (Goby 0.63 + PG 2.20) | **`0.086 cores` / `1.721 s`** | PG accounts for 78% of Goby stack CPU |
| | Peak / idle Anon | 360.6 / 255.4 MiB | **126.7 / 118.2 MiB** | Goby process 16.5–30.1 MiB |
| **User seeding (16 -> 2,000)** | Wall / CPU-s | 39.3 s / 144.9 s (200x bcrypt) | 1.8 s / 4.7 s | Emby hashing is much lighter |
| **Idle @ 2,000 users (25 s)** | Steady Anon | 255.3 MiB (Goby 41.5 + PG 213.8, 10 conns) | **144.3 MiB** (+26.1 MiB vs 16 users) | Goby total idle memory unchanged; Emby data dir grew to 63 MiB |
| **A2 (2,000-user DB)** | Total CPU (cores / s) | **`0.122 cores` / `2.457 s`** (Goby 0.64 + PG 1.81) | `1.035 cores` / `20.868 s`\* | Goby shows zero degradation; \*Emby had post-seed background activity on A2, returning to `0.060 cores` in Phase B c=16 |
| | `PlaybackInfo` p50 / Seek p95 | 8.95 ms / 38.31 ms | **1.03 ms / 9.75 ms** | Cross-process PG round-trip floor |

---

## Phase B: High-concurrency multi-user playback at 2,000 users (Core Metric 3)

Distinct active users (`1 user = 1 account + 1 DeviceId + 1 PlaySessionId`) streaming at 15 Mbps for 30 s with progress reports every 10 s.

| Concurrency (Agg Mbps) | Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | Comparison |
| :--- | :--- | :--- | :--- | :--- |
| **16 users** (241 Mbps) | Total CPU (cores / s) | `0.085 cores` / `2.569 s` (Goby 0.55 + PG 2.02) | **`0.060 cores` / `1.788 s`** | PG uses 79% of Goby stack CPU |
| | Peak Anon / Startup p95 | 380.1 MiB / 11.90 ms (`2xx: 16`) | **160.1 MiB / 4.63 ms** (`2xx: 16`) | 0 errors |
| **32 users** (481 Mbps) | Total CPU (cores / s) | `0.096 cores` / `2.899 s` (Goby 0.68 + PG 2.22) | **`0.069 cores` / `2.061 s`** | PG uses 77% of Goby stack CPU |
| | Peak Anon / Startup p95 | 426.8 MiB / 44.95 ms (`2xx: 32`) | **159.8 MiB / 19.65 ms** (`2xx: 32`) | 0 errors |
| **56 users** (842 Mbps) | Total CPU (cores / s) | **`0.120 cores` / `3.615 s`** (Goby 1.13 + PG 2.49) | `0.129 cores` / `3.874 s` | **Goby 7% less CPU** |
| | Peak Anon / Startup p95 | 420.0 MiB / 136.12 ms (`2xx: 56`) | **165.4 MiB / 20.48 ms** (`2xx: 56`) | 14-slot per-root open queue on Goby |
| **64 users** (962 Mbps) | Total CPU (cores / s) | `0.128 cores` / `3.853 s` (Goby **1.17** + PG 2.68) | **`0.124 cores` / `3.735 s`** | Tied overall (Goby process alone is 0.039 cores) |
| | Peak Anon / Startup p95 | 393.8 MiB / 131.97 ms (`2xx: 64`) | **167.5 MiB / 30.62 ms** (`2xx: 64`) | Goby process peak 59.2 MiB |
| **80 users** (1.20 Gbps) | Total CPU / Status | `0.145 cores` / **`2xx: 64, 429: 16`** (963 Mbps) | **`0.140 cores` / `2xx: 80`** (1,205 Mbps) | **Goby hits `streamSlots = 64` ceiling (20% rejected)** |
| | Peak Anon / Startup p95 | 385.0 MiB / 229.85 ms | **169.1 MiB / 45.83 ms** | |

---

## Phase C: Multi-user continuous seek scrubbing at 2,000 users (Core Metric 4)

### C1: Clean cancel-then-seek (~1 seek/s/user, 2 MiB burst + 15 Mbps pacing, 30 s, 0 errors)

| Concurrency (Seeks/s, Agg Mbps) | Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | CPU comparison |
| :--- | :--- | :--- | :--- | :--- |
| **16 users** (15.8/s, 548 Mbps) | Total CPU (cores / ms per 100 seeks) | **`0.205 cores` / `1,296 ms`** (Goby 3.22 s + PG 3.12 s) | `0.251 cores` / `1,583 ms` | **Goby 18.1% less CPU** |
| | Peak Anon / TTFB p95 / 2 MiB p95 | 389.9 MiB / 10.28 / 13.27 ms | **172.3 MiB / 4.02 / 10.22 ms** | 489 / 489 ok |
| **32 users** (31.4/s, 1.09 Gbps) | Total CPU (cores / ms per 100 seeks) | **`0.331 cores` / `1,052 ms`** (Goby 5.96 s + PG 4.28 s) | `0.440 cores` / `1,399 ms` | **Goby 24.8% less CPU** |
| | Peak Anon / TTFB p95 / 2 MiB p95 | 338.7 MiB / 10.33 / 14.46 ms | **168.4 MiB / 5.98 / 12.15 ms** | 973 / 973 ok |
| **56 users** (55.2/s, 1.91 Gbps) | Total CPU (cores / ms per 100 seeks) | **`0.474 cores` / `858 ms`** (Goby 9.13 s + PG 5.56 s) | `0.704 cores` / `1,276 ms` | **Goby 32.7% less CPU** |
| | Peak Anon / TTFB p95 / 2 MiB p95 | 383.1 MiB / 12.41 / 17.25 ms | **168.3 MiB / 5.83 / 12.58 ms** | 1,711 / 1,711 ok; Goby TTFB p99 139.9 vs 28.8 ms |

### C2: Overlapping scrubbing seek (old stream held 50 ms after next seek starts, 20 s)

| Concurrency | Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | Comparison |
| :--- | :--- | :--- | :--- | :--- |
| **32 users** | CPU / Status | **`0.319 cores`** (`1,025 ms/100sk`) / `2xx: 652` | `0.392 cores` (`1,256 ms/100sk`) / `2xx: 652` | **Goby 18.5% less CPU**, 0 errors |
| **56 users** | CPU / Status | **`0.500 cores`** (`925 ms/100sk`) / **`2xx: 1142, 429: 24`** | `0.585 cores` (`1,071 ms/100sk`) / **`2xx: 1148`** | Goby starts rejecting overlapping seeks (**2.1% HTTP 429**) |
| **64 users** | CPU / Status | `0.535 cores` / **`2xx: 1214, 429: 467`** (57.5/s) | `0.635 cores` / **`2xx: 1309`** (62.3/s, 0 err) | **Goby rejects 27.8% of overlapping seeks** at `streamSlots = 64` |

---

## Phase D: Large-media 3 GiB 4K + 50-movie ingest during 16-user continuous seek (Core Metrics 1 + 4)

| Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | Comparison |
| :--- | :--- | :--- | :--- |
| **Incremental scan duration (+1x 3 GiB 4K + 50 movies)** | **3.294 s** fg (**5.004 s** full drain), 305 movies | **0.979 s** (0.966 s server), 305 movies | Emby 3.4x faster fg (5.1x full drain) |
| **30.9 s mixed window total CPU** | `14.848 s` (`0.480 cores`, Goby 5.41 + PG 9.44) | **`8.635 s`** (`0.279 cores`) | Delta over C1 c=16 baseline: **Goby +8.51 s vs Emby +0.89 s (9.5x)** |
| **Foreground 16-user seek stability** | 489 ok, 0 errors, TTFB p95 **12.11 ms** (+1.8 ms) | 489 ok, 0 errors, TTFB p95 **4.73 ms** (+0.7 ms) | Both maintain zero-error foreground playback |
| **Mixed peak / final 25 s idle Anon** | 360.0 / 252.0 MiB (Goby 36.3 + PG 215.7, 10 conns) | **200.5 / 160.2 MiB** | PG pool reclaims cleanly |
| **Total data directory footprint (2,000 users)** | **105 MiB** (PG 101M + logs 3.4M) | **63 MiB** (config 24M + data 20M + logs 12M) | Gap narrowed from 5.5x (8 users) to 1.67x (2,000 users) |

---

## Prioritized optimization targets from this stress baseline

1. **Remove the `streamSlots = 64` bottleneck for Direct Play & overlapping seeks (Core Metrics 3 & 4)**: Raise or decouple the fixed 64-slot limit and avoid rejecting overlapping seeks on the same `PlaySessionId` so Goby sustains 80–100+ concurrent streams and 64+ overlapping scrubbers with zero `HTTP 429`. Also review `mediaSourceRootOwnerLimit = 14` queuing that pushes 56–64-stream simultaneous startup p95 to 132–136 ms.
2. **Cut PostgreSQL write CPU during cold and incremental media ingest (Core Metric 1)**: PostgreSQL accounts for 73–74% of scan CPU (`39.07 s` cold scan, `+6.32 s` in Phase D). Batching item/metadata/subtitle/seek-ingest writes is the largest remaining CPU win.
3. **Trim per-request PostgreSQL overhead during steady playback and continuous seek (Core Metrics 3 & 4)**: PostgreSQL accounts for 70% of combined CPU during 64-stream steady playback (`2.68 s` vs Goby `1.17 s`) and 38% during 56-user continuous seek (`5.56 s` vs Goby `9.13 s`). Coalescing session presence/progress writes and short-window `PlaySessionId` verification can reduce total playback and seek CPU further.
