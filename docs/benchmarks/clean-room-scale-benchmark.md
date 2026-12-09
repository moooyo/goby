# Clean-Room Architecture (RFC v1.2) — Real PostgreSQL 17 & FFmpeg Scale Benchmarks

Measured on `test-env` (`12` x86_64 CPU cores, Linux `6.12.0`, Go `1.27.4`, real `postgres:17-bookworm` container, real `ffmpeg 7.1.5`, local `ext4` synthetic fixtures only, **zero NAS access**).

---

## 1. Real PostgreSQL 17 + FFmpeg 7.1.5 Two-Node End-to-End Verification

Executed `TestPG17TwoNodeE2EAndRealFFmpeg` across two homogeneous `NewPGNode` instances connected to one real PostgreSQL 17.12 database (`PGBus` `LISTEN/NOTIFY` + isolated foreground/background pools + real POSIX `os.Root` storage + local SHA-256 CAS `BlobStore`):

| Verification Check | Result |
| --- | --- |
| Idempotent 21-table PG17 schema migration (`pg.Migrate` under advisory xact lock) | **PASS** |
| Real FFmpeg 7.1.5 AV1+AAC MP4 & MKV synth -> pure-Go `kernel/probe` (`ProbedNative: 2, ProbedFallback: 0`) | **PASS** |
| Non-sticky cross-node playback (Node A mints `?ticket=` -> Node B delivers CMAF `#EXTM3U`, zero 404) | **PASS** |
| First-class Emby direct stream (HTTP `206`, zero `302`) + write-through `Progress`/`Stopped` -> Plex `/hubs/continueWatching` immediate visibility | **PASS** |
| Real PG17 `LISTEN/NOTIFY` instant revocation (Node A revokes session -> Node B returns HTTP `401` on in-flight `?ticket=`) | **PASS** |
| Real FFmpeg 7.1.5 **Tier 2 Audio-Only CMAF** (`aac -> opus`, `pipe:1` fMP4 split) | **PASS** (`init=693 B`, `2` segments) |
| Real FFmpeg 7.1.5 **Tier 3 4s Deterministic-Grid CMAF** (`av1 + aac`, `pipe:1` fMP4 split) | **PASS** (`init=1245 B`, `2` segments) |

---

## 2. Four Core Scale Benchmarks: Clean-Room vs. Legacy Monolith Baseline

Legacy baselines are drawn from `docs/benchmarks/scale-performance.md` on the same `test-env` host class.

| Workload | Legacy Architecture Baseline | Clean-Room Architecture (PG17) | Improvement / Notes |
| --- | ---: | ---: | --- |
| **1A. 10,000-Item Cold Scan** (2.5k Movies + 7.5k TV Episodes, local ext4 -> PG17) | `7.54 s` – `10.70 s` (single-writer `scanOwnership`) | **`10.069 s`** (`993.2 files/s`, concurrent MVCC, 0 global lock) | Eliminates single-connection write lock & 262k staging cap |
| **1B. 10,000-Item Warm No-Change Rescan** (`0` changes, `0` probes) | `2.12 s` – `3.14 s` | **`0.038 s`** (**`259,844 files/s`**) | **`55.8×` – `82.6×` faster** |
| **2A. 50k-Item × 5,000-User Emby Home + Grid Mix** (`100` workers, `Views` + `Resume` + `NextUp` + `Latest` + `Items?SortBy=SortName`) | `1,513.6 rps` (PG-direct) / `21,204 rps` (legacy CQRS, 4,096 user cap, Home only) | **`18,312.9 rps`**, p50 **`4.54 ms`**, p99 **`17.84 ms`**, `0` err | **No 4,096-user ceiling** (`5,000` users seeded); covers single-library grids + O(1) Euler-Tour counts |
| **2B. 50k-Item × 5,000-User Native `/api/v1/home` + CJK `/api/v1/search`** (`100` workers) | `687.3 rps` (PG-direct) / `15,998 rps` (legacy CQRS) | **`10,447.9 rps`**, p50 **`8.81 ms`**, `0` err | Zero `/emby/` dependency; full EN+CJK N-gram search |
| **3. 100-Concurrency Pure-Go CMAF Remux Delivery** (stateless `?ticket=`, zero DB RTT, zero `Lstat`) | `3,104.9 rps` (legacy cached HLS with PG epoch check) | **`36,527.2 rps`** (loopback HTTP/1.1), p50 **`2.60 ms`**, p99 **`5.42 ms`**, `0` err | **`11.8×` vs legacy PG-checked HLS**; zero DB queries & zero `Lstat` on warm delivery |
| **4. 100-Concurrency Continuous Seek** (Emby `Progress` write-through + random CMAF segment jump) | `1,463.3 ops/s` (9A) / `3,384.8 rps` (9C `TimeUpdate` only) | **`37,780.4 rps`**, p50 **`2.52 ms`**, p99 **`6.49 ms`**, **`0` errors (`0` × 429)** | **`25.8×` vs 9A / `11.2×` vs 9C**; `64.5 MiB` `HeapAlloc` across 50k items + 5k users |

---

## 3. Four-Replica Horizontal Scaling & High-Concurrency Scan Bottleneck A/B Profile

Profiled on `test-env` (`12` x86_64 cores, Linux `6.12.0`, real `postgres:17-bookworm` with `pg_stat_statements`, local `ext4`, **zero NAS access**) across **4 independent libraries × 2,500 files = 10,000 files** and **50,000 items × 2,000 users at 200 concurrent HTTP workers**.

### 3A. High-Concurrency Cold Scan & CQRS Load Bottlenecks (`pg_stat_statements` A/B)

Initial profiling revealed three primary SQL hotspots:
1. `catalog.PGRepository.LoadLibraryShard` used a correlated `LEFT JOIN LATERAL` per item (`1,813.2 ms` mean under 4-node concurrency) -> replaced with a single set-based `item_durations` CTE hash join (**`234×` faster**, `7.75 ms` mean).
2. `ingest.PGRepository.UpsertBatch` executed ~7 single-row SQL RTTs per file (~70,000 calls for 10k files) -> replaced with a 4-statement bulk `UNNEST` path (`pg_repo_bulk.go`) for flat movie batches (**`-98.9%` SQL calls**).
3. `jobs.PGQueue` inserted async metadata jobs one row at a time -> added `EnqueueBatch` bulk `UNNEST` (`10,000 -> 160` SQL calls).
4. `identity.Service.ResolveToken` queried `auth_sessions` on every request -> added a 16-shard bounded in-memory `tokenCache` (16,384 sessions) gated strictly by `RevocationCache` (user/session/policy scopes, zero global `auth_epoch`).

| Metric (`test-env`, real PG17, `0` errors) | Before Optimization | After Optimization | Delta |
| --- | ---: | ---: | ---: |
| **1-Node Cold Scan (10,000 files / 4 libs)** | `10.516 s` (`951 files/s`) | **`0.800 s`** (**`12,508 files/s`**) | **`13.15×` faster (`-92.4%` wall)** |
| **4-Replica Concurrent `SKIP LOCKED` Cold Scan (10,000 files / 4 libs)** | `5.397 s` (`1,853 files/s`, `1.95×` vs 1-node) | **`0.362 s`** (**`27,649 files/s`**, **`2.21×`** vs 1-node) | **`14.91×` faster (`-93.3%` wall)** |
| **`LoadLibraryShard` SQL mean (4-node concurrent)** | `1,813.2 ms` (`14,505.8 ms` total) | **`7.745 ms`** (`147.2 ms` total) | **`234×` faster (`-99.6%`)** |
| **Total cold-scan SQL calls (10k files)** | ~`70,000` calls | **`800` calls** (`160 × 5` bulk `UNNEST`) | **`-98.9%` SQL RTTs** |

### 3B. 1 vs. 2 vs. 4 Homogeneous Replicas Horizontal Scaling (200 Concurrent Workers, Single-Host Loopback)

| Replicas | Emby Home + Grid + `/api/v1/home` (`50k×2k`) | Pure-Go CMAF Remux Delivery | Continuous Seek (`Progress` + CMAF) |
| ---: | ---: | ---: | ---: |
| **1 Replica** | `25,833.5 rps` (p50 `5.36 ms`) | `26,405.9 rps` (p50 `7.21 ms`) | `42,699.9 rps` (p50 `4.55 ms`, `0` err) |
| **2 Replicas** | **`35,963.4 rps`** (p50 **`4.31 ms`**, `+83.5%` vs Before) | `39,957.7 rps` (p50 `4.90 ms`) | **`61,552.4 rps`** (p50 **`2.77 ms`**, `0` err, `+60.9%` vs Before) |
| **4 Replicas** *(all 4 servers + 200 clients + PG17 sharing one 12-core host)* | `32,411.9 rps` (p50 `4.76 ms`) | **`42,640.7 rps`** (p50 **`4.00 ms`**) | `57,293.3 rps` (p50 `2.88 ms`, `0` err) |

*Note: On a single 12-core host where 4 Goby replicas, 200 HTTP client goroutines, and PG17 all contend for the same CPU cores, total loopback throughput saturates at ~61.5k RPS; across dedicated hosts, stateless CMAF and token-cached CQRS reads scale horizontally without PostgreSQL saturation.*

---

## 4. Real AMD Radeon GPU VA-API / Vulkan Hardware Transcode Verification (`homelab-pve`)

Verified on `homelab-pve` (`docker-gpu`, Linux `7.0.2-6-pve`, AMD Radeon `radeonsi` `/dev/dri/renderD128`, FFmpeg `9.0.1`) inside a hardened non-root container (`--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--security-opt seccomp=deploy/oci/seccomp.amd.json`, `--user 10001:10001`, `--group-add 993`, local synthetic fixtures only, **zero NAS access**) via `TestAMDGPUHardwareTranscodeAndWorkerE2E` (`cmd/goby-worker/amd_gpu_e2e_test.go`):

| Verification Workload (Hardened Non-Root + `seccomp.amd.json`) | Measured Result | Notes |
| --- | ---: | --- |
| **1. Startup Real Hardware Matrix Probe (`ProbeHardware`)** | **`1.176 s`** | Detected `vaapi`/`amd`, `scale_vaapi=true`, `vk_placebo=true`, `deinterlace_vaapi=false` (gfx1150 safety verified), `h264(8-bit)` + `hevc(10-bit)` + `av1(10-bit)` decode & encode |
| **2. 1080p H.264 8-bit → 720p H.264 VA-API Zero-Copy (`scale_vaapi=1280:720:nv12`, 8s)** | TTFS **`313 ms`** / wall **`490 ms`** | `16.3×` realtime; `init=1,288 B`, `2` CMAF segments (`3.01 MB`), zero `kcmp` warnings |
| **3. 4K HEVC 10-bit SDR → 1080p H.264 8-bit VA-API Zero-Copy (`scale_vaapi=1920:1080:nv12`, 6s)** | TTFS **`634 ms`** / wall **`817 ms`** | `init=1,290 B`, `2` CMAF segments, zero CPU `hwdownload`/`hwupload` round-trip |
| **4. 4K HEVC 10-bit SDR → 1080p HEVC 10-bit VA-API Zero-Copy (`scale_vaapi=1920:1080:p010le`, 6s)** | TTFS **`637 ms`** / wall **`816 ms`** | `init=1,366 B`, `2` CMAF segments, pure 10-bit GPU pipeline |
| **5. 4-Concurrency Remote `goby-worker` + `compute.Scheduler` (VA-API + `segcache` reuse)** | wall **`461 ms`** (`0` err) | Mutual HMAC auth, zero media mount on worker, `8` cross-user cache hits over `3` entries (`init` + `seg0` + `seg1`), `0` lingering FFmpeg processes |

### 4B. 4K 10-bit HDR10 & HLG Hardware Tone-Mapping (`Vulkan libplacebo` + `VA-API` Encode)

Verified on the same `homelab-pve` AMD Radeon Graphics (`RADV GFX1150`, `/dev/dri/renderD128`, FFmpeg `9.0.1`, `libplacebo v7.349.0`) inside the hardened `--read-only` + `seccomp.amd.json` container (`XDG_CACHE_HOME=/tmp`, **zero NAS access**) via `TestAMDGPU4KHDRToneMapping`:

- **Optimization discovered on real hardware**: Replacing the initial CPU-roundtrip `hwdownload,format=p010le,libplacebo=format=yuv420p:...,scale=w=1920:h=1080` graph (`wall=3.077 s`, `TTFS=2.237 s`) with **DMA-BUF zero-copy input + GPU-fused scaling** (`hwmap=derive_device=vulkan,libplacebo=w=1920:h=1080:format=nv12:...,hwdownload,format=nv12,...,hwupload=derive_device=vaapi`) reduced 4K HDR10 -> 1080p SDR wall time by **`2.51×`** (`3.077 s -> 1.228 s`, `4.9×` realtime) and TTFS by **`-59.1%`** (`2.237 s -> 915 ms`).
- **Driver safety finding**: Reverse `hwmap=derive_device=vaapi:reverse=1` fails `libplacebo` `target->texture.renderable` validation on AMD RADV `gfx1150` and produces blank frames; keeping the post-downscale `hwdownload` (1/8 the bandwidth of 4K `p010le`) + `hwupload=derive_device=vaapi` avoids the driver bug while preserving full frame integrity (`signalstats` verified).

| 4K HDR Tone-Mapping Workload (`6s` 4K HEVC 10-bit BT.2020) | TTFS | Wall (`6s` clip) | `ffprobe` + `signalstats` Verification |
| --- | ---: | ---: | --- |
| **4K HDR10 (PQ) → 1080p H.264 8-bit SDR** *(before GPU-fused `hwmap`+scale)* | `2,237 ms` | `3,077 ms` (`1.95×` RT) | `h264`, `1920×1080`, `yuv420p`, `bt709` |
| **4K HDR10 (PQ) → 1080p H.264 8-bit SDR** *(after `hwmap` + GPU `libplacebo` scale)* | **`915 ms`** | **`1,228 ms`** (**`4.9×` RT**) | `h264`, `1920×1080`, `yuv420p`, `bt709`, `YAVG=154.2` (`0` HDR metadata) |
| **4K HDR10 (PQ) → 1080p HEVC 10-bit SDR** | **`1,010 ms`** | **`1,328 ms`** (**`4.5×` RT**) | `hevc`, `1920×1080`, `yuv420p10le`, `bt709`, `YAVG=616.8` |
| **4K HDR10 (PQ) → Native 4K (3840×2160) H.264 8-bit SDR** | **`1,626 ms`** | **`2,264 ms`** (**`2.65×` RT**) | `h264`, `3840×2160`, `yuv420p`, `bt709`, `YAVG=154.4` |
| **4K HLG (`arib-std-b67`) → 1080p H.264 8-bit SDR** | **`928 ms`** | **`1,249 ms`** (**`4.8×` RT**) | `h264`, `1920×1080`, `yuv420p`, `bt709`, `YAVG=131.2` |

---

## 5. Head-to-Head Benchmark: Goby Clean-Room (PG17) vs. Official Emby Server `4.10.3.0`

Measured on the same `test-env` host (`12` x86_64 cores, Linux `6.12`, `15 GiB` RAM, local `ext4`, **zero NAS access**), running sequentially on the identical **2,000-movie real 1080p MP4 corpus**, using the exact same Go 100-concurrency Emby HTTP/1.1 load generator (`5 s` per workload, `0` errors), direct loopback networking (zero Docker NAT proxy overhead), and internet metadata fetchers disabled on both servers.

After the initial comparison revealed PostgreSQL CPU (`~541%`) on `/emby/Items/{id}/PlaybackInfo` and `/emby/Videos/{id}/stream.mp4`, adding 16-shard bounded LRU caches invalidated on `bus.TopicCatalogDelta` to `catalog.Service.GetDetail` (`4,096` items) and `pgAssetResolver` (`4,096` assets) dropped PostgreSQL load during 100-concurrency playback/seek from `541%` to **`0.02% – 0.13%`** and boosted throughput by `7.6× – 13.0×`:

| Workload (`test-env` 12 cores, `2,000` real 1080p MP4 movies, `100` workers, `0` err) | Official Emby `4.10.3.0` | Goby Clean-Room *(before detail/asset cache)* | Goby Clean-Room *(after delta-invalidated LRU)* | Goby vs. Official Emby |
| --- | ---: | ---: | ---: | ---: |
| **Cold Scan (`2,000` MP4 files)** | `30.753 s` (`65.0 files/s`) | `0.489 s` (`4,090 files/s`) | **`0.483 s`** (**`4,141 files/s`**, `native\|2000`) | **`63.7×` faster** |
| **Warm No-Change Rescan (`2,000` files)** | `530 ms` | `138 ms` | **`160 ms`** | **`3.3×` – `3.8×` faster** |
| **Home + Paginated Grid Browse** (`Views` + `Latest` + `Resume` + `Items`) | `1,361.4 rps` (`p50 68.79 ms`, `p99 143.33 ms`) | `34,768.8 rps` (`p50 1.08 ms`, `p99 17.57 ms`) | **`36,502.9 rps`** (`p50 1.10 ms`, `p99 16.17 ms`) | **`26.8×` RPS** (`62.5×` lower p50) |
| **`PlaybackInfo` Negotiation** (`POST /emby/Items/{id}/PlaybackInfo`) | `5,466.9 rps` (`p50 17.21 ms`, `p99 31.58 ms`) | `7,657.5 rps` (`p50 12.84 ms`, `p99 17.98 ms`) | **`74,142.4 rps`** (`p50 0.69 ms`, `p99 8.20 ms`) | **`13.6×` RPS** (`24.9×` lower p50) |
| **Direct Stream 64 KiB Range 206** (`GET /emby/Videos/{id}/stream.mp4`) | `5,755.3 rps` (`p50 16.77 ms`, `p99 33.08 ms`) | `6,242.4 rps` (`p50 15.89 ms`, `p99 21.01 ms`) | **`80,829.0 rps`** (`p50 0.70 ms`, `p99 6.68 ms`) | **`14.0×` RPS** (`24.0×` lower p50) |
| **Continuous Seek** (`50% Progress` + `50% Range 206`) | `3,469.7 rps` (`p50 27.30 ms`, `p99 69.95 ms`) | `11,955.8 rps` (`p50 7.81 ms`, `p99 21.07 ms`) | **`90,577.2 rps`** (`p50 0.63 ms`, `p99 5.74 ms`) | **`26.1×` RPS** (`43.3×` lower p50) |
| **Peak CPU Utilization** | `601%` (single process) | `314%` (`goby`) + `541%` (`pg17`) | **`390%`** (`goby`) + **`0.13%`** (`pg17`) | **`-35%` peak CPU** at **`13.6× – 26.8×`** RPS |
| **Post-Load Memory Footprint (RSS)** | `255.7 MiB` (Emby + SQLite) | `41.8 MiB` + `108.3 MiB` = `150.1 MiB` | **`47.1 MiB`** (`goby`) + `119.2 MiB` (`pg17`) = **`166.3 MiB`** | **`-35.0%` total RSS** (`goby` itself is `1/5.4` of Emby) |
