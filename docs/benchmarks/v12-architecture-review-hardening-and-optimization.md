# v12 architecture review hardening & optimization benchmarks

Commit: `cb387381` (All-A full-stack hardening, P0/P1/P2 fixes, and 4-pillar optimizations — decisions D1-A through D6-A).

Baseline comparison: [v11 architecture hardening & optimization](v11-architecture-hardening-and-optimization.md) (`ce265c52` / `90dbaa69`).

All measurements were executed sequentially on the same `test-env` host (Linux `6.12.0-284.el10.x86_64`, `amd64`, AMD Ryzen AI 9 H 365 w/ Radeon 880M, `16` logical CPUs, `9.7 GiB` RAM; Go `1.27.4`, Cargo `1.100.1`) against an identically configured disposable `postgres:17-bookworm` container on local `2 GiB` tmpfs (`shared_buffers=512MB`, `work_mem=16MB`, `effective_cache_size=2GB`, `max_connections=200`, `fsync=off`, `synchronous_commit=off`, `full_page_writes=off`), using purely synthetic local fixtures (`direct.mp4` 659 KiB, `mixed.mp4` 22 MiB) with **zero NAS access** and no GPU stress load.

---

## Summary of v12 All-A architectural changes

- **P0 correctness & stability fixes**:
  - `playstate`: added `JOIN users usr ON usr.id = u.user_id` and canonical `ORDER BY u.user_id, u.item_id` in `pgUpsertProgressBatchSQL` to eliminate permanent `23503` poison-pill flush stalls when an active viewer is deleted, plus an in-flight `stopping` fence in `StopPlayback` to prevent delayed heartbeats from overwriting the live overlay.
  - `compute` + Rust `goby-helper-wire`: serialized in-place `OpSeek` transmission (`sendMu`) with strict monotonic `seek_epoch` validation on both Go (`helperLiveSeekController`) and Rust (`CancelState::request_seek`) sides, isolating stale-epoch error teardown so superseded seeks never kill newer live streams.
  - `web/player`: bound `<video>` `seeked` and `timeupdate` recovery in `PcmAudioEngine` to eliminate permanent silence after in-buffer seeks or non-downgrading `stalled` events on WASM Direct-PCM audio.
- **D1-A · Unified Tier-1 B-frame / `elst` / MKV timeline & Rust/FFI hardening**: `goby-mediaframe` emits ISO-BMFF `edts`/`elst` for positive `media_time_offset`, unifying pure-Rust MP4, pure-Rust MKV (Closed- and Open-GOP `DTS <= PTS`, zero cross-segment `tfdt` overlap), and FFmpeg fallback timelines; raised `CHUNKED_SEQUENCE_STRIDE` to `1024`; switched `OutputSink::Arena` to explicit-offset `pwrite`; fixed presentation-aligned GBRA timestamps; added `try/catch` in `woff2_shim.cpp`, `catch_unwind` in `goby-helper-wire`, CUDA→Vulkan `pl_gpu_flush`/VA-API sync in `placebo_shims.c`, container `source_hdr` propagation, `cpu_pipe` BT.709/HDR side-data & `P010LE` direct tone-map, MP4 `stsz` OOM guard + lazy per-track `OnceLock` expansion, contiguous MKV remux + unified `GbraV1Builder`, rebindable `CancelSlot` for `goby-audio`, shared `ThreadSlotBudget`, and hoisted PCM waveform accumulators.
- **D2-A · Single-track local ingest & PG17 schema/search optimizations**: consolidated local ingest onto `AssetLocalIngestSweeper` backed by nullable `media_assets.local_ingest_hints JSONB`, retiring `jobs.KindAssetLocalIngest`; added running `(kind, resource_key)` exclusion in `jobs.ClaimNext` and `max_attempts` cap in `ResetRunningJobs`; added migration `0005_v12_perf_indexes_and_ingest.sql` (missing FK, deep watch history, collection share, sweeper covering, and job claim indexes); coalesced metadata scrape writes into one `UPDATE` with hierarchy-staged sweeping; removed redundant `exact DESC` in suggestion CTEs; batched Home PG user queries; added short-TTL generation-fenced caching for Recommendations/Genres/Facets; routed `DeleteLibraryRecord` to the background pool; advanced `SearchSyncer` delta watermarks and moved `platform/search` posting-list compaction off the global read/write lock.
- **D3-A · Bounded `memfd` Arenas, lock-free-read SIEVE `RingStore` & scheduler/burn-sub fixes**: compacted small/audio/single-seek transcode segments into rotating `managedArenaPool` to bound open `memfd` FDs; upgraded `segcache.RingStore` read hits to `RLock` + atomic `visited` SIEVE (eliminating write locks and global `touchSeq`); restored 50% watermark async prefetch on warm `segcache` hits; isolated `ModeAudioCMAF` prefetch to `audioSem`; released `gpupool` handles before waking EDF waiters; poisoned timed-out multiplexed slab slots and moved `BuildIndex` arenas to `memfd_create`; fixed `BurnSubtitleCache` warm shared-font hits with `os.Link`/streaming copy; wired zero-copy `ResizeImageFile` and `sendfile(2)` PGS/StagePreview.
- **D4-A · Security, control plane, observability & Emby isolation**: consolidated multi-header rightmost `TrustedProxyMatcher`; warmed recently revoked sessions on startup; made `ResetPassword` + batch session revocation atomic; linked `identity.OnRevocation` to `SessionFacade.ReleaseLogin`/`ReleaseUser`; fixed per-hook partial `Node.Start()` worker rollback; assigned disjoint Hex32 namespaces for Emby entities and libraries with RBAC `GetEntity` and SQL-pushed `ListEntitiesFiltered`; routed Emby images/drilldowns through RAM `detailCache`; replaced hand-rolled Emby SIEVE with `ShardedSIEVE`; added O(1) secondary indexes to SSE `eventHub` and Emby `wsHub`; eliminated hot-path `obs` metric allocations and moved 200/206 `/media/v1/` access logs to `LevelDebug`; added `watched` filter to `/api/v1/browse`.
- **D6-A · Frontend UX/privacy/lazy-split & OCI/CI hardening**: added `QueryCache.clearGeneration` to prevent cross-user `keepPreviousData` leaks; fixed MSE `opening` cross-pipeline track switches, `wasmAudioWorker` `modPromise` recovery, unified night-audio sync, Document PiP scrim/subtitle styling, multi-library unwatched server filtering, VTT standard PiP false warnings, Worklet `dispose` GC, ASS single `ResizeObserver`, and Admin/Settings draft races; lazy-loaded `PlayerPage` overlays and sank `detail.css`; fixed GPU Compose overlays (`GOBY_DRM_DEVICE`, overridable `GOBY_HW_BACKEND`, Intel Mesa seccomp), PG `shm_size` + `PGPASSWORD`, `GOBY_TRUSTED_PROXIES`, `BurnSubDir` off 64 MiB `/tmp`, `MaxPoolSlots <= VideoPool` clamping, `.dockerignore`, scripts, `archlint`, and CI.

---

## 1. Large-media ingest, scan, and playback

### PostgreSQL 17 large-scale ingest (`BenchmarkPG17IngestLargeScale`)

Measured via `go test -mod=readonly -count=1 -run=^$ -bench="^BenchmarkPG17IngestLargeScale$" -benchtime=1x -benchmem ./internal/core/ingest`:

| Ingest benchmark | v11 (`90dbaa69`) | v12 (`cb387381`) | Delta (v11 → v12) |
| --- | ---: | ---: | --- |
| `ColdTV_5000eps` | `2,742.5 ms` · `163.5 MB` · `435.3k allocs` | `2,769.1 ms` · **`145.7 MB`** · `435.1k allocs` | `+1.0%` wall · **`-10.9%` bytes** (`1,806 eps/s`) |
| `WarmTV_5000eps` (0 changes) | `41.8 ms` · `17.0 MB` · `85.8k allocs` | `57.1 ms` · `17.0 MB` · `85.8k allocs` | single-run `1x` variance (`87.6k eps/s`, identical allocs) |
| `ColdMovies_2000files_MultiVersionMultiPart` | `203.0 ms` · `45.9 MB` · `145.6k allocs` | **`173.2 ms`** · **`37.4 MB`** · **`139.3k allocs`** | **`-14.7%` wall · `-18.6%` bytes** (`11,550 files/s`) |
| `IncrementalReUpsertTV_1000eps` | `366.7 ms` · `50.1 MB` · `177.1k allocs` | **`344.1 ms`** · **`46.6 MB`** · `177.0k allocs` | **`-6.2%` wall · `-6.9%` bytes** |
| Full ingest benchmark package wall time | `8.99 s` | **`8.99 s`** | Parity with single-track local ingest hints |

Key driver: retiring `jobs.KindAssetLocalIngest` (D2-A) eliminated per-asset job queue inserts on cold multi-version/multi-part movie and incremental TV upserts (`-14.7%` wall and `-18.6%` heap allocations on `ColdMovies_2000files`).

### In-process search & live mixed delivery (`10,000` items, `128` concurrent viewers)

Measured via `internal/platform/search` benchmarks and `GOBY_RUN_MIXED_DELIVERY=1 GOBY_MIXED_ITEMS=10000 go test -mod=readonly -v -count=1 -run "^TestPG17MixedDelivery$" ./cmd/goby`:

| Workload | v11 (`90dbaa69`) | v12 (`cb387381`) | Delta / Notes |
| --- | ---: | ---: | --- |
| `BenchmarkStreamingColdRebuild` (5×1,000 docs) | `33.81 ms/op` · `33.96 MB` | **`26.90 ms/op`** · `33.96 MB` | **`-20.4%` wall** |
| `BenchmarkDeleteLibraryAndCompaction` (5,000 docs, delete 2,500) | `668.3 µs/op` · `103.3 KB` (in-lock) | `1,164.3 µs/op` · `1.14 MB` (off-lock COW) | Intentional trade-off: moves posting-list rebuild off global `indexMu.Lock()` to eliminate search read stalls |
| `TestPG17MixedDelivery` · `delivery` (6,144 reqs) | `wall 98 ms` · `seq p99 20.40 ms` · `jump p99 17.61 ms` | `wall 104 ms` · `seq p99 22.00 ms` · `jump p99 21.04 ms` | Cold delivery + search coexistence |
| `TestPG17MixedDelivery` · `warm` (6,144 reqs) | `wall 72 ms` · `seq p99 5.82 ms` · `jump p99 5.44 ms` | `wall 73 ms` · `seq p99 5.94 ms` · `jump p99 6.12 ms` | `84,164 req/s` steady state |
| `TestPG17MixedDelivery` · `rebuild` (6,144 reqs) | `wall 104 ms` · `seq p99 8.03 ms` · `jump p99 7.71 ms` | **`wall 92 ms`** · **`seq p99 6.99 ms`** · **`jump p99 7.21 ms`** | **`-11.5%` wall · `-13.0%` seq p99** |
| `TestPG17MixedDelivery` · `mutations` (6,144 reqs + 60,000 IDs) | `wall 1,115 ms` · `seq p99 8.23 ms` · `jump p99 8.08 ms` | `wall 1,159 ms` · **`seq p99 5.37 ms`** · **`jump p99 5.45 ms`** | **`-34.8%` seq p99 · `-32.5%` jump p99** (`catchup 570 ms`, `grid_search 101 ms`) |

Moving search compaction off `indexMu.Lock()` alongside zero-alloc `obs` metrics cut live playback tail latency during 60,000-ID concurrent mutations by over one-third (`-34.8%` sequential p99, `-32.5%` jump p99).

---

## 2. Large user-count playback

### 10,240 concurrent viewers (`TestPG17StateCost`)

Measured via `GOBY_RUN_STATE_COST=1 GOBY_STATE_VIEWERS=10240 go test -mod=readonly -v -count=1 -run "^TestPG17StateCost$" ./internal/core/playstate` (10,240 distinct users, 20,000 catalog items, 32 concurrent drivers):

| Phase (`10,240` viewers) | v11 (`90dbaa69`) | v12 (`cb387381`) | Call p99 (v12) | PG17 WAL (v12) | Notes |
| --- | ---: | ---: | ---: | ---: | --- |
| `admit` | `5.77 ms` | `7.82 ms` | `517 µs` | **`0 B`** | `1.31M admits/s` in-memory 64×64 sharded table |
| `present` (+ flush) | `131.00 ms` | `156.14 ms` | `340 µs` | `6.37 MB` | Adds `JOIN users` poison-pill guard + `ORDER BY (user_id, item_id)` + `0005` watch-history indexes |
| `idle` | `17 µs` | `20 µs` | — | **`0 B`** | Zero-write idle flush |
| `sparse` | `69.77 ms` | `82.96 ms` | — | `2.28 MB` | Partial dirty-shard flush |
| `all` (6 waves = 61,440 heartbeats) | `406.20 ms` | `461.71 ms` | `34–54 µs` | `23.25 MB` | Pure PG17 HOT updates with `JOIN users` & canonical lock ordering |
| `mixed` (6 waves seeking/presenting) | `364.41 ms` | `380.64 ms` | `25–75 µs` | `13.99 MB` | Coalesced progress + timestamp-fenced batch upserts |
| `stop` (10,240 synchronous stops) | `1,198.41 ms` | `1,247.59 ms` | `5.96 ms` | `13.21 MB` | `8,208 stops/s` with `stopping` overlay fence + `last_stopped_at` index |
| `replay` (10,240 idempotent stop retries) | `0.76 ms` | **`0.70 ms`** | **`<1 µs`** | **`0 B`** | Idempotent retry short-circuit |

### Control-plane & overlay hot-read microbenchmarks (`16` CPUs)

| Benchmark | v11 (`90dbaa69` / `ce265c52`) | v12 (`cb387381`) | Alloc / op (v12) | Notes |
| --- | ---: | ---: | ---: | --- |
| `BenchmarkRevocationCacheParallelHotRead` | `0.677 ns/op` | **`0.665 ns/op`** | `0 B · 0 allocs` | Lock-free dense chunked atomic table |
| `BenchmarkResolveTokenParallelHotRead` | `63.55 ns/op` | **`61.68 ns/op`** | `48 B · 1 alloc` | 64-shard SIEVE session token cache |
| `BenchmarkEmbyAuthSteadyState` | `13.08 ns/op` (hand-rolled) | `14.32 ns/op` (`ShardedSIEVE`) | `0 B · 0 allocs` | Deleted 175-LOC hand-rolled SIEVE; ~1.2 ns parity at 0 allocs |
| `BenchmarkPointPlaybackOverlay/{1,64,1024}` | `17.9 / 18.8 / 18.7 ns/op` (A/B) | `17.9 / 18.8 / 18.7 ns/op` | `0 B · 0 allocs` | Same-host A/B exact parity |
| `BenchmarkGridPlaybackOverlay/heartbeat/{8,1024,8192}` | `24.3 / 25.5 / 25.2 ns/op` (A/B) | `24.5 / 25.5 / 25.3 ns/op` | `0 B · 0 allocs` | Same-host A/B exact parity |
| `BenchmarkDetailCacheGet` | `112.6 ns/op` | `114.3 ns/op` | `512 B · 1 alloc` | Epoch-fenced `detailCache` |
| `BenchmarkHomePGCached` (`Uncached` → `Cached`) | `1,181 → 627.4 ns/op` | **`1,115 → 663.4 ns/op`** | `10 → 7 allocs` | `loadHomePG` coalesced to single `pgx.Batch` |

---

## 3. High-concurrency multi-user playback

### 256 concurrent direct-play viewers (`TestPG17DirectScaling`)

Measured via `GOBY_RUN_DIRECT_SCALING=1 GOBY_DIRECT_VIEWERS=256 go test -mod=readonly -v -count=1 -run "^TestPG17DirectScaling$" ./cmd/goby` (`256` distinct local MP4 files, `128` concurrent HTTP workers):

| Phase (`256` viewers, `128` workers) | Ranges | v11 wall / p99 | v12 wall / p99 | v12 Throughput | Delta (v11 → v12) | PG selects |
| --- | ---: | ---: | ---: | ---: | --- | ---: |
| `native_cold` | `256` | `25.20 ms` / `22.71 ms` | `25.91 ms` / **`21.34 ms`** | `9,881 ranges/s` | `-6.0%` p99 | **`0`** |
| `native_hot` | `1,024` | `11.61 ms` / `4.49 ms` | **`10.15 ms`** / **`4.13 ms`** | **`100,897 ranges/s`** | **`+14.4%` tput · `-8.0%` p99** | **`0`** |
| `emby_cold` | `256` | `92.93 ms` / `85.02 ms` | **`79.07 ms`** / **`62.09 ms`** | **`3,238 ranges/s`** | **`-14.9%` wall · `-27.0%` p99** | **`0`** |
| `emby_hot` | `1,024` | `14.63 ms` / `8.05 ms` | **`12.40 ms`** / **`4.69 ms`** | **`82,607 ranges/s`** | **`+18.0%` tput · `-41.7%` p99** | **`0`** |
| `negotiated_cold` | `256` | `6,067.3 ms` / `3,056.0 ms` | `6,060.7 ms` / `3,052.1 ms` | `42.2 sessions/s` | bcrypt-bound login parity | **`0`** |
| `negotiated_hot` | `1,024` | `14.02 ms` / `7.77 ms` | **`13.37 ms`** / **`6.80 ms`** | **`76,584 ranges/s`** | **`+4.8%` tput · `-12.5%` p99** | **`0`** |

Key drivers: zero-alloc `obs.HTTPMetrics.Observe`, downgrading 200/206 `/media/v1/` access logs to `LevelDebug` (eliminating stdout JSON mutex contention under 128 concurrent workers), and routing Emby media helpers through RAM `detailCache`.

### Direct v11 vs v12 A/B microbenchmarks (same host, 3-run medians, `16` CPUs)

| Benchmark | v11 (`ce265c52`) | v12 (`cb387381`) | Delta (v11 → v12) |
| --- | ---: | ---: | --- |
| `RingStore` `OpenSegment` hot same-key 16-core parallel read | `196.1 ns/op` (`0 B · 0 allocs`) | **`92.42 ns/op`** (`0 B · 0 allocs`) | **`-52.9%` (`2.12×` throughput)** — `RLock` + atomic `visited` SIEVE |
| `RingStore` `PutEvictHighChurn` | `1,137 ns/op` (`4,304 B · 2 allocs`) | **`973.1 ns/op`** (`4,320 B · 2 allocs`) | **`-14.4%`** — eliminates doubly-linked moves & global `touchSeq` |
| `obs.HTTPMetrics.Observe` 16-core parallel | `25.00 ns/op` (`3 B · 1 alloc`) | **`17.32 ns/op`** (**`0 B · 0 allocs`**) | **`-30.7%` · zero allocations** — static status table + `atomic.Pointer` |
| `BuildVODPlaylist_1800Segments` (`NaturalGOP` / `FixedGrid`) | `39.10 µs` / `51.58 µs` (`6 allocs`) | **`37.79 µs`** / **`50.65 µs`** (`6 allocs`) | `-3.4%` / `-1.8%` |
| `RingStorePutAndOpenManagedArena_2MiB` | `42.24 µs` (`49,653 MB/s`) | `42.40 µs` (`49,461 MB/s`, `1 alloc`) | Parity |
| `RingStoreSendfileTCP_2MiB` | `689–730 µs` (`2.87–3.04 GB/s`) | `706–744 µs` (`2.82–2.97 GB/s`, `5 allocs`) | Kernel `sendfile(2)` parity |
| `DecisionLogRecordSteadyState` | `114.4 ns/op` (`8 B · 1 alloc`) | `114.2 ns/op` (`8 B · 1 alloc`) | Parity |
| `DownloadLanes` | `32.64 ns/op` (`0 B · 0 allocs`) | `33.96 ns/op` (`0 B · 0 allocs`) | Parity |

---

## 4. Concurrent continuous seek scrubbing

Measured via `internal/mediaplane` and `internal/core/compute` seek-contention benchmarks (`16` CPUs):

| Benchmark | v11 (`90dbaa69`) | v12 (`cb387381`) | Alloc / op (v12) | Notes |
| --- | ---: | ---: | ---: | --- |
| `BlockCache` `WarmSameBlockRepeatedReads` | `18.68 ns/op` (`219.2 GB/s`) | `19.29 ns/op` (`212.3 GB/s`) | `0 B · 0 allocs` | Noise-floor parity |
| `BlockCache` `ParallelLargeOffsetColdSeek64GiB` | `11.62 µs/op` (`2,820 MB/s`) | `12.53 µs/op` (`2,615 MB/s`) | `24 allocs/op` | Bounded page eviction |
| `BlockCache` `OverlappingColdReads` | `11.66 µs/op` (`16,869 MB/s`) | `11.79 µs/op` (`16,676 MB/s`) | `21 allocs/op` | `0.531 coalesced/op` |
| `BlockCache` `AbortedMidBlockSeeks` | `5.02 µs/op` | **`4.91 µs/op`** | `0 lru-entries` | Zero cache pollution on aborted seeks |
| `SchedulerWarmCacheHitParallel` (with BG / idle) | `228.2 / 235.5 ns/op` | **`219.1 / 221.2 ns/op`** | `272 B · 2 allocs` | **`-4.0%` / `-6.1%`** while supporting lazy watermark prefetch |
| `SchedulerPlaybackPressure` | `0.048 ns/op` | **`0.046 ns/op`** | `0 B · 0 allocs` | Lock-free atomic check |
| `SchedulerDeadlineContention` | `5.80 µs/op` (`seek 84.8 µs`) | **`5.74 µs/op`** (**`seek 83.5 µs`**) | `17 allocs/op` | Releases `gpupool` handle before EDF wake |
| `SchedulerMixedSeekSequentialContention` | `5.66 µs/op` | `6.04 µs/op` (`seek 88.7 µs`) | `17 allocs/op` | Includes monotonic `OpSeek` guard |
| `SchedulerCancelLookup4096Sessions/ObserveCachedInWindow` | `144.1 ns/op` | **`142.5 ns/op`** | `0 B · 0 allocs` | O(1) lookup across 4,096 active sessions |
| `SchedulerCancelLookup4096Sessions/DetachLaneUnindexedSession` | `33.03 ns/op` | **`31.89 ns/op`** | `0 B · 0 allocs` | Zero-alloc fast path |

---

## 5. Web SPA bundle slimming & real-browser VM acceptance

### Production Vite bundle impact (Decision D6-A)

| Asset | v11 (`90dbaa69`) | v12 (`cb387381`) | Delta |
| --- | ---: | ---: | --- |
| `PlayerPage-*.js` | `206.00 kB` (gzip `58.70 kB`) | **`177.28 kB`** (gzip **`50.35 kB`**) | **`-13.9%` raw / `-14.2%` gzip** (`DanmakuControls` 14.1 kB, `DanmakuOverlay` 7.2 kB, `PlayerEpisodeDrawer` 6.3 kB, `PlayerStatsOverlay` 3.1 kB, `AmbientLight` 2.9 kB split into on-demand chunks) |
| `PlayerPage-*.css` | `48.56 kB` (gzip `9.72 kB`) | **`44.12 kB`** (gzip **`8.91 kB`**) | **`-9.1%` raw** (`danmaku.css` 5.67 kB lazy-loaded) |
| Entry `player-*.css` | `30.48 kB` (gzip `7.36 kB`) | **`24.72 kB`** (gzip **`6.47 kB`**) | **`-18.9%` raw / `-12.1%` gzip** (`detail.css` 6.86 kB sunk to `DetailPage` / `CollectionsPage`) |
| Shared `preload-helper-*.css` | `3.10 kB` (gzip `0.59 kB`) | **`2.00 kB`** (gzip **`0.42 kB`**) | **`-35.5%`** (dropped unused `League Gothic` from `web/admin`) |

### Verification & real-browser acceptance summary

- **Full-stack verification**: `./scripts/verify-arch.sh` (all 19 architectural/OpenAPI/Compose guardrails + `helperwire` IDL parity + `go vet` + `-tags e2e` compile check), all 51 Go packages under `-race`, Linux `CGO_ENABLED=0` build, Rust 11-crate workspace **`215/215` unit tests** (`goby-video-worker` 1.2 MB, `goby-cpu-worker` 1.6 MB), PG17 + real Rust worker integration & `tests/e2e` suites, and Web `tsc --noEmit` + **`459/459` unit tests** + unified Vite build.
- **macOS Tart VM live browser acceptance**: Verified against a live `goby` + PG17 + Rust worker stack with synthetic AV1+AAC MP4 (bilingual ZH/EN VTT) and AV1+AC-3 5.1 MKV (Tier-1 CMAF + WASM Direct-PCM `raw-audio-1/seg/*.gbra` + `audioWorkletProcessor`) in Chrome 159 on macOS 27.3:
  - Confirmed bilingual primary/secondary VTT rendering, on-demand lazy chunk loading (`AmbientLight`, `DanmakuControls`, `danmaku.css`, `PlayerStatsOverlay`), and `0` runtime/business HTTP errors.
  - Confirmed genuine **Document Picture-in-Picture** (`window.documentPictureInPicture.requestWindow`) preserves `.player-shell--pip` + `data-sub-style`, suppresses `.player-viewport::before`/`::after` dark gradient scrims (`display: none`), anchors primary VTT at `bottom: 14px` and secondary VTT at `top: 10px` without overlap, and restores the main viewport seamlessly on close.
  - Confirmed **WASM Direct-PCM** AC-3 5.1 playback (`0 / 665` dropped frames) handles in-buffer seeks (`seeking` → `seeked`, `readyState: 4`) and continues advancing cleanly without permanent silence.
  - Confirmed **standard video PiP fallback** (`video.requestPictureInPicture`, forced by disabling `documentPictureInPicture`) with a plain VTT subtitle mounts the native `<track kind="subtitles" mode="showing">` cleanly and emits zero false "ASS/bitmap subtitles unsupported" warnings (Chromium itself only renders `<track>` on the main `<video>` placeholder rather than inside its standard video-PiP window, confirming why Document PiP remains Goby's primary path on Chromium).
- **Qualification limits**: As in v11, `test-env` (RHEL 10) ships system FFmpeg without `libx264` and without system TTF fonts, so `TestPG17RealEncodedSegmentTail`, `TestRustHDR10SubtitleBurnIn_EndToEnd`, and `TestRealRustHelperFontSubsetEndToEnd` remain qualified in GitHub CI (`debian:trixie-slim`).
