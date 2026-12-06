# Local-disk performance benchmark: Goby (`a0dcab84`) vs stock Emby (`4.10.3.0`)

Date: 2026-12-06  
Raw evidence: [emby-local-disk-benchmark-results-20261206.json](emby-local-disk-benchmark-results-20261206.json)

## Scope and methodology

This baseline compares Goby (`main` commit `a0dcab84` + `postgres:17-bookworm`) against official stock Emby (`emby/embyserver:latest`, version `4.10.3.0`) on `homelab-pve` (`docker-gpu`) using **100% local NVMe ext4 storage** and **zero NAS mount access**.

- **Host**: `docker-gpu` (`homelab-pve`), 10 vCPUs, 12 GiB RAM, Proxmox unprivileged LXC (cgroup v2), local root block device `/dev/mapper/pve-vm--110--disk--0` (`ext4`).
- **Symmetric container quotas & fair accounting**:
  - Goby stack: `bench-goby` (`6 CPU / 4 GiB`) + `bench-goby-pg` (`2 CPU / 2 GiB`) = **`8 CPU / 6 GiB`**. All CPU, anonymous memory, and disk I/O figures are reported as the combined Goby + PostgreSQL 17 sum alongside per-container breakdowns.
  - Emby stack: `bench-emby` = **`8 CPU / 6 GiB`**.
  - Both stacks ran **serially** (never concurrently) and mounted the media directory `:ro`.
- **100% locally generated corpus (~12.4 GiB)**:
  - **4 large Direct Play movies (~12 GiB total)**: locally generated via `ffmpeg` (`Synth4K_MP4` 3.05 GiB 4K H.264/AAC `+faststart`, `Synth1080p_MKV`, `Synth1080p_MP4`, `Synth720p_MKV`), each paired with local NFO, poster JPEG, and external `.en.srt`.
  - **1,000 scale library items (~429 MiB)**: 250 movies (`ScaleMovie_001..250`, every 10th using Chinese title `满江红测试片`) + 20 TV shows / 750 episodes (`ScaleShow_01..20`, every 5th using Chinese title `太空剧集`), each with local NFO, poster, and `.en.srt`.
  - **Incremental delta**: +50 staged movies (`IncrMovie_001..050`) + 10 modified existing NFOs, applied cleanly for Phase 2b and reverted between stacks.
  - Both servers disabled online metadata/image fetchers, chapter/BIF extraction, and transcoding.
- **Measurement rigor**:
  - Static Linux/amd64 Go HTTP client over `127.0.0.1` with HTTP keep-alive connection pooling (`MaxIdleConnsPerHost=256`), eliminating Python GIL and per-request TCP handshake noise.
  - Page cache evicted with `posix_fadvise(POSIX_FADV_DONTNEED)` before cold scan, cold start, cold seek, unthrottled cold read, and 8-stream cold burst.
  - Cgroup v2 `cpu.stat`, `memory.stat` (`anon`), and `io.stat` (max-device per container to avoid LVM dm + NVMe double-counting) sampled every 200 ms.
  - Scan completion polled every 50 ms on both stacks (plus Emby server-side `LastExecutionResult` start/end timestamps), fixing the 1.2 s artificial polling floor from an earlier informal run.

---

## 1. Library scan, disk footprint, and idle memory (1,004 -> 1,054 items)

Both stacks indexed identical item counts (254 movies, 20 series, 750 episodes; 304 movies after incremental delta).

| Phase / Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | Comparison |
| :--- | :--- | :--- | :--- |
| **Cold scan wall time** | **27.03 s** fg (31.01 s full drain) | **15.32 s** (15.30 s server) | Emby 1.77x faster fg (2.02x full) |
| **Cold scan total CPU-s** | **53.84 s** (Goby 14.77 s + PG 39.07 s) | **19.22 s** | Emby 2.80x less CPU (73% in PG) |
| **Cold scan peak Anon** | **235.2 MiB** (Goby 74.9 + PG 195.8) | **176.0 MiB** | Goby stack +34%; Go process 74.9 MiB |
| **Cold scan disk read / write** | 85.9 MiB / **70.2 MiB** | 80.8 MiB / 264.0 MiB | **Goby writes 3.76x less** (27% of Emby) |
| **Post-scan idle Anon (25 s)** | **241.5 MiB** (Goby **19.0** + PG 222.5, 8 conns) | **124.9 MiB** | Goby process 19.0 MiB; PG baseline 222.5 MiB |
| **Warm rescan (0 changes)** | **0.746 s** fg (1.076 s full drain) | **0.257 s** (0.236 s server) | Emby 2.90x faster fg |
| **Warm rescan CPU-s** | **1.326 s** (Goby 0.343 s + PG 0.984 s) | **0.299 s** | Emby 4.43x less CPU |
| **Incremental scan (+50 / 10 NFO)** | **3.937 s** fg (5.366 s full), 6.34 s CPU, **4.7 MiB** write | **0.974 s** (0.925 s server), 1.08 s CPU, 19.3 MiB write | Emby 4.04x faster / 5.86x less CPU; **Goby writes 4.1x less** |
| **Final idle Anon (25 s)** | **260.5 MiB** (Goby **40.3** + PG 220.2, 10 conns) | **147.3 MiB** | PG pool reclaims cleanly back to 220 MiB |
| **Data directory disk usage** | **94 MiB** (PG 93M + logs 816K + state 44K) | **17 MiB** | PG17 baseline tablespace & WAL overhead |

---

## 2. Single-stream Direct Play (3.05 GiB 4K MP4 with `PlaySessionId`)

| Scenario / Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | Comparison |
| :--- | :--- | :--- | :--- |
| **`PlaybackInfo` p50** | 14.80 ms | **1.25 ms** | Emby 11.8x faster |
| **Cold start TTFB / first 8 MiB** | **8.46 ms / 13.10 ms** | 23.10 ms / 31.71 ms | **Goby 2.7x / 2.4x faster** |
| **Warm start TTFB / first 8 MiB (p50)** | 4.51 ms / 6.18 ms | **1.29 ms / 3.32 ms** | Emby 3.5x / 1.9x faster (both single-digit ms) |
| **Cold random Seek TTFB / first 4 MiB (p50)** | 3.76 ms / **6.04 ms** | **1.64 ms** / 5.85 ms | First 4 MiB essentially tied (+0.19 ms) |
| **Warm random Seek TTFB / first 4 MiB (p50)** | 3.84 ms / **6.21 ms** | **1.59 ms** / 6.01 ms | First 4 MiB essentially tied (+0.20 ms) |
| **Sustained 80 Mbps x 20 s (w/ progress)** | **0.365 CPU-s (0.018 cores)**, 261.7 MiB | 0.516 CPU-s (0.026 cores), **134.7 MiB** | **Goby uses 29% less CPU** |
| **Unthrottled 2 GiB cold read** | **1,409.3 MiB/s / 0.331 cores per GiB/s** | 938.3 MiB/s / 1.247 cores per GiB/s | **Goby 1.50x throughput, 3.77x better CPU efficiency** |
| **Unthrottled 2 GiB warm read** | 1,603.6 MiB/s / **0.304 cores per GiB/s** | **2,085.5 MiB/s** / 0.794 cores per GiB/s | Emby higher cached speed; **Goby 2.61x better CPU efficiency** |
| **50x rapid Seek storm (p50 / p95)** | 3.43 / 9.63 ms (**0.095 CPU-s**) | **0.96 / 1.57 ms** (0.140 CPU-s) | Emby 3.6x lower latency; **Goby 32% less CPU** |

---

## 3. Concurrent Direct Play (8 accounts across 4 large files, 40 Mbps x 15 s + 3 Seeks, 0 errors)

| Concurrency | Metric | Goby `a0dcab84` + PG17 | Emby `4.10.3.0` | Comparison |
| :--- | :--- | :--- | :--- | :--- |
| **Cold 8-stream burst (4 MiB)** | TTFB p50 / p95; 4 MiB p50 / p95 | 17.08 / 26.43 ms; 22.49 / 32.59 ms | **6.63 / 6.97 ms**; 22.16 / **23.95 ms** | First 4 MiB p50 tied; p95 +8.6 ms |
| **4 streams (160 Mbps)** | Total CPU-s / peak Anon | **0.457 s (0.030 cores)** / 288.3 MiB | 0.740 s (0.049 cores) / **136.2 MiB** | **Goby 38% less CPU** |
| | Startup p95 / Seek p95 | 10.71 ms / 12.96 ms | **2.36 ms / 3.03 ms** | Both < 15 ms |
| **8 streams (320 Mbps)** | Total CPU-s / peak Anon | **0.742 s (0.049 cores)** / 311.1 MiB | 2.796 s (0.186 cores) / **141.9 MiB** | **Goby linear CPU scaling** |
| | Startup p95 / Seek p95 | 12.27 ms / 13.06 ms | **4.26 ms / 5.78 ms** | Both < 15 ms |
| **16 streams (640 Mbps)** | Total CPU-s / peak Anon | **1.269 s (0.084 cores)** / 380.9 MiB | 1.273 s (0.085 cores) / **144.2 MiB** | **CPU tied** |
| | Startup p95 / Seek p95 | 31.75 ms / 60.77 ms | **14.25 ms / 5.94 ms** | Moderate PG lock queuing on Goby |
| **32 streams (1.28 Gbps)** | Total CPU-s / peak Anon | **2.237 s (0.148 cores)** / 481.7 MiB | 2.461 s (0.164 cores) / **145.9 MiB** | **Goby 9% less CPU**, 0 errors; PG drives 435.9 MiB peak |
| | Startup p95 / Seek p95 | 60.46 ms / 35.20 ms | **9.93 ms / 10.52 ms** | Goby 3.3–6.1x higher tail latency |

---

## 4. High-frequency APIs (Go keep-alive, 0 errors) and mixed interference

| Endpoint / Workload | Goby `a0dcab84` (p50 / p95 / RPS) | Emby `4.10.3.0` (p50 / p95 / RPS) | Comparison |
| :--- | :--- | :--- | :--- |
| **Browse Movies (`c=1`)** | 6.72 / 10.42 ms / 137.0 | **1.96 / 3.30 ms / 449.0** | Emby 3.3x RPS |
| **Browse Movies (`c=16`)** | 18.91 / 85.37 ms / 381.6 | **9.24 / 13.88 ms / 1,651.2** | Emby 4.3x RPS, 6.2x lower p95 |
| **Items/Latest (`c=1`)** | 6.14 / 8.83 ms / 155.4 | **2.61 / 3.26 ms / 363.7** | Emby 2.3x RPS |
| **Items/Latest (`c=16`)** | 23.22 / 91.61 ms / 334.5 | **9.19 / 12.76 ms / 1,720.8** | Emby 5.1x RPS, 7.2x lower p95 |
| **Search/Hints EN (`c=1` / `c=16`)** | 2.74 ms (359) / 5.60 ms (**1,598 RPS**) | **0.17 ms (3,933) / 0.92 ms (14,273 RPS)** | Emby 8.9–11x RPS |
| **Search/Hints ZH `满江红` (`c=1` / `c=16`)** | 3.11 ms (303) / 7.72 ms (**1,253 RPS**) | **0.15 ms (5,148) / 0.88 ms (15,045 RPS)** | Emby 12–17x RPS |
| **Warm Images/Primary (`c=1` / `c=16`)** | 1.60 ms (585) / 2.96 ms (**3,902 RPS**) | **0.27 ms (3,425) / 1.45 ms (10,160 RPS)** | Emby 2.6x RPS; Goby p95 6.88 ms |
| **Mixed (4x Direct Play + Warm Rescan)** | Rescan **0.542 s**, Seek p50/p95 **6.91 / 10.24 ms**, 0 err | Rescan **0.260 s**, Seek p50/p95 **2.26 / 7.97 ms**, 0 err | Emby rescan 2.1x faster; playback stable on both |

---

## Summary of remaining gaps for future work

- **Strengths already ahead of or matching stock Emby**: Direct Play data-plane CPU efficiency (9–38% lower total CPU across 1–32 streams; 2.6–3.8x fewer cores per GiB/s unthrottled), cold single-stream startup (2.7x faster), low disk write amplification during scans (25–27% of Emby), and tiny Go server RSS (19–46 MiB across idle through 32 streams).
- **Highest-leverage remaining gaps**:
  1. **Catalog browsing (`Browse Movies` & `Items/Latest`)**: 4.3–5.1x lower RPS and 85–92 ms p95 at `c=16` vs Emby's 13–14 ms.
  2. **Cold and incremental scan PG write overhead**: PostgreSQL consumes 73–80% of scan CPU (39.07 s on cold scan, 5.05 s on +50 incremental scan) vs Emby's in-process SQLite.
  3. **Per-request `PlaySessionId` & `PlaybackInfo` round-trip floor**: `PlaybackInfo` (14.80 vs 1.25 ms) and 32-stream startup/seek tail latency (60.5 / 35.2 ms vs 9.9 / 10.5 ms) reflect cross-process PG `FOR SHARE` validation per request.
  4. **Peak PG anonymous memory under heavy concurrency**: climbs to 436–521 MiB during 32-stream and `c=16` bursts before reclaiming cleanly to 220 MiB after 25 s idle.
