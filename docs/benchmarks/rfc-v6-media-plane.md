# RFC v6: media-plane cost and delivery checks

This supplements the [control-plane measurements](rfc-v6-control-plane.md). The comparison point is `72875e13`. These are fixed-work samples on a shared Linux amd64 host, not capacity limits, presented-frame times, or certification of any GPU or client. Only disposable local media was used. Each median below is taken separately across three runs unless marked otherwise. Small differences and tails are particularly sensitive to host contention.

For subsequent changes against `e134ee3c`, see the [ingestion, seek contention and direct delivery follow-up](ingestion-seek-direct.md).

## Media and reproducibility

Use a new directory on a large, sparse-capable local volume. FFmpeg with libx264 and DejaVu Sans are required. Do not copy the sparse fixture with a tool that materializes holes. Run from the repository root, with build outputs separate from fixtures:

```sh
python3 -I scripts/media-plane-fixtures.py "$NEW_LOCAL_DIR" --feature
go build -o "$BIN_DIR/driver" scripts/media-plane-driver.go
go build -o "$BIN_DIR/verify" scripts/media-plane-verify.go
```

The common directory has 512 independent files with identical bytes: 16 s, 1920x1080, 24 fps, H.264 with a 2 s GOP and stereo AAC. Rich has 128 MKVs with an embedded ASS caption and TrueType attachment. Identical content favors CAS deduplication. The sparse file moves the payload beyond a 32 GiB `free` box and converts chunk offsets to `co64`. The long timeline separately concatenates the clip with stream copy. Neither sample simulates two hours of independent visual content. FFmpeg decodes the short high-offset file and the tail of the two-hour file.

Use a fresh isolated PostgreSQL 17 and a fresh local CAS for each Goby run. Bootstrap one movie library per directory, mounted read-only. Disable external networking and use the software backend, real Rust helpers and search process. Start timing just before starting the application. Poll registration and Rust probe/index completion every 400 ms plus query overhead. For rich files, wait for the embedded subtitle and font keys, then explicitly schedule the preview phase **only in the disposable test database**; the product does not automatically transcode previews for every import:

```sql
WITH queued AS (
  INSERT INTO jobs(kind, resource_key, priority, payload, max_attempts, run_after)
  SELECT 'media_analysis', 'analysis:' || id, 140,
         jsonb_build_object('asset_id', id, 'library_id', library_id, 'rel_path', rel_path,
                            'media_revision', media_revision, 'restore_required', true), 1, now()
  FROM media_assets RETURNING id
)
SELECT pg_notify('goby_bus', json_build_object('topic', 'goby_jobs_wakeup',
       'payload', json_build_object('jobs_enqueued', count(*)))::text) FROM queued;
```

Stop timing at BIF publication. Require all jobs done and no failures. Verify after timing in the isolated environment, using the CAS visible to the verifier:

```sh
psql -XqAt -v ON_ERROR_STOP=1 -f scripts/media-plane-verify.sql | "$BIN_DIR/verify" "$LOCAL_CAS" rich 128
```

Use `common 512`, `sparse 1` or `feature 1` for the other runs. The verifier parses each index against its file size and requires audio, video and segments. For each rich asset it checks caption content and TrueType signature, parses the BIF and decodes every JPEG. Do not equate checking a font signature with validating glyph coverage. A preliminary harness run notified the wrong channel and waited for the 30 s polling fallback; it is excluded from both sides.

## Origin and cache experiments

Use four CPUs, `GOMAXPROCS=4`, and independent processes. For the baseline, copy the new benchmark files and the `testing.TB` signature of `buildVirtualMP4Asset` into a disposable source snapshot, not the production changes. Alternate baseline/candidate, candidate/baseline, baseline/candidate. Use `-run '^$'` for benchmarks. CPU for the loopback and mux experiments is total cgroup `usage_usec`, including test startup and any in-process fixture work, not just handler CPU.

```sh
go test -run '^$' -bench 'BenchmarkDirectOrigin/hot_false' -benchtime=256x -benchmem ./internal/mediaplane
go test -run '^$' -bench 'BenchmarkDirectOrigin/hot_true' -benchtime=256x -benchmem ./internal/mediaplane
go test -run '^$' -bench BenchmarkParallelRemuxAdmission -benchtime=512x -benchmem ./internal/mediaplane
go test -run '^$' -bench BenchmarkRingStoreGetHit -benchtime=4000000x -benchmem ./internal/platform/segcache
```

- **Cold WebDAV:** 256 byte-verified, unaligned 64 KiB reads above 32 GiB from a synthetic loopback HTTP origin. Each starts in a different 2 MiB block. Both issued 256 GETs plus HEADs. Origin payload fell from 512 MiB to 32 MiB for 16 MiB delivered (32x to 2x); median CPU 0.282 to 0.163 s and elapsed 572 to 331 µs/request. A 32-way same-range test required one origin GET and 32 HEADs. Partial origin data cannot populate the cache. The hint only applies to small bounded or suffix reads without If-Range. Large, multipart and open-ended requests keep normal blocks. POSIX continues to use the seekable file path.
- **Repeated same range:** one origin GET in both versions. CPU 0.095 to 0.099 s; elapsed 150 to 173 µs/request. No hot-path gain established. Different overlapping small ranges may require separate GETs; the test does not simulate WAN latency or a NAS.
- **Resident hits:** 64 keys serially, 256 keys in parallel, 256 KiB each, no payload copying. Median 76.1 to 70.5 ns/op serial and 63.8 to 36.0 ns/op parallel, zero allocations. An initial generic whole-key hash regressed serial hits and was discarded. Shard selection is local, not a new cache identity. Per-shard hits are summed at stats collection; only touching the oldest entry changes the eviction watermark on a RAM hit.
- **Concurrent cold remux:** 512 independent admissions of 2 MiB synthetic MP4 payloads, 64 MiB RAM cache, network writes discarded. Allocation fell from 8,427,175 to 4,216,486 B/op. CPU per GiB of input payload was 1.436 vs 1.453 s; this is an allocation reduction, not a CPU win. An intermediate version that still copied the first fragment took more CPU. Only a complete immutable result can transfer ownership. Ordinary `Put` remains defensive; tiered uploads still honor queue limits and deletion generations.

## Library cost and large inputs

CPU is cumulative app plus PostgreSQL cgroup time in seconds, including helpers, search, and polling SQL. PostgreSQL data was on tmpfs; application storage was local. Wall time includes startup. The candidate's helper includes the video framing correction below; the probe, extraction and BIF code is the same. The 1,024-file pair used the same rebuilt helper for both servers. The two independent long-file checks and the 512-file ingestion are single runs, not statistically significant A/B results.

| Work to completion | Baseline wall / CPU (s) | Candidate wall / CPU (s) |
| --- | ---: | ---: |
| Sparse 34,364,828,740 B, Rust index | 0.995 / 0.475 | 0.820 / 0.512 |
| 7,200.039 s, 2,285,529,884 B, 1,798 natural segments | 1.734 / 2.506 | 1.829 / 2.959 |
| 512 MP4 files through Rust index | 4.207 / 6.252 | 4.621 / 6.479 |
| 128 MKV through index, subtitles and fonts | 4.303 / 6.981 | 3.911 / 7.435 |
| Same 128 including preview generation | 7.805 / 13.360 | 7.463 / 13.814 |
| 1,024 MKV through index, subtitles and fonts (one run) | 29.070 / 54.540 | 30.744 / 58.047 |
| Same 1,024 including preview generation (one run) | 55.473 / 109.215 | 56.176 / 111.399 |

Both 1,024-file runs completed 1,024 metadata jobs, 1,024 index jobs, 1,024 analysis jobs and one scan. There were 1,027 distinct nonempty CAS objects and 2,048 JPEGs decoded by the verifier across the 1,024 asset references (not 2,048 distinct pictures). Use `--rich 1024` to reproduce. These runs **do not show a full ingestion CPU reduction**. A workload with nonidentical long movies, fonts and previews is still needed; the earlier 49,950-item catalog benchmark did not process these assets.

Local CAS now checks for an already published, same-size blob before creating a staging file for a `bytes.Reader`. It refreshes the GC timestamp under the same lock as deletion, rechecks at publication to handle races, and still syncs new objects. Streaming inputs keep single-pass staging. To isolate the saving, run `go test -run '^$' -bench BenchmarkLocalCASPut -benchtime=64x -benchmem ./internal/platform/blob` with a local scratch directory. Copy `local_cas_put_bench_test.go` unchanged to the comparison snapshot. Median elapsed times per operation on Linux:

| Input | Baseline ms | Candidate ms |
| --- | ---: | ---: |
| Duplicate 64 KiB | 1.455 | 0.037 |
| Duplicate 512 KiB | 2.005 | 0.227 |
| Duplicate 2 MiB | 3.276 | 0.914 |
| New 64 KiB | 2.502 | 2.491 |
| New 512 KiB | 3.209 | 3.145 |
| Duplicate 64 KiB via generic reader | 1.390 | 1.418 |
| One new subtitle, six shared fonts and one shared BIF | 14.625 | 3.448 |

## Seek cost and correctness

With 4,096 tracked sessions, the old cancellation path inspected every viewer while holding the scheduler lock. The new index scopes work to the session and track lane. The same tracker and window generation must survive an unlocked cache probe. Released owners cannot recreate old windows. A shared producer remains live while a subscriber still needs it. `BenchmarkSchedulerCancelLookup4096Sessions` is a single-goroutine lookup test, not 4,096 concurrent transcodes. Run with `-run '^$' -bench BenchmarkSchedulerCancelLookup4096Sessions -benchtime=10000x -benchmem ./internal/core/compute` on both snapshots, copying `scheduler_batch_cancel_bench_test.go` to the baseline.

| Operation | Baseline ns/op | Candidate ns/op |
| --- | ---: | ---: |
| Observe cached demand inside window | 29,331 | 215 |
| Cancel obsolete window and reinsert | 31,825 | 974 |
| Cancel lane and reinsert | 28,989 | 1,253 |
| Detach a lane with no tracker | 28,840 | 58 |

The two reinsertion cases trade 96 B / 2 allocations for 912 B / 4 allocations per operation. The other two remain allocation-free. No cache key includes a viewer or the scheduling hint.

`TestSoftwareJumpOutputCost` requires `GOBY_COST_MP4` pointing to the generated 160 s `long.mp4` and `GOBY_GPU_HELPER_BIN` pointing to the rebuilt helper. Run each `time_addressed_{false,true}_resume_{false,true}` subtest in its own 4-CPU cgroup, with `-count=1 -v`. The test uses four real software helpers, 960x540 H.264 video only, one thread per encoder, 4 s grid, 500 ms parts, a 128 MiB cache and four independent asset identities. Three sessions each fetch eight full segments, dwelling 120 ms after each jump. A bystander concurrently fetches segments 0–7. No browser, network worker or GPU is involved.

An initial resume test failed: the 100 s IDR had a rebased decode time of 99.979733 s, was grouped into segment 24, and left segment 25 starting with a dependent part at 100.479733 s. The helper now assigns an early IDR within 83,334 µs of the next video grid line to the next segment, without rewriting timestamps or changing audio schedules. This is a bounded tolerance, not general VFR qualification. The existing 250 ms timeline assertion was not relaxed; the final workload also checks the first video part's IDR flag. Compare scheduling policies on the **same corrected helper** because the old helper produced different segment boundaries.

Always launching a one-segment batch on a time alias reduced speculative output but added a restart for a single jump followed by playback. In that pilot, resume output not requested by any consumer rose from 0 to 228,780 bytes. The final policy keeps a normal batch for a first versioned jump and limits a different cold target within four seconds on the same lane. The next numbered miss can batch normally. Unversioned time aliases conservatively use one segment. Already shared producers are not shortened. Native Web plans provide time URLs, but numbered requests alone cannot identify scrubbing.

The final binary ran three alternating pairs per workload. Both arms emitted 32 completed media segments each time. Unconsumed bytes are helper media payload received by Go minus requested bytes; this counts partial future fragments, not discarded source reads, internal encoder work, init bytes or GPU cycles. The bystander has only eight observations per run; the existing test uses sorted index `floor((n-1)*0.95)`. These are complete-segment waits, **not** first-frame delays.

| Demand | CPU s | Wall s | Unconsumed B | Foreground p95 ms | Bystander p95 ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| 24 jumps, numbered control | 26.072 | 7.173 | 5,124,774 | 828.30 | 672.66 |
| 24 jumps, time-addressed | 23.964 | 7.524 | 1,130,684 | 827.14 | 761.91 |
| One jump per foreground session then sequential, numbered control | 19.379 | 4.867 | 0 | 750.26 | 685.25 |
| One jump per foreground session then sequential, first request time-addressed | 19.725 | 5.019 | 0 | 754.63 | 687.99 |

The jump workload delivered the same 24,486,825 requested bytes per run with 77.9% less speculative output and 8.1% less CPU. Wall time and bystander p95 increased; this is not evidence of lower latency. The resume controls both delivered 24,560,922 bytes with no unused emitted output; time-addressed CPU was 1.8% higher. A prior run before the multipart cache transfer also found lower jump CPU (25.812 to 23.384 s) but did not reproduce the magnitude of the bystander change (680 to 686 ms).

## Independent HTTP comparison

Official Emby Server 4.10.3.0 and Goby ran separately, without Internet access, with the same read-only 512-movie directory and the same four CPUs (0–3). The test client used a separate cgroup on cores 4–7 in the server's network namespace. No external metadata or artwork was fetched. Use a fresh temporary `tester` account and supply the password via `TEMP_PASS`, never on the command line. Wait for the exact 512 movies. Mount the server cgroups' `cpu.stat` files read-only in the client and set `SERVER_CPU_STATS` to their space-separated paths. Use the application and database cgroups for Goby; Emby includes SQLite and child processes in its application cgroup. Run `GOMAXPROCS=4 "$BIN_DIR/driver" "$NEW_LOCAL_DIR/sample.mp4"` against loopback port 8096. Client CPU is excluded. This differs from in-process control-plane measurements.

Each server used one authenticated account, 32 concurrent HTTP workers, four warm-up requests per worker per phase, then three measured rounds. Grid requests check page length and status, not JSON equality (11,062,287 B/round for Goby vs 7,009,600 B for Emby). Every static media response must be HTTP 206 with the exact Content-Range and payload. Range cycles through four 1 MiB spans per worker; jump distributes unaligned 64 KiB requests over the library. Mixed uses eight sequential and 24 jumping workers. All measured rounds had zero request errors. These are compatibility routes, not native player sessions, transcoding or a comparison of feature completeness. Client body allocation, verification and host load can limit throughput.

| Round workload | Emby req/s / p99 ms / CPU s | Goby baseline | Goby candidate |
| --- | ---: | ---: | ---: |
| 1,024 pages of 24 items | 1,170 / 50.87 / 2.935 | 7,967 / 8.93 / 0.418 | 7,633 / 8.45 / 0.417 |
| 2,048 ranges, 2 GiB | 2,277 / 31.30 / 2.712 | 3,813 / 22.38 / 0.574 | 3,702 / 22.70 / 0.572 |
| 2,048 jumps, 128 MiB | 6,812 / 11.25 / 0.900 | 21,150 / 5.16 / 0.248 | 12,134 / 16.30 / 0.407 |
| 2,048 mixed, 608 MiB | 4,640 / 19.15 / 1.185 | 7,259 / 11.71 / 0.337 | 7,261 / 12.09 / 0.383 |

CPU s/GiB for range, jump and mixed respectively: Emby 1.356 / 7.203 / 1.995; baseline 0.287 / 1.985 / 0.567; candidate 0.286 / 3.258 / 0.646. Mixed sequential-worker p99 was 26.45 / 12.12 / 12.18 ms for Emby / baseline / candidate. The candidate used less CPU than the independent server here, **not** consistently less than the Goby baseline. Candidate jump p99 was also worse than Emby's in this comparison. This POSIX path does not exercise the new remote probe policy. The original HTTP pass preceded the last scheduler-only cache transfer; neither static endpoint calls the scheduler.

A second pass reversed the Goby order with the final binary and freshly seeded databases. Results below retain the first pass above rather than selecting the faster result. All 512 candidate and baseline indexes parsed successfully in this second pass. Jump CPU remained higher on the candidate, though the p99 difference changed direction. No causal explanation has been established.

| Recheck | Candidate req/s / p99 ms / CPU s | Baseline req/s / p99 ms / CPU s |
| --- | ---: | ---: |
| Grid | 6,817 / 10.36 / 0.462 | 6,552 / 11.02 / 0.489 |
| Range | 3,521 / 22.73 / 0.626 | 3,481 / 25.28 / 0.665 |
| Jump | 16,421 / 6.57 / 0.278 | 18,643 / 7.40 / 0.228 |
| Mixed | 7,235 / 11.85 / 0.379 | 7,489 / 12.42 / 0.370 |

## Verification boundary

The release-mode Rust helper workspace passed 98 tests offline. The Linux server and worker built with CGO disabled. All 12 required PostgreSQL/helper and recovery cases ran without skips, including real Tier 2 and Tier 3 output. A first full Go race run saw seven instead of six simulated helper restart attempts. The fixture could crash before its init payload reached the parent, legitimately enabling a pre-output retry on the second slot. Waiting for the parent to acknowledge the init frame in that test retained the original five failures and one success assertion. The case passed 12 repetitions, then the complete race suite passed. No hardware load or client-device testing was performed. Recheck the compatibility jump cost, bystander waits, and full-library CPU before extrapolating these results to production.
