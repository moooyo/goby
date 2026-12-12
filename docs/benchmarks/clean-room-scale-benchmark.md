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

### 4C. Persistent Pre-Warmed AMD GPU Pool (`goby-gpu-helper` C11 Libav) A/B TTFS Verification

Verified on `homelab-pve` (`/dev/dri/renderD128`, render GID `993`, Debian Trixie FFmpeg `7.1.6`) inside the hardened multi-stage worker OCI container (`deploy/oci/Dockerfile.worker`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--security-opt seccomp=deploy/oci/seccomp.amd.json`, `--user 10001:10001`, zero `gcc` in runtime, **zero NAS access**) via `TestAMDGPUWarmPoolTTFSBenchmark`:

- **Startup GPU Cache Pre-Warm (`WarmupGPUCaches`)**: Pre-compiled `2` pipelines (`h264_vaapi` + Vulkan `libplacebo` HDR10 BT.2390) in **`197 – 284 ms`** into `MESA_SHADER_CACHE_DIR` / `XDG_CACHE_HOME`.
- **Single Resident GPU Context + Persistent `AVFilterGraph` + VA-API Surface Pool**: One stripped C11 `goby-gpu-helper` process (`hw_backend=vaapi`, `hw_context_warm=true`, PID `583`) keeps the VA-API device context (`g_hw_device_ctx`), pre-derived Vulkan device context (`g_vulkan_ctx`), VA-API decoder surface pool (`g_cached_dec_hw_frames`, 32 surfaces), and configured video `AVFilterGraph` (`g_cached_vgraph`, including Vulkan `libplacebo` BT.2390 shader graph) warm across seeks with monotonic PTS offsets. It served all **20 consecutive hardware seek jobs** (`5×` 1080p→720p VA-API + `5×` 4K 10-bit HEVC→1080p VA-API + `5×` 4K HDR10 PQ 4s-grid + `5×` 4K HDR10 PQ 2s short-grid) with **`0` fallbacks** and **`0` respawns**, producing verified non-blank BT.709 SDR frames (`YMIN=17–20`, `YAVG=154.08–154.20`, `YMAX=228–229`, zero leaked HDR metadata).

| AMD Radeon Real Hardware A/B Workload (`5` consecutive seeks) | Cold Per-Seek CLI FFmpeg TTFS | Resident C11 GPU Warm Pool TTFS | Speedup / Delta |
| --- | ---: | ---: | ---: |
| **1080p H.264 8-bit SDR → 720p H.264 VA-API** (`4s` grid) | med **`322 ms`** (`min 308 ms`) | med **`246 ms`** (`min 240 ms`) | **`1.31×`** (**`-76 ms`**) |
| **4K HEVC 10-bit SDR → 1080p H.264 8-bit VA-API** (`4s` grid) | med **`690 ms`** (`min 664 ms`) | med **`627 ms`** (`min 617 ms`) | **`1.10×`** (**`-63 ms`**) |
| **4K HDR10 (PQ) Vulkan `libplacebo` → 1080p H.264 SDR** (`4s` grid, persistent `AVFilterGraph` + surface pool) | cold **`1,115 ms`** / warm-cache CLI med **`1,047 ms`** (`min 982 ms`) | med **`756 ms`** (`min 586 ms`, `avg 723 ms`) | **`1.47×` vs cold (`-359 ms`)** / **`1.38×` vs warm CLI (`-290 ms`)** |
| **4K HDR10 (PQ) Vulkan `libplacebo` → 1080p H.264 SDR** (**`2.0s` short grid** + persistent `AVFilterGraph` + surface pool) | *(vs `4s` cold CLI `1,115 ms` / `4s` resident `756 ms`)* | med **`406 ms`** (**`min 218 ms`**, `avg 333 ms`) | **`2.75×` vs 4s cold (`-709 ms`)** / **`1.86×` vs 4s resident (`-350 ms`)** |

*Note: Adding persistent `AVFilterGraph` + VA-API decoder surface pool reuse saved an additional `162 ms` median (`918 ms -> 756 ms`) on the 4s 4K HDR10 grid, and pairing it with the default `2.0s` short transcode grid (`GOBY_TRANSCODE_GRID_MS=2000`) brought real AMD Radeon 4K HDR10 BT.2020 PQ → 1080p BT.709 SDR seek TTFS down to **`406 ms` median (`218 ms` min)** — a **`2.75×`** total reduction from cold CLI FFmpeg.*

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

---

## 6. Post-Hardening (P0/P1/P2) Scale Benchmarks & Real Browser E2E Gate (`test-env`)

Measured on `test-env` (`12` x86_64 cores, Linux `6.12`, real `postgres:17-bookworm`, real `ffmpeg 7.1.5`, local `ext4` synthetic fixtures only, **zero NAS access**) after landing zero-clone CQRS user progress sets, lock-free incremental playstate heartbeats, TV episode bulk `UNNEST` cold scan, partial content fingerprinting (`pf1:`), durable `PGBus` Outbox, Tier 2 natural-GOP audio alignment, Tier 3 canonical `tfdt` rebasing + `delay_moov` + `master.m3u8`, and real headless Chromium + `hls.js` E2E verification:

### 6A. Four Core Scale Benchmarks (`TestPG17ScaleBenchmarks`, Real 8s AV1+AAC MP4 Fixtures)

| Workload (`test-env`, real PG17, `0` errors) | Initial Clean-Room Baseline | Post-Hardening (P0/P1/P2) | Delta / Notes |
| --- | ---: | ---: | ---: |
| **1A. 10,000-Item Mixed Cold Scan** (`2.5k` Movies + `7.5k` TV Episodes, real 8s AV1+AAC MP4 + `pf1:` fingerprint) | `10.069 s` *(1 KB stubs)* / `18.365 s` *(real 8s MP4s, pre-TV bulk)* | **`2.462 s`** (**`4,062.4 files/s`**, `native=10,000`, `fallback=0`) | **`7.46×` faster** vs row-by-row TV scan (`-86.6%` wall) |
| **1B. 10,000-Item Warm No-Change Rescan** (`WalkStream` single-pass, `0` probes) | `0.038 s` (`259.8k files/s`) | **`0.046 s – 0.050 s`** (`~200k – 216k files/s`) | Single-pass O(N) `os.Root` streaming walk |
| **2A. 50k-Item × 5,000-User Emby Home + Grid Mix** (`100` workers) | `18,312.9 rps` (`p50 4.54 ms`, `p99 17.84 ms`) | **`38,690.8 – 76,750.6 rps`** (`p50 0.97 – 1.97 ms`, `p99 5.57 – 10.56 ms`) | **`2.1× – 4.19×` RPS** (zero-clone CQRS user state + token cache) |
| **2B. 50k-Item × 5,000-User Native `/api/v1/home` + CJK Search** (`100` workers) | `10,447.9 rps` (`p50 8.81 ms`) | **`13,404.2 – 13,819.9 rps`** (`p50 4.73 – 5.27 ms`) | **`+28.3% – +32.3%` RPS** |
| **3. 100-Concurrency Pure-Go CMAF Remux Delivery** (stateless `?ticket=`, zero DB RTT) | `36,527.2 rps` (`p50 2.60 ms`) | **`42,544.0 – 43,463.8 rps`** (`p50 2.29 – 2.30 ms`, `p99 6.95 ms`) | **`+16.5% – +19.0%` RPS** |
| **4. 100-Concurrency Continuous Seek** (`Progress` write-through + random CMAF jump) | `37,780.4 rps` (`p50 2.52 ms`, `p99 6.49 ms`, `0` err) | **`65,311.8 – 75,871.2 rps`** (`p50 0.39 – 0.44 ms`, `p99 6.74 ms`, **`0` err**) | **`+72.9% – +100.8%` RPS**, **`5.7× – 6.5×` lower p50** (`99.6 MiB` heap) |

### 6B. Multi-Replica Horizontal Scaling (`TestPG17FourReplicaAndScanBottleneckProfile`, 200 Workers, Real 8s MP4s)

| Replicas (`12`-core single host loopback) | Emby + Native Home (`50k×2k`) | Pure-Go CMAF Remux | Continuous Seek (`Progress` + CMAF) |
| ---: | ---: | ---: | ---: |
| **1 Replica** | `31,202.1 rps` (`p50 4.64 ms`) | `27,868.3 rps` (`p50 6.62 ms`) | `46,971.1 rps` (`p50 2.79 ms`, `0` err) |
| **2 Replicas** | `30,339.9 rps` (`p50 5.12 ms`) | `39,117.1 rps` (`p50 4.35 ms`) | **`73,895.3 rps`** (`p50 2.00 ms`, `0` err) |
| **4 Replicas** | **`32,465.4 rps`** (`p50 4.67 ms`) | **`45,167.9 rps`** (`p50 3.44 ms`) | `72,147.4 rps` (`p50 2.06 ms`, `0` err) |
| **4-Node Concurrent `SKIP LOCKED` Cold Scan** (`10k` real 8s MP4s / `4` libs + `pf1:` fingerprint) | **`0.898 s`** (`11,132 files/s`, **`3.27×`** vs 1-node `2.937 s`) | — | — |

### 6C. Real Headless Chromium + `hls.js` Playback & Timeline Continuity E2E Gate

Executed via `./scripts/run-browser-playback-e2e.sh` on `test-env` (ephemeral PG17 + `goby` + built `web/player` + Playwright Chromium `1243`, **zero NAS access**):

| E2E Suite (`4/4 PASS` in `18.8 s`) | Verified Invariants |
| --- | --- |
| **`e2e/playback-timeline.spec.ts` (Test 1 — `6.0 s`)** | Real Chromium `<video>` playback advance, forward seek (`8.5s`) & backward seek (`2.0s`) timeline continuity, `>= 5h` ticket TTL, Read-Your-Writes `resume.position_ms`, zero `/emby/` or `/admin/v1/` calls |
| **`e2e/playback-timeline.spec.ts` (Test 2 — `5.5 s`)** | Forced Tier 3 `window_transcode` (`av1/opus`) on `2.0s` short grid, self-describing multi-rung ABR `master.m3u8` RFC 6381 `CODECS`, random-seek middle segment canonical `seq` + `tfdt` (zero `tfdt=0` cache pollution), `delay_moov` complete `av1C`, real Chromium `hls.js` MSE playback + `8.5s` seek |
| **`e2e/playback-timeline.spec.ts` (Test 3 — `5.9 s`)** | Live video quality switching (`Auto <-> 480p` Tier 3) and live sidecar subtitle switching (`EN SRT -> ZH VTT -> Off`) in real Chromium |
| **`e2e/player-native.spec.ts` (`536 ms`)** | Clean-room standalone native SPA auth with scoped `blob_ticket` artwork delivery (zero `401`/`403`), library browse, detail view, `/media/v1/` CMAF delivery, zero `/emby/` or `/admin/v1/` leakage |

---

## 7. Post-P0–P4 Real AMD Radeon GPU Regression (`homelab-pve`)

Re-verified after completing the full P0–P4 architectural refactoring on `homelab-pve` (`docker-gpu`, Linux `7.0.2-6-pve`, AMD Radeon `radeonsi` `/dev/dri/renderD128`, render GID `993`, **zero NAS access**) inside the latest hardened multi-stage worker OCI image (`deploy/oci/Dockerfile.worker`, `--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, hardened `deploy/oci/seccomp.amd.json` with `ptrace`/`process_vm_readv`/`process_vm_writev` removed, `--user 10001:10001`, `--group-add 993`):

- **Hardened `seccomp.amd.json` + C11 Helper Verification**: Removing `ptrace`, `process_vm_readv`, and `process_vm_writev` introduced zero regressions across VA-API decode/encode, Vulkan `libplacebo` HDR tone-mapping, and the non-blocking C11 `goby-gpu-helper` warm pool (`3/3` E2E suites PASS, `20/20` consecutive warm-pool seeks served by a single resident helper PID `3573` with `0` fallbacks and `0` respawns).
- **Independent Decode + Encode Hardware Micro-Probing (`ProbeHardware`)**: Verified `encode=[h264(8-bit), hevc(10-bit), av1(10-bit)]` and `decode=[h264(8-bit), hevc(10-bit), av1(10-bit)]` independently in **`2.035 s`**, preserving `scale_vaapi=true`, `vk_placebo=true`, and `deint_vaapi=false` (gfx1150 safety).
- **Unified `XDG_CACHE_HOME` Shader Cache & `hvc1` CMAF Tag**: Aligning `WarmupGPUCaches` and `goby-gpu-helper` onto `<cacheDir>/xdg_cache` improved resident warm-pool median TTFS across 4K SDR (`-26 ms`), 4K HDR10 4s grid (`-13 ms`), and 4K HDR10 2s short grid (`-14 ms`), while VA-API HEVC 10-bit CMAF segments (`hvc1` tag) verified cleanly across both SDR and 4K HDR10 tone-mapping.

| AMD Radeon Real Hardware Workload (`homelab-pve`, Hardened Rootless + `seccomp.amd.json`) | Prior Baseline (Section 4) | Post-P0–P4 Verified Result | Delta / Notes |
| --- | ---: | ---: | --- |
| **Startup Real Decode+Encode Probe (`ProbeHardware`)** | `1.176 s` *(encode-only)* | **`2.035 s`** *(encode + decode)* | Real independent decode & encode capability matrix |
| **1080p H.264 → 720p VA-API** *(Warm Pool, `5` seeks, `4s` grid)* | med `246 ms` (`min 240 ms`) | med **`244 ms`** (`min 242 ms`, `avg 245 ms`) | **`1.35×` vs CLI `331 ms`** (`-2 ms` vs prior) |
| **4K HEVC 10-bit SDR → 1080p VA-API** *(Warm Pool, `5` seeks, `4s` grid)* | med `627 ms` (`min 617 ms`) | med **`601 ms`** (`min 590 ms`, `avg 601 ms`) | **`1.16×` vs CLI `697 ms`** (**`-26 ms`** vs prior) |
| **4K HDR10 (PQ) Vulkan `libplacebo` → 1080p SDR** *(Warm Pool, `4s` grid)* | med `756 ms` (`min 586 ms`) | med **`743 ms`** (`min 585 ms`, `avg 714 ms`) | **`1.46×` vs cold CLI `1.084 s`** (**`-13 ms`** vs prior); `YAVG=154.204` |
| **4K HDR10 (PQ) Vulkan `libplacebo` → 1080p SDR** *(Warm Pool, **`2.0s` short grid**)* | med `406 ms` (`min 218 ms`) | med **`392 ms`** (**`min 216 ms`**, `avg 324 ms`) | **`2.76×` vs 4s cold** / **`1.89×` vs 4s resident** (**`-14 ms`** vs prior); `YAVG=154.079` |
| **4K HEVC 10-bit → 1080p HEVC 10-bit (`hvc1` VA-API)** | TTFS `637 ms` / wall `816 ms` | TTFS **`648 ms`** / wall **`826 ms`** | Verified `hvc1` tag, `init=1,438 B`, `2` segments |
| **4K HDR10 (PQ) → 1080p HEVC 10-bit SDR (`hvc1` VA-API)** | TTFS `1,010 ms` / wall `1,328 ms` | TTFS **`910 ms`** / wall **`1,207 ms`** | **`-100 ms` TTFS**, `yuv420p10le`, `bt709` |
| **4-Concurrency Remote `goby-worker` + `segcache` Reuse** | wall `461 ms` (`0` err) | wall **`614 ms`** (`0` err, `8` hits / `3` entries) | Zero leaked FFmpeg processes, zero `429` |

---

## 8. Post-P0 & P1 Architectural Upgrade Benchmarks (`test-env`)

Measured on `test-env` (`12` x86_64 cores, Linux `6.12`, Go `1.27.4`, real `postgres:17-bookworm`, real `ffmpeg 7.1.5`, local `ext4` synthetic fixtures only, **zero NAS access**) after landing:
- **P0-1 (`c6d77faa`)**: Persistent precomputed binary container index (`goby.idx.v1`) with prebuilt `init.mp4` segments, `media_assets.index_blob_key` migration (`0003`), async `build_media_index` jobs, Blob GC protection, and zero-storage-read L2 cold index loading.
- **P0-2 (`034534f8`)**: Object-scoped `b1.` HMAC blob tickets (strict `403` on cross-object replay, `401` on revocation) and unified `mediaplane/imaging` quantized L1/L2 + singleflight service (eliminating duplicate Emby/Plex image resizers).
- **P1-1 (`828757e0`)**: Shared `platform/cluster` consistent-hash ring + circuit breaker, stream-keyed Compute Owner routing (`POST /internal/v1/compute/segment`), and Worker-owned slot admission (zero PostgreSQL `free_slots` write contention).
- **P1-2 (`3da1034f`, `5d3a7717`)**: Pointer-free flat catalog index (`int64Int32Map`, CSR adjacency, `stringArena`, `ngramCSR` + CoW overlay), two-tier progressive memory shedding (Search Tier before Core Tier), 16-shard `userStateCache`, Chunked Bitset `bits.OnesCount64` Euler counting, cached `NextUp` watched series, and bounded top-K zero-alloc search ranking.

### 8A. Four Core Scale Benchmarks (`TestPG17ScaleBenchmarks`, Real 8s AV1+AAC MP4s)

| Workload (`test-env`, real PG17, `0` errors, per-request JSON access logs enabled) | Prior Baseline (Section 6A) | Post-P0 & P1 Measured | Delta / Notes |
| --- | ---: | ---: | --- |
| **1A. 10,000-Item Mixed Cold Scan** (`2.5k` Movies + `7.5k` TV Episodes, real 8s MP4 + `pf1:`) | `2.462 s` (`4,062.4 files/s`) | **`2.131 s`** (**`4,692.6 files/s`**, `native=10,000`) | **`-13.4%` wall time** (includes `build_media_index` job enqueue) |
| **1B. 10,000-Item Warm No-Change Rescan** (`0` changes, `0` probes) | `0.046 – 0.050 s` | **`0.091 s`** (`109,348 files/s`, `0` probes) | Single-pass `os.Root` streaming walk |
| **2A. 50k-Item × 5,000-User Emby Home + Grid Mix** (`100` workers) | `38,690.8 – 76,750.6 rps` | **`49,457.4 rps`** (`p50 1.39 ms`, `p99 8.65 ms`) | Pointer-free compact shard + 16-shard bitset user cache |
| **2B. 50k-Item × 5,000-User Native `/api/v1/home` + CJK Search** (`100` workers) | `13,404.2 – 13,819.9 rps` (`p50 4.73 ms`) | **`23,097.3 rps`** (`p50 3.28 ms`, `p99 18.01 ms`) | **`+67.1%` RPS**, **`-30.7%` p50** (bounded top-K zero-alloc search + `ngramCSR`) |
| **3. 100-Concurrency Pure-Go CMAF Remux Delivery** (`?ticket=`, zero DB RTT) | `42,544.0 – 43,463.8 rps` (`p50 2.29 ms`) | **`49,272.7 rps`** (`p50 1.08 ms`, `p99 7.77 ms`) | **`+13.4%` RPS**, **`2.1×` lower p50** |
| **4. 100-Concurrency Continuous Seek + Go Heap** (`Progress` + CMAF jump) | `65,311.8 – 75,871.2 rps`, **`99.6 MiB` heap** | **`72,900.3 rps`** (`p50 0.89 ms`, `0` err), **`54.7 MiB` heap** | **`-45.1%` `HeapAlloc`** across 50k items + 5k users + 200k playstate rows |

### 8B. 100,000-Item Single-Library Memory Footprint & Microbenchmarks (`test-env` x86_64)

Executed via `TestCatalog100kMemoryFootprint` and `BenchmarkCatalog100kItems10kUsers` on `internal/core/catalog`:

| Metric (`100,000` items in a single library, default `256 MiB` CQRS budget) | Measured Result | Notes |
| --- | ---: | --- |
| **Total Shard Memory Footprint** | **`37.63 MiB`** (`Core = 23.77 MiB`, `Search = 13.86 MiB`) | `Loaded=1, CoreOnly=0, Degraded=0` (default `256 MiB` budget fits `>600k` full items) |
| **`EulerSeriesSummary`** (Chunked Bitset `bits.OnesCount64` range popcount) | **`196.1 ns/op`** (`64 B/op`, `3 allocs/op`) | Replaces sorted `[]int32` binary search & per-shard `eulerCache` |
| **`HomeWarmSeriesCache`** (cached watched series tips on 100k catalog) | **`2,904 ns/op`** (`7,648 B/op`, `15 allocs/op`) | Avoids O(N) full `watchedIDs` scan on `NextUp` |
| **`BrowseLibrary`** (`50`-item page on 100k catalog) | **`5,513 ns/op`** (`15,616 B/op`, `51 allocs/op`) | On-demand `compactItem` materialization |
| **`SearchEN`** (CSR `ngramCSR` + bounded top-K on 100k catalog) | **`40.8 µs/op`** (`3,752 B/op`, `27 allocs/op`) | Zero-pointer CSR inverted index |

### 8C. Regression Gates Re-Verified Post-P0 & P1

- **`./scripts/verify-arch.sh` & `go test -race ./...`**: All 14 `archlint` suites (including `TestOpenAPIRouteCoverage`) and all 31 Go packages pass on both macOS and Linux `test-env`.
- **`TestPG17TwoNodeE2EAndRealFFmpeg`**: PASS (`1.25 s`) on real PostgreSQL 17 (`0003` migration + `build_media_index` enqueue + Tier 2/3 real FFmpeg).
- **`./scripts/run-browser-playback-e2e.sh`**: **4/4** real headless Chromium Playwright E2E specs PASS (`18.8 s`) with per-object signed artwork/subtitle URLs and zero `/emby/` or `/admin/v1/` leakage.

---

## 9. Post-P2 & P3 Real AMD Radeon GPU Verification: Rust Helper + 4s GOP / 500ms Chunked CMAF (`homelab-pve`)

Verified on `homelab-pve` (`/dev/dri/renderD128`, render GID `993`, Debian Trixie FFmpeg `7.1.6`) inside the hardened rootless multi-stage `deploy/oci/Dockerfile.worker` OCI container (`--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges:true`, `--security-opt seccomp=deploy/oci/seccomp.amd.json`, `--user 10001:10001`, `--group-add 993`, **zero NAS access**) running the new memory-safe **Rust `goby-gpu-helper`** (`631 KB` stripped, zero compiler toolchain in runtime image) paired with **P2-1 Progressive Chunked CMAF** (`4.0s` steady-state GOP + `500ms` `moof+mdat` chunks):

- **All 3 Real Hardware Suites PASS (`3/3`)**: `TestAMDGPUHardwareTranscodeAndWorkerE2E` (`6.70 s`, `sched_coalesced=6` across 4 concurrent remote-worker sessions, `0` err), `TestAMDGPU4KHDRToneMapping` (`11.74 s`), and `TestAMDGPUWarmPoolTTFSBenchmark` (`27.12 s`).
- **Single Resident Rust Helper PID (`3585`)**: Served all **20 consecutive hardware seek jobs** with **`0` fallbacks** and **`0` respawns**, producing verified non-blank BT.709 SDR frames (`YMIN=17–20`, `YAVG=154.079–154.204`, `YMAX=228–229`, zero leaked HDR metadata).
- **4s GOP Matches 2s Grid TTFS (`148 ms` vs `148 ms`)**: Decoupling the `4.0s` steady-state GOP from `500ms` progressive chunk flushes achieved **sub-150ms median 4K HDR10 seek TTFS** while restoring the full `4.0s` GOP (cutting steady-state IDR keyframes and segment count in half).

| AMD Radeon Real Hardware Workload (`homelab-pve`, Hardened Rootless + `seccomp.amd.json`) | Prior C11 4s Grid (Section 7) | Prior C11 2s Grid (Section 7) | **Rust Helper + P2-1 4s GOP / 500ms Chunk** | Speedup vs Prior 4s C11 |
| --- | ---: | ---: | ---: | ---: |
| **1080p H.264 → 720p VA-API** (`5` seeks) | med `244 ms` | — | med **`42 ms`** (`min 42 ms`, `avg 44 ms`) | **`5.81×` faster** (`2.96×` vs CLI `126 ms`) |
| **4K HEVC 10-bit SDR → 1080p VA-API** (`5` seeks) | med `601 ms` | — | med **`91 ms`** (`min 91 ms`, `avg 93 ms`) | **`6.60×` faster** (`2.46×` vs CLI `224 ms`) |
| **4K HDR10 (PQ) Vulkan `libplacebo` → 1080p SDR** (`5` seeks) | med `743 ms` | med `392 ms` | med **`148 ms`** (**`min 43 ms`**, `avg 134 ms`) | **`5.02×` vs 4s C11** / **`2.65×` vs 2s C11** |
| **4-Concurrency Remote `goby-worker` + In-Flight Coalescing** | wall `614 ms` | — | wall **`567 ms`** (`0` err, `sched_coalesced=6`, `3` entries) | Zero leaked processes, zero `429` |

---

## 10. Post-Wave 0–4 Scale Benchmarks, Head-to-Head Official Emby `4.10.3.0` Comparison & Dual-Socket Rust GPU Verification

Measured on `test-env` (`12` x86_64 CPU cores, Linux `6.12`, Go `1.27.4`, real `postgres:17-bookworm`, real `ffmpeg 7.1.5`, local `ext4` synthetic fixtures only, **zero NAS access**, **zero GPU load on `homelab-pve`**) after landing all 5 refactoring waves (Wave 0–4, migrations `0001`–`0010`, `main` `da295c50`).

### 10A. Four Core Scale Benchmarks (`TestPG17ScaleBenchmarks`, Real 8s AV1+AAC MP4s)

| Workload (`test-env`, real PG17, `0` errors, per-request JSON access logs enabled) | Post-P0 & P1 Baseline (Section 8A) | **Post-Wave 0–4 Measured** | Delta / Notes |
| --- | ---: | ---: | --- |
| **1A. 10,000-Item Mixed Cold Scan** (`2.5k` Movies + `7.5k` TV Episodes, real 8s MP4 + `pf1:` + `sidecar_digest`) | `2.131 s` (`4,692.6 files/s`) | **`2.409 s`** (**`4,151.2 files/s`**, `native=10,000`, `fallback=0`) | 100% pure-Go probing with `sidecar_digest` + `0001`–`0010` schema |
| **1B. 10,000-Item Warm No-Change Rescan** (`0` changes, `0` probes) | `0.091 s` (`109,348 files/s`) | **`0.071 s`** (**`139,985 files/s`**, `0` probes) | **`+28.0%` faster** warm scan |
| **2A. 50k-Item × 5,000-User Emby Home + Grid Mix** (`100` workers) | `49,457.4 rps` (`p50 1.39 ms`, `p99 8.65 ms`) | **`47,615.2 rps`** (`p50 1.34 ms`, `p99 8.85 ms`) | Unified 4-tier memory budget + per-library bitsets + `deltaOverlay` |
| **2B. 50k-Item × 5,000-User Native `/api/v1/home` + CJK Search** (`100` workers) | `23,097.3 rps` (`p50 3.28 ms`, `p99 18.01 ms`) | **`24,851.8 rps`** (`p50 3.14 ms`, **`p99 15.11 ms`**) | **`+7.6%` RPS**, **`-16.1%` p99** |
| **3. 100-Concurrency Pure-Go CMAF Remux Delivery** (`?ticket=` + `PlaybackGrant` + `auth_gen`) | `49,272.7 rps` (`p50 1.08 ms`, `p99 7.77 ms`) | **`70,187.1 rps`** (**`p50 0.92 ms`**, **`p99 5.75 ms`**) | **`+42.4%` RPS**, **`-26.0%` p99** (64-shard zero-copy `RingStore`) |
| **4. 100-Concurrency Continuous Seek + Go Heap** (`Progress` + CMAF jump) | `72,900.3 rps` (`p50 0.89 ms`), `54.7 MiB` heap | **`89,286.0 rps`** (**`p50 0.77 ms`**, **`p99 5.48 ms`**, `0` err), **`46.5 MiB` heap** | **`+22.5%` RPS**, **`-15.0%` `HeapAlloc`** across 50k items + 5k users |

### 10B. 100,000-Item CQRS Microbenchmarks & Real Browser E2E (`test-env`)

- **100k Single-Library Footprint (`TestCatalog100kMemoryFootprint`)**: **`37.63 MiB`** (`Core = 23.77 MiB`, `Search = 13.86 MiB`, `Loaded=1, CoreOnly=0, Degraded=0`).
- **Microbenchmarks (`BenchmarkCatalog100kItems10kUsers`)**: `EulerSeriesSummary` **`260.8 ns/op`** (`80 B/op`), `HomeWarmSeriesCache` **`4.14 µs/op`**, `BrowseLibrary` **`5.39 µs/op`**, `SearchSingleChar100k` **`6.91 µs/op`** (O(log N + K) prefix lookup replacing 100k linear scan), `SearchEN` **`61.46 µs/op`**, `SearchFuzzyCommonBigrams100k` **`514.4 µs/op`** (bounded high-frequency bigrams).
- **Real Headless Chromium + `hls.js` Playback E2E (`./scripts/run-browser-playback-e2e.sh`)**: **4/4 PASS** in **`18.6 s`** (verifying track-decoupled Tier 3 HLS random-seek continuity, live quality switching `Auto <-> 480p`, live sidecar subtitle switching `EN SRT -> ZH VTT -> Off`, and standalone native SPA with zero `/emby/` or `/admin/v1/` calls).

### 10C. Head-to-Head Benchmark: Goby (Post-Wave 0–4) vs. Official Emby Server `4.10.3.0` (`test-env`, CPU/ext4 Only)

Measured sequentially on the identical idle `test-env` host (`12` cores, Linux `6.12`, local `ext4`, **zero NAS access**, **zero GPU transcode**), over **2,000 distinct real 1080p 24fps AV1+AAC MP4 movies** (`~3.01 MB` each, `~6 GB` total), using the exact same 100-concurrency Go Emby HTTP/1.1 load generator (`5 s` per workload after `500 ms` warmup, `0` errors), direct loopback (`127.0.0.1:8096`, Emby `--network host`), and internet metadata fetchers disabled on both servers:

| Workload (`test-env`, 2,000 real 1080p MP4 movies, 100 workers, `0` errors) | Official Emby `4.10.3.0` | **Goby (Post-Wave 0–4) + PG17** | Goby vs. Official Emby |
| --- | ---: | ---: | ---: |
| **Cold Scan (`2,000` real 1080p MP4 files)** | `19.328 s` (`103.5 files/s`) | **`0.875 s`** (**`2,284.8 files/s`**, `2,000/2,000` native) | **`22.1×` faster** |
| **Warm No-Change Rescan (`2,000` files)** | `461.8 ms` | **`88.1 ms`** | **`5.2×` faster** |
| **Home + Paginated Grid Browse** (`Views` + `Latest` + `Resume` + `Items`) | `1,456.0 rps` (`p50 64.22 ms`, `p99 125.61 ms`) | **`34,527.0 rps`** (**`p50 1.06 ms`**, **`p99 17.43 ms`**) | **`23.7×` RPS** (`60.6×` lower p50) |
| **`PlaybackInfo` Negotiation** (`POST /emby/Items/{id}/PlaybackInfo`) | `5,959.1 rps` (`p50 15.86 ms`, `p99 29.73 ms`) | **`72,788.0 rps`** (**`p50 0.67 ms`**, **`p99 7.61 ms`**) | **`12.2×` RPS** (`23.7×` lower p50) |
| **Direct Stream 64 KiB Range 206** (`sendfile(2)` zero-copy) | `6,167.2 rps` (`p50 15.70 ms`, `p99 30.75 ms`) | **`74,028.8 rps`** (**`p50 0.75 ms`**, **`p99 7.34 ms`**) | **`12.0×` RPS** (`20.9×` lower p50) |
| **Continuous Seek** (`50% Progress` + `50% Range 206`) | `3,833.3 rps` (`p50 25.24 ms`, `p99 46.99 ms`) | **`73,461.2 rps`** (**`p50 0.80 ms`**, **`p99 6.47 ms`**) | **`19.2×` RPS** (`31.6×` lower p50) |
| **Peak CPU Utilization** | `615.5%` (single process) | **`303.0%`** (`goby`) + `37.0%` (`pg17`) = **`340.0%`** | **`-44.8%` total CPU** at `12×–23.7×` RPS |
| **Post-Load Memory Footprint (RSS)** | `244.1 MiB` (Emby + SQLite) | **`44.0 MiB`** (`goby`) + `87.5 MiB` (`pg17`) = **`131.5 MiB`** | **`-46.1%` total RSS** (`goby` is `1/5.5` of Emby) |

### 10D. Targeted Single-Run Dual-Socket Rust GPU Helper Verification (`homelab-pve`)

Verified on `homelab-pve` (`/dev/dri/renderD128`, render GID `993`, hardened `--read-only` + `seccomp.amd.json` + non-root `10001:10001`, **zero NAS access**) for the Wave 2 dual Unix Domain Socket (`--ctrl-sock` / `--data-sock`) Rust `goby-gpu-helper` with `stream_key`-scoped `AVFilterGraph` reuse and static IDR decode probes (now detecting `vp9` 10-bit hardware decode alongside H.264/HEVC/AV1):

- **All 3 Suites PASS (`3/3`)**: single resident Rust helper PID (`918`) served all 20 consecutive seeks across 4 distinct `StreamKey`s with **`0` fallbacks** and **`0` respawns** (`YAVG=154.204`, zero leaked HDR metadata).
- **1080p H.264 → 720p VA-API**: med **`48 ms`** (`3.01×` vs CLI `145 ms`).
- **4K HEVC 10-bit SDR → 1080p VA-API**: med **`95 ms`** (`2.50×` vs CLI `238 ms`).
- **4K HDR10 (PQ) Vulkan `libplacebo` → 1080p SDR (`4s` grid, same-stream `StreamKey`)**: med **`150 ms`** (**`min 42 ms`**, `avg 131 ms`, **`3.07×` vs cold CLI `461 ms`** / **`2.69×` vs warm CLI `404 ms`**).
- **4K HDR10 (PQ) (`2s` short grid, same-stream `StreamKey`)**: med **`149 ms`** (**`min 42 ms`**, **`3.10×` vs cold CLI**).

---

## 11. Tantivy Search, PG17 Schema Diet, Go NextUp Rollups & End-to-End `mediaframe.v1` Delivery (2026-12)

Measured on `test-env` (`12` x86_64 CPU cores, real `postgres:17-alpine`, local `ext4` synthetic fixtures only, **zero NAS access**) after landing Tantivy search, PG17 schema diet, Go-maintained NextUp rollups, and end-to-end `mediaframe.v1` delivery.

### 11A. Tantivy 10k-Item Search vs. PG17 & Schema Diet Invariants

Verified via `TestPG17Tantivy10kLatencyComparison` and `TestPG17GoMaintainedNextUpRollups` (Tantivy 10k-item cold index build: **`171 ms`**; PG17 schema invariants: `playstate_triggers=0`, `legacy_search_tables=0`, `has_search_seq=1`):

| Workload (`10,000` items, real `postgres:17-alpine`) | PG17 SQL | **Tantivy + Hydrate** | Speedup |
| --- | ---: | ---: | ---: |
| **Multi-facet + RBAC + Unwatched + Deep Page** (`total=1,485`) | `4.85 ms` | **`1.53 ms`** | **`3.2×`** |
| **4-Char CJK + RBAC Search** | `6.40 ms` | **`1.07 ms`** | **`6.0×`** |

### 11B. Native `mediaframe.v1` Streaming, Continuous Scrub & Warm Playback (`test-env`, Software x264)

Measured on `/media/v1/assets/{assetId}/stream` with 720p MKV software x264 fixtures (`GOBY_WARM_POOL_SIZE=4` for concurrent seek):

| Workload (`test-env`, software x264, `0` errors) | Measured Result | Footprint / Notes |
| --- | ---: | --- |
| **Cold TTFS: Legacy HLS vs. Native `mediaframe.v1`** | `70.0 ms` (`4` RTTs) → **`44.3 ms`** (`1` RTT, **`-36.7%`**) | First `PART` `68,949 B` |
| **16-User Concurrent Continuous Seek Scrubbing (4×1 single-session helpers)** (`80` seeks across `0..56s`, `GOBY_WARM_POOL_SIZE=4`) | **`80/80` OK**, wall **`1.60 s`**, all `p50=145.0 ms` / `p95=773.0 ms` / `p99=1104.8 ms` | `6` total helper OS procs (`4` interactive + `2` bg); cold (`n=70`) `p50=173.4 ms`, warm (`n=10`) `p50=7.1 ms`; post-burst RSS `goby` `306.6 MiB` / `postgres:17` `48.93 MiB`, idle CPU `0.00%` |
| **16-User Concurrent Continuous Seek Scrubbing (Phase 4 1×4 multi-session shared helper)** (`80` seeks, `GOBY_WARM_POOL_SIZE=4`, `GOBY_HELPER_SESSIONS=4`) | **`80/80` OK**, wall **`2.26 s`**, all `p50=189.1 ms` / `p95=805.8 ms` / `p99=1026.8 ms` | **`2` total helper OS procs** (`1×4` interactive + `1×4` bg, **`-67%` procs / `-75%` GPU contexts**); warm (`n=4`) `p50=7.0 ms` / `p95=8.9 ms`; post-burst RSS **`goby` `226 MiB` (`-26.3%`)** / `postgres:17` `52.01 MiB`, idle CPU `0.00%` |
| **Single-User `20×` Rapid Sequential Scrub (4×1 vs. Phase 4 1×4)** | `0.92 s` (`p50=4.2 ms`, `p95=351.8 ms`) → **`0.49 s`** (**`p50=3.0 ms`**, **`p95=294.2 ms`**) | **`20/20` OK**, **`-47%` wall**; zero errors under rapid seek cancel/restart |
| **32-User Concurrent Warm Playback** (`160` full `mediaframe.v1` stream reads) | **`160/160` OK**, `p50=7.6 ms` / `p95=34.4 ms` / `p99=40.6 ms`, **`7.0 MB/s`** | Post-burst RSS `goby` `182.1 MiB` / `postgres:17` `61.24 MiB` |

### 11C. `web/player` Native MSE / ManagedMediaSource Bundle Diet

After removing `hls.js` in favor of native `mediaframe.v1` MSE / `ManagedMediaSource` delivery:

| Asset (`web/player` production build) | Before (`hls.js`) | After (Native `mediaframe.v1`) | Delta / Notes |
| --- | ---: | ---: | --- |
| **Main Bundle (raw / gzip)** | `872.71 kB` / `267.50 kB` | **`295.41 kB`** / **`88.42 kB`** | **`-66%`**; `0` Vite warnings, `0` npm vulnerabilities |

---

## 12. Head-to-Head Re-Benchmark: Latest Goby (Tantivy + PG17 + `mediaframe.v1` + Phase 4 1×4) vs. Official Emby Server `4.10.3.0` (2026-12)

Measured sequentially on the identical idle `test-env` host (`12` x86_64 CPU cores, Linux `6.12`, `15 GiB` RAM, local `ext4`, **zero NAS access**, `--network host` loopback) over **2,000 real 1080p MP4 movies** (75% EN + 25% CJK titles) plus a **60s 720p MPEG-4 MKV** transcode fixture, using the exact same 100-concurrency Go HTTP/1.1 load generator (`5 s` per workload after `500 ms` warmup, **`0` errors** on both servers) with internet metadata fetchers disabled on both servers.

Profiling during this run uncovered and eliminated two post-Wave-3 hotspots before capturing the final numbers:
1. `cmd/goby-search` `GridSegmentCollector::collect` previously called `BytesColumn::ord_to_bytes` + heap-allocated `String` for every matching document on `SortBy=SortName`; switching per-segment top-K pruning to raw lexicographic `u64` ordinals (`ord_to_bytes` resolved only for the top `keep_k` winners in `harvest()`) lifted `home_grid_browse` **`10.0×`** (`517.9 → 5,158.8 rps`, p99 `542.46 → 57.30 ms`).
2. `catalog.Service.GetDetailStatic` skipped unused per-user `user_item_state` PG lookups on `PlaybackInfo` and Emby stream handlers (preserving strict RBAC on `DetailCache` hits), lifting `playback_info` / `direct_range_206` / `continuous_seek` **`2.4× – 3.6×`** and cutting PG17 average CPU by **`-77.6%`** (`250.2% → 56.0%`).

| Workload (`test-env` 12 cores, `2,000` real 1080p MP4 movies, `100` workers, `0` errors) | Official Emby `4.10.3.0` | **Latest Goby + PG17 + Tantivy** | Goby vs. Official Emby |
| --- | ---: | ---: | --- |
| **Cold Scan (`2,000` real 1080p MP4 files)** | `21.231 s` (`94.2 files/s`) | **`0.842 s`** (`2,375 files/s`; all async bg jobs `9.142 s`) | **`25.2×` faster** (`2.32×` incl. all async bg jobs) |
| **Warm No-Change Rescan (`2,000` files)** | `1,302.3 ms` | **`63.1 ms`** | **`20.6×` faster** |
| **Cold Software Transcode TTFS** (`60s` 720p MKV → H.264/AAC) | `392.1 ms` (HLS, `309 KB` TS seg) | **`51.4 ms`** (Native `mediaframe.v1`, `68.9 KB` first PART) | **`7.6×` faster** |
| **Home + Paginated Grid Browse** (`Views` + `Latest` + `Resume` + `Items?SortBy=SortName`) | `1,439.2 rps` (`p50 63.26 ms`, `p99 129.76 ms`) | **`5,158.8 rps`** (**`p50 3.97 ms`**, **`p99 57.30 ms`**) | **`3.6×` RPS** (`15.9×` lower p50) |
| **Mixed EN + CJK Search** (`SearchTerm`, 4 EN + 4 CJK terms) | `3,520.1 rps` (`p50 26.77 ms`, `p99 49.94 ms`) | **`6,669.9 rps`** (**`p50 14.75 ms`**, **`p99 22.95 ms`**) | **`1.9×` RPS** (`2.2×` lower p99) |
| **`PlaybackInfo` Negotiation** (`POST /emby/Items/{id}/PlaybackInfo`) | `5,368.0 rps` (`p50 17.33 ms`, `p99 34.82 ms`) | **`50,314.9 rps`** (**`p50 1.42 ms`**, **`p99 8.93 ms`**) | **`9.4×` RPS** (`12.2×` lower p50) |
| **Direct Stream 64 KiB Range 206** (`GET /emby/Videos/{id}/stream.mp4`) | `5,463.3 rps` (`p50 17.84 ms`, `p99 37.88 ms`) | **`51,030.5 rps`** (**`p50 1.36 ms`**, **`p99 8.83 ms`**) | **`9.3×` RPS** (`13.1×` lower p50) |
| **Continuous Seek** (`50% Progress` + `50% Range 206`) | `1,318.8 rps` (`p50 24.94 ms`, `p99 345.70 ms`) | **`51,723.4 rps`** (**`p50 1.26 ms`**, **`p99 8.85 ms`**) | **`39.2×` RPS** (`39.1×` lower p99; zero SQLite lock) |
| **CPU Utilization (100-worker saturation)** | `304.2%` avg / `749.1%` peak | `493.8%` (`goby`) + `56.0%` (`pg17`) avg | **~`2× – 12×` higher RPS per CPU core** (`pg17` stays at `56%` avg) |
| **Post-Load Memory Footprint (RSS)** | `271.1 MiB` (Emby + SQLite) | **`188.1 MiB`** (`goby` + Tantivy + 2 warm helpers) + `153.6 MiB` (`pg17`) | App RSS **`-30.6%`**; combined `+70.6 MiB` includes PG17 + resident Rust search & warm media helpers |

---

## 13. Post-RFC v3.0 Orthogonal Convergence Benchmarks & Deep-Grid K-Way Selection (`test-env`, 2026-12-13)

Measured on `test-env` (`12` x86_64 CPU cores, Linux `6.12`, Go `1.27.4`, real `postgres:17-bookworm`, local `ext4` synthetic fixtures only, **zero NAS access**) after landing RFC v3.0 Waves 0–4 (`1 Process = 1 Session` isolation, squashed `0001_baseline.sql` without `search_text`, transactional `search_outbox` + `pg_snapshot_xmin()` fence, verbatim `mediaframe.v1` `SegmentBundle`, 4s segmented progressive pull MSE player, unified `wshub`, embedded UI 2-container OCI image, and `goby-search` O(N) + k-way order-statistic deep-grid selection).

### 13A. Core Scale Benchmarks (`TestPG17ScaleBenchmarks` & `TestPG17Tantivy10kLatencyComparison`)

| Workload (`test-env`, real PG17, `0` errors) | Prior v2.0 Wave 0–4 Baseline | **RFC v3.0 Measured** | Delta / Notes |
| --- | ---: | ---: | --- |
| **1A. 10,000-Item Mixed Cold Scan** (`2.5k` Movies + `7.5k` TV Episodes, real MP4 + `pf1:` + `search_outbox`) | `2.409 s` (`4,151.2 files/s`) | **`1.440 s`** (**`6,944.8 files/s`**, `10,000/10,000` native) | **`+67.3%` faster** (`-40.2%` wall) after schema diet & dropping `search_text` |
| **1B. 10,000-Item Warm No-Change Rescan** (`0` changes, `0` probes) | `0.071 s` (`139,985 files/s`) | **`0.069 s`** (**`145,124 files/s`**, `0` probes) | **`+3.7%` faster** |
| **2T-A. Tantivy 10k Multi-Facet + RBAC + Unwatched + Deep Page** (`total=1,485`) | `1.53 ms` (vs PG `4.85 ms`) | **`1.52 ms`** (vs PG `4.71 ms`, cold build `200 ms`) | **`3.1×` faster** than PG with `search_outbox` + `Arc` `exclude_ids` |
| **2T-B. Tantivy 10k 4-Char CJK + RBAC Search** | `1.07 ms` (vs PG `6.40 ms`) | **`1.26 ms`** (vs PG `5.55 ms`) | **`4.4×` faster** than PG with word-level prefixes & accented Latin parity |
| **3. 100-Concurrency Pure-Go CMAF Remux Delivery** (`?ticket=`, zero DB RTT) | `70,187.1 rps` (`p50 0.92 ms`) | **`76,070.4 rps`** (**`p50 0.94 ms`**, **`p99 6.09 ms`**) | **`+8.4%` RPS** |
| **4. 100-Concurrency Continuous Seek + Go Heap** (`Progress` + CMAF jump) | `89,286 rps`, `46.5 MiB` heap | **`72,807.5 rps`** (`p50 0.80 ms`, `p99 6.41 ms`, **`0` err**), **`26.3 MiB` heap** | **`-43.4%` `HeapAlloc`** across 50k items + 5k users + 200k playstate rows |

### 13B. 50,000-Item × 100-User × 100,000-Playstate Containerized Scale Benchmark (`Wave 4 OCI` + Real Tantivy, 64 Workers)

Profiling `W2_DEEP_GRID` (`offset=40,000, limit=50`) during this run exposed `GridSegmentCollector::harvest()` resolving `BytesColumn::ord_to_bytes()` + heap `String` for all `40,050` entries per segment. Replacing eager `harvest()` string materialization with flat deep collection + single-segment `select_nth_unstable_by` + multi-segment O(S·log²N) k-way order-statistic selection lifted deep-grid and mixed RW throughput by **`39× – 43×`**:

| Workload (`50,000` items × `100` users × `100k` playstates, `64` workers, `5 s`, `0` errors) | Before K-Way Selection | **After K-Way Selection (RFC v3.0)** | Speedup / Notes |
| --- | ---: | ---: | --- |
| **Single-Query Deep Grid (`offset=40000, limit=50`)** | `329.85 ms` | **`9.61 ms`** | **`34.3×` faster** |
| **`GOBY_NAT_W1_HOME`** (Native Home) | `4,582.3 rps` (`p99 25.3 ms`) | **`4,567.3 rps`** (`p50 13.2 ms`, `p99 26.2 ms`) | Consistent |
| **`GOBY_EMBY_W1_HOME_RESUME`** (Emby Home/Resume) | `4,709.7 rps` (`p99 24.5 ms`) | **`4,681.8 rps`** (`p50 13.0 ms`, `p99 24.9 ms`) | Consistent |
| **`GOBY_NAT_W2_DEEP_GRID`** (`offset=40000`) | `19.6 rps` (`p99 3,486.3 ms`) | **`845.8 rps`** (`p50 75.0 ms`, **`p99 86.6 ms`**) | **`43.2×` RPS** (`40.3×` lower p99) |
| **`GOBY_EMBY_W2_DEEP_GRID`** (`offset=40000`) | `19.8 rps` (`p99 3,412.0 ms`) | **`799.4 rps`** (`p50 79.4 ms`, **`p99 86.9 ms`**) | **`40.4×` RPS** (`39.3×` lower p99) |
| **`GOBY_NAT_W3_SEARCH_CJK`** (50k CJK Search) | `4,122.5 rps` (`p99 23.1 ms`) | **`4,088.0 rps`** (`p50 15.5 ms`, `p99 23.6 ms`) | `2.96 ms` single-query |
| **`GOBY_NAT_W4_SEARCH_EN`** (50k EN Search) | `4,055.7 rps` (`p99 23.7 ms`) | **`3,944.5 rps`** (`p50 16.0 ms`, `p99 27.0 ms`) | `3.14 ms` single-query |
| **`GOBY_NAT_W5_MIXED_RW`** (Browse + Search + Write) | `67.3 rps` (`p99 2,611.0 ms`) | **`2,711.6 rps`** (`p50 16.2 ms`, **`p99 74.1 ms`**) | **`40.3×` RPS** (`35.2×` lower p99) |
| **`GOBY_EMBY_W5_MIXED_RW`** (Emby Mixed RW) | `66.5 rps` (`p99 2,700.5 ms`) | **`2,582.2 rps`** (`p50 16.2 ms`, **`p99 81.3 ms`**) | **`38.8×` RPS** (`33.2×` lower p99) |
| **`GOBY_NAT_SUBSTR_CJK` / `SUBSTR_EN`** | `4,141.9 / 4,135.3 rps` | **`4,205.0 / 4,182.2 rps`** (`p50 15.1 ms`, `p99 23.1 ms`) | `~2.0 ms` single-query |
| **Post-Load Container Memory** | PG `283.6 MiB` / Goby `325.7 MiB` | PG **`291.7 MiB`** / Goby **`295.3 MiB`** (`-9.3%` RSS) | Idle CPU `0.02%` |

### 13C. Real Chromium Playwright E2E Gate on Hardened 2-Container Wave 4 OCI Stack

- **`web/player` (`6/6 PASS`, `0` page errors)**: `player-native.spec.ts`, `playback-timeline.spec.ts` (3 specs incl. canonical `CHUNKED_SEQUENCE_STRIDE = 64` Tier 3 random-seek continuity), `native-mediaframe-mse.spec.ts` (4s segmented progressive pull, `hls_m3u8=0`, ABR & dual-audio hot-switch), and `ws-realtime-sync.spec.ts` (dual-tab `/api/v1/events` sync & remote revocation).
- **`web/admin` (`1/1 PASS`, `846 ms`)**: `setup-and-admin.spec.ts` against embedded `/admin/` + live `goby-worker` container (`Dockerfile.worker`, `GOBY_WORKER_HELPER_SESSIONS=1`), verifying First-Run Setup Wizard, `/api/v1/events` WS (`101`), active worker fleet, scan trigger (`202`), RBAC user creation (`201`), and zero `/emby/` requests.

---

## 14. Head-to-Head Final Comparison: Goby RFC v3.0 (`5b6a1e11`) vs. Official Emby Server `4.10.3.0` (`test-env`, 2026-12-13)

Measured sequentially on the identical idle `test-env` host (`12` x86_64 CPU cores, Linux `6.12`, `15.26 GiB` RAM, local `ext4`, **zero NAS access**, `--network host` loopback) with internet metadata fetchers disabled on both servers and **`0` errors** across all workloads.

### 14A. 2,000-Movie Real 1080p MP4 Corpus (75% EN + 25% CJK, 100 Workers) + 60s 720p MKV Cold Software Transcode

| Workload (`test-env` 12 cores, `2,000` real 1080p MP4 movies, `100` workers, `0` errors) | Official Emby `4.10.3.0` | **Goby RFC v3.0 (`5b6a1e11`) + PG17 + Tantivy** | Goby vs. Official Emby |
| --- | ---: | ---: | --- |
| **Cold Scan (`2,000` real 1080p MP4 files)** | `20.299 s` (`98.5 files/s`) | **`0.268 s`** (**`7,457.9 files/s`**) | **`75.7×` faster** |
| **Warm No-Change Rescan (`2,000` files)** | `58.7 ms` | **`27.3 ms`** | **`2.15×` faster** |
| **Cold Software Transcode TTFS** (`60s` 720p MPEG-4 MKV → H.264/AAC) | `427.0 ms` (HLS, `1.17 MB` first TS seg) | **`95.4 ms`** (`mediaframe.v1`, `146 KB` first PART) | **`4.48×` faster** |
| **Home + Paginated Grid Browse** (`Views` + `Latest` + `Resume` + `Items?SortBy=SortName`) | `1,165.8 rps` (`p50 73.75 ms`, `p99 247.77 ms`) | **`15,174.9 rps`** (**`p50 5.95 ms`**, **`p99 19.88 ms`**) | **`13.0×` RPS** (`12.4×` lower p50, `12.5×` lower p99) |
| **Mixed EN + CJK Search** (`SearchTerm`, 4 EN + 4 CJK terms) | `3,344.4 rps` (`p50 27.86 ms`, `p99 52.86 ms`) | **`7,838.6 rps`** (**`p50 12.09 ms`**, **`p99 32.53 ms`**) | **`2.34×` RPS** (`2.3×` lower p50) |
| **`PlaybackInfo` Negotiation** (`POST /emby/Items/{id}/PlaybackInfo`) | `5,671.5 rps` (`p50 16.85 ms`, `p99 34.17 ms`) | **`26,308.2 rps`** (**`p50 3.54 ms`**, **`p99 9.26 ms`**) | **`4.64×` RPS** (`4.8×` lower p50) |
| **Direct Stream 64 KiB Range 206** (`sendfile(2)` zero-copy) | `5,708.8 rps` (`p50 16.97 ms`, `p99 32.80 ms`) | **`47,223.0 rps`** (**`p50 1.36 ms`**, **`p99 9.14 ms`**) | **`8.27×` RPS** (`12.5×` lower p50) |
| **Continuous Seek** (`50% Progress` + `50% Range 206`) | `3,599.4 rps` (`p50 26.52 ms`, `p99 55.62 ms`) | **`76,397.4 rps`** (**`p50 0.74 ms`**, **`p99 6.87 ms`**) | **`21.2×` RPS** (`35.8×` lower p50) |
| **CPU Utilization (100-worker saturation)** | `420.7%` avg / `785.6%` peak | `384.9%` (`goby`) + `133.2%` (`pg17`) = `518.1%` avg | **`2× – 17×` higher RPS per CPU core** |
| **Post-Load Memory Footprint (RSS)** | `261.1 MiB` (Emby + SQLite) | `278.3 MiB` (`goby` + Tantivy + 6 isolated `1:1` helpers) + `194.1 MiB` (`pg17`) | Trades `+211 MiB` for `1:1` fault isolation & PG17 truth |

### 14B. 2,000 Simultaneous Active Users — Concurrent Playback & Continuous Mid-Playback Seek

Provisioned **2,000 distinct registered users** (`u0001..u2000`) with real authenticated sessions over **200 real 30s 1080p MP4 movies** (`22.9 MB` each, local `ext4`, `ulimit -n 65535`). All **2,000 goroutines (1 per active user)** executed simultaneously across three phases: (1) simultaneous playback start storm (`PlaybackInfo` → `Sessions/Playing` → initial `Range 206`), (2) `12 s` sustained concurrent streaming + mid-playback seeking (`Progress` at random position + immediate new-offset `Range 206`), and (3) simultaneous playback stop (`Sessions/Playing/Stopped`).

| 2,000 Simultaneous Users Benchmark (`test-env` 12 cores, `200` × `22.9 MB` 1080p MP4s, `0` errors) | Official Emby `4.10.3.0` | **Goby RFC v3.0 (`5b6a1e11`) + PG17** | Goby vs. Official Emby |
| --- | ---: | ---: | --- |
| **Phase 1: 2,000-User Simultaneous Playback Start Storm** | wall `3.774 s` (`p50 3,562.7 ms`, `p99 3,769.1 ms`) | wall **`0.289 s`** (**`p50 254.4 ms`**, **`p99 284.2 ms`**) | **`13.1×` faster** (`14.0×` lower p50) |
| **Phase 2: Total Sustained HTTP Throughput (`12 s`, 2k active users)** | `3,326.4 rps` (`41,948` reqs) | **`85,371.6 rps`** (**`1,029,715` reqs**) | **`25.7×` RPS** |
| **Phase 2: Media Stream 64 KiB Range 206** | `2,227.9 rps` (`p50 621.43 ms`, `p99 967.84 ms`) | **`56,935.0 rps`** (**`p50 9.73 ms`**, **`p99 163.33 ms`**) | **`25.6×` RPS** (`63.9×` lower p50) |
| **Phase 2: Mid-Playback Seek `Progress` Report** | `1,098.5 rps` (`p50 542.65 ms`, `p99 851.74 ms`) | **`28,436.6 rps`** (**`p50 9.94 ms`**, **`p99 163.97 ms`**) | **`25.9×` RPS** (`54.6×` lower p50) |
| **Phase 2: End-to-End Mid-Playback Seek RTT (`Progress` + `206` jump)** | `1,098.5 seeks/s` (`p50 1,140.87 ms`, `p99 1,579.03 ms`) | **`28,436.6 seeks/s`** (**`p50 26.48 ms`**, **`p99 225.68 ms`**) | **`25.9×` seeks/s** (`43.1×` lower p50) |
| **Phase 3: 2,000-User Simultaneous `Stopped` Flush** | `0.312 s` (`p50 299.0 ms`, async SQLite) | `2.204 s` (`p50 1,323.9 ms`, `0` err; full ACID PG17 tx + audit + locked rollup) | Strong ACID durability under 2k stop storm |
| **CPU Utilization (2,000 active users)** | `317.5%` avg / `581.3%` peak | `402.4%` (`goby`) + **`16.7%` (`pg17`)** / **`562.2%` peak** | **`-3.3%` lower peak CPU** at **`25.7×` throughput** (`pg17` at `16.7%`) |
| **Post-Load Memory Footprint (RSS, 2,000 active users)** | `523.8 MiB` (Emby + SQLite) | **`277.6 MiB`** (`goby`) + `199.4 MiB` (`pg17`) = **`477.0 MiB`** | **`-8.9%` lower total RSS** (`goby` alone is `53%` of Emby) |

#### Live Memory Profile Across All 2,000-User Phases (`400 ms` `docker stats` sampling)

| Phase (`2,000` simultaneous active users) | Official Emby `4.10.3.0` | **Goby Container** *(Go + Tantivy + 6× `1:1` helpers)* | **PG17 Container** | **Goby + PG17 Combined** | Combined vs. Official Emby |
| --- | ---: | ---: | ---: | ---: | ---: |
| **Pre-Load** *(2,000 sessions ready, idle)* | `202.7 MiB` | `129.2 MiB` | `88.3 MiB` | `217.5 MiB` | `+7.3%` |
| **Phase 1 Peak** *(2,000-user start storm)* | `362.6 MiB` | `249.4 MiB` | `150.5 MiB` | `399.9 MiB` | `+10.3%` |
| **Phase 2 Sustained Avg** *(2k play + seek)* | `525.6 MiB` | **`288.3 MiB`** | `150.9 MiB` | **`439.2 MiB`** | **`-16.4%` (`-86.4 MiB`)** |
| **Phase 2 Sustained Peak** *(2k play + seek)* | `545.9 MiB` | **`298.4 MiB`** | `151.4 MiB` | **`449.3 MiB`** | **`-17.7%` (`-96.6 MiB`)** |
| **Phase 3 Peak** *(2,000 simultaneous `Stopped`)* | `535.9 MiB` | `285.2 MiB` | `198.9 MiB` | `484.1 MiB` | **`-9.7%` (`-51.8 MiB`)** |
| **Post-Load** *(1 s after stop)* | `535.8 MiB` | **`284.6 MiB`** | `199.6 MiB` | **`484.2 MiB`** | **`-9.6%` (`-51.6 MiB`)** |

*Goby internal Go runtime metrics 1 s post-load (`/admin/v1/metrics`): `goby_go_goroutines = 64` (zero leaked goroutines/connections), `goby_go_heap_alloc_bytes = 55.8 MiB`, `goby_go_memory_total_bytes = 159.3 MiB`, `goby_go_gc_cycles_total = 266`.*

### 14C. Single-Node Idle & 2,000-User Memory Footprint Optimization (`5301f0fc`, `compose.single-node.yaml`)

Following the RFC v3.0 `1:1` helper isolation rollout, four zero-TTFS-regression memory optimizations were added in `5301f0fc`: elastic `gpupool` reaping (`bgPool` `MinWarmProcs=0` / `60 s` scale-to-zero; `warmPool` `MinWarmProcs=1` / `5 m` reap), lazy & `60 s` idle-dropped Tantivy `IndexWriter` (`16 MiB` default writer heap + Linux `malloc_trim(0)`), `pgxpool` idle reclaim (`MinConns=0`, `MaxConnIdleTime=2m`), and single-node `compose.single-node.yaml` defaults (`GOMEMLIMIT=384MiB`, PG17 `shared_buffers=64MB`, `work_mem=2MB`, `max_connections=64`, `GOBY_PG_FG_CONNS=20`, `GOBY_PG_BG_CONNS=8`).

Measured on the hardened 2-container `compose.single-node.yaml` stack (`test-env`, 2,000 local 1080p MP4 movies, 2,000 authenticated users, `400 ms` `docker stats` sampling, `0` errors across all 24,000 concurrent playback/seek requests):

| Stage / Metric | Before (`5b6a1e11`) | **After (`5301f0fc`)** | Delta vs. Before | vs. Official Emby `4.10.3.0` |
| --- | ---: | ---: | --- | --- |
| **Cold Boot Idle** *(0 movies, healthy)* | — | **`60.4 MiB`** (`goby 24.1` + `pg17 36.3`) | — | **`-70.2%`** (`202.7 MiB`) |
| **Warm Idle** *(2,000 movies indexed, post-reap)* | `217.5 MiB` (`129.2` + `88.3`) | **`129.7 MiB`** (`goby 48.1` + `pg17 81.6`) | **`-40.4%`** (`goby -62.8%`) | **`-36.0%`** (`202.7 MiB`) |
| **2,000-User Playback & Seek Peak** | `484.1 MiB` (`285.2` + `198.9`) | **`322.0 MiB`** (`goby 137.9` + `pg17 184.1`) | **`-33.5%`** (`goby -53.8%` vs. `298.4` peak) | **`-41.0%`** (`545.9 MiB`) |
| **Post-Load (`+1 s`)** | `484.2 MiB` (`284.6` + `199.6`) | **`283.4 MiB`** (`goby 98.3` + `pg17 185.1`) | **`-41.5%`** (`goby -65.5%`) | **`-47.1%`** (`535.8 MiB`) |

*Key post-reap observations (`5301f0fc`): after ingesting 2,000 movies and waiting `70 s` idle, `bgPool` scales completely to `0` resident processes while `warmPool` retains `1` pre-warmed `goby-gpu-helper` (`39.5 MiB` VmRSS), `goby-search` drops its `IndexWriter` down to `13.8 MiB` VmRSS (`5.4 MiB` at cold boot) while serving immediate queries in `3.16 ms`, and the 2,000-user Phase 2 seek burst sustains `15,896.4 seeks/s` (`p50 14.05 ms`, `p95 30.81 ms`, `0` errors) with post-load Go heap at `23.7 MiB` (`goby_go_memory_total_bytes = 71.4 MiB`).*



