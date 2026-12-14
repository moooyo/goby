# Core architecture: change scope, ownership and playback reads

Baseline: `b592bc96` ([direct delivery projection](direct-delivery-projection.md)). This is an implementation review, not a replacement for RFC v6. The design question was which data each operation must own or read, rather than how many services to deploy.

## Decisions

**Catalog writes and search.** Keep PostgreSQL as the authority for identity, grants, ingest, catalog, progress, leases and durable work. Commit catalog changes and outbox records together. A shared credit's display name can change items outside the edited library: group those references by their actual library before recording them. Bind serialized JSON as text for both pgx modes. Passing byte slices to JSONB failed with SQLSTATE 22P02 under simple protocol on the baseline.

Keep Tantivy rebuildable and local. Cache invalidation may consume committed database changes before search catches up. Only the search-visible path sends client notifications. Keep the settled `(txid, seq)` watermark and the unsettled-transaction check: the largest sequence is not a commit boundary. The two consumers can both invalidate an item; neither is an exactly-once delivery mechanism.

**Cache scope.** A normal item batch advances the affected library generation once per delta, not the global generation once per ID. Evict in bounded groups of 32 per shard without a batch-sized deduplication map. Repeated IDs cost lookups but cannot double-debit memory. All-library viewers still refresh. Generation bucket collisions can conservatively refresh other viewers. Unknown catalog scope still triggers a full refresh; missing asset IDs can still require whole-library asset invalidation.

**Reset and recovery.** Invalidate navigation and details before reloading navigation, even if the database call fails. Capture an epoch for navigation, point and batch reads. A full reset also drops the repository's static Latest pages and separates their in-flight reads. In a PG regression, changing the underlying title without changing the outbox cursor and then issuing a full reset returned `Updated 7` instead of `Restored` before this fix. This simulates cursor reuse; it is distinct from the actual backup/restore tests. Epochs prevent stale refills and joining old work, not completion of requests already in progress.

**Job ownership.** Use a fresh owner for each worker lifetime, even on restart with the same node and slot. Renewal, completion, release and failure require a running job, matching owner and unexpired lease. A successful export publishes its result and terminal state in one conditional update. An expired attempt cannot replace the next attempt's input or output. The archive is written to blob storage before that update; this does not make external effects exactly-once or eliminate unreferenced blobs. The change is a correctness boundary, not a queue throughput claim.

**Playback.** Keep first-party Web on the native API and Emby as a one-way adapter. Replace the old choice between route and complete catalog detail with four projections sharing one bounded LRU. PostgreSQL point reads use the following statement counts, excluding user state, admission, ticket validation and physical file resolution. A pgx batch pipelines multiple statements; these counts are not round trips.

| Projection | Required data | Point statements | Consumers |
| --- | --- | ---: | --- |
| Route | Library, rating, tags and ordered asset routes | 1 | Direct item routing and policy-only progress/stop checks |
| Sources | Summary, logical duration, versions, parts, assets and streams | 5 | All-source negotiation, native download selection and duration checks |
| Presentation | Sources plus attachments and timeline markers | 7 | Native playback, with resume read separately unless explicitly positioned |
| Detail | Presentation plus display metadata and credits | 8 | Catalog detail and editing |

A richer entry may supply a narrower read, never the reverse. A late narrow load cannot downgrade a richer entry. The load key includes item, shard epoch and projection. Caller copies omit fields outside the requested view even on a rich cache hit. Recheck library, parental rating and tags per request. Never share viewer state, source choice, grants or tickets in the static projection.

**Byte delivery and compute.** Keep admission, media revision checks, the existing HTTP Range implementation and POSIX streaming path. A narrower catalog read cannot accelerate an already warm file transfer by itself. Replacing Range handling or sharing open files across revisions would require independent evidence and tests for cancellation, descriptor lifetime and short reads. Keep scheduler-owned shared producers, revisioned segment caches and separate per-playback intent, progress and stop receipts. See [mixed playback](mixed-playback-scaling.md) and [state pressure](playback-state-pressure.md) for earlier measurements, not results of this change.

## Measurement protocol

Use an isolated disposable PG17 cluster only: the integration tests drop the public schema, and optional SQL instrumentation resets cluster statistics. Use synthetic local files, never a deployed database or library. Linux amd64, Go 1.27, four shared CPUs, 3 GiB each for the Go and PG containers, 256 MiB shared buffers. Sum Go (including the test driver) and PG cgroup CPU deltas within each phase, then take the median of three runs per arm. Wall time is for the complete phase. No hardware GPU, browser decoding, network share, WAN, or long-duration capacity claim.

### Catalog changes

`TestPG17ScopedHomeRefresh` warms 64 accounts with disjoint access to eight libraries, eight viewers per library. It commits eight title changes and corresponding outbox records in one library. Each change is projected synchronously and followed by 64 sequential Home calls. All 512 responses must show the correct item and current title. This measures the PG fallback, not HTTP, outbox polling or search indexing. Pool acquisitions count only the reads, not SQL statements or new TCP connections. The cursor-reuse regression runs after timing. For a baseline comparison copy the same timed portion of the test, omitting the post-timing reset assertion that the old code fails.

In baseline/candidate, candidate/baseline, baseline/candidate order, read-side acquisitions decreased from 704 to 88 (−87.5%). CPU including the writes and projection decreased from 153.319 to 26.186 ms (−82.9%); wall time decreased from 152.275 to 30.753 ms (−79.8%). This is a favorable distribution for scope isolation: seven of eight viewer groups are unaffected. If all viewers can see the edited library, none of those viewers can skip the refresh.

`BenchmarkProjectionItemBurst` applies 4,096 upserts and 128 overlapping invalidations to an empty detail cache without an asset resolver. Copy the benchmark into the baseline and run `go test -run '^$' -bench '^BenchmarkProjectionItemBurst$' -benchmem -benchtime=750ms ./internal/core/media` with four logical CPUs. In baseline/candidate, candidate/baseline, baseline/candidate order, median time fell from 162,967 to 14,651 ns per batch, allocated bytes from 180,706 to 160 and allocations from 21 to 3. This isolates dispatch and eviction bookkeeping, not deletion of thousands of live objects or total ingest time.

### Negotiation and byte delivery

Repeat the [direct scaling fixture and instrumentation](direct-delivery-projection.md) with `GOBY_DIRECT_VIEWERS=1024`, `GOBY_DIRECT_BURST=1`, `GOBY_DIRECT_SQL_STATS=1`, `GOBY_RUN_DIRECT_SCALING=1` and `-run '^TestPG17DirectScaling$/^negotiated$'`. Each of 1,024 warmed accounts has a distinct file. Local TCP clients start together, call Emby PlaybackInfo, then fetch and check a 64 KiB Range using the returned signed native URL. The warm phase makes four more requests per viewer without renegotiating. The harness verifies active leases and stops the sessions outside the timed phases. No helper probing or decoding in this measurement. Order: candidate/baseline, baseline/candidate, candidate/baseline. Six runs checked 30,720 ranges.

| Phase | Combined CPU ms before → after | Wall ms before → after | Per-operation p99 ms before → after |
| --- | ---: | ---: | ---: |
| Negotiation and first Range | 2,143.550 → 1,796.531 | 666.657 → 575.032 | 664.319 → 569.975 |
| Warm Range | 278.384 → 282.886 | 81.071 → 81.924 | 28.297 → 28.319 |

Cold CPU decreased 16.2% and p99 decreased 14.2%. Median SELECT/WITH calls fell from 14,323 to 11,012; stream/attachment/marker statements fell from 3,072 to 1,024. Estimated catalog detail bytes fell from 7,319,303 to 4,308,743 (−41.1%), not a measure of process RSS. Warm SELECT/WITH calls were zero in both arms; warm CPU was **1.6% higher**. Do not extrapolate this small burst to sustained bandwidth, a Web first-frame time, or thousands of devices decoding video. A useful next experiment is to separate transport, storage opens and per-request admission under longer warm transfers before changing the byte path.

### Regression gates

The Linux gate runs 18 PG/helper tests including real software Tier 2 and Tier 3 CMAF, three recovery tests, and four repeated PG tests in simple protocol (25 executions, no skips). The simple-protocol group includes a real metadata update, blocked-tag filtering, shared-entity rename scope, point/batch parity, multipart projection upgrades and downgrades, viewer isolation, lease takeover and same-cursor reset. Local race tests also cover delayed navigation and detail reads, failed refresh, duplicate invalidations, failed exports, and worker restart. These checks do not simulate physical node loss or certify queue throughput.
