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
