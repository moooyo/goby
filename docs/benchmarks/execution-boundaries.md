# Execution, storage and scale boundaries

Baseline: `ce0cb43f`. Measurements below describe independent experiments, not one simultaneous load. Linux/amd64, four shared logical CPUs (`GOMAXPROCS=4`), local synthetic data, no NAS, GPU load or browser playback. Where used, PostgreSQL 17 ran in its own disposable container on the same CPUs. Server-and-driver CPU includes the client; PostgreSQL CPU comes from its cgroup. The driver and servers share a process unless noted. Results from intermediate subsystems are identified below. See the [deployment guide](../../deploy/oci/README.md#work-placement-and-storage-budgets) before changing roles or schemas.

## 1. Execution and resource isolation

The scheduler uses queue and caller deadlines, observed segment duration, coalesced demand and active continuations to select waiters. Credits and cross-class rescue bursts are bounded. There is no fixed producer sleep or promise to meet every deadline. The runner limits claims **before** reserving a job lease; existing work drains and one claimant can still progress. Local signals include foreground compute contention, media I/O and remux pressure, active native media responses, foreground database occupancy and Go memory-limit pressure. This is not system CPU or network QoS. The HTTP counter does not cover direct Emby calls into the service.

Real software experiment: `TestSoftwareJumpOutputCost/time_addressed_true_resume_false`, two slots, three jumping sessions (24 requests) and eight sequential requests, plus 128 background jobs on synthetic H.264/AAC media with subtitles. The software helper actually encodes. This measures server output, not displayed frames. Use `GOBY_COST_SATURATED=1`, `GOBY_COST_MP4` and `GOBY_COST_BACKGROUND` with the helper executables on PATH. Compare three pairs in baseline/candidate, candidate/baseline, baseline/candidate order. Report medians of the per-run statistics; these are small samples.

All six final runs emitted exactly 32 segments with no unconsumed output and completed all 128 background jobs. Median sequential p95 **777.24 → 925.40 ms**, jump p95 **1,802.87 → 1,896.94 ms**, foreground wall **10,967 → 11,139 ms**. The sequential samples ranged from 653.49–1,406.91 ms on the baseline and 689.30–1,424.66 ms on the candidate. An earlier three-pair run before the ordinary-seek fairness cap showed 705.70 → 704.68 ms sequential and 1,788.20 → 1,872.91 ms jump p95. **Neither run establishes a latency win.** Keep the overloaded software case open; simulated queue fairness is not a substitute for meeting playback deadlines.

## 2. Physical reads and direct delivery

Remote file data uses a unified page namespace (normally 64 KiB), contiguous extents, shared in-flight pages and probationary/protected queues. Sequential demand ramps up; cancellation detaches only that consumer. Downloads do not promote pages. POSIX seekable files retain their independent offsets and `ServeContent` path. Budgeted remux assembly and optional streaming cache fills can decline admission. These limits do not include all decoder memory, returned spans or retained cache entries.

`BenchmarkBlockCacheLargeOffsetContinuousSeek`, three pairs, four CPUs, synthetic 64 GiB origin. Median 32 KiB cold reads at large offsets dropped from **19.547 to 9.521 µs** and **256 to 64 KiB** per operation at the origin. Mid-read cancellation took 6.390 versus 4.899 µs; both stopped after 16 KiB with zero admitted entries. These arms used 1,024 iterations. The original 4 KiB warm-up no longer warms the full 1 MiB working set on the smaller pages. Repeating with the same full-span warm-up on both revisions and 500,000 iterations showed **44.84 to 55.95 ns** for 4 KiB reads (slower, zero allocations per operation). This is not a network-storage latency benchmark.

### 4,096 HTTP readers

`TestPG17DirectScaling/native` with a distinct small MP4, account, signed URL and goroutine per reader. Use `GOBY_RUN_DIRECT_SCALING=1`, `GOBY_DIRECT_VIEWERS=4096`, `GOBY_DIRECT_MP4`, `GOBY_DIRECT_HZ`, optionally `GOBY_DIRECT_LARGE_RANGE=1` for 256 KiB. Raise the FD limit (32,768 here). A cold burst precedes a ten-second scheduled hot phase. Check status, Content-Range and every byte. Latencies include accumulated delay from the planned request start. Late means longer than one request interval. The same delivery build was used across these runs, before the final worker-cache and ingest adjustments.

| App memory | KiB × Hz per reader | Late / scheduled | Hot p99 ms | Hot wall s |
| --- | --- | ---: | ---: | ---: |
| 3 GiB | 64 × 4 | 162,320 / 163,840 | 9,046.696 | 18.848 |
| 3 GiB | 64 × 2 | 0 / 81,920 | 226.420 | 10.000 |
| 5 GiB | 256 × 1 | 11,792 / 40,960 | 6,672.900 | 15.141 |
| 5 GiB | 64 × 4 | 1,276 / 163,840 | 222.129 | 10.000 |
| 5 GiB | 256 × 1 | 0 / 40,960 | 137.719 | 10.000 |
| 5 GiB | 64 × 2 | 0 / 81,920 | 1.829 | 10.000 |

The two 10 GiB workloads have different request counts and deadlines. In the fixed-5-GiB sequence, 64 KiB × 4 and 256 KiB × 1 consumed 27.18 and 14.90 combined CPU seconds respectively. Fixture pages, client buffers, the process and network all compete for resources. Variance across repeats precludes a stable 1 GiB/s claim. The lighter 512 MiB/s workload met its schedule in two short trials, not an availability guarantee. A passing correctness test alone is insufficient.

## 3. Partitioned scans and user state

Scan storage in UTF-8 byte order against 4,096-row PostgreSQL keyset pages. The partition target defaults to the larger of 1,024 media entries and twice the write batch. Closed directories can flush while parent context remains live. Only checkpoint after committed partitions at safe boundaries. Force a full scan to discard a checkpoint. A resumed or prefix pass does not infer missing files; the next clean full enumeration reconciles them. Excess missing candidates spill locally and are applied in batches of 2,048 after EOF. A single huge directory, sidecar context, move candidates and explicit delta inputs can still dominate memory. `ScanDelta` accepts trusted change sets, not a new filesystem watcher. A missing directory marker alone is not proof that object-store children are gone.

`BenchmarkPG17IngestLargeScale`, three interleaved pairs, `-benchtime=1x`, real PG17, synthetic in-memory walker, durable job enqueue but no downstream probe execution. Median wall time and cumulative Go allocation (not peak RSS):

| Work | Baseline → candidate ms | MB allocated |
| --- | ---: | ---: |
| Cold TV, 5,000 episodes | 1,125.21 → 1,126.94 | 207.27 → 209.99 |
| Unchanged TV | 28.20 → 30.69 | 16.83 → 19.29 |
| 2,000 multi-version / multi-part files | 247.61 → 241.66 | 46.52 → 47.81 |
| 1,000 changed episodes in a full pass | 253.66 → 325.19 | 57.29 → 59.14 |

The last row is not a trusted delta feed. The new design trades additional paging and partition work for resumability and avoiding a resident full-library map. It does **not** demonstrate faster general ingestion.

The admin directory now uses keyset pages (50 default, 200 maximum) and case-insensitive username prefix matching. Only returned users' grants are fetched. `total` is page length; follow `has_more` and `next_cursor`. This does not convert every small administrative collection to a paged API. User-state writes stamp the transaction ID. The next reconciliation begins at the previous snapshot xmin, not the highest seen ID, and advances only on success. Startup, epoch reset and periodic full passes remain. The PG gate includes an older writer committing after a newer writer and a reconciliation pass.

In a separate identity-only comparison (`TestPG17Population`, `GOBY_RUN_POPULATION=1 GOBY_DENSE_POPULATION=1`), one million non-default accounts and 1,048,576 history rows, two pairs in opposite order: mean combined startup CPU **454.86 → 486.01 ms**; unchanged reconciliation **339.73 → 0.95 ms**. Ten 50-row directory pages took 4.50–4.68 ms unfiltered and 4.37–4.76 ms with a mixed-case prefix. These are service calls, not HTTP or UI timings.

## 4. Role isolation, reuse and recovery

`TestPG17RolePlacement` runs five server instances against one disposable PG17 cluster. It checks queue placement, native range delivery, search projection and invalidation after a revision change. Search notification summaries promote to broader invalidation beyond 8,192 detail keys; the actual index still consumes the original events. Delivery nodes still require up-to-date authorization and catalog invalidation. Role separation does not elect a leader or provide database HA.

Independent schedulers prefer the same worker for comparable available capacity and equivalent cold windows. A worker can replay a **completed** range-source window for 30 seconds using four 8 MiB buckets, scoped by dataset generation, media revision, exact window, stream and encode settings. No streamed input, body subtitle job, failed, oversized or incomplete window is reusable. Admission still applies. The unit test uses two caller identities and a counting executor. A separate Linux test (`TestRealC11HelperBinaryEndToEnd`, `GOBY_TEST_REAL_HELPER_BIN`) used a resident Rust helper in software mode with a synthetic local H.264/AAC source. Two independently signed calls with distinct source URLs and session IDs consumed one additional encode, returning the same 236,292 bytes including terminal framing. These are handler calls on one worker, not two physical hosts. Contention, failover and eviction may still produce duplicates.

`TestPG17RoleSoak`, `GOBY_ROLE_SOAK=150s GOBY_ROLE_VIEWERS=1024`: one API and two delivery instances, local TCP, 1 TiB + 313 byte sparse file with 1,024 populated 64 KiB spans. Verified **1,536,000** offset-changing responses and final search visibility after **137** catalog mutations, with one controlled delivery shutdown and restart. The driver excludes the stopped instance; this is not automatic network failover or 1 TiB of physical media. No decoding. Use a disposable PG cluster, local sparse-capable storage and a test timeout exceeding the duration plus setup and teardown. The harness accepts 5 seconds through 72 hours.

## 5. Lifecycle and state capacity

Differential backups retain a full logical table snapshot and reuse only currently referenced objects from a verified full base. PG tests verify missing/wrong bases before writes, omission of obsolete blobs, restore and dataset rollover. The GC mark phase streams sorted keys to a local file with a fixed prefix directory and a bounded lookup page. Temporary disk and database sort work grow with the live set. Local and S3 pin readers stop GC rather than discarding protection when the live pin budget is exceeded. See the [offline runbook](../../deploy/oci/README.md#differential-cas-backups).

`TestPG17StateCost`, `GOBY_RUN_STATE_COST=1 GOBY_STATE_VIEWERS=100000`: isolated state-store experiment with 32 drivers, 100,000 distinct users, items and playback instances, synthetic event timestamps. This is not 100,000 concurrent network clients. The test verified ownership, final positions, zero leases after stop and exactly 100,000 terminal receipts after replay.

| Phase | Wall s | WAL bytes |
| --- | ---: | ---: |
| Admission | 14.251 | 67,566,704 |
| First presentation | 17.064 | 172,525,616 |
| 12 idle flushes | 0.000008 | 0 |
| Ten staggered 10% updates | 2.930 | 93,147,064 |
| Six complete updates | 21.283 | 763,348,928 |
| Six complete updates with catalog reads | 20.469 | 737,272,608 |
| Stop | 27.597 | 248,773,512 |
| Duplicate stop | 4.617 | 142,760 |

WAL accounting includes all writes on the disposable cluster. The test resets the schema; never aim this or the ingestion benchmarks at an existing database. The 10-million-item, 100-million-history and 24–72 hour targets remain unverified. Neither the short runs nor the mock-worker tests establish production capacity, real network partition tolerance or GPU throughput.
