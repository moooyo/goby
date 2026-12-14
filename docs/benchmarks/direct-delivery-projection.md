# Direct delivery: separate the read path from rich metadata

Baseline `04fd2dcc`. The [previous mixed delivery test](mixed-playback-scaling.md) used 128 identities reading one shared file. Here each account reads a different asset. The decisive difference is what has to be fetched when the node has no cached details for that item.

## Decision

Keep PostgreSQL as the authority. Do not add a second database, materialized table, background copier, per-viewer permission cache or another unbounded asset map. Instead separate two questions:

- Which assets belong to this item, in what order, and may this viewer access them? On a catalog miss fetch library, parental rating, tags and ordered asset candidates. Keep the existing viewer policy checks on every request. Explicit parts win over duplicate physical links; duplicate references collapse per version, not globally. The protocol adapter still selects a preferred source. Missing assets do not cause silent fallback to a different version.
- Where are the bytes for the selected active asset? Fetch its identifier, library, path, storage URI, modification time, container and media revision. Use one snapshot for the revision check, response name and actual file lookup. Signed direct requests validate scope and grants before admission and check the selected revision after any wait, before opening the production backend. This avoids validating one revision and then resolving another after a queued request wakes.

The narrow and rich representations share their respective existing sharded LRUs, expiration, capacity and invalidation. Full detail can satisfy a narrow request; the reverse is forbidden. A late narrow fill cannot replace a full entry or extend its TTL. In-flight reads are separated by invalidation epoch and projection. No changes to byte-range semantics, user parallelism limits, source selection, remux or transcode policy. The full catalog detail query now also filters deleted libraries, matching the direct projection.

## Reproduce

Only use a private disposable PostgreSQL 17 cluster: the test **resets the public schema**. To count calls enable `shared_preload_libraries=pg_stat_statements` at server start and `GOBY_DIRECT_SQL_STATS=1` in the test. That option installs the extension in the disposable database and resets the cluster's statement counters before each phase. Leave it off on CI. Set `GOBY_PG17_TEST_URL` and use fresh local storage. For CPU measurement set `GOBY_BENCH_PG_CPU_STAT` as in the [state report](playback-state-pressure.md). Copy the same `pg17_direct_scaling_test.go` and `pg17_mixed_delivery_test.go` into the baseline for the comparison.

```sh
ffmpeg -nostdin -v error -f lavfi -i testsrc2=size=480x270:rate=24:duration=5 \
  -f lavfi -i sine=frequency=440:sample_rate=48000:duration=5 -c:v mpeg4 -b:v 850k \
  -threads 2 -g 48 -c:a aac -movflags +faststart demo.mp4
ffmpeg -v error -xerror -i demo.mp4 -f null -
export GOBY_DIRECT_MP4="$PWD/demo.mp4" GOBY_RUN_DIRECT_SCALING=1 GOBY_DIRECT_BURST=1
CGO_ENABLED=0 go test -mod=readonly -c -o /tmp/direct.test ./cmd/goby
for n in 512 1024; do
  GOBY_DIRECT_VIEWERS=$n GOMAXPROCS=4 /tmp/direct.test -test.v -test.run '^TestPG17DirectScaling$'
done
```

Linux amd64, four CPUs shared by PG17 and the Go driver/server, separate 3 GiB containers, 256 MiB PG shared buffers, file descriptor limit 8,192. The source fixture is a five-second MPEG-4/AAC MP4. Each local copy has a distinct trailing `free` box with its file ID. Extra metadata is synthetic: each asset has 14 stream rows, four attachments and 20 markers in PG; these are not embedded subtitle tracks in the MP4. Each account has a separate session and library grant. Token resolution is warmed before timing, and transcoding is disabled. The test uses real HTTP over local TCP, not an external device or WAN. Each viewer has its own goroutine released from a common barrier in burst mode, sharing an HTTP transport. Without burst mode the worker count is capped at 128. This is not 1,024 simultaneous video decoders, or evidence that all sockets were active at the same instant.

Each path starts a fresh node. Cold means an empty application metadata cache, not cold disk or PG pages. Each initial 64 KiB tail range includes the unique ID. Warm reads repeat that check and read other offsets. All responses must be 206, have the exact Content-Range and match the source bytes. No redirects. The three paths are:

1. Emby-compatible direct GET by item ID using the viewer's session.
2. Native direct GET by asset ID using an independently pre-issued ticket. Ticket issuance and plan creation are outside timing.
3. Emby PlaybackInfo, actual admission and first GET of the returned signed direct URL, timed together. Check one distinct owner per item, then stop every playback and verify no leases remain. Stop cost is outside timing. Only this arm creates playback instances.

## Results

Order at each scale: baseline, candidate, candidate, baseline, baseline, candidate. Medians of three per arm; CPU is the sum of application (including HTTP driver and byte checks) and database cgroup deltas before computing the median. Wall and CPU cover the whole phase; p99 is per operation. Cold phases have one operation per viewer. Queries count SQL statements, not network round trips: the original implementation already pipelines several statements.

| Viewers | Cold path | CPU ms before → after | Wall ms before → after | p99 ms before → after |
| ---: | --- | ---: | ---: | ---: |
| 512 | Emby direct | 912 → 377 | 281 → 159 | 277.6 → 155.4 |
| 512 | Native ticket | 318 → 206 | 87 → 57 | 84.9 → 55.2 |
| 512 | Negotiation + signed GET | 1,307 → 1,137 | 358 → 312 | 355.7 → 310.4 |
| 1,024 | Emby direct | 1,645 → 564 | 495 → 214 | 486.1 → 201.1 |
| 1,024 | Native ticket | 519 → 311 | 141 → 86 | 136.9 → 82.8 |
| 1,024 | Negotiation + signed GET | 2,442 → 2,113 | 659 → 576 | 653.7 → 573.1 |

With 1,024 viewers, direct item routing dropped from 11,264 to 2,048 SELECT/WITH calls, and the native ticket path from 3,072 to 1,024. Neither direct-only arm read stream, attachment or marker tables after the change. The catalog's estimated cache bytes in the direct item arm fell from 7,311,111 to 532,397 (−92.7%); this is not total heap or RSS. The negotiation arm still hydrates full detail and made 3,072 rich queries instead of 5,120. All warm phases had zero measured SELECT/WITH calls. The two burst scales across both arms checked 138,240 ranges.

**Warm traffic is not a demonstrated CPU improvement.** At 1,024 viewers the short four-range Emby repeat regressed from 298 to 362 ms CPU and 29.0 to 41.3 ms p99. In a separate reversed-order comparison with `GOBY_DIRECT_STEADY=1` (32 warm ranges per viewer per path, 608,256 total ranges including cold across six runs), Emby warm CPU was 2,424 → 2,429 ms (+0.2%), native 2,256 → 2,335 ms (+3.5%), negotiated 2,273 → 2,405 ms (+5.8%). Cold CPU in this repeat fell 63.6%, 31.9% and 15.1% respectively. With no warm metadata queries left, investigate HTTP transport, file access and per-request CPU separately rather than increasing cache capacity. The fixture is metadata-heavy and all workloads are short bursts on a shared host.

The 64-viewer CI case checks all three paths without timing assertions. Additional PG tests compare narrow and full ordering across overlapping versions and repeated parts, verify policy on both representations, upgrade metadata and invalidate changed assets and deleted libraries. A queued-range regression changes the revision while the request waits and verifies that the old grant cannot open the replacement file.
