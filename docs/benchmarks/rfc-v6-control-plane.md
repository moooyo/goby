# RFC v6: catalog and playback CPU

2026-12-15 · Baseline `93d2cd71` · [Prior measurements](../architecture/rfc-v6-release-evidence.md)

## Scope and method

The goal was to investigate the earlier single-run playback negotiation and native home/search regressions. The comparison uses the baseline product with the new benchmark file only, and the candidate including its matching search binary. It measures **HTTP requests and aggregate CPU**, not rendered video, device performance or an independent Emby server. All media and state were synthetic, local and disposable.

- Linux, Go 1.27.4, PostgreSQL 17, cgroup v2. A 4-CPU cgroup ran the Go server, loopback HTTP driver, Tantivy process and any local child processes. A separate 2-CPU cgroup ran PostgreSQL on tmpfs. No remote worker or GPU participated. CPU seconds are the sum of both `usage_usec` deltas for the named phase, including the driver and incidental background work. They are not elapsed seconds. SQL statement time is not CPU time.
- Register 10,000 local copies of an 8 s 320×180 AV1/AAC fixture, rescan, seed 49,950 catalog items, 200 active accounts and 200,000 history rows. Vary registered accounts from 5,000 to 50,000 while holding the active cohort and item history fixed. The scan leaves 10,000 probes pending. The projection phase includes refresh, runtime start and search catch-up; it is not full media analysis.
- For each setup, issue 20,000 requests per mixed browse phase with 100 workers. The Emby adapter mix rotates views, resume, next up, latest and library grid. The native mix alternates home and the same CJK query. The 100 sequential playback creations include the first manifest and remux warm-up. Hot remux and alternating adapter progress/native time jumps use 100 independently negotiated native tickets, two rounds of 150,000 requests each. The seek CPU interval includes a final flush.
- After jumps, report the first 5,000 home requests separately from two 50,000-request warm rounds. Then run three rounds each of repeated search and varied numeric search (5,000 requests/round), fresh starts with unique create operations (500/round), and explicit position replans with increasing intent revisions (500/round). Times are not equivalent to first-frame latency. A single common search phrase is intentionally a high-overlap workload. The varied queries are a control, not a typical language distribution.

## What changed

**Index projection.** On a freshly populated database before automatic statistics collection, `EXPLAIN (ANALYZE, BUFFERS, TIMING OFF)` showed 49,950 rows entering expensive joins for a 1,000-item page, including 10,000 full scans each of `playable_segments` and `media_assets`. The first diagnostic page took 10.53 s with 4.7 million shared buffer hits. After statistics changed, the same query could instead take milliseconds. The fix limits the active item set before expanding metadata, versions and media. Both version-owned files and segment references contribute active video codecs and height. Duplicate links are harmless for distinct codec sets and maximum height. Library deletion is filtered before pagination so it cannot create false end-of-data.

**Browse and search.** Resume, Next Up and Latest use the same bounded per-user shelf cache and generation checks. Item-level restrictions bypass this cache. Concurrent unfiltered Latest reads can share only a static projection for the exact sorted library set, page size and settled outbox watermark. The batch releases its database connection before waiting. Every caller hydrates their own watched, favorite and container rollup state. Resume probes one ordering row per item instead of joining all orderings repeatedly. An intermediate build that accelerated index creation without addressing cold shelves exposed a post-seek home p99 above 600 ms; the cold and warm phases are now separate.

Overlapping static search/grid requests share one IPC read for the full serialized query, including access filters, generation and commit boundary. The flight retains no completed result. Large user-specific watched/favorite ID sets bypass coalescing. Mutating a result or canceling a waiter does not change another reader's data. Tantivy uses its already loaded summary for tie-breaking instead of opening two fast fields per hit. The index format did not change.

**Playback.** Explicit start positions, including zero, do not load resume state. Implicit resume on playable leaves uses one primary-key read instead of container rollup joins. Point overlays no longer scan and clone the user's full recent delta map. In a local Go microbenchmark with a fixed test clock and 1,024 deltas the median changed from 28,335 ns and 180,353 bytes per lookup to 14.6 ns and zero allocated bytes. This is only the in-memory overlay, not a full request.

PG admission and first presentation pipeline separate statements after the per-user lock, preserving READ COMMITTED visibility for competing transactions. The write itself returns the allocated owner version. Prepared and simple protocols both passed a 16-contender, two-slot test covering expiration, retry at cap, stale intent, identity mismatch and repeated first presentation. The optimization does not relax completion or receipt checks.

## Results

Order: candidate 5k, baseline 5k, baseline 50k, candidate 50k. Each is one fresh deployment. Tables show medians across the rounds described above, including medians of round p99s, not pooled p99s. Single-phase measurements (registration, rescan, projection, mixed browse, initial negotiations and post-jump refill) are individual observations. The two runs per user count did not perform a manual `ANALYZE`. All four completed with zero HTTP errors. The baseline and candidate each used their own production code and the same test file.

Projection wall time changed from 23.929 to 1.205 s at 5k and 27.841 to 1.036 s at 50k. The corresponding 100 sequential starts took 298 → 181 ms and 375 → 171 ms, including the first warm-up. These observations do not establish a linear relationship to registered user count.

### 5,000 registered users

| Work per phase or round | Combined CPU s, old → new | CPU change | Requests/s, old → new | p99 ms, old → new |
| --- | ---: | ---: | ---: | ---: |
| 10,000 registrations | 4.635 → 3.606 | -22.2% | — | — |
| 10,000 unchanged | 0.187 → 0.185 | -1.1% | — | — |
| 49,950 search documents | 24.597 → 1.753 | -92.9% | — | — |
| 20k adapter shelf/grid requests | 31.683 → 3.806 | -88.0% | 2,771 → 21,522 | 169.26 → 53.81 |
| 20k native home/search requests | 16.710 → 4.238 | -74.6% | 4,506 → 24,501 | 72.14 → 14.58 |
| 100 sequential starts + warm-up | 0.336 → 0.212 | -36.8% | — | — |
| 500 starts at concurrency 100 | 1.010 → 0.565 | -44.0% | 1,300 → 2,941 | 98.75 → 63.06 |
| 500 replans at concurrency 100 | 0.927 → 0.459 | -50.5% | 1,654 → 4,756 | 93.83 → 32.62 |
| 5k home requests after jumps | 1.068 → 0.839 | -21.5% | 18,350 → 20,978 | 72.85 → 50.31 |
| 50k warm home requests | 6.869 → 6.348 | -7.6% | 20,759 → 21,731 | 22.27 → 21.66 |
| 5k same-term searches | 7.630 → 1.927 | -74.7% | 2,671 → 8,516 | 56.15 → 31.78 |
| 5k distinct numeric searches | 2.438 → 2.464 | +1.1% | 9,444 → 7,243 | 48.95 → 29.86 |
| 150k hot remux requests | 11.764 → 11.260 | -4.3% | 42,262 → 50,086 | 10.57 → 10.51 |
| 150k progress/jump requests | 16.115 → 15.527 | -3.6% | 29,368 → 30,562 | 17.24 → 15.98 |

### 50,000 registered users

| Work per phase or round | Combined CPU s, old → new | CPU change | Requests/s, old → new | p99 ms, old → new |
| --- | ---: | ---: | ---: | ---: |
| 10,000 registrations | 3.595 → 4.336 | +20.6% | — | — |
| 10,000 unchanged | 0.217 → 0.157 | -27.5% | — | — |
| 49,950 search documents | 28.487 → 1.586 | -94.4% | — | — |
| 20k adapter shelf/grid requests | 28.177 → 4.103 | -85.4% | 3,066 → 19,986 | 113.22 → 87.59 |
| 20k native home/search requests | 13.962 → 4.167 | -70.2% | 6,060 → 24,654 | 63.03 → 14.62 |
| 100 sequential starts + warm-up | 0.271 → 0.185 | -31.6% | — | — |
| 500 starts at concurrency 100 | 0.934 → 0.468 | -49.9% | 1,654 → 4,498 | 96.34 → 69.43 |
| 500 replans at concurrency 100 | 0.786 → 0.388 | -50.6% | 1,748 → 4,865 | 91.06 → 68.08 |
| 5k home requests after jumps | 0.778 → 0.528 | -32.1% | 34,512 → 42,913 | 77.07 → 34.96 |
| 50k warm home requests | 2.914 → 3.078 | +5.6% | 63,322 → 59,662 | 5.36 → 5.71 |
| 5k same-term searches | 6.186 → 1.410 | -77.2% | 3,493 → 19,495 | 58.40 → 10.12 |
| 5k distinct numeric searches | 2.116 → 2.164 | +2.3% | 10,763 → 11,233 | 48.34 → 47.72 |
| 150k hot remux requests | 7.970 → 8.347 | +4.7% | 67,149 → 64,186 | 5.20 → 5.51 |
| 150k progress/jump requests | 6.962 → 7.025 | +0.9% | 79,191 → 78,638 | 4.69 → 4.69 |

### Interpretation and limits

The most consistent changes were lower CPU for projection, repeated browse/search and playback admission. The mixed search improvement is dominated by repeated queries, not a comparable speedup for unique terms. For 5k users, varied searches used 1.1% more CPU and lost 23.3% throughput despite lower p99. At 50k they used 2.3% more CPU with slightly higher throughput. Do not claim a varied-query improvement. No scan or media-plane change was targeted. The 50k run used 20.6% more CPU for initial registration, 5.6% more on the warm home path and 4.7% more on hot remux. Registration happens before the additional users are created. It cannot be attributed to growth in registered users.

Host load varied significantly: within the same 5k candidate run hot remux changed from 64,751 to 35,422 requests/s between rounds, and both 5k builds ran much slower on mixed jumps than their 50k counterparts. Preserve these observations rather than selecting the fastest round. Compare repeat runs on dedicated cores before drawing conclusions from small deltas or provisioning capacity. Long-file ingest, sustained viewer stalls, wasted reads, first-frame timing and remote encoding costs require separate tests.

An additional fresh 5k candidate run used the final rebuilt search binary. Projection took 1.116 s, 100 sequential starts took 171 ms and the post-jump refill p99 was 39.13 ms. The two warm home rounds reached 56,634 and 57,833 requests/s; median varied search was 11,347 requests/s. This was a repeat, not a replacement for the slower paired result above.

The final Go race suite passed across 47 distinct packages with tests. An initial slow-client fan-out test timed out on the healthy socket. It now waits for a KeepAlive acknowledgement after the HTTP upgrade before measuring delivery; the original 500 ms push bound and payload assertions remain. Twelve focused repeats passed. Twelve Rust search tests and twelve isolated PG17 cases passed, including an extra one-connection outbox refresh test, cross-user Latest isolation, out-of-order transactions, page boundaries and CJK ranking. No hosted CI result is implied.

## Reproduction

Use an isolated, disposable database **only**. The test drops and recreates the public schema. Build `cmd/goby-search` with `cargo build --locked --release`. Set `GOBY_PG17_TEST_URL` in the test environment without logging it. Provide `GOBY_SEARCH_BIN` and `GOBY_BENCH_LOCAL_MP4` as local paths. Mount the disposable PG cgroup's `cpu.stat` read-only in the test container and set `GOBY_BENCH_PG_CPU_STAT` to that file. The test reads its own `/sys/fs/cgroup/cpu.stat`. Use the same media, benchmark source, CPU quotas and counters in both builds. Run serially and replace the database between builds.

```sh
GOBY_RUN_SCALE_BENCH=1 GOBY_BENCH_CONTROL=1 GOBY_BENCH_USERS=5000 \
GOBY_BENCH_REQUESTS_PER_VIEWER=200 GOBY_BENCH_MEDIA_REQUESTS_PER_VIEWER=1500 \
GOBY_BENCH_MEDIA_ROUNDS=2 go test -count=1 -v -timeout 10m \
  -run '^TestPG17ScaleBenchmarks$' ./cmd/goby

go test -run '^$' -bench '^BenchmarkPointPlaybackOverlay$' -benchmem -count=3 ./internal/core/catalog
```

Repeat with `GOBY_BENCH_USERS=50000`. For a separate control, set `GOBY_BENCH_ANALYZE=1` in **both** builds to update planner statistics after search projection and before browse. It does not change production behavior. The original default benchmark still supports duration-based execution without these optional switches.
