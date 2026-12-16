# v6 architecture convergence benchmarks (PG17, lock-free Go hot paths, split Rust workers)

Commits: `3b32f516` (Waves 1–3 merged on `main`) and `0917556a` (`costRunner` zero-copy Arena accounting fix in `cmd/goby/media_plane_cost_test.go`). Baseline comparison: `8204406c` ([single-instance-simplification.md](single-instance-simplification.md)), measured on the same `test-env` host (Linux/amd64, AMD Ryzen AI 9 H 365, 12 logical CPUs) against disposable `postgres:17-alpine` containers on local tmpfs (`fsync=off`, `synchronous_commit=off`, `full_page_writes=off`), local synthetic fixtures only, zero NAS access, no GPU load, and no browser playback. These are single-run measurements capturing each subsystem independently rather than one simultaneous production workload.

## 1. Full OCI `runtime-slim` image & split Rust workers

Built via `DOCKER_BUILDKIT=1 docker build -f deploy/oci/Dockerfile` (embedding Web Player `/` and Web Admin `/admin/` via `-tags embed_ui`, split `goby-video-worker` and `goby-cpu-worker`, and binary-IPC `goby-search`):

| Metric | Baseline (`8204406c`) | v6 (`3b32f516`) | Change |
| --- | ---: | ---: | --- |
| `runtime-slim` image size | `439 MB` | **`415 MB`** | **-24 MB (-5.5%)** |
| Resident media workers | single `goby-media-worker` | `goby-video-worker` (`1,015 KB`) + `goby-cpu-worker` (`1,007 KB`) | GPU/Vulkan/libplacebo/libass isolated from CPU-only jobs |
| `goby` server (`-tags embed_ui`) | — | `27 MB` | — |
| `goby-search` (Tantivy, binary IPC) | — | `5.7 MB` | `serde`/`serde_json` removed from IPC path |

- `goby-video-worker --probe-hw --backend software` verified `["h264","hevc","av1"]` software encoders inside the OCI image.
- Split CPU worker end-to-end tests (`TestRustBuildBIF_EndToEnd`, `TestRustDetectMarkers_EndToEnd`, `TestRustAnalyzeVideoAndSCMRightsFileJobs_EndToEnd`) all passed (`0.01 s` each) with sibling `goby-cpu-worker` auto-resolved alongside `goby-video-worker`.

## 2. Zero-copy Arena (`segcache`) & lock-free Go hot-path microbenchmarks

Linux/amd64 Go microbenchmarks (`-benchmem`) after replacing `/proc/self/fd` sendfile indirection with direct offset-based `syscall.Sendfile`, adding `FALLOC_FL_PUNCH_HOLE` arena reclamation, introducing lock-free `ShardedSIEVE`, 64-shard RCU `RevocationCache`, zero-clone `Principal.User`, and atomic-refcount POSIX warm path:

| Benchmark | Baseline (`8204406c`) | v6 (`3b32f516`) | Observed change |
| --- | --- | --- | --- |
| `segcache` 2 MiB `PutAndOpenArena` | `68,924 ns/op` · `30.43 GB/s` · `230 B/op` (`6 allocs`) | **`44,439 ns/op` · `47.19 GB/s` · `149 B/op`** (`3 allocs`) | **~1.55x faster; 50% fewer allocs** (vs `PutAndGetBytes` `227,036 ns/op`, `2 MiB/op`) |
| `segcache` 2 MiB spill `OpenSegment_WriteTo` | `61,238 ns/op` · `34.25 GB/s` · `482 B/op` | **`63,192 ns/op` · `33.19 GB/s` · `499 B/op`** | **~5.6x faster** than `Get_ReadFile` (`354,328 ns/op` · `5.92 GB/s` · `2.1 MiB/op`) |
| `RevocationCacheParallelHotRead` (12-core single key) | — | **`2.122 ns/op` · `0 B/op` · `0 allocs`** | Wait-free RCU `atomic.Pointer` |
| `ShardedSIEVEParallelHotRead` (12-core single key) | — | **`33.93 ns/op` · `0 B/op` · `0 allocs`** | Read-lock-free visited bit |
| `ResolveTokenParallelHotRead` (12-core single key) | — | **`59.07 ns/op` · `48 B/op` · `1 alloc`** | Zero `User.Clone()` |
| `POSIXBackendParallelStat` | — | **`354.9 ns/op` · `232 B/op` · `3 allocs`** | Atomic warm refcount |
| `SchedulerConcurrentContinuousSeek` | `16.52 µs/op` · `5,853 B/op` | **`17.45 µs/op` · `5,269 B/op`** | -10% bytes/op |
| `GridPlaybackOverlay` (`playstate`, 0 / 8 / 8,192 deltas) | `10.91` / `147.6` / `221.6 ns/op` (`0 B/op`) | **`11.10` / `148.0` / `231.5 ns/op`** (`0 B/op`) | Zero allocations |
| `GridPlaybackOverlay` (`catalog`, 0 / 8,192 deltas) | `1.42` / `165.5 ns/op` (`0 B/op`) | **`1.457` / `535.4 ns/op`** (`0 B/op`) | Zero allocations |

## 3. High-concurrency playback state & stateless direct delivery (real PG17)

### 1,024 concurrent viewers playstate pressure (`TestPG17StateCost`, `GOBY_STATE_VIEWERS=1024`)

Removing global `pendingMu` (sharded into 64 `activeShards`/`pidShards`), converting `playstate.Overlay` to `RWMutex` + intrusive SIEVE, and collapsing `CommitPlaybackStop` into a 1-RTT CTE:

| Phase (1,024 viewers) | Baseline (`8204406c`) | v6 (`3b32f516`) | Observed change |
| --- | --- | --- | --- |
| `admit` | `4.87 ms` wall · `p99 = 1.39 ms` · `0 B` WAL | **`0.743 ms` wall · `p99 = 0.030 ms` · `0 B` WAL** | **~6.6x wall; ~46x lower p99** |
| `present` | `43.12 ms` wall · `p99 = 1.30 ms` · `550,400 B` WAL | **`36.85 ms` wall · `p99 = 0.311 ms` · `550,544 B` WAL** | **~4.2x lower p99** |
| `all` (6 full heartbeat rounds) | `p99 = 0.53–1.07 ms` | **`p99 = 0.018–0.098 ms`** | **~10x–30x lower p99** |
| `mixed` (6 heartbeat + catalog rounds) | `p99 = 0.48–0.86 ms` | **`p99 = 0.014–0.091 ms`** | **~10x–35x lower p99** |
| `stop` (1,024 presented stops, 1-RTT CTE) | — | **`137.72 ms` wall · `p99 = 36.12 ms`** | Single PG round-trip per stop |
| `replay` (1,024 duplicate stops) | `0.53 ms` wall · `p99 = 0.16 ms` · `0 B` WAL | **`0.220 ms` wall · `p99 = 0.002 ms` · `0 B` WAL** | **~80x lower p99** |

### 64-viewer stateless signed direct delivery (`TestPG17DirectScaling`, `pg_stat_statements` enabled)

| Phase (64 concurrent viewers) | Ranges | Wall ms | p99 ms | PG `selects` | PG `rich_queries` |
| --- | ---: | ---: | ---: | ---: | ---: |
| `emby_hot` | 2,048 | 35.28 | 5.72 | **0** | **0** |
| `native_hot` | 2,048 | 34.84 | 4.81 | **0** | **0** |
| `negotiated_hot` | 2,048 | 34.75 | 5.34 | **0** | **0** |

## 4. Large-scale ingest & Tantivy binary-IPC catalog search (real PG17)

### Directory-tree ingest reconciliation (`BenchmarkPG17IngestLargeScale`, real PG17)

Explicit Go-transaction materialized summaries (`media_versions.(duration_ms, primary_asset_id)` and `catalog_container_counts`, zero PG triggers), `ShardedSIEVE` tree scan cache, coalesced local disk ingest jobs, and unified sidecar handling:

| Workload | Baseline (`8204406c`) | v6 (`3b32f516`) | Speedup |
| --- | ---: | ---: | ---: |
| `WarmTV_5000eps` (unchanged rescan, 0 PG WAL writes) | `81.97 ms` (~61k eps/s) | **`45.49 ms`** (~110k eps/s) | **1.80x** |
| `ColdMovies_2000files_MultiVersionMultiPart` | `513.19 ms` (~3.9k files/s) | **`343.24 ms`** (~5.8k files/s) | **1.50x** |
| `IncrementalReUpsertTV_1000eps` | `2,958.46 ms` | **`298.13 ms`** | **9.92x** |
| `ColdTV_5000eps` | `4,726.99 ms` | **`1,222.80 ms`** | **3.87x** |

### Binary-IPC Tantivy (`goby-search`) & PG17 fallback grid

- **10k items (`TestPG17Tantivy10kLatencyComparison`, real PG17 + `goby-search` binary IPC + `crossbeam-channel` reader pool):**
  - Cold index build: **`146 ms`**
  - Multi-facet + RBAC + unwatched + deep page (`total=1485`): **`5.58 ms`**
  - 4-char CJK + RBAC search: **`1.42 ms`**
- **100k items PG17-only fallback (`TestPG17GridCost`, Tantivy disabled):**
  - Varied scattered (24): `717 ms`; deep midpoint (24): `665 ms`; adjacent (24): `247 ms`
  - Concurrent HTTP Emby grid (256 requests): **`660.1 req/s`**, **`p99 = 75.38 ms`**

## 5. Real split `goby-video-worker` concurrent seek & resume cost

Measured inside `runtime-slim` using `TestSoftwareJumpOutputCost` (`0917556a`) with `/usr/local/bin/goby-video-worker` (software H.264 encoder, 4 concurrent viewers: 3 foreground jump viewers × 8 targets = 24 segments + 1 sequential bystander × 8 segments = 32 requested segments total) against a local synthetic 160 s 640×360 24 fps 2 s-GOP MP4 fixture:

| Pool slots | Mode (`seek` / `resume`) | Wall ms | Emitted segs | Unconsumed bytes | Foreground p95 ms | Bystander p95 ms |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 4 | `seek=false, resume=false` | 4,917 | 32 | 6,641,955 B | 520.23 | 495.08 |
| 4 | `seek=true, resume=false` | 4,743 | 32 | 841,464 B | 527.63 | 508.86 |
| 4 | `seek=false, resume=true` | 3,514 | 32 | **0 B** | 491.06 | 489.80 |
| 4 | `seek=true, resume=true` | 3,549 | 32 | **0 B** | 526.71 | 531.27 |
| 2 (saturated) | `seek=false, resume=false` | 7,427 | 32 | 1,389,630 B | 1,051.05 | 919.60 |
| 2 (saturated) | `seek=true, resume=false` | 6,927 | 32 | **0 B** | 1,103.87 | 808.21 |
| 2 (saturated) | `seek=false, resume=true` | 6,584 | 32 | 94,123 B | 1,313.04 | 1,299.56 |
| 2 (saturated) | `seek=true, resume=true` | 6,679 | 32 | **0 B** | 1,253.09 | 1,273.59 |
