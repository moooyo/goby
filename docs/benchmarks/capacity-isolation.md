# Capacity and isolation on four shared CPUs

Baseline `b4296006`. Separate the cost of registered accounts, active viewers, HTTP requests, physical storage work and background computation. A faster lookup is not a higher guaranteed stream count.

## What the load represents

Linux amd64, Go 1.27, PostgreSQL 17 with 256 MiB shared buffers, application and database each limited to 3 GiB on the same four CPUs. The HTTP client, server, scheduling timers and byte verification share the application cgroup. Reported CPU adds the two cgroup usage deltas per phase before summarizing runs. The synthetic sources are local; no network mount, hardware encoding, remote device decoding or WAN traffic. Only use a disposable isolated PG cluster: tests **drop the public schema** and optional statement counting resets cluster statistics. The [direct delivery report](direct-delivery-projection.md) describes fixture generation and CPU instrumentation.

## Direct playback

For `TestPG17DirectScaling/native`, set `GOBY_RUN_DIRECT_SCALING=1`, `GOBY_DIRECT_VIEWERS=1024`, `GOBY_DIRECT_MP4` and `GOBY_DIRECT_HZ`. A viewer has its own account, file, signed URL and goroutine. After a cold tail Range, each viewer requests different offsets on a ten-second absolute schedule with staggered initial offsets, reusing the local five-second MPEG-4/AAC fixture. Latency starts at the planned send time so a slow response cannot hide accumulated delay. A response arriving more than one interval after that start is late, not necessarily a playback stall. Check status, Content-Range and exact bytes. Use the same timed harness on the baseline. These tests measure a warm, page-cache-friendly workload, not storage throughput from a cold library.

- Repeated local requests still get distinct file descriptions and seek offsets. Keep `http.ServeContent`, file confinement and the kernel sendfile path. Reuse the root idle timer instead of allocating a new timer on every idle transition. Download admission is sharded by account and playback; limits, cancellation and runtime downgrades remain per playback.
- For S3 and WebDAV, share only overlapping size queries for the same backend instance, asset, revision and path. Never persist a completed result. A departing first reader cannot cancel a remaining reader. A controlled WebDAV origin with a 5 ms HEAD delay and 32 simultaneous readers in each of ten waves served 320 HEADs before, and 11, 10, 10 in three candidate runs. Both required one 128 KiB GET. Wall medians were 95.6 and 99.3 ms; this removes upstream work, not the round trip per wave. The file is logically 200 GiB plus 337 bytes.
- Linux `BenchmarkPOSIXRangeOpen` on a 200 GiB sparse local file: median 1,874 to 1,749 ns, 552 to 408 allocated bytes per open/close. `BenchmarkDownloadLanes` with 64 independent callers: 150.7 to 24.0 ns per acquire/release and one allocation to zero. Three runs each, `GOMAXPROCS=4`. These are isolated costs, not HTTP speedups.
- At 16 requests/s of 64 KiB per viewer, three paired runs in AB/BA/AB order yielded median hot CPU 20.863 to 20.642 seconds (−1.1%) and p99 1.642 to 1.451 ms. One baseline run had 704 late reads, the other five runs none. No robust large end-to-end speedup is established. All six hot phases measured zero SELECT/WITH statements.

### Request sizing experiment

Two additional candidate runs per setting. At equal bytes per second, use 16/24/32 Hz for 64 KiB vs 4/6/8 Hz with `GOBY_DIRECT_LARGE_RANGE=1` for 256 KiB. Each cell lists both observations. The large request has a four-times-longer deadline. This is a workload change, **not** the effect of the server patch or a change to the Web player's defaults.

| MiB/s per viewer | Range | Combined CPU s | p99 ms | Late reads |
| --- | --- | --- | --- | --- |
| 1 | 64 KiB | 21.16 / 20.65 | 1.82 / 1.49 | 0 / 0 |
| 1 | 256 KiB | 7.23 / 7.12 | 1.33 / 1.33 | 0 / 0 |
| 1.5 | 64 KiB | 24.45 / 24.46 | 1.55 / 1.86 | 0 / 0 |
| 1.5 | 256 KiB | 12.31 / 11.97 | 1.36 / 51.36 | 0 / 0 |
| 2 | 64 KiB | 28.31 / 27.53 | 35.67 / 4.66 | 5,474 / 0 |
| 2 | 256 KiB | 16.72 / 16.89 | 1.38 / 1.46 | 0 / 0 |

At 2 MiB/s per viewer the offered aggregate is 2 GiB/s over loopback. The small-Range runs each check 327,680 hot responses; one missed 1.67% of the 31.25 ms deadlines. This does not establish a sustainable device count. Request frequency matters even at identical payload throughput.

### Concurrent discovery and direct reads

`GOBY_DIRECT_SCAN=1` with 1,024 native viewers at 16 Hz starts a cold scan in a second library and an unchanged rescan at the start of the hot phase. Each scan uses 4,096 distinct local synthetic MP4 prefixes, a real POSIX walker and PostgreSQL. Phase 2 jobs are registered but not executed. In the final candidate/baseline/candidate sequence both candidates ingested all files, skipped all unchanged files, and had zero scan errors. Cold scan wall times were 789 / 525 / 672 ms and rescan times 22 / 25 / 27 ms. Out of 163,840 checked reads per run, 504 / 140 / 0 missed the 62.5 ms deadline, with p99 36.60 / 34.30 / 5.22 ms. All bytes matched. These short overlaps show that real contention remains: neither a guaranteed uninterrupted playback experience nor a faster mixed cold scan is established.

## Large offsets and cancellation

Share a cold load until the last waiter leaves. A cancelled reader releases its own demand, not another reader's open descriptor. Stop reading abandoned ranges and do not put abandoned or truncated known-length blocks into the LRU. Only unpublished scratch buffers are recyclable (at most four full blocks); this is separate from the LRU quota. A reader's last-block hint loses its reference on eviction so idle readers cannot pin entire evicted blocks. Borrowed slices remain valid. Suppress speculative work under foreground pressure, avoid joining a foreground miss just to prefetch it, and use smaller sample coalescing windows when the shared block layer already combines storage requests.

Linux `BenchmarkBlockCacheLargeOffsetContinuousSeek`, `-benchtime=1024x -benchmem`, four logical CPUs, BA/AB/BA, copy `block_seek_bench_test.go` alone to the baseline. Medians:

- Repeated 4 KiB reads within one hot block: 289.9 → 97.85 ns/op. This is a short memory microbenchmark.
- Random 32 KiB cold reads in a synthetic 64 GiB file: 18.47 → 19.94 µs/op, **8.0% slower**. Both read 256 KiB from the synthetic origin per operation. Cancellation support and bookkeeping are not free.
- Abort during a 2 MiB block: 214.97 → 6.49 µs/op, 2,098,478 → 3,865 allocated bytes/op. Both synthetic backends stop at 16 KiB; the difference here is scratch reuse, not fewer observed bytes. Separate tests cover blocked I/O cancellation, overlapping waiters, large `co64` offsets, interleaved tracks and demux pipe closure.

## Ingest: cold, unchanged and incremental

Large directories index sidecars by name and target instead of matching every media file against every sidecar. Small directories retain a linear path. Reuse fingerprint scratch space, avoid rebuilding job inputs for unchanged sidecars and avoid keeping a second full copy of each unchanged asset. Pipeline related writes in the original transaction, skip unchanged conflict updates and recover skipped IDs with a fresh statement under the row locks. Chunk large path and sidecar sets. The file walk and existing-asset map still scale with the selected scope; a warm scan is not zero work.

Copy `ingest_bench_test.go` to the baseline and run `go test -run '^$' -bench '^BenchmarkPG17IngestLargeScale$' -benchmem -benchtime=1x ./internal/core/ingest` on an isolated fresh database only; this benchmark truncates tables. Three runs per revision, BA/AB/BA. Time includes Go discovery and real PG writes and job registration, not execution of the queued probes. File entries and payloads come from an in-memory synthetic walker, not a remote filesystem. Numbers are median elapsed time and Go bytes allocated, not CPU or peak heap.

| Workload | Before → after (ms) | Before → after (MB allocated) |
| --- | ---: | ---: |
| 5,000 TV episodes, cold | 1,600.1 → 1,043.5 | 715.8 → 207.2 |
| Same TV library, unchanged | 423.3 → 25.8 | 180.2 → 16.8 |
| 1,000 modified, 4,000 unchanged | 673.6 → 263.2 | 288.5 → 56.9 |
| 2,000 multi-version/part movie files, cold | 242.1 → 224.0 | 184.4 → 46.7 |

A separate generated differential check compared 80,000 filenames and 4,400 sets of subtitle, artwork, metadata and season matches with the baseline. It caught a case-folding mismatch for the Unicode long s in episode markers. After correction both comparisons agreed; a targeted regression remains in the suite.

## Registered population and history

Each `TestPG17Population` run seeds 1,000,000 registered accounts and 1,048,576 real `user_item_state` rows (64 viewers × 16,384 items) with `GOBY_RUN_POPULATION=1`. Initial warm-up and subsequent reconciliation are separate from 64 sequential per-user resume reads. All 768 returned positions and item IDs are verified. Timings exclude seeding, ANALYZE and explicit pre-phase GC. Allocations are Go TotalAlloc deltas, **not** retained heap or RSS. The sparse baseline times the same three phases without the new assertions on reduced cache cardinality. Dense runs use the same test file on both revisions.

- Sparse: 0.3% non-default accounts, three runs per revision. Median startup CPU 651.38 → 5.60 ms, reconciliation CPU 553.23 → 2.00 ms, reconciliation elapsed time 380.00 → 1.48 ms. Reconciliation allocations fell from 225,738,032 to 34,592 bytes. Resume query CPU 56.42 → 54.13 ms; no history algorithm change or claimed speedup.
- Dense (`GOBY_DENSE_POPULATION=1`): every account has a non-default policy. Two runs per revision in AB/BA order. Mean startup CPU 655.54 → 406.98 ms; reconciliation CPU 526.32 → 312.31 ms. Reconciliation allocations 225,738,088 → 34,728 bytes. The first pass still allocates about 168 MB for a million distinct states and the dense query still visits a million rows. History CPU 53.29 → 59.74 ms; two samples cannot separate this variation from host noise.

The periodic query uses a partial covering index for disabled accounts and non-default generations or policy versions. Recheck local explicit user revocations as well. No timestamp cursor or reliance on reliable bus delivery. Merge in batches of 1,024 without holding the state lock for the whole table, and only mark freshness after both reads succeed. The separate full user-list operation is unchanged. Environment bootstrap now probes for existence instead of hydrating all accounts and grants.

The index is in the pre-GA schema baseline. Editing it does **not** upgrade a previously initialized database. Without the index the query is correct but may scan the full table. Rehearse the index addition on a separate copy before adopting it on a populated installation. No existing deployment was changed.

## Compute overload and worker loss

Separate who cleans up a draining stream from whether its slot may be handed back. Do not start work after cancellation, attach to a finished stream or retain an anonymous session indefinitely. Detach a cancelled owner without killing demand from a peer. Keep admission backoff across unrelated wakeups. Drop failed worker affinity and do not credit a free slot to an unreachable worker. A replacement endpoint can leave local backoff on a new heartbeat. Limit remote failover to two scheduler retries per requested segment across owner, peer and private-buffer paths. Once a streaming response has emitted bytes, never splice in a replacement producer; only a still-private buffer can be discarded and rebuilt.

With eight sessions and a synthetic busy runner, the 220 ms overload test observed 121, 104 and 153 attempts on the baseline and 40 in each candidate run (local Darwin arm64, `GOMAXPROCS=4`). Tests also inject a broken worker HTTP stream, a busy alternative, local fallback, a partial response and simultaneous subscriber cancellation. These are controlled failure injections, not a real cluster outage.

Repeat the [saturated software fixture](mixed-playback-scaling.md) with two slots, three jumping sessions, one sequential session, 128 background jobs and no hardware acceleration. Three paired AB/BA/AB runs finished all jobs and emitted exactly the requested 32 segments. Median wall time 10,330 → 10,373 ms, jump p95 1,759 → 1,770 ms, sequential p95 **689 → 821 ms**. The sequential sample has only eight requests per run and the harness takes the seventh of eight sorted observations for p95. A separate last-slot delay experiment did not establish a consistent win and was not shipped. The scheduling changes address overload and recovery, not a proven software-transcoding latency win. Track sequential tails under sustained mixed load before raising slot counts.

A separate BA/AB repeat with the integrated build also showed higher sequential tails: 650 / 676 ms on the baseline vs 830 / 705 ms on the candidate. Jump p95 was 1,902 / 1,864 vs 1,813 / 1,886 ms. All four runs finished the 128 jobs and 32 requested segments without unconsumed output. Treat sequential software playback under saturation as an open regression, not a capacity improvement.

The opt-in `TestRingStoreSustainedChurn` additionally completed 2,097,152 writes and 16,384 invalidations. At the final sample an 8 MiB budget contained 2,048 entries and 8,388,608 bytes. Accelerated churn is not a multi-day soak.

## Playback and maintenance ownership

The production PG node assigns telemetry, receipt and lease retention, and expired identity records to the background pool. Admission, durable progress/stop and freshness checks stay on the foreground pool. Expiry work cannot block the recurring identity reconciliation loop. Session and revocation sweeps lock at most 1,000 rows per table and skip busy rows. The playback sweep uses the expiration index, a five-minute grace after expiry and at most 1,024 rows per transaction. This does not lengthen admission leases. Cleanup never creates watch history, completion or a receipt. No new pool or extra connection budget is required.

`TestPG17AbandonedPlayback` exhausts one pool at a time, races two sweepers against a row being renewed, and verifies 2,049 abandoned leases are removed while the renewed, recent and active rows survive. It also stalls a progress flush, seeks from 19 s back to 3 s and verifies a peer reads the newer position and sequence after retry. These are real pool, transaction and lock tests, not physical database failover. The integration gate runs them with both prepared and simple protocols.
