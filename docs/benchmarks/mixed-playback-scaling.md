# Mixed playback and changing catalogs

Baseline: `952e3c0c`. These experiments isolate different parts of the system. A playback ID is not a decoder, an HTTP range is not a displayed frame, and the software encoder measurements are not a hardware qualification. All media is synthetic and stored on local disk. No production libraries or network shares are involved.

## Independent HTTP viewers and index churn

`TestPG17MixedDelivery` resets the public schema. Use **only a disposable PostgreSQL 17 cluster**. Build `goby-search` with `cargo build --release --locked`, set `GOBY_SEARCH_BIN` and `GOBY_PG17_TEST_URL`, and generate a local fixture in a fresh workspace. The 10,000-item case is a correctness gate; no timing assertion is used in CI.

```sh
ffmpeg -nostdin -v error -f lavfi -i testsrc2=size=640x360:rate=24:duration=96 \
  -f lavfi -i sine=frequency=440:sample_rate=48000:duration=96 \
  -c:v mpeg4 -b:v 1800k -threads 2 -g 48 -c:a aac -movflags +faststart movie.mp4
ffmpeg -v error -xerror -i movie.mp4 -f null -
GOBY_RUN_MIXED_DELIVERY=1 GOBY_MIXED_ITEMS=1000000 GOBY_MIXED_MP4="$PWD/movie.mp4" \
  go test -mod=readonly -count=1 -timeout 15m -v -run '^TestPG17MixedDelivery$' ./cmd/goby
```

The service uses a real TCP loopback listener. There are 128 separate database users with one-stream caps, library grants and independent authentication sessions. The harness seeds session records, negotiates 128 distinct Emby-compatible playback IDs, reports progress and checks each owner's position. It verifies the final positions, lease removal and one receipt per user after stopping. The adapter serves a shared local MP4, not a million distinct files. Neither password login cost nor sustained real-time viewing is measured.

Each phase has six synchronized bursts. Half the viewers read consecutive 64 KiB ranges and half jump to unrelated byte offsets. Each sends eight requests per burst: 6,144 responses and 384 MiB per phase. Every response must be 206 with exact Content-Range and body bytes; redirects fail. The final harness separates initial requests and a warm repeat. During rebuild, six page milestones release bursts without pausing the real Tantivy writer. During mutation, each burst starts after one committed database mutation, concurrently with incremental projection and a middle-page read. After each index commit the test checks the front, both ends of the replaced interval, midpoint and last page, and queries both the new and obsolete title tokens.

Per mutation: 32 hard deletes, 32 replacements at the same sort ranks, 2,048 retitles, 6,000 repeat notifications covering 128 hot items, plus three array notifications. Six commits total 36,018 outbox rows. Notifications are synthetic, inserted in the same transaction as the catalog changes. A full application scan or network ingestion is not implied. Unlike the shuffled [static ranking test](catalog-grid-scaling.md), initial sort keys here follow item IDs.

The projector now coalesces hot IDs across outbox pages, flushing before library operations and when another distinct ID would exceed the document limit. Missing rows are still deleted. The existing transaction watermark, independent invalidation consumer and post-commit publication order remain. This bounds **per-query and per-IPC document counts**, not total size of a single incoming notification, the projection callback or the duration of an entire drain. Across both scales, requested upsert IDs fell from 17,088 to 12,480; the largest batch fell from 2,080 to 1,000. The limit used to count notification rows only.

For comparisons copy the same test harness to the baseline. Share four CPU cores between PG17 and the test container (3 GiB each, `GOMAXPROCS=4`, 256 MiB shared buffers). Measure CPU as in [playback state pressure](playback-state-pressure.md), summing both cgroup deltas per run. This includes the HTTP client, byte checks, search process and PG. The database and index are recreated per arm; data seeding is outside the timed phases. P99 is per viewer class across each phase, not an average of per-viewer percentiles. Wall time for a mixed phase includes background work and validation, not just delivery.

A routing-only Linux microbenchmark (`BenchmarkCanonicalMediaRoute`, four CPUs, three runs) fell from 495 to 212 ns/op and 1,120 to 528 B/op (7 to 3 allocations). The adapter copies the URL for case normalization, without cloning read-only headers. Authentication, media policy and the actual range implementation are unchanged. The microbenchmark does not predict end-to-end speed.

An early three-pair comparison without the warm repeat showed 1,416.5 → 1,123.6 ms CPU at 10k and 4,612.3 → 4,029.9 ms at 1M for mutations, but 1M sequential p99 rose from 19.0 to 29.8 ms. A separate five-pair 10k run with the warm repeat showed 584 → 467 ms cumulative catch-up time and 1,275.3 → 1,188.0 ms mutation CPU. Warm delivery CPU rose from 326.2 to 346.8 ms. A trial adding a direct-request counter and a fixed 5 ms per-page yield under load did not resolve the 1M latency issue (sequential mutation p99 17.5 → 20.1 ms vs baseline). The counter and artificial delay were discarded. Short phases on this shared host are noisy; do not attribute changes in initial connection latency or cold build speed to notification coalescing.

The integrated one-million-item run below used the warm repeat and no artificial delay. Order: candidate, baseline, baseline, candidate, candidate, baseline. Each row is a three-run median per arm, before → after. This measures delivery and search; the subsequent change to 1,024-row heartbeat chunks is outside these timed phases. The test's control-plane progress flush is before timing.

| Phase | Combined CPU ms | Wall ms | Sequential p99 ms | Random p99 ms |
| --- | ---: | ---: | ---: | ---: |
| Initial delivery | 381 → 394 | 134 → 147 | 28.89 → 31.71 | 29.27 → 31.15 |
| Warm delivery | 350 → 329 | 97 → 89 | 5.57 → 4.72 | 5.53 → 4.69 |
| Full rebuild | 20,250 → 19,881 | 10,848 → 10,790 | 13.64 → 10.91 | 12.93 → 11.11 |
| Mutations | 3,363 → 3,037 | 1,531 → 1,401 | 16.71 → 12.56 | 16.72 → 12.70 |

All 147,456 responses across the six runs passed the byte and header checks. Cumulative catch-up time fell from 648 to 516 ms; post-commit grid and text checks took 527 → 538 ms. The initial delivery regression, inconsistent tail results across comparisons and the much higher mixed than warm p99 rule out a claim that playback is fully isolated.

## Scheduler and background work

Under contention, foreground requests queue in FIFO order within three classes. Up to three sequential grants precede a waiting jump; up to two ordinary jump grants precede a waiting repeated scrubber. These are grant counts, not deadlines. A preempting session must return its slot when others are waiting. A shared producer is not owned by the first viewer. Speculative prefetch must leave interactive capacity on multi-slot pools. An existing job is never canceled just to meet an admission limit.

The local job runner samples compute pressure **before** claiming durable work. When foreground slots are saturated or foreground viewers are waiting, allow one claim or handler to continue draining. Workers already executing may finish. Deferred workers recheck after 250 ms even without a notification. They hold no job lease while waiting. This is per node, not a global cap or a throttle on direct downloads, and it does not control parallelism inside one running library scan.

`TestSoftwareJumpOutputCost/time_addressed_true_resume_false` uses the 160 s H.264/AAC fixture from the [media-plane report](rfc-v6-media-plane.md). Set `GOBY_COST_SATURATED=1`, `GOBY_COST_MP4`, `GOBY_GPU_HELPER_BIN` (software backend only), `GOBY_CPU_HELPER_BIN` and `GOBY_COST_BACKGROUND`. The last directory must contain the original 16 s `sample.mp4` and `caption.mkv` remuxed from it with an SRT track at stream index 2 containing `Mixed media`. For the baseline, copy the two cost test files, omit the new pressure field in the job runner config and pass nil instead of the new scheduler callback.

```sh
printf '1\n00:00:00,500 --> 00:00:01,500\nMixed media\n' > caption.srt
ffmpeg -nostdin -v error -i sample.mp4 -i caption.srt -map 0 -map 1 -c copy caption.mkv
go test -mod=readonly -v -count=1 -timeout 4m \
  -run '^TestSoftwareJumpOutputCost$/^time_addressed_true_resume_false$' ./cmd/goby
```

Four viewers compete for two software slots: 24 time-addressed jumps and eight sequential segments. Each of 128 background jobs runs a real fused probe and index build, subtitle extraction and two-frame BIF generation against the same local fixtures. The job queue is in memory, with four workers and a separate four-process CPU helper pool. Foreground timing ends after scheduler shutdown; the harness waits for all background jobs before exiting and checks the artifacts. CPU includes both helper pools and the test process in a four-CPU cgroup. No work is credited for simply being deferred past the measurement.

On Linux, `TestSchedulerFairnessAndIsolationContentionMetrics` ran ten times per arm with two slots, two sequential viewers (12 segments each), six jumping viewers (six jumps each, mixed numbered and time-addressed), and 8 ms simulated work per segment. Copy just the workload and its request, emit and percentile helpers into the baseline; omit the new pressure and yield telemetry. The median of per-run cold sequential p95s fell from 73.15 to 14.45 ms, while jump p95 rose from 97.67 to 109.66 ms. Median elapsed time was 301.0 → 270.0 ms. The final ten candidate runs were a separate repeat after adding the cold-burst yield described below. All 60 requests finished in each run. This is an arbitration test, not video latency.

The separate real software runs showed **no consistent sequential p95 win**. In an initial three-pair run sequential p95 was 710 → 686 ms, jump p95 1,837 → 1,727 ms and CPU 22.32 → 22.66 s. Reversing the order after simplifying the prefetch policy gave 696 → 766 ms sequential, 1,741 → 1,725 ms jump, 10.59 → 10.11 s wall and 22.09 → 22.18 s CPU. All runs completed the 128 jobs by foreground exit, validated all 32 segments and reported no unconsumed media payload. The eight-sample sequential tail is especially sensitive to the first scheduling decision and encoder jitter. With the final prefetch budget alone, sequential p95 regressed from 684 to 1,053 ms. A separate trace showed the long waits at segments 0 and 4 (the first segment of each batch). Priority among **queued** requests cannot help if jumping clients have already claimed the available slots. Before claiming a slot for an isolated jump with an empty queue, yield once to already-runnable goroutines without a fixed timer. Existing waiters do not lose their FIFO position. In the first three-pair trial this measured 683 → 665 ms for sequential p95, 1,752 → 1,690 ms for jump p95 and 21.89 → 22.02 s for CPU. A final reverse-order three-pair confirmation measured 708 → 689 ms sequential p95, 1,744 → 1,711 ms jump p95, 10.32 → 10.07 s wall and 21.96 → 22.11 s CPU. One candidate run still had a 1,037 ms sequential p95. This is a scheduling opportunity, not a guarantee of start order. The small median changes are not evidence of lower encoder CPU.

## Playback heartbeats

Use the [state pressure harness](playback-state-pressure.md) with 4,096 instances. Coordinating dirty lease renewals with progress updates avoids a second lease lookup and a separate row-lock write on the common existing-row path. The renewed rows carry the authoritative owner. Identities and ownership must match, a terminal receipt still fences progress, and the same manual-update and timestamp guards apply. First inserts, peer-renewed leases and unmatched progress still pass through the fenced upsert. An interrupted drain retries from the current observations, not an obsolete owner or sequence.

Three interleaved arms (baseline, 1,024-row batches, 4,096-row batches), three runs each. Each cell is the median per phase. CPU is Go plus PostgreSQL, WAL is cluster-wide decimal MB. Full and mixed each include six reports per viewer, with no reduction in work or reporting cadence. Mixed also reads 20,000 search documents in the background.

| Phase | CPU ms: baseline / 1,024 / 4,096 | Wall ms: baseline / 1,024 / 4,096 | WAL MB: baseline / 1,024 / 4,096 |
| --- | ---: | ---: | ---: |
| First presentation | 1,466 / 1,491 / 1,484 | 574 / 607 / 582 | 7.38 / 7.08 / 7.43 |
| Sparse | 87.8 / 73.3 / 81.7 | 102 / 82 / 94 | 4.04 / 3.48 / 3.56 |
| Full | 558.8 / 448.0 / 487.0 | 621 / 456 / 487 | 27.77 / 22.10 / 25.35 |
| Mixed | 682.5 / 664.9 / 664.1 | 577 / 529 / 516 | 26.99 / 21.91 / 24.69 |

The 1,024-row cap saved 19.8% full CPU and 20.4% full WAL in this comparison, with only a small mixed CPU change and a first-presentation cost. Earlier 4,096-row trials had mixed CPU regressions despite lower WAL. The data favors bounded batches over maximizing batch size. The separate confirmation run with the final 1,024-row path and original progress ingestion locks measured full CPU 493.6 → 443.1 ms, wall 548 → 478 ms and WAL 27.81 → 22.05 MB. Mixed CPU was 651.4 → 663.4 ms (+1.8%) and WAL 26.94 → 21.89 MB (−18.8%). Idle WAL stayed at zero.

## Cache churn and invalidation

- Track in-flight spills by prefix as well as bytes. Pending spill data is capped separately at the smaller of twice the RAM budget and 64 MiB. Deleting a prefix waits for its own spills, not unrelated writes. These limits do not bound total process RSS, readers holding old buffers, allocator retention or the OS page cache.
- Coalesced local computations and shared object-store reads include a deletion generation. A late result cannot populate a newly invalidated generation or overwrite a newer resident write. Invalidation history is capped at 1,024 prefixes and aged on maintenance; advancing a conservative floor can discard unrelated old work rather than revive invalid data. An upload replacement is budgeted with the active upload. Local eviction metadata is embedded in the entry instead of a separate list node.
- The multi-node test uses independent local stores and a loopback S3-compatible fixture. Nodes must still receive invalidations; this is not distributed linearizability or a real object-store SLA. Long loops stress churn rather than simulating months of operation.

```sh
GOMAXPROCS=4 GOBY_RUN_CACHE_SOAK=1 go test -count=1 -v \
  -run '^TestRingStoreSustainedChurn$' ./internal/platform/segcache
GOMAXPROCS=4 go test -run '^$' -benchmem -benchtime=800ms \
  -bench '^BenchmarkRingStore(GetHitParallelSharded|PutEvictHighChurn|PutOwnedEvictHighChurnParallel)$' \
  ./internal/platform/segcache
```

For baseline measurements copy the soak test and the two Put benchmarks unchanged. The soak keeps an 8 MiB store alive for 16 epochs of eight workers, each issuing 16,384 writes and immediate reads of 4 KiB segments per epoch. It also deletes a prefix every 128 iterations. It checks byte and entry accounting after each epoch and samples live Go heap after a forced GC. Additional race tests exercise local spill files and shared L2 under bounded budgets.

On four Linux cores, three interleaved runs per arm (800 ms benchmark setting) gave the following medians. The first version increased parallel eviction to 2,011 ns/op; avoiding the deletion lock when there has been no intervening invalidation and trying another cold shard on contention removed that regression. Under contention the victim is approximately, not strictly, the globally oldest entry.

| Operation | Baseline ns/op | Candidate ns/op | Allocations before → after |
| --- | ---: | ---: | ---: |
| Sharded parallel hot read | 34.12 | 27.90 | 0 → 0 |
| 4 KiB write with eviction | 1,155 | 971 | 3 → 2 |
| Parallel owned 4 KiB write with eviction | 993 | 913 | 3 → 2 |

Both arms passed 2,097,152 writes and 16,384 prefix deletions per instance. The final sample in both was 2,048 entries and 8,388,608 resident bytes. The candidate's last six post-GC live heap samples were 10.65–10.66 MB, with 10.66 MB at the end versus 10.57 MB for baseline. This is not a reduction in total live heap. The in-memory churn test took seconds and cannot rule out wall-clock leaks over days. Block-reader regressions also cover closing a reader during open and deduplicating 100 prefetch requests for one in-flight block without starving a second block.

## Verification scope

The final Linux server and worker built with CGO disabled. The 15 required PG17/helper cases and three recovery cases ran without skips, including actual Tier 2 and Tier 3 output, both pgx query protocols, delayed cross-node progress, the mixed delivery test and search outbox ordering. The local architecture checks, Go vet and 47-package race suite passed. A preliminary environment lacked helper executables on PATH (422 on remux and a skipped HDR test); the required tests were rerun with the built executables on PATH, without relaxing the checks. A stalled-upload fixture also timed out in HTTP server teardown until it consumed the request body and gained an explicit cleanup signal. The corrected cache suite passed three race runs. No browser or hardware benchmarks are included.
