# Single-instance simplification benchmarks (media plane, catalog, playstate and ingest)

Commit: `8204406c`. Measured on `test-env` (Linux/amd64, AMD Ryzen AI 9 H 365, 12 logical CPUs, Go 1.27.4) against disposable `postgres:17-alpine` containers on local tmpfs (`fsync=off`, `synchronous_commit=off`, `full_page_writes=off`), local synthetic fixtures only, zero NAS access, no GPU load, and no browser playback. These are single-run post-convergence measurements capturing each simplified subsystem independently—not one simultaneous production workload.

## 1. Full OCI image build & rootless runtime smoke

Built via `DOCKER_BUILDKIT=1 docker build -f deploy/oci/Dockerfile` (embedding Web Player `/` and Web Admin `/admin/` via `-tags embed_ui`, full Rust `goby-media-worker` linked against Debian Trixie `libav*`/`libplacebo`/`libass`/`libharfbuzz`/`libwoff`, and `goby-search` Tantivy):

- `runtime-slim` image size: **439 MB**.
- Hardened rootless smoke (`--read-only --cap-drop=ALL --security-opt=no-new-privileges:true`, UID `10001`):
  - `GET /healthz` → `200 {"status":"ok",...}`
  - `GET /` → `200` (`0.145 ms`)
  - `GET /admin/` → `200` (`0.154 ms`)
  - `GET /admin/v1/setup/status` → `200 {"initialized":false}` (`0.547 ms`)
  - `goby-media-worker --probe-hw software` → verified `["h264","hevc","av1"]` software encoders; resident warm pool initialized (`pool_size=4, warm_ready=1`).

## 2. Zero-copy shared Arena FD (`memfd_create` + `sendfile(2)`) & pure-Go direct L3 indexing

Linux/amd64 Go microbenchmarks (`-benchtime=200ms -benchmem`) comparing the previous heap-copying / `goby.idx.v2` round-trip paths against the new shared Arena FD (`PutArenaSegment` / `OpenSegment` / `SegmentHandle.WriteTo` via `/proc/self/fd`) and direct in-memory pure-Go L3 CMAF indexer:

| Benchmark | Previous / Round-Trip | Simplified / Direct | Observed change |
| --- | --- | --- | --- |
| `segcache` 2 MiB put + read (`PutAndGetBytes` vs `PutAndOpenArena`) | `136,605 ns/op` · `15.35 GB/s` · `2,097,161 B/op` (`1 alloc`) | **`68,924 ns/op` · `30.43 GB/s` · `230 B/op`** (`6 allocs`) | **~2.0x faster; ~9,118x less Go heap** |
| `segcache` 2 MiB NVMe spill read (`Get_ReadFile` vs `OpenSegment_WriteTo`) | `289,568 ns/op` · `7.24 GB/s` · `2,105,740 B/op` (`5 allocs`) | **`61,238 ns/op` · `34.25 GB/s` · `482 B/op`** (`6 allocs`) | **~4.73x faster; ~4,369x less Go heap** |
| `mediaframe` 40B Arena descriptor decode (`BenchmarkReadFrameMetaArena`) | — | **`14.97 ns/op` · `0 B/op` · `0 allocs/op`** | Zero allocations |
| Cold L3 MP4 index (12k video + 1.2k audio frames) | `735,977 ns/op` · `2,085,447 B/op` (`308 allocs`) | **`142,878 ns/op` · `389,251 B/op`** (`176 allocs`) | **~5.15x faster; -81.3% bytes allocated** |
| Cold L3 MKV index (500 clusters/cues) | `147,976 ns/op` · `300,149 B/op` (`3,988 allocs`) | **`86,952 ns/op` · `224,424 B/op`** (`3,915 allocs`) | **~1.70x faster; -25.2% bytes allocated** |

## 3. Stateless signed direct delivery & media-plane concurrency

`TestPG17DirectScaling` (`GOBY_RUN_DIRECT_SCALING=1 GOBY_DIRECT_VIEWERS=64 GOBY_DIRECT_STEADY=1 GOBY_DIRECT_SQL_STATS=1`) against a 1 MiB synthetic MP4 fixture with `pg_stat_statements` enabled:

| Phase (64 concurrent viewers) | Ranges | Wall ms | p99 ms | PG `selects` | PG `rich_queries` |
| --- | ---: | ---: | ---: | ---: | ---: |
| `emby_hot` | 2,048 | 28.44 | 4.05 | **0** | **0** |
| `native_hot` | 2,048 | 28.04 | 5.32 | **0** | **0** |
| `negotiated_hot` | 2,048 | 20.46 | 3.33 | **0** | **0** |

Additional media-plane & scheduler microbenchmarks (`-benchtime=200ms -benchmem`):

- `BenchmarkBlockCacheLargeOffsetContinuousSeek/WarmSameBlockRepeatedReads`: `45.93 ns/op` (`89.17 GB/s`, `0 allocs/op`).
- `BenchmarkBlockCacheLargeOffsetContinuousSeek/ParallelLargeOffsetColdSeek64GiB`: `11.64 µs/op` (`2.81 GB/s`, `64 KiB` origin read/op).
- `BenchmarkSchedulerConcurrentContinuousSeek`: `16.52 µs/op` (`5,853 B/op`).
- `BenchmarkSchedulerCancelLookup4096Sessions/ObserveCachedInWindow`: `153.2 ns/op`, `0 B/op`, `0 allocs/op`.
- `BenchmarkSchedulerPlaybackPressure`: `0.066 ns/op`, `0 B/op`, `0 allocs/op`.

## 4. Catalog Tantivy grid & unified `playstate` overlay

Measured with the compiled `goby-search` binary extracted from the OCI image against real PG17:

- **Parity (`CatalogProjector` + `SearchSyncer.EnqueueDelta` without `internal/platform/bus`):** `TestPG17TantivySearchAndFacetParity` (`0.38 s`) and `TestPG17SearchOutboxHardDeletesAndLibraryOps` (`0.27 s`) passed.
- **100,000 shuffled items + 100,000 registered users (`TestPG17GridCost`, `GOBY_GRID_SIZE=100000 GOBY_GRID_SHUFFLE=1`):**
  - Cold index build: `23.20 s`
  - Varied scattered (24 queries): `85 ms` wall; deep midpoint (24): `31 ms`; adjacent pages (24): `9 ms`
  - Concurrent HTTP Emby grid (256 requests): **`6,574.0 req/s`**, **`p99 = 19.20 ms`**
- **1,024 concurrent viewers playstate pressure (`TestPG17StateCost`, `GOBY_STATE_VIEWERS=1024`):**
  - `admit`: `4.87 ms` wall, `p99 = 1.39 ms`, `0 B` WAL
  - `present`: `43.12 ms` wall, `p99 = 1.30 ms`, `550,400 B` WAL
  - `all` (6 full heartbeat rounds): `p99 = 0.53–1.07 ms`
  - `mixed` (6 mixed heartbeat + catalog-read rounds): `p99 = 0.48–0.86 ms`
  - `replay` (1,024 duplicate stops): `0.53 ms` wall, `p99 = 0.16 ms`, `0 B` WAL
- **Unified 64-shard `playstate` overlay (`BenchmarkGridPlaybackOverlay`, 24-item page, Linux/amd64):**
  - `internal/core/playstate`: `0` deltas `10.91 ns/op`, `8` deltas `147.6 ns/op`, `8,192` deltas **`221.6 ns/op`**, all **`0 B/op, 0 allocs/op`**.
  - `internal/core/catalog` (delegating via `LivePlaystateOverlay`): `0` deltas `1.42 ns/op`, `8` deltas `99.92 ns/op`, `8,192` deltas **`165.5 ns/op`**, all **`0 B/op, 0 allocs/op`**.

## 5. Directory-tree ingest reconciliation (`seenIDSet` bitmap)

`BenchmarkPG17IngestLargeScale` (`-benchtime=200ms -benchmem`, real PG17, synthetic in-memory walker, durable job enqueue without downstream probe execution):

| Workload | Wall ms | Go allocs |
| --- | ---: | ---: |
| `WarmTV_5000eps` (unchanged warm rescan, zero PG WAL writes) | **81.97 ms** (~61k eps/s) | 15.67 MiB |
| `ColdMovies_2000files_MultiVersionMultiPart` | **513.19 ms** (~3.9k files/s) | 40.87 MiB |
| `IncrementalReUpsertTV_1000eps` | 2,958.46 ms | 51.04 MiB |
| `ColdTV_5000eps` | 4,726.99 ms | 175.28 MiB |

Note: the cold TV benchmark ran with `GOBY_PG17_TEST_URL` pointed at a single-container disposable PG17 instance sharing host CPUs with the Go test process; wall times are not directly comparable to earlier 4-CPU cgroup-pinned baselines without re-running both revisions on the same host and cgroup budget.
