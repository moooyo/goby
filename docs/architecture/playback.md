# Playback, delivery and compute

[Architecture](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Library and storage](library-and-storage.md)

A play has three lifetimes. The **viewing instance** represents the viewer's intent and durable progress. A **request** obtains bytes under a scoped grant. A **producer** performs work that may serve several requests and outlive the first subscriber. A request ending does not stop the play. A viewer leaving does not necessarily stop the producer. A producer finishing does not mark the work watched.

## From a selection to an executable plan

The browser negotiates through `POST /api/v1/playback/sessions`. The [native handler](../../internal/api/v1/playback.go) obtains the principal, validates the selection and cooperates with the [session facade](../../internal/core/playback/facade.go) and playstate service. The [Emby adapter](../../internal/compat/emby) translates a device profile and protocol-specific source or session requests into the same domain operations. It can request multiple planned sources for a compatibility response; that does not mean several views have started.

1. **Resolve identity and scope.** Use the requested item, version or physical asset, the caller's grants and restrictions, and the intended start position. An asset pin is binding. An ordered version uses the selected part of its logical timeline. Pending technical evidence may require an on-demand probe; missing facts are not evidence of compatibility.
2. **Determine eligible alternatives.** An automatic choice can consider equivalent presentations. Check edition, duration, window and requested track meaning. Stream index 2 on another file need not be the same language, commentary or subtitle role. A reviewed match cannot waive these checks. A feasible explicit pin does not enter a cost competition.
3. **Plan each candidate.** The [planner](../../internal/core/playback/planner.go) tests container and codec combinations, level and pixel constraints, bit depth, HDR and Dolby Vision evidence, dimensions, bitrate, audio channel support, subtitles, client delivery modes and usable encoders. A client that supports codec A and container B independently has not proved it can play A in B. Direct-file support is distinct from support for a codec in a fragmented stream.
4. **Choose permitted work.** Prefer a feasible source according to the active policy. A more expensive server action is not allowed simply because a client requests it. When server conversion is forbidden, try legal direct, copy or client-side actions; do not silently encode or burn subtitles. A required track must be honorably satisfiable. An impossible intersection is a planning failure, not a late surprise after publishing a playlist.
5. **Admit and return one presentation.** Enforce the active-instance policy and return the current identifiers, logical duration and position, asset revision, selected tracks, plan tier, grant, URLs, video download limit and any native stream manifest. The response describes permitted work. It does not reserve a permanent encoder or charge progress for downloaded bytes.

### Track actions and delivery tiers

Tier is a description of the resulting plan, not a ladder the server must climb on each failure. Audio, picture, subtitles and transport are chosen separately.

| Tier | Picture | Audio and subtitles | Data path |
| --- | --- | --- | --- |
| 0 `direct_play` | Original file | Browser/device handles compatible embedded streams; eligible external captions remain separate | Original file, HTTP byte ranges, no server media conversion |
| 1 `cmaf_remux` | Copy indexed samples | Copy compatible audio or use a negotiated client-side WASM path; external subtitles | Go packages time-addressed fragments without video encoding |
| 2 `demuxed_hybrid` | Copy compatible video | Server converts audio separately; external subtitles | Preserve the video path and compute only the audio output |
| 3 `window_transcode` | Encode a bounded presentation window | Plan compatible audio independently; burn-in is a picture transformation | Local or remote helper, progressive output where supported |

External subtitle rendering is preferred when feasible. A receiver may support direct video but not the desired audio selection or desired subtitle mode. The server can choose remux instead of treating that as a video codec failure. A subwindow cannot be implemented by handing out unrestricted direct-file bytes and trusting the player to stop.

Three environment controls are independent and off by default. `GOBY_AUTO_OPTIMIZE_SOURCE` permits ranking feasible equivalents by server cost; when off, retain a feasible primary but still consider alternatives if necessary. `GOBY_WEB_SIMPLE_DIRECT` permits the simple browser file path instead of preferring a suitable enhanced remux. `GOBY_REUSE_TRANSCODE_AUDIO` permits compatible whole-timeline audio copy with video conversion. Forced conversion and subwindows constrain reuse. A shadow comparison is diagnostic, not another ticket, admission or job. See [configuration](../../cmd/goby/config.go).

## Time coordinates

Use milliseconds for domain positions; convert at protocol boundaries. Let `[s,e)` be the visible interval in a physical source, `a` the decode anchor at or before `s`, `S` an absolute source timestamp, and `p` the accumulated duration of earlier parts. For an anchored fragment stream:

| Coordinate | Value | Used by |
| --- | --- | --- |
| Source | `S` | Sample lookup, keyframes and physical track timing |
| Element | `M = S - a` | Media element and fragment decode timeline |
| Visible part | `U = M - (s - a)` | Part-relative progress, clipped to the visible interval |
| Logical work | `P = p + U` | Resume, completion, navigation and whole-version progress |

Example: the second part begins 40 seconds into the work. Its source interval starts at 30 seconds and its decode anchor is at 28 seconds. A request for logical second 45 selects part second 5, source second 35 and element second 7. Presentation begins at element second 2, **not** at the decode anchor. A marker at source second 35 is shown at logical second 45. Do not add the part offset twice or count preroll as viewing.

The [part resolver](../../internal/core/playback/parts.go) checks ordering, asset membership, duration and bounds. A boundary belongs to the next half-open interval. The presentation's server-confirmed duration, not a padded encoder tail or the whole multi-episode source, governs completion. A natural keyframe schedule is not interchangeable with a fixed encoding grid. The default transcode grid is 4,000 ms, configurable from 1,000 to 10,000 ms. Bind the segmentation rule to the plan and cache key; do not reinterpret old segment numbers after a grid change.

## The byte path

The media plane checks the requested route, grant, current account state and relevant media revision before serving data. Validate profile, track and window where applicable. A cached immutable object is not an authorization decision. Separate original-file downloads from permission to play. The [OpenAPI description](../api/v1-openapi.yaml) specifies the public paths and response forms.

### Original files

[Original delivery](../../internal/mediaplane/direct_delivery.go) preserves HTTP range and conditional semantics. `ServeContent` remains authoritative for satisfiable, suffix, multipart, conditional and HEAD requests. A range hint only guides I/O; it cannot change the returned representation. POSIX uses an independently positioned seekable handle where available, preserving the operating system's file-send fast path. Sharing one mutable file position across readers would corrupt concurrent seeks. Remote origins expose random or range reads; concurrent metadata lookups may coalesce without turning a stat result into indefinite truth.

The [block cache](../../internal/mediaplane/block_cache.go) maps an asset, media revision, path and page index to immutable data. The normal configuration uses 64 KiB pages, a 2 MiB maximum read-ahead extent and 128 MiB of retained page data. A small random read fetches aligned demand, not an unconditional full extent. Sustained adjacent reads increase the target; pressure reduces speculative work. A 129 KiB aligned request therefore needs three pages rather than switching to a different multi-megabyte cache namespace.

Register cold pages before starting origin I/O. Overlapping requests join shared work for pages already in flight; new contiguous reads stop at cached or in-flight boundaries. A waiter can cancel independently. Abandon a demand load only when no consumer remains. Never admit cancelled or truncated known-length data. Probationary entries absorb one-off reads; repeated consumption can promote pages into the protected segment. Downloads do not promote a one-pass scan into the hot set. A reader hint must not retain evicted data indefinitely.

### Packaged media

The [CMAF kernel](../../internal/kernel/cmaf) and [delivery handlers](../../internal/mediaplane/cmaf_delivery.go) produce initialization data and media fragments. A remux uses source indexes and track timing to copy selected samples into fMP4. A seek can require decoding from a preceding keyframe. Do not fabricate an empty success for a missing in-range segment. A large or non-cacheable result can be streamed in bounded fragments; a cache-fill failure must not require concatenating an alternate stream after output has begun.

[Segment identity](../../internal/platform/segcache/segcache.go) includes asset, revision, timeline, profile, track and segment index. A playable item ID alone cannot distinguish a cut, grid, audio selection or rendition. The serving process uses a bounded local ring with optional spill and a shared object tier when configured. Generation-separated persistent namespaces and invalidation fences prevent a late read or queued upload from republishing obsolete data. A cache hit can satisfy demand without opening a producer; a cached seek must still update intent so obsolete work can yield.

| Resource | Default or rule | When constrained |
| --- | --- | --- |
| In-flight origin bytes | `GOBY_ORIGIN_INFLIGHT_MB`, 32 MiB per server | Bound the extent, wait cancellably and recheck shared work after waking |
| Foreground origin calls | `GOBY_ORIGIN_REQUESTS`, 16 | Speculative reads are separately limited and yield to demand |
| Remux assembly and optional cache fills | `GOBY_REMUX_INFLIGHT_MB`, 64 MiB | Decline full assembly or abandon optional caching and keep streaming where supported |
| Viewer video downloads | Live admin policy, effective 1–4 | Limit new requests per user and playback on the serving node |
| Compute slots | Configured pool and worker capacity | Queue with a deadline, bound lookahead and surface overload instead of unbounded dispatch |

These budgets have different owners. Neither the origin budget nor the remux reservation is a cap on total application RSS, kernel page cache, decoder memory or bytes already borrowed by a reader.

## Producer and worker lifecycle

The [scheduler](../../internal/core/compute/scheduler.go) owns streams and subscriptions. On demand, check cached output, a covering running stream and a compatible pending start before taking a slot. Waiters recheck after wakeups. Session intent identifies obsolete work; the producer may still serve other viewers. Detach the subscriber, trim unused lookahead and release the slot only through its owner. Do not cancel a shared producer to accelerate one subscriber's new seek.

The [slot arbiter](../../internal/core/compute/slot_pool.go) distinguishes sequential demand, isolated jumps and continuous scrubbing. It considers the earlier of the request deadline and queue timeout, observed video/audio segment costs, waiting demand, estimated batch work and active sequential continuation. Priority credits and urgent cross-class bursts are bounded. Equal-priority work retains arrival ordering. A contested jump can reduce its batch to one requested segment. Background prefetch is speculative; it is not equal to a foreground subscriber. Fairness constrains scheduling decisions, **not** real-time completion of an already running encode.

### Execution and transport

| Boundary | Input and control | Output |
| --- | --- | --- |
| Server to local helper | Warm process pool, [helperwire](../../internal/kernel/helperwire) control socket and descriptor passing where appropriate | Structured helper results or `mediaframe.v1` |
| Server to worker | [Worker protocol](../../internal/kernel/workerwire), bounded job window, demux stream or internal range source | Framed HTTP stream; the server consumes frames before public delivery |
| Server to browser | Native plan, authorized original URL, manifest or independent media URLs | Ordinary file bytes, HLS or standard initialization and CMAF fragments; browser playback is not the helper IPC protocol |

The [frame definition](../../internal/kernel/mediaframe/mediaframe.go) uses a fixed 32-byte big-endian header. It carries magic, version and type, flags, stream epoch, segment and part coordinates, a reserved field, microsecond start and duration, and payload length. One frame payload is capped at 32 MiB. `INIT` provides initialization, `PART` carries a fragment, and a final-part flag or `SEG_DONE` closes a segment. `EOS` closes the requested stream, not the user's entire viewing session. `ERROR` reports a failed stream; `HEARTBEAT` is not media progress. Do not treat transport EOF alone as proof of a successful complete window.

Worker selection first respects capability, health, draining state and available capacity. Session affinity favors continuity. Among comparable candidates, a deterministic rendezvous choice favors the same worker for equivalent cold windows, while coarse load buckets reduce churn from heartbeat noise. The routing key is a locality hint, **not** permission to substitute encoded bytes.

The [worker reuse cache](../../cmd/goby-worker/window_cache.go) applies a stricter identity: dataset generation, asset and revision, stream and complete encode settings, exact window and schedule, excluding sender-local IDs and source transport addresses. Only eligible completed range-source jobs are captured. Streaming demux inputs, subtitle bodies, incomplete or failed output and over-budget windows bypass reuse. Four direct-mapped 8 MiB buckets retain results for up to 30 seconds. Contention can bypass capture; a hit still passes normal job validation and admission. This is best-effort reuse, not exactly-once execution across nodes.

A busy worker signals temporary capacity loss. A failed worker can lose affinity and enter backoff; retries are bounded and must preserve required capabilities. Local fallback is conditional, never a way around policy. A private buffer can be discarded and replaced. Once a downstream consumer has seen bytes, do not splice another producer into that response. Terminate the failed path and recover at a fresh request or presentation boundary.

## Browser ownership

The [player](../../web/player/src/pages/player) negotiates capabilities and renders the chosen plan. It owns device observations, local preferences, display timing and cancellation of stale work. A browser's capability report is evidence for a plan, not authorization to exceed policy.

**Direct playback.** A [same-origin Service Worker bridge](../../web/player/src/lib/directRange.ts) can turn eligible file playback into validated 2 MiB ranges on a secure context. Preserve byte order and validators when reassembling. A missing bridge permits ordinary native delivery or a compatible remux; it is not a reason to force server conversion.

**MSE and MMS.** The [segment pump](../../web/player/src/lib/mediaframe/segmentPump.ts) may request independent remux video segments ahead. Live video encoding remains sequential in the player. Serialize appends and removals per source buffer. The [seek coordinator](../../web/player/src/lib/mediaframe/seekCoordinator.ts) checks coverage across active tracks: reuse buffered data if sufficient, otherwise retire obsolete pulls and restart at the correct anchor. Keep late responses from an earlier seek out of the current buffers. A quality switch is a new rendition choice, not permission to mix incompatible initialization data.

**Audio and subtitles.** Compatible audio may be copied. For negotiated raw audio, a [WASM worker](../../web/player/src/lib/mediaframe/wasmAudioWorker.ts) performs client conversion and the browser path packages FLAC for playback. This is not universal lossless passthrough. [Subtitle adapters](../../web/player/src/lib/subtitles) handle supported text, ASS, PGS and VobSub sources, fonts and local tracks. Synchronize presentation with decoded video frames where supported. GPU compositing on the client is not evidence of GPU encoding on the server. Fall back only to supported, permitted plans.

**Parallel buffering.** Admin can disable parallel downloads or choose a ceiling of 2, 3 or 4. Disabled means one, without forgetting the saved ceiling. The player defaults to one and uses the lower of its preference and the server limit. New admissions read current policy, even for existing tickets; admitted work can finish. Audio, initialization, subtitles and internal worker reads are not extra video lanes. Keep asset affinity at ingress. A browser connection count is not a cluster-wide quota. Display contiguous playable time and observed payload rate, not encoded bitrate or the sum of disjoint future buffers. Unobservable browser-managed transfers have no measured rate.

## What gets persisted

| Identifier or counter | Scope | Why it is distinct |
| --- | --- | --- |
| Auth session ID | Login and device | One login can start multiple independent plays |
| Playback ID | One viewing instance, serialized as a string | Admission, progress, stop and retry identity |
| Intent revision | Ordered playback decisions | Reject superseded plans; a buffered seek need not renegotiate |
| Plan revision | Server-selected presentation | Reject observations for a replaced plan |
| Event sequence | Ordered observations for the play | Late or duplicate progress cannot rewind a newer accepted event |
| Resume owner version | User and logical item | An older viewer cannot overwrite the new owner's position |
| Media revision | Physical asset | A changed file invalidates previously derived media |
| Dataset generation | Installation data epoch | A restore cannot inherit unrelated persistent cache contents |

A [viewing instance](../../internal/core/playstate/instance.go) begins planned. It can present, pause, seek or recover before becoming terminal. The first accepted presentation, not negotiation, establishes resume ownership. A second device may prepare the same title without stealing resume. Once it actually presents and becomes the new owner, a delayed stop from the first device cannot overwrite that position.

The [state service](../../internal/core/playstate/playstate.go) coalesces progress and flushes changes. The live view is more recent than the last committed checkpoint and can disappear on failure. A stop uses a stable terminal operation ID and synchronously commits the result. Replaying the operation returns its receipt without duplicating completion or reviving the lease. Terminal receipts are retained for seven days. Expired leases are reclaimed in bounded maintenance batches without inventing a stop reason or a watched event.

For a known server-confirmed logical duration, normal stop can auto-complete at 90%. An explicit completed stop may also qualify at 80% or more **and** within two seconds of the end. Error, superseded, aborted and expired reasons never auto-complete. Unknown duration is not completion. Manual watched state is a separate user action.

## Diagnosing a playback report

Start with the first boundary where expectations differ. Compare the requested source and capabilities with the selected plan, then the actual media route and cache result, then the worker and encoded output if execution was needed, and finally presentation and accepted progress. A fast Range does not establish first-frame latency. A successful helper run does not establish correct browser timing. A green state test does not measure network capacity. The [measurement record](../benchmarks/execution-boundaries.md) keeps these workloads separate.
