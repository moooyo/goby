# Catalog grid scaling: ranking and viewer overlays

This follows the [direct delivery and ingestion report](ingestion-seek-direct.md). The earlier 512-movie grid regression motivated this experiment. It is not possible to attribute the entire earlier regression to one cause: the database, driver, protocol path and host load differ. The comparisons below use the same Go harness and PostgreSQL database in both arms and switch only the real Rust search binary (baseline `b153fd61` versus this change). Go overlay changes are measured separately.

## What changed

- A Tantivy reader owns up to 32 recent grid windows. A window covers whole pages up to 192 ranked addresses; only requested summaries are read. A requested range that straddles a window goes through normal ranking. Entries with more than 16 tags or more than 1,024 stored bytes are not retained as summaries. Keys above the 4 KiB admission threshold and sparse user include/exclude sets bypass reuse.
- Each key includes all static access restrictions, filters and ordering. Only pagination is normalized. Concurrent requests for the same window share the ranking step. The directory lock is not held during ranking or document reads. Reload, including commit, reset and dirty idle-writer release, retires older generations. A delayed old reader cannot publish into a newer directory. No on-disk schema, API, user-state cache or protocol change is needed.
- Repeated deep windows with identical filters can promote one sorted set of segment-local ranks. This is limited to indexes of at most 1,048,576 live documents and 64 segments; larger indexes still use bounded windows. It is not a copy of all stored metadata. A filter change can evict the deep order, and an in-flight reader may temporarily hold an older one. The merge resolves a title ordinal only when its segment head changes. The first deep request still pays for selection and promotion costs a full sort. This is a CPU-for-memory trade, not constant-time cold ranking.
- PostgreSQL and recent progress remain per viewer. Pages of at most 128 items probe the user's recent changes under one shard lock, without cloning the entire map. Large lists use the snapshot path. A conservative earliest-expiry deadline avoids scanning the map on every heartbeat. Refreshes may cause one early sweep, but expired entries do not hide a newer database value.

## Reproduce

Use an isolated, disposable PostgreSQL 17 database **only**. The test resets the public schema. Set `GOBY_PG17_TEST_URL`, `GOBY_SEARCH_BIN` (candidate) and `GOBY_GRID_REFERENCE_BIN` (baseline release executable). Build both search executables with `cargo build --release --locked`. Run on a local volume with separate compiler scratch; no physical media is required. Without a reference binary the test runs just one correctness arm, as in CI.

```sh
GOBY_RUN_GRID_COST=1 GOBY_GRID_SIZE=1000000 GOBY_GRID_SHUFFLE=1 \
  go test -mod=readonly -count=1 -timeout 18m -v -run '^TestPG17GridCost$' ./cmd/goby
go test -run '^$' -bench BenchmarkGridPlaybackOverlay -benchtime=200ms -benchmem ./internal/core/catalog
```

Test host: shared Linux amd64, 4 CPU cores shared by the application and PG17, `GOMAXPROCS=4`, four search read threads, 64 MiB writer setting. The application container had 4 GiB and PG17 had 3 GiB. When measuring CPU, mount the dedicated PostgreSQL cgroup v2 `cpu.stat` read-only in the application container and point `GOBY_BENCH_PG_CPU_STAT` to it. Use a private cgroup namespace so `/sys/fs/cgroup/cpu.stat` covers the test process and its search subprocess. Add the two `usage_usec` deltas per phase **before** taking the median. CPU includes the in-process driver, JSON decoding and result checks. It excludes data seeding and index construction. Request rates do not measure a network, browser, decoder, or official Emby server.

Each scale has as many synthetic registered user rows as movie rows. Only 32 accounts have library grants, independent sessions and sparse history. These are **not** a million active users, playback sessions, scanned movies or full media indexes. The reference engine projects the database once, then the two engines reopen that same index in order A/B/B/A/A/B. The one-million-row projection took 14.42 s with ordered titles and 14.64 s with shuffled titles in the reported runs; neither is a comparison of rebuild speed. Each phase reports the median over three runs per engine. The shared host and short samples limit precision.

## Concurrent Emby-compatible handler

The HTTP phase opens a fresh search process independently from the raw grid phases. Warm each viewer on page zero, then rotate the first 20 pages of 24 items. Each response must contain the exact order, total, favorite flags and per-viewer position; the harness checks that grid calls actually reached the engine and did not fall back to SQL. After timing, change PG state and write-through progress on already-read pages and check every account again.

| Items and registered users | Title order | Requests per arm per run | CPU ms before → after | Requests/s before → after | p99 ms before → after |
| --- | --- | ---: | ---: | ---: | ---: |
| 512 | ordered | 1,024 | 333 → 316 | 9,744 → 10,051 | 6.02 → 5.46 |
| 512 | shuffled | 1,024 | 340 → 307 | 9,540 → 10,473 | 6.15 → 5.80 |
| 100,000 | ordered | 256 | 277 → 85 | 3,373 → 8,997 | 19.76 → 7.42 |
| 100,000 | shuffled | 256 | 311 → 99 | 2,897 → 7,536 | 18.94 → 7.89 |
| 1,000,000 | ordered | 256 | 1,726 → 114 | 580 → 4,566 | 108.72 → 35.82 |
| 1,000,000 | shuffled | 256 | 1,746 → 142 | 565 → 4,077 | 152.67 → 38.74 |

The large benefit is specific to common page and filter reuse. Small-library CPU fell 5–10% here, not enough to assert that the earlier network benchmark's 25.6% regression has been fully explained or eliminated.

## Direct grid requests

The ordered run visits adjacent pages, then pages near the midpoint, then scattered offsets. The shuffled run permutes title ranks relative to item IDs and runs **scattered offsets first** in a fresh process, then midpoint and adjacent pages. The latter phases can reuse earlier work; do not describe them as cold. The harness checks IDs by inverting the permutation. All figures below are cumulative CPU ms per sequence, not ms per request.

| Size / order | Requests per phase | Scattered before → after | Midpoint before → after | Adjacent before → after |
| --- | ---: | ---: | ---: | ---: |
| 100k ordered | 24 | 65.6 → 51.8 | 67.8 → 25.4 | 48.2 → 13.8 |
| 100k shuffled | 24 | 72.6 → 70.4 | 69.7 → 23.8 | 52.1 → 11.1 |
| 1M ordered | 12 | 335.2 → 26.5 | 365.8 → 121.1 | 219.2 → 37.1 |
| 1M shuffled | 12 | 389.4 → 149.1 | 405.4 → 43.9 | 241.0 → 28.2 |

Cold-start scattered reads improved only 3% at 100k, versus 61.7% at 1M. After the shuffled 1M scattered phase, app-cgroup anonymous memory sampled from `memory.stat` was 18.4 MiB versus 54.9 MiB (medians). This includes Go, the search process and allocator retention. It is not a peak or a bound on total RSS. Continuously changing filters, frequent commits and larger-than-cap libraries will have different reuse rates.

An additional independent run of the shuffled 1M fixture after strengthening the state checks showed 329.7 → 130.2 ms CPU for cold-start scattered reads and 1,323.1 → 124.6 ms CPU for the 256 handler requests (p99 95.56 → 31.47 ms). The sampled anonymous memory was 18.6 → 54.8 MiB. These are separate three-run medians, not pooled with the table.

## Active viewer overlay

Linux Go microbenchmark at four CPUs, fixed test clock, median of three runs per version. Copy `overlay_grid_test.go` unchanged to the baseline when comparing. Each page has 24 items. These are recent unexpired write-through deltas for **one** user, not a database history count. The fixed clock deliberately isolates the hot path, not the cost of expiration sweeps.

| Deltas | Page ns/op before → after | Page B/op before → after | Heartbeat ns/op before → after |
| ---: | ---: | ---: | ---: |
| 0 | 10.9 → 11.5 | 0 → 0 | — |
| 8 | 309 → 187 | 752 → 0 | 71 → 35 |
| 1,024 | 33,458 → 290 | 180,352 → 0 | 6,879 → 38 |
| 8,192 | 303,381 → 276 | 1,442,484 → 0 | 56,246 → 37 |

The empty-overlay control did not improve. The high-cardinality rows are stress cases, not an estimate of normal viewing history. The next measurements should vary access policies, edits, sorting and history distributions concurrently with playback, rather than infer playback capacity from these browse-only tests. The [playback state pressure report](playback-state-pressure.md) separately measures independent playback instances and concurrent catalog projection reads.
