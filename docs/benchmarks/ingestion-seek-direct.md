# Ingestion, seek contention and direct delivery follow-up

Comparison point: `e134ee3c`. Use the [media-plane fixtures and protocol](rfc-v6-media-plane.md), with `--rich 1024`. The test host was shared Linux amd64; no NAS, physical GPU, real browser, or external media was involved. These are fixed-work experiments, not a capacity estimate. The independent Emby Server comparison in the earlier report was not repeated. The HTTP tests here compare two Goby versions through their compatibility routes.

See the [catalog grid scaling follow-up](catalog-grid-scaling.md) for isolated ranking and viewer-state measurements up to one million items.

## Complete ingestion

For each run start with an empty local CAS, cache, search projection and isolated PostgreSQL 17 database. Enable `pg_stat_statements` at startup on both sides. Mount only the synthetic movie directory read-only. Keep the app (including helper and search children) and database on the same four CPUs. Measure the sum of their cgroup CPU usage deltas from app launch to each milestone. PostgreSQL startup is excluded, polling queries are included. Do not estimate helper CPU by summing only the processes still alive when the run ends: helpers recycle.

After indexing, wait for both the ASS subtitle and font keys, then schedule previews explicitly as described in the earlier report. This is not a new default scan policy. Polling adds around 400 ms plus query overhead. Verify all jobs and artifacts **after** timing. The 1,024 files are independent copies of the same short MKV, not independent full-length movies.

Matroska text extraction now opens the container headers, checks the requested tracks, time bases and required ASS/SSA codec private data before deciding whether stream discovery is necessary. Full discovery remains in use for other containers, missing parameters, bitmap subtitles and the primary media probe. Seekable BIF generation uses a single decoder thread to avoid extra frame-thread delay when decoding one keyframe before the next seek; the thumbnail filter uses one thread. The number of targets, image size and job concurrency did not change.

The first pair kept the Go server fixed and changed only the CPU helper. Cumulative results, seconds:

| Work completed | Baseline wall | Candidate wall | Baseline CPU | Candidate CPU |
| --- | ---: | ---: | ---: | ---: |
| Rust probe and index | 27.057 | 20.232 | 53.434 | 37.146 |
| Including subtitles and fonts | 27.210 | 20.394 | 53.532 | 37.244 |
| Including previews | 54.544 | 43.778 | 110.890 | 86.714 |

Inline subtitle extraction precedes final index publication, so the difference between the first two rows is **not** the cost of subtitles. The preview phase alone took 57.36 vs 49.47 CPU seconds. Total PostgreSQL CPU was 13.88 vs 12.86 s; app and children took 97.01 vs 73.85 s. Two smaller 128-file checks also improved: 16.90 and 15.56 CPU seconds before, 10.87 and 11.32 after.

A reverse-order run with the new server and helpers, then the original build, took 49.526 vs 62.237 s wall and 87.160 vs 120.914 s CPU respectively. The original build ran during additional validation on a disjoint CPU set; the host was not dedicated. Do not use that larger difference as a point estimate. The first pair, which isolates the helper change, reduced CPU by 21.8% and wall time by 19.7%. Across all four full runs every index, subtitle, font and BIF reference was present, all jobs finished and 2,048 preview images per run decoded successfully. These counts refer to references, not unique content.

`TestDerivedMediaHelperParity` takes `GOBY_COST_FIXTURES` (fixture root, not the rich subdirectory), `GOBY_COST_BASE_CPU_HELPER` and `GOBY_CPU_HELPER_BIN` (the two release CPU helpers). Run `go test -count=1 -v -run '^TestDerivedMediaHelperParity$' ./cmd/goby` with FFmpeg on PATH. Compare actual subtitle and font records including repeated, empty and out-of-range track lists, SRT, WebVTT, ASS and MP4 mov_text. Compare eight full BIF files byte for byte (3 s and 10 s intervals on short MP4, MKV, 160 s MP4 and high-offset MP4), then decode every JPEG. The compared outputs matched. This does not establish parity for all codecs, HDR or malformed containers.

## Software seek scheduling

Run `TestSoftwareJumpOutputCost/time_addressed_true_resume_false` as in the earlier report. Copy only the test harness into the comparison snapshot for the two-slot run. `GOBY_COST_SATURATED=1` limits both the software helper pool and scheduler to two slots while keeping the same four CPUs, 24 jumps across three sessions and eight sequential segments for a fourth. Without it both pools have four slots. Run one arm per process in order candidate, baseline, baseline, candidate, candidate, baseline; take medians per metric. The pilot using a different strategy and an earlier host-load interval is not pooled with these runs.

A one-segment software video-only jump now bounds the local encoder duration as well as the consumer's segment count. Shorter part windows still win; audio, muxed jobs and hardware encodes keep their original duration. If another foreground request is queued, even a first jump can give up speculation. If contention arrives during a batch, stop at a completed segment boundary only when no subscriber still needs output. A gated one-slot test verifies that an unrelated request runs before speculative lookahead and an already-subscribed peer still gets its segment.

| Slots / build | CPU s | Wall s | Unconsumed bytes | Jump p95 ms | Sequential p95 ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| 2 baseline | 22.117 | 11.304 | 628,320 | 2,257 | 697 |
| 2 candidate | 20.023 | 10.468 | 0 | 1,834 | 704 |
| 4 baseline | 23.510 | 7.502 | 1,130,684 | 835 | 664 |
| 4 candidate | 21.390 | 6.403 | 628,320 | 752 | 666 |

All 32 requested segments completed in each measured run, totaling 24,486,825 requested bytes. Unconsumed output is the difference between media bytes received from the helper and requested bytes, not a count of all internally decoded or encoded frames. The sequential p95 comes from only eight waits per run. There is **no demonstrated reduction in bystander p95**. These are full-segment waits, not first-frame or stall measurements.

Separate correctness runs with both slot counts exercised jumps and single-jump-then-resume using the release helper. They required complete 3.9–4.1 s terminal media frames for these non-tail fixture segments, first-part IDRs, moof/mdat and the existing 250 ms start-timestamp check. Under load a first jump can now lose its normal batch, so the next numbered request may require another start. The two-slot resume check emitted 854,138 unused bytes; the zero observed for repeated jumps is not a general guarantee.

## Direct delivery: distinguish first touches from repeated reads

The 512-movie driver warms only four requests per worker before each phase. This touches only a subset of the items used by the random jumps. On fresh databases, the first measured jump round therefore still loads cold metadata. Later rounds predominantly read cached metadata. Mixing them into one median or comparing the most favorable round obscures two very different costs. Neither experiment changes the POSIX `ServeContent` or sendfile path.

- With a warm item, the adapter used to clone every stream, attachment and metadata field just to choose an asset. It now visits a scalar projection under the same item, library, rating and tag checks. The selection and ticket rules remain in the adapter. `BenchmarkDeliveryAsset` uses one item with three versions, 12 streams and eight attachments. On Linux, three runs of 300,000 iterations gave medians of 1,388 ns and 4,928 B (six allocations) for the full clone vs 93 ns and zero allocations for selection on the projection. This measures metadata only, not an HTTP request.
- A `pg_stat_statements` sample for 512 single-item loads highlighted repeated stream queries. On the freshly populated database a forced generic plan for the former `IN (… UNION …)` could scan all 1,024 media streams to return two rows. An intermediate array-subquery variant still scanned the table and did not improve first-round CPU (0.799 vs 0.842 s). It was discarded. The final single-item lookup resolves versions first and uses correlated version and asset probes; the bulk branch keeps its existing joins. Repeated direct and playable-segment references are deduplicated. The real PG17 `TestPG17DeliveryPointAndBatchParity` case is now mandatory in CI.

For the final A/B run, enable `pg_stat_statements` in each disposable PostgreSQL 17 instance. Verify all indexes before driving HTTP. Use the same original CPU helper for both servers, so ingestion changes do not affect this comparison. Run one fresh instance at a time, in candidate/baseline, baseline/candidate, candidate/baseline order. CPU includes the database and Goby cgroups; the independent client on four separate cores checks every 206, Content-Range and byte. Compare the first 2,048-request jump round separately from the two later rounds. Compare plans after timing with `SET plan_cache_mode = force_generic_plan` and `EXPLAIN (ANALYZE, BUFFERS)` on the two prepared stream queries in the same database. Statement execution time can overlap across connections and is not CPU time.

In all six plan checks the old stream query scanned 1,024 rows and the point query reached the two matching rows via `media_streams_pkey`. Across the three servers per version, the 512 stream-query calls used a median 25,600 vs 6,151 shared buffer hits and zero physical block reads. Their summed execution-time medians were 325.3 vs 40.9 ms. This establishes a cold metadata cost, not a full explanation of all differences between runs in the earlier report.

| HTTP phase | Rounds per build | Baseline CPU s / req/s / p99 ms | Candidate CPU s / req/s / p99 ms |
| --- | ---: | ---: | ---: |
| 24-item grid | 9 | 0.380 / 8,531 / 8.47 | 0.477 / 6,758 / 9.97 |
| 1 MiB Range | 9 | 0.612 / 3,644 / 24.38 | 0.632 / 3,552 / 23.79 |
| 64 KiB jumps, first measured round | 3 | 0.770 / 9,089 / 30.47 | 0.662 / 9,432 / 23.59 |
| 64 KiB jumps, later rounds | 6 | 0.245 / 17,742 / 6.18 | 0.238 / 17,914 / 5.97 |
| Mixed sequential and jumps | 9 | 0.365 / 7,551 / 11.44 | 0.363 / 7,377 / 11.76 |

Each build completed 64,512 measured requests with zero errors. First-round random Range CPU fell 14.1% and p99 fell 22.6%. Later-round CPU was 3.2% lower, too small to claim a consistent warm improvement. Mixed CPU was close, sequential CPU rose 3.3%, and grid CPU rose 25.6%. The grid phase does not run the direct handler. Host conditions varied significantly; neither the new query nor the local projection benchmark proves a general improvement in HTTP throughput. Follow up on grid CPU and sequential-viewer waits with a dedicated host and longer runs.

## Verification

Both Linux binaries built with CGO disabled. The release Rust workspace passed 98 tests. All 13 required PostgreSQL/helper and recovery cases ran without a skip; the new single/bulk detail test includes direct references, repeated parts, segment-only assets and an unrelated movie. Go vet, architecture checks and the 47-package race suite passed. The media parity and duration checks above ran separately with real helpers rather than relying on skipped optional cases in the default suite.
