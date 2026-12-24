# v11 architecture hardening & optimization benchmarks

Commits: `705cbf50` (Phase 1: P0/P1 security, memory safety, stability, and playback fixes — Waves F1–F5 + decisions D2-A, D3-C, D4-A), `a7571e63` (Phase 2: CPU/seek hot-path optimizations, lazy CSS, and dead-code cleanup — Waves O1–O5 + decisions D5-A, D6-A + CL), and `90dbaa69` (rebuilt `goby_audio.wasm` from hardened C sources and fixed `TestPG17StateCost` isolated-DB DSN).

Baseline comparison: [v9 architecture convergence](v9-architecture-convergence.md) (`6a790ed7`).

All measurements were executed sequentially on `test-env` (Linux `6.12.0-284.el10.x86_64`, `amd64`, AMD Ryzen AI 9 H 365 w/ Radeon 880M, `16` logical CPUs, `9.7 GiB` RAM; Go `1.27.4`, Cargo `1.100.1`) against a disposable `postgres:17-bookworm` container on local `2 GiB` tmpfs (`shared_buffers=512MB`, `work_mem=16MB`, `effective_cache_size=2GB`, `max_connections=200`, `fsync=off`, `synchronous_commit=off`, `full_page_writes=off`), using purely synthetic local fixtures (`direct.mp4` 659 KiB, `mixed.mp4` 22 MiB) with **zero NAS access** and no GPU stress load. Note that the earlier v9 host ran with `12` logical CPUs vs `16` on this `test-env` instance.

---

## 1. Large-media ingest, scan, and playback

### PostgreSQL 17 large-scale ingest (`BenchmarkPG17IngestLargeScale`)

Measured via `go test -mod=readonly -count=1 -run=^$ -bench="^BenchmarkPG17IngestLargeScale$" -benchtime=1x -benchmem ./internal/core/ingest`:

| Ingest benchmark | v9 (`6a790ed7`) | v11 (`90dbaa69`) | Delta (v9 → v11) |
| --- | ---: | ---: | --- |
| `ColdTV_5000eps` | `3,006 ms` · `156.2 MB` · `435.4k allocs` | **`2,742.5 ms`** · `163.5 MB` · `435.3k allocs` | **`-8.8%` wall** (`1,823 eps/s`) |
| `WarmTV_5000eps` (0 changes) | `48.5 ms` · `17.0 MB` · `85.8k allocs` | **`41.8 ms`** · `17.0 MB` · `85.8k allocs` | **`-13.8%` wall** (`119.6k eps/s`) |
| `ColdMovies_2000files_MultiVersionMultiPart` | `343.0 ms` · `44.4 MB` · `147.7k allocs` | **`203.0 ms`** · `45.9 MB` · `145.6k allocs` | **`-40.8%` wall** (`9,855 files/s`) |
| `IncrementalReUpsertTV_1000eps` | `385.2 ms` · `48.2 MB` · `177.3k allocs` | **`366.7 ms`** · `50.1 MB` · `177.1k allocs` | **`-4.8%` wall** |
| Full ingest benchmark package wall time | `10.11 s` | **`8.99 s`** | **`-11.1%` wall** |

Key driver: replacing per-batch `CREATE TEMP TABLE` + `pgx.CopyFrom` + `INSERT ... SELECT` in `playable_segments` bulk ingest with a single pipelined `UNNEST` upsert eliminated 2 round-trips and PostgreSQL `pg_class` temp-table catalog churn (most visible on multi-version/multi-part movie libraries at `-40.8%`).

### In-process search & live mixed delivery (`10,000` items, `128` concurrent viewers)

Measured via `internal/platform/search` benchmarks and `GOBY_RUN_MIXED_DELIVERY=1 GOBY_MIXED_ITEMS=10000 go test -mod=readonly -v -count=1 -run "^TestPG17MixedDelivery$" ./cmd/goby`:

| Workload | Result | Notes |
| --- | ---: | --- |
| `BenchmarkDeleteLibraryAndCompaction` (5,000 docs, delete 2,500) | **`668.3 µs/op`** · `103.3 KB/op` · `104 allocs/op` | Tombstone bitmap + single-pass dirty posting-list compaction (replacing O(N²) slice shifting) |
| `BenchmarkStreamingColdRebuild` (5×1,000 docs) | **`33.81 ms/op`** · `33.96 MB/op` · `117.4k allocs/op` | Streams directly into staging `memIndex` over primary-key scan (eliminating 2× rebuild RAM) |
| `TestPG17MixedDelivery` · `delivery` (6,144 reqs) | `wall 98 ms` · `seq p99 20.40 ms` · `jump p99 17.61 ms` | Cold delivery + search coexistence |
| `TestPG17MixedDelivery` · `warm` (6,144 reqs) | **`wall 72 ms`** · `seq p99 5.82 ms` · `jump p99 5.44 ms` | `85,333 req/s` steady state |
| `TestPG17MixedDelivery` · `rebuild` (6,144 reqs) | `wall 104 ms` · `seq p99 8.03 ms` · `jump p99 7.71 ms` | Search rebuild concurrent with live playback |
| `TestPG17MixedDelivery` · `mutations` (6,144 reqs + 60,000 IDs) | `wall 1,115 ms` · `seq p99 8.23 ms` · `jump p99 8.08 ms` | `catchup 509 ms`, `grid_search 99 ms`, `max_batch=1000` |

---

## 2. Large user-count playback

### 10,240 concurrent viewers (`TestPG17StateCost`)

Measured via `GOBY_RUN_STATE_COST=1 GOBY_STATE_VIEWERS=10240 go test -mod=readonly -v -count=1 -run "^TestPG17StateCost$" ./internal/core/playstate` (10,240 distinct users, 20,000 catalog items, 32 concurrent drivers):

| Phase (`10,240` viewers) | Wall time | Call p99 | PG17 WAL | Notes |
| --- | ---: | ---: | ---: | --- |
| `admit` | `5.77 ms` | `329 µs` | **`0 B`** | `1.77M admits/s` in-memory 64×64 sharded table |
| `present` (+ flush) | `131.00 ms` | `261 µs` | `5.60 MB` | Initial durable `user_item_state` insert (~547 B/viewer) |
| `idle` | `17 µs` | — | **`0 B`** | Zero-write idle flush |
| `sparse` | `69.77 ms` | — | `2.29 MB` | Partial dirty-shard flush |
| `all` (6 waves = 61,440 heartbeats) | `406.20 ms` | `22–71 µs` | `21.24 MB` | Pure PG17 HOT updates (~346 B/heartbeat) |
| `mixed` (6 waves seeking/presenting) | `364.41 ms` | `25–37 µs` | `13.92 MB` | Coalesced progress + timestamp-fenced batch upserts |
| `stop` (10,240 synchronous stops) | `1,198.41 ms` | `5.38 ms` | `11.50 MB` | `8,545 stops/s` with advisory-locked stop transactions |
| `replay` (10,240 idempotent stop retries) | `0.76 ms` | **`1 µs`** | **`0 B`** | Idempotent retry short-circuit |

### Control-plane & overlay hot-read microbenchmarks (`16` CPUs)

| Benchmark | Result | Alloc / op | Notes |
| --- | ---: | ---: | --- |
| `BenchmarkRevocationCacheParallelHotRead` | **`0.677 ns/op`** | `0 B · 0 allocs` | `-23.9%` vs v9 (`0.89 ns/op`) |
| `BenchmarkResolveTokenParallelHotRead` | `63.55 ns/op` | `48 B · 1 alloc` | 64-shard SIEVE session token cache |
| `BenchmarkEmbyAuthSteadyState` | **`13.08 ns/op`** | `0 B · 0 allocs` | Replaced global write lock + map alloc with sharded SIEVE |
| `BenchmarkGridPlaybackOverlay/page/{0,8,1024,8192}` | `10.7 / 141.4 / 222.7 / 226.8 ns/op` | `0 B · 0 allocs` | Constant-cost overlay merge up to 8,192 live entries |
| `BenchmarkGridPlaybackOverlay/heartbeat/{8,1024,8192}` | `33.7 / 35.3 / 36.0 ns/op` | `0 B · 0 allocs` | Zero-alloc heartbeat overlay write |
| `BenchmarkPointPlaybackOverlay/{1,64,1024}` | `27.1 / 27.6 / 27.8 ns/op` | `0 B · 0 allocs` | O(1) point lookup |
| `BenchmarkDetailCacheGet` / `GetDetailStatic` / `GetDetailWithOverlay` | `112.6 / 169.4 / 265.2 ns/op` | `1 / 1 / 3 allocs` | Epoch-fenced `detailCache` (v11 Phase 1) |
| `BenchmarkHomePGCached` (`Uncached` → `Cached`) | `1,181 ns/op` → **`627.4 ns/op`** | `10 → 7 allocs` | `1.88×` faster cached home projection |

---

## 3. High-concurrency multi-user playback

### 256 concurrent direct-play viewers (`TestPG17DirectScaling`)

Measured via `GOBY_RUN_DIRECT_SCALING=1 GOBY_DIRECT_VIEWERS=256 go test -mod=readonly -v -count=1 -run "^TestPG17DirectScaling$" ./cmd/goby` (`256` distinct local MP4 files, `128` concurrent HTTP workers):

| Phase (`256` viewers, `128` workers) | Ranges | Wall time | p99 latency | Throughput | PG selects |
| --- | ---: | ---: | ---: | ---: | ---: |
| `native_cold` | `256` | `25.20 ms` | `22.71 ms` | `10,158 ranges/s` | **`0`** |
| `native_hot` | `1,024` | **`11.61 ms`** | **`4.49 ms`** | **`88,207 ranges/s`** | **`0`** |
| `emby_cold` | `256` | `92.93 ms` | `85.02 ms` | `2,755 ranges/s` | **`0`** |
| `emby_hot` | `1,024` | **`14.63 ms`** | **`8.05 ms`** | **`70,003 ranges/s`** | **`0`** |
| `negotiated_cold` | `256` | `6,067.34 ms` | `3,056.04 ms` | `42.2 sessions/s` | **`0`** |
| `negotiated_hot` | `1,024` | **`14.02 ms`** | **`7.77 ms`** | **`73,059 ranges/s`** | **`0`** |

### Media plane, zero-copy `sendfile(2)`, HLS & HTTP edge microbenchmarks (`16` CPUs)

| Benchmark | Result | Alloc / op | Notes |
| --- | ---: | ---: | --- |
| `BenchmarkRingStorePutAndOpenManagedArena_2MiB` | **`41.86 µs/op`** (`50,101.7 MB/s`) | `10 B · 1 alloc` | Shared rotating `memfd` Arena write + open |
| `BenchmarkRingStoreSendfileTCP_2MiB` | **`729.5 µs/op`** (`2,874.6 MB/s`) | `101 B · 5 allocs` | Kernel `sendfile(2)` over loopback TCP |
| `BenchmarkRingStoreGetHitParallelSharded` | `12.27 µs/op` | `65,537 B · 1 alloc` | 64 KiB parallel sharded read |
| `BenchmarkBuildVODPlaylist_1800Segments` (`NaturalGOP` / `FixedGrid`) | **`39.10 µs/op`** / **`51.58 µs/op`** | `156 KB · 6 allocs` | Cut from ~18,000+ allocs/req to 6 allocs/req |
| `BenchmarkDecisionLogRecordSteadyState` | **`114.4 ns/op`** | `8 B · 1 alloc` | Sharded ring buffer, zero map cloning |
| `BenchmarkDownloadLanes` | **`32.64 ns/op`** | `0 B · 0 allocs` | Sharded per-playback + outer per-user limiter |
| `obs.ExtractOrGenerateRequestID` | **`50.42 ns/op`** | `32 B · 1 alloc` | Zero `crypto/rand` syscalls per request |
| `obs.IsStreamingOrWebSocketPath` | **`15.63 ns/op`** | `0 B · 0 allocs` | Zero-alloc ASCII matching |
| `obs.RedactQueryClean` / `RedactQueryTicket` | **`34.94 ns/op`** / **`85.45 ns/op`** | `0 allocs` / `1 alloc` | Single-pass lazy builder |
| `BenchmarkSchedulerWarmCacheHitParallel` | **`228.2–235.5 ns/op`** | `272 B · 2 allocs` | Read-lock fast path avoids global `Scheduler.mu` write lock |
| `BenchmarkSchedulerPlaybackPressure` | **`0.048 ns/op`** | `0 B · 0 allocs` | Lock-free atomic check |

---

## 4. Concurrent continuous seek scrubbing

Measured via `internal/mediaplane` and `internal/core/compute` seek-contention benchmarks (`16` CPUs):

| Benchmark | v9 (`6a790ed7`) | v11 (`90dbaa69`) | Alloc / op / Notes |
| --- | ---: | ---: | --- |
| `BlockCache` `WarmSameBlockRepeatedReads` | `21.67 ns/op` (`189 GB/s`) | **`18.68 ns/op`** (**`219.2 GB/s`**) | **`-13.8%`**, `0 B · 0 allocs` |
| `BlockCache` `ParallelLargeOffsetColdSeek64GiB` | `12.72 µs/op` | **`11.62 µs/op`** (`2,820.3 MB/s`) | **`-8.6%`**, `24 allocs/op` |
| `BlockCache` `OverlappingColdReads` | — | **`11.66 µs/op`** (`16,869.3 MB/s`) | `0.531 coalesced/op`, `21 allocs/op` |
| `BlockCache` `AbortedMidBlockSeeks` | — | **`5.02 µs/op`** | `0 lru-entries` (zero cache pollution) |
| `SchedulerConcurrentContinuousSeek` | — | **`13.43 µs/op`** | `5,647 B · 56 allocs` |
| `SchedulerDeadlineContention` | — | **`5.80 µs/op`** | `seek 84.8 µs/op`, `seq 113.4 µs/op`, `17 allocs` |
| `SchedulerMixedSeekSequentialContention` | — | **`5.66 µs/op`** | `seek 82.9 µs/op`, `seq 114.4 µs/op`, `16 allocs` |
| `SchedulerCancelLookup4096Sessions/ObserveCachedInWindow` | — | **`144.1 ns/op`** | `0 B · 0 allocs` across 4,096 sessions |
| `SchedulerCancelLookup4096Sessions/DetachLaneUnindexedSession` | — | **`33.03 ns/op`** | `0 B · 0 allocs` |
| `SchedulerCancelLookup4096Sessions/CancelObsoleteAndReinsert` | — | `905.0 ns/op` | `912 B · 4 allocs` |

---

## 5. Web SPA bundle & WASM audio verification

- **Route-lazy entry CSS splitting (Decision D6-A)**:
  - `player-*.css`: `94.15 kB` (gzip `18.60 kB`) → **`30.48 kB`** (gzip **`7.36 kB`**) — **`-67.6%` raw / `-60.4%` gzip**.
  - `admin-*.css`: `71.85 kB` (gzip `12.81 kB`) → **`33.30 kB`** (gzip **`7.16 kB`**) — **`-53.7%` raw / `-44.1%` gzip**.
- **Hardened `goby_audio.wasm` rebuild (`90dbaa69`)**: Rebuilt via `scripts/build-audio-wasm.sh` (`emscripten/emsdk:7.0.5` + FFmpeg `7.1.1`, `-O3 -flto -msimd128`, zero warnings on `goby_audio_wasm.c`) at `674,321 B` (`659 KiB`), verified in Node across all 22 `EMSCRIPTEN_KEEPALIVE` exports plus 451/451 web unit tests (`@goby/shared` 12, `@goby/player` 342, `@goby/admin` 97) and unified Vite production build.
- **Verification & qualification limits**:
  - Passed `./scripts/verify-arch.sh` (19 architectural/OpenAPI contract checks + `go vet`), all 47 Go packages under `-race`, `CGO_ENABLED=0` Linux static build, Rust 11-crate release build (`goby-video-worker` 1.2 MB, `goby-cpu-worker` 1.6 MB) with 196 passing unit tests, and PG17 + real Rust worker integration & `tests/e2e` suites (both extended and `simple_protocol` modes).
  - Because `test-env` (RHEL 10) ships system `ffmpeg`/`libavcodec` without `libx264`, the 3 `libx264`-dependent cases (`remux::tests::end_to_end_remux_jobs_on_ffmpeg_synthetic_mkv_and_mp4`, `remux::tests::pure_rust_vs_ffmpeg_parity_on_generated_mp4_and_mkv`, and `TestPG17RealEncodedSegmentTail`) are qualified in GitHub CI (`debian:trixie-slim`).
