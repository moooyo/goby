# Goby RFC v6.0: Capability-Driven Playback and Media Asset Architecture

- **Status:** Accepted; implementation in progress. See the [verification record and remaining release gates](rfc-v6-verification.md).
- **Accepted:** 2026-12-14
- **Review baseline:** `1e8382ca` (four architecture reviews, including local experiments).
- **Scope:** Library identity, derived media, playback planning, delivery, compute, Web playback, Emby compatibility, playstate and recovery.
- **Predecessors:** [RFC v5.0](rfc-v5-production-hardening-and-modularization.md), [cold-origin isolation](rfc-cold-origin-decoupling.md), [direct libplacebo](rfc-direct-libplacebo-pipeline.md), [mediaframe.v1](rfc-mediaframe-v1.md) and [Tantivy](rfc-tantivy-search.md). Retain their boundaries except where this RFC explicitly revises them.

## 1. Decision

**Choose the right content before transforming it. Change only the tracks that need it. Share the output, not the viewer's state.** A successful request, an advancing media clock and a completed viewing are three different observations.

Consider two viewers watching the same episode from a file containing two episodes. They choose different audio languages. One scrubs five times while the other keeps watching. The server should reuse compatible video bytes, stop work for abandoned positions and finish the second viewer's segment. Both viewers should see the correct first frame, subtitles and episode-relative position. An interrupted transfer must not mark the episode watched. Replacing the file later must not undo the administrator's split or move either viewer's progress to another cut.

### Product and implementation boundaries

- **First-party clients are Web-only:** [Player](../../web/player) and [Admin](../../web/admin). Third-party clients use the in-process, one-way [Emby adapter](../../internal/compat/emby). No first-party native shell, embedded native player or second client API. The Web apps never speak Emby; the core never imports Emby.
- Keep the Go modular server, pure-Go direct delivery and remux, isolated Rust helpers, PostgreSQL 17 transactional truth, node-local Tantivy and read-only POSIX/S3/WebDAV origins. Keep standard CMAF/fMP4 at the edge and `mediaframe.v1` internal. Keep libavcodec plus direct libplacebo and the existing hardware qualification criteria.
- Default to [single-node deployment](../../deploy/oci/README.md) with Goby and PostgreSQL. No new mandatory daemon, distributed lock service, event broker, shared cache or per-segment SQL round trip. Remote workers need neither media mounts nor database access.
- Prefer client-side decoding and subtitle rendering when viable. `AllowTranscode=false` forbids server audio/video conversion and burn-in on **every** path, including retries, precomputation and fallback. A request may narrow policy, never broaden it. An explicit user selection outranks an optimization.
- Optimize aggregate server CPU before memory, subject to bounded memory, I/O, queueing, device viability and correct playback. Do not trade a lower CPU number for lost tracks, hidden failures or a worse viewing experience.

## 2. Evidence and limits

The following are observations from temporary experiments at the review baseline, **not** permanent tests, production benchmarks or measured v6 improvements. Local Go overlays, synthetic media, an isolated headless Chrome 159, in-memory repositories, gated runners and loopback HTTP were used as indicated. The experiments did not exercise live PostgreSQL, real remote storage, GPU hardware, Safari or third-party devices. Recreate the cases as checked-in regression tests before changing the corresponding behavior.

| ID | Observation | What it establishes |
|---|---|---|
| E1 | Default 4K HEVC plus compatible H.264/AAC alternative, H.264-only receiver, conversion disabled: both single-source and all-source planning failed. Naming the compatible asset succeeded. | Default selection and candidate failure handling can hide a playable source. It does not prove that arbitrary editions are interchangeable. |
| E2 | A synthetic Emby profile allowed HEVC in MKV but only H.264 in HLS. With only an H.264 encoder the planner still selected HEVC output. Toggling `EnableDirectStream` with direct play disabled did not change a remux decision. | Direct and output capabilities must remain distinct through translation and planning. |
| E3 | Changing Web declarations for CMAF preference, 40 Mbps, screen dimensions or audio channels changed the selected route. Chrome directly played the first of two AAC tones and exposed no `audioTracks` API. Goby MSE selected either tone and retained the second after a buffered seek. | A codec list alone cannot promise an audio selection. A planning result is not a decoder test. |
| E4 | Two delivery services shared a cache. After segment 10 on a 4 s grid, a 2 s grid returned the 40–44 s marker with a 22 s end header instead of 20–22 s. Independent cache control was correct. | A real key collision, using a timestamp-emitting test encoder. |
| E5 | For a 12 s video, remux of [6,12) buffered at 6–12 s with no frame at zero. For [5,10.5), subtracting 5 s discarded the preceding keyframe. Keeping 1 s of preroll and translating the seek request restored startup. | Chrome video-only result with real remux and a synthetic index. Audio, B-frames, variable frame rate and other clients still need verification. |
| E6 | A synthetic 8 s, 36 Mbps, single-keyframe GOP produced a 36,000,008-byte `mdat`. Chrome rejected it four times. The same samples in four fragments in one HTTP segment played to completion in one request (+384 bytes). | Box size and random-access interval are independent. Filler controls size, not decoder workload. |
| E7 | A and B received the first part of one stream. Canceling A's HTTP request let B finish. Stopping or seeking A caused B to receive unexpected EOF. A far cached seek retired the old producer through the scheduler but not through the outer delivery method. | Shared output currently inherits the initiating session's lifetime. A truncated response may be retried, not necessarily a visible playback failure. |
| E8 | At 10 ms per loopback object miss, one viewer generated 6 or 9 GETs; eight simultaneous viewers generated 27–31, including lookahead probes. One compute start in each case. Coalescing remote reads and checking locally inside scheduling reduced each all-cold group to one GET across three runs. | A read amplification mechanism. First write fell from roughly 57–103 ms to 11–13 ms in the synthetic setup, not a browser or production speedup. |
| E9 | With only [0,2) buffered, seeking to 8.1, 10.1 and 1.1 s stalled near 1.96 s. Resuming at the contiguous buffer end crossed the boundary without fetching segment 0 again. After prefetch handoff, canceling after the first 32 KiB still allowed 672 KiB to be sent; canceling the reader stopped at 32 KiB. | Buffered position and active supply differ. Fetch completion at headers does not transfer cancellation through body consumption. |
| E10 | Missing both second tracks in an 8 s sample made Chrome report 2 s duration and `ended`. Replaying the events through the controller and memory store produced watched=true, resume=0. The 8 s control preserved 2 s. A delayed progress callback could follow stop; replaying completion twice could increment twice. | A cross-layer failure reproduced by event replay, not a live database E2E. |
| E11 | Two titles sharing a login ID overwrote one active entry; stopping the first cleared the second. At 50,000 active records, checking a per-user concurrency cap allocated about 4.4 MB per check. | This cost tracks active streams, not total registered users. |
| E12 | A one-file prefix walk over 300,000 synthetic records retained about 99 MiB of additional Go heap at the walk boundary. Injected enqueue failure after a successful catalog write left zero jobs after two unchanged rescans. | Scope and work registration are independent of how fast the directory walk is. Heap sample is not peak RSS. |
| E13 | For 4.8 MB of remux output, cumulative allocation was about 14.43 MB cold, 9.62 MB with one defensive copy, 4.81 MB with ownership transfer. Producer reuse corrupted the last prototype despite passing race tests. | Keep one copy unless ownership is proven. Allocation reduction is not a CPU measurement. |

Additional **code-review hypotheses**, not reproduced production incidents, include curation drift after re-ingest, stale projections after restore, incomplete backup references, slow search blocking invalidation, lost remote session reuse and mismatched GPU frame formats. Sections 7–9 specify how to test them. [Historical benchmarks](../benchmarks/clean-room-scale-benchmark.md) remain historical: the 2,000-user HTTP workload and a 64 KiB Range response do not measure 2,000 rendered streams or seek-to-frame latency.

## 3. Ownership and contracts

These are responsibilities within the current packages, not proposed network services.

| Owner | Owns | Must not decide |
|---|---|---|
| [Catalog](../../internal/core/catalog) and [ingest](../../internal/core/ingest) | Works, editions, ordered parts, interchangeable sources, evidence and revisions | User intent from a filename alone |
| [Web API](../../internal/api/v1) and Emby adapter | Translate requests, preferences, constraints and observations | Independent conversion or completion policy |
| [Playback core](../../internal/core/playback) | Feasible candidates, immutable plan, timeline and reasons | Storage reads or process execution inside the pure planner |
| [Media plane](../../internal/mediaplane) and [CMAF kernel](../../internal/kernel/cmaf) | Interpret one schedule, deliver complete compatible bytes | Re-plan a track differently for HLS and Web |
| [Compute](../../internal/core/compute) | Subscriptions, producer lifetime, capacity and cancellation | Viewing history or client-specific protocol rules |
| [Web player](../../web/player/src/pages/player) | Actual engine selection, presentation, bounded recovery and feedback | Overriding server policy or declaring a partial stream complete |
| [Playstate](../../internal/core/playstate) | Ordered observations, durable terminal transitions and user state | Inferring playback from plan creation or segment requests |

### 3.1 Identities and ordering

| Identity | Lifetime and rule |
|---|---|
| Authentication session | Login, device, permissions and revocation. Not a player, producer or deduplication key for viewing. |
| Playback instance | One viewing in one player. The server assigns an opaque ID bound to principal and content. Track switches, retries and ticket renewal retain it; a new title, tab or replay creates another. |
| Intent revision | Monotonic within a playback instance. The Web controller advances it for committed seeks and selection changes. Track-local generations invalidate obsolete callbacks without invalidating an unaffected sibling. |
| Plan revision | Immutable result of negotiation. Same instance may re-plan; an ordinary seek need not. Renewal of delivery credentials alone does not change the plan. |
| Output identity | Shared across authorized viewers only when the bytes and initialization contract are compatible. Independent of login, consumer, request, worker and intent revision. |

A node-local generation can restart when a scheduler entry is removed. Do not compare local counters from unrelated nodes. Order control messages by playback instance and intent revision, with explicit lane and operation scope. Reject stale or duplicate operations before mutating state. An unordered peer notification is a hint, not authority to kill a producer with other subscribers. On ambiguity preserve the current valid consumer and expire stale demand under a bounded lease.

### 3.2 Proposed wire and persistence changes

Names below describe the proposed contract, not current fields. Update [Web OpenAPI](../api/v1-openapi.yaml), [Admin OpenAPI](../api/admin-v1-openapi.yaml), generated types, [shared SDK](../../web/shared/nativeSdk.ts), handlers and callers in the same change as each wire revision. Test encoded requests and responses, not just route coverage.

- `POST /api/v1/playback/sessions`: distinguish `selection=auto` from an explicit version/asset pin. Supply semantic track preferences, required features, scoped capabilities and, for renegotiation, the existing `playback_id` and `intent_revision`. A retry of the same create operation must not consume another admission slot.
- Return `playback_id`, `plan_revision`, selected source and media revision, track actions and URLs, logical duration, timeline mapping, compatible alternatives and structured rejection/fallback reasons. Keep `tier` as a diagnostic summary. The server binds output-changing parameters to the authorized plan; client hints alone cannot alter them.
- Progress and stop carry `playback_id`, ordered event sequence, applicable intent/plan revision and logical position. Stop includes reason and a stable terminal operation ID. The server resolves the selected window, not an arbitrary client-provided denominator. Persist the terminal receipt with the resulting user-state change. A retry returns the recorded outcome.
- Extend diagnostics with actual execution route, per-stage delays, producer reuse, wasted work and termination reason. Expose no private worker framing through client URLs. Keep secrets, tickets and high-cardinality identifiers out of metrics labels.
- Map Emby `PlaySessionId`, `MediaSourceId`, position ticks and reported method at the edge. When identifiers are missing, correlate conservatively using the active device, item and source. Do not infer two viewings are the same solely from login, or treat an ambiguous stop as a command to release all playback. No Goby-specific extension is required from third-party clients.

## 4. Planning: choose content, then actions

Replace the four-tier decision tree as the source of truth with one candidate planner. Preserve direct play, remux, hybrid and window transcode as **derived labels**. Do not create a second planner per protocol.

1. Resolve the authorized work, edition and ordered logical parts. A pin is binding. An automatic selection may switch only between proven equivalent sources. A different cut, language role, commentary track or forced subtitle is not a cheaper equivalent. Resolve preferences by semantic metadata, not stream number across files.
2. Enumerate active candidates from hot metadata. Probe only unresolved facts that could change the winning plan, with a bounded deadline. An explicitly selected ready asset must not wait for every pending alternative. Share a foreground probe with background materialization.
3. Intersect policy, requested operations, source properties, receiver combinations and actual producer capability. Model direct containers separately from remux and transcode targets, including codec/profile, bit depth, dynamic range, resolution, channels, subtitle method and transport. Unknown is not affirmative support. An empty intersection yields a reason, never a speculative encoder choice.
4. Reject candidate-local incompatibility without aborting the set. Do not disguise authorization, persistence or source failures as codec mismatches. Web selects one feasible plan. Emby enumerates feasible sources and respects explicit source and direct-play, direct-stream and conversion flags. If none qualify, explain why; never silently switch editions.
5. Among equally valid plans, prefer a compatible existing source and the least work that can sustain playback. Account for cold-origin cost, expected startup, network, client smoothness, energy and server CPU. Use stable tie-breaking and record the deciding constraint. Do not enumerate every device capability synchronously on startup.

### 4.1 Per-track execution

| Dimension | Choices and constraints |
|---|---|
| Video | Original file, compressed copy, qualified hardware conversion, software conversion. Do not re-encode compatible video because audio failed. |
| Audio | Original, remux, Web GBRA → WASM → FLAC/fMP4, or permitted server audio conversion. Video conversion alone is not a reason to re-encode AAC. |
| Subtitle | Embedded when usable, client text/ASS/PGS/VobSub or a required, permitted compatibility burn-in. Prefer client rendering; do not silently omit a required track. |
| Transport | Native file Range, standard CMAF via MSE/MMS, or compatible native HLS. HLS fallback must preserve the selected tracks and window. |
| Schedule | Natural keyframes, deterministic grid or ordered logical windows. Prove A/V alignment before combining different track schedules. |

Example: for equivalent 4K HEVC and 1080p H.264 copies, an H.264-only receiver with conversion disabled should still get the compatible copy in Auto. If the user pinned the 4K edition, explain the conflict and offer the alternative. A Web receiver selecting a non-default language without reliable native track selection should receive independent CMAF tracks. A third-party client that can select that track in the original container may receive the file. Both outcomes honor the same intent.

## 5. One timeline, multiple representations

### 5.1 Time and output identity

Define half-open source and presentation intervals. Preserve integer track ticks and rational time bases through decode and presentation ordering; convert to milliseconds at protocol boundaries with a documented rounding rule. Distinguish source presentation time `S`, the mechanical media-element clock `M`, and user-visible time `U`. Decode timestamps order samples; do not substitute them for presentation timestamps.

For one rate-1 window `[s,e)` with a preceding random access anchor `a`, use `M = S - a`, `U = M - (s - a)` for a remux retaining preroll. The inverse for a logical seek is `S = s + U`. For a source window `[5,10.5)` anchored at 4 s, retain the first second for decoding, start the element at 1 s, stop at 6.5 s and expose `[0,5.5)` to the viewer. The server's time-based route takes **logical** time; do not add the source offset twice. A rebased transcode may instead have `M = U`. Ordered parts use cumulative logical durations and their own anchors.

- Apply the mapping to startup, seek, track replacement, append limits after abort, subtitle cues and bitmap windows, chapters, thumbnails, Media Session, resume and completion. Decode preroll must not be presented or counted as watched. Never expose source ranges outside the authorized delivery contract.
- The server owns segment count, random-access lookup and final bounds. Use the existing time-based lookup or authoritative boundaries for non-zero starts. A 4 s grid yields two segments for 8,100 and 8,249 ms, three for 8,250 ms. Do not recalculate with a browser-side ceiling. A transient index failure cannot silently change an existing plan's schedule.
- Native HLS cannot depend on Web-only clock adjustments. Verify actual decoded first/last frames and sound. Prefer an equivalent source if accurate clipping is impossible. Only evaluate boundary conversion when permitted and proven compatible; otherwise return an explicit limitation. Changing `EXTINF` alone does not clip samples.

Use one canonical output descriptor for planning, initialization, HTTP delivery, in-flight coalescing, worker reuse and [segment storage](../../internal/platform/segcache). It includes dataset generation, asset and media revision, track identity, source schedule or fixed grid and tail policy, effective interval/window, output codec and initialization compatibility, packaging generation and every transformation affecting bytes (including HDR handling and burned subtitle/font revisions). Derive init and media keys explicitly; a segment ordinal is meaningful only inside this schedule. Reuse identical physical remux bytes across windows only when presentation metadata is applied separately and access permits it. A different audio language alone must not invalidate identical video.

Incompatible output changes create a new namespace, including shared L2. Old plans must execute under their declared schedule or explicitly renegotiate. Never reinterpret an old URL with a new node's grid. No user ID or per-build nonce in the shared byte key. Authorization is checked separately even on hits.

### 5.2 Bound fragments, not just seconds

Keep three independent units: random-access interval, HTTP/cache segment and decoder append fragment. Within one long GOP, emit consecutive complete `moof`/`mdat` pairs on sample boundaries, with correct per-track decode times, sequence numbers and sync flags. Only the actual random-access point is independently seekable. This is standard VOD CMAF, not a return to LL-HLS.

Respect the [Web framer's 32 MiB box limit](../../web/player/src/lib/mediaframe/cmafFramer.ts), internal frame limits and configured cache admission limits separately. Budget bytes and duration, including headers. Do not split a single encoded sample arbitrarily. If it cannot fit, choose another valid route or report an incompatibility. Never retry the identical oversized representation as a transient network error. Enforce byte backpressure during response consumption, not only between requests. Cache only completed, validated segments. Do not concatenate every fragment again solely to cache it when the result exceeds the admission budget.

## 6. Demand-driven delivery and compute

### 6.1 Separate subscriptions from production

A **subscription** identifies an instance, lane, intent revision, required output interval and priority. A **producer** owns a bounded output range, its execution context, subscribers and capacity reservation. The owner is the scheduler, not the first viewer. Multiple segments may share an encoder run; each is published independently. This is node-local coordination, not a cluster-wide lock.

1. Validate the plan and update confirmed demand even on a hot hit. Do not open the origin or build an expensive execution request for a hit. Initialization, HEAD, speculative fetches and reordered chunk requests are not proof of a new seek.
2. On a miss, join a compatible in-flight range or elect one producer. Register demand before exposing the producer. Serialize joining, last-subscriber departure and retirement by task generation. Do not hold a global lock during I/O or callbacks.
3. Deliver complete fragments progressively to interested subscribers. Keep a bounded replay buffer for late joiners. A slow reader must not hold the producer indefinitely; detach it with a recoverable outcome if it falls behind. A late joiner must start from a valid fragment boundary with all prerequisites, not a suffix of an undecodable segment.
4. Cancel or seek detaches only that viewer's obsolete demand. If another viewer still needs the segment, finish it and trim unneeded lookahead. Stop work after the last subscriber leaves unless a separately budgeted prefetch owns it. Retire old work on a cached jump too. Release capacity exactly once, after the executor exits. An obsolete completion cannot publish over a new generation.
5. Before emitting any bytes, a retry may select a compatible replacement worker. After emission, never splice outputs from different encoders into the same response. Abort an incomplete response; recover at a validated boundary without appending duplicate samples. A failed partial output never becomes a cache hit.

The [scheduler](../../internal/core/compute/scheduler.go), [stream state](../../internal/core/compute/stream_state.go), [runner](../../internal/core/compute/stream_runner.go) and [outer delivery path](../../internal/mediaplane/cmaf_delivery.go) must obey the same contract. Test both the direct scheduler API and actual HTTP entry. With a single slot, finishing B's already-started segment may delay A's new seek; acceptance is bounded fair progress, not impossible simultaneous service.

### 6.2 Make storage cost explicit

- **Local observation:** a non-blocking lookup of known ready/resident ranges for scheduling, overlap and wakeup checks. Never call a full remote `Get` or read a spill file merely to ask whether work overlaps.
- **Demand read:** only requests for actual bytes can initiate a remote lookup. Coalesce overlapping same-key requests, limit wait time and outstanding bytes, then backfill L1 on a hit. A canceled waiter cannot cancel another waiter's read. Permit one bounded recheck after a material queue delay if another node is likely to have produced expensive output. Distinguish absence from timeout, storage error and corruption.
- **Speculation:** sequential playback can prefetch; repeated disjoint seeks shrink or suspend lookahead until the landing stabilizes. Cancel unused reads, not shared reads. Reserve queue bytes before copying data. Drop low-value writes before blocking interactive delivery. Use independent budgets for durable CAS, optional S3 segment reuse, source reads, local spill and uploads.

The [tiered store](../../internal/platform/segcache/tiered_store.go) is not a free membership test. A cached jump must notify demand management without forcing a remote probe. Keep one immutable defensive copy shared by waiters and cache unless a producer explicitly relinquishes exclusive ownership. Test sequential producer buffer reuse as well as races. Track all resident and queued bytes together; do not infer actual RSS from a sum of configured cache ceilings.

### 6.3 Schedule by work and capacity

Pass the predicted batch range through [hybrid dispatch](../../internal/core/compute/remote_runner.go) before overlap checks. Record the actual range after executor selection. Respect natural audio schedules and logical tails. Prefer current playback and committed seeks over speculation and background materialization. Retain a global resource ceiling; account for CPU audio, video encoder slots, source I/O and remote availability separately. Test mixed-lane contention before changing slot ratios.

Maintain an active-instance index per user. Admission must not copy all active streams. A strict cross-node cap needs atomic, expiring reservations at admission and idempotent release, not an observation feed or a database read on each seek. If a strict cap cannot be enforced, report unavailable rather than pretending a best-effort counter is authoritative.

Report worker affinity, process reuse and actual decoder/encoder reuse separately. A remote stream or Range input is not a reusable local file. Measure reopen time and affinity wait before extracting reusable codec or font state from input lifetime. Do not expand worker storage access to raise a hit counter.

## 7. Web execution and durable viewing state

### 7.1 One controller, two playback paths

Keep React as a consumer of the [playback controller](../../web/player/src/pages/player/playerStore.ts). The controller owns intent and plan revisions; engine adapters own media resources. A presentation clock converts between source, element and user time. Share UI, accessibility, track memory, subtitle controls and watch reporting across paths.

- **Native file:** prefer a compatible, full-length, fast-start or efficient Range source when the selected tracks, display, restart, seeking and controls are reliable. Do not infer track selectability from container support. Screen size is not a decoder ceiling. A configured quality cap is not the same as an unmeasured network estimate.
- **Enhanced playback:** use [MSE/MMS](../../web/player/src/lib/mediaframe/msePlayer.ts) for independently selected tracks, remux, client audio, windows or adaptive variants. Use receiver-specific MIME checks for the actual output, including `audio/mp4; codecs="fLaC"`; raw FLAC file support is insufficient. Treat MediaCapabilities smoothness and efficiency as hints. Confirm success by actual decoding. Native HLS is a negotiated fallback, not a third independent state machine.
- Preserve the Web WASM audio route and GPU subtitle rendering. The [current WASM conversion](../../web/player/wasm/goby_audio_wasm.c) targets 16-bit PCM before FLAC and may change channel layout. Distinguish source passthrough, client conversion and server conversion. Do not claim original 24-bit or bitstream fidelity. Test per-channel pulses, sample continuity, long seeks and actual Worker binaries, not only mocks.

### 7.2 Request and buffer lifecycle

For each required track, exactly one condition must explain forward progress: active acquisition, sufficient buffer with a registered wakeup, explicit bounded wait/recovery, confirmed end, or visible terminal failure. A buffered target does not establish that a downloader still exists.

- Track a request from [prefetch through response-body consumption](../../web/player/src/lib/mediaframe/segmentPump.ts). Keep cancellation connected after headers. On retirement cancel the reader or its underlying fetch before releasing ownership. Cover init, stream, whole-buffer GBRA, subtitles and previews. Release only this consumer's interest upstream.
- A committed seek invalidates stale callbacks. Rapid scrubs may abort before debounce. If the final target becomes buffered, cancel the obsolete timer and resume each orphaned lane at its next unconsumed boundary. Do not use the end of an unrelated buffer island, re-download the first segment unnecessarily or overwrite a healthy sibling. Test MMS `endstreaming`/`startstreaming`, quota recovery and pending `changeType` operations.
- Keep [SourceBuffer operations](../../web/player/src/lib/mediaframe/sourceBufferQueue.ts) serialized. Bound seconds, pending bytes and operation count; leave room for at least one complete legal fragment. After eviction, resume from a valid dependency point. Reapply window bounds on resets. Align subtitle rendering to presented frame time with a paused-seek fallback.
- Separate bandwidth estimation from starvation prevention. A slow cold encoder is not proof of a slow network, but a depleting buffer still needs action on a stream with no cache hits. Use queue wait, production cadence, transfer time, required-track buffer and dropped frames to select a bounded response. Avoid repeated cold encoder restarts, with cooldown and recovery hysteresis. Validate source-, encoder-, network- and decoder-limited cases separately.

### 7.3 Recovery and end-of-stream

| Observation | Required behavior |
|---|---|
| Temporary disconnect or truncated body | Bounded retry with backoff and cancellation; resume at an independently valid boundary. Count bytes already appended. |
| In-range 404, missing track, or unexplained early EOF | Never infer successful EOS. Revalidate the current plan once when appropriate, recover or stop with the last confirmed position. Do not let the other required track run indefinitely. |
| Deterministic format, parser, WASM or subtitle failure | Exclude that failing combination for this attempt. Re-plan only affected lanes, retain language and position, and obey policy. Do not repeatedly fetch identical bytes. |
| Changed source or plan | Reject obsolete results. Negotiate a compatible revision or explain the change. Renewal is scoped to the expiring grant, not a login-wide once-only retry. |
| Verified last segment and drained required buffers | Treat as stream end, then wait for actual presentation to finish. An `ended` event alone is insufficient evidence of completion. |

### 7.4 Commit viewing state, not transport state

`planned → presenting ↔ paused/seeking/recovering → terminal`. A plan can fail before presentation and expire without a watch. A terminal instance cannot be revived. A new viewing receives a new ID. Track switches and plan changes are not terminal transitions. An admission reservation is not a history entry.

- Web confirms start with a presented frame and advancing playback, or advancing audio for audio-only content. Use presentation evidence from all required lanes; do not monitor real user audio spectra to infer silence. Emby uses available client reports and labels the evidence source. Do not fabricate browser-level telemetry.
- Keep coalesced heartbeats and local read-your-writes. Reject stale revisions, duplicate sequences and post-terminal progress **before** updating active streams or overlays. On stop, cancel queued Web progress timers synchronously. Keep the same operation ID through retries until acknowledged. A browser-only `stopped` flag cannot guarantee server idempotence.
- Persist the terminal receipt and user-state transition atomically in PostgreSQL. The same logical completion increments play count at most once, including on retry to another node. Fence in-flight progress batches against the closed instance in the write transaction. Protect independent favorite and explicit watched/unwatched actions. Do not use maximum position: a deliberate rewind is valid.
- Use confirmed **logical** duration and terminal reason. A truncated browser duration cannot shorten the denominator. Normal stops may apply the configured completion policy; failures, superseded actions and uncertain ends cannot auto-complete or trigger Up Next. Natural completion needs consistent end evidence, with a documented tolerance for padding and frame boundaries. Unknown duration without sufficient evidence preserves resume. Manual watched actions remain explicit.
- For concurrent instances of the same user and item, a later confirmed viewing takes resume ownership; stale background events from a superseded viewing may close its own resources but cannot move the newer resume point. Use a server-assigned ownership version at the transition, not comparisons of unrelated client clocks. Batch invalidation of affected personal shelves after commit. Test non-sticky reads and long-series rollups; recompute each affected container once per batch before considering incremental counters.

## 8. Asset lifecycle and recovery

### 8.1 Curation and scoped reconciliation

Treat path parsing and partial fingerprints as evidence, not authority. Persist manual merge, split, edition matching and field ownership independently of scanner proposals. Keep ordered parts and intentional multi-episode references. A confirmed relocation or track repair updates physical facts without undoing curation; a different work at the same path must not silently inherit history. Route conflicting evidence to Admin for preview, explicit resolution and undo.

The [scanner](../../internal/core/ingest/scanner.go) and [PG repository](../../internal/core/ingest/pg_repo.go) must use the requested scope. Query a prefix or bounded partition, then batch unresolved move candidates across directories. Persist source-specific validators, including ETag strength or object version when available; same size and time are not proof of sameness. Do not use an ETag as a universal content digest. Only mark missing after a complete, successful reconciliation of the authoritative scope. An offline origin, partial listing or canceled walk must not imply mass deletion. Avoid one update per unchanged file simply to reduce heap.

### 8.2 Derived work must survive failure

Record required work in the catalog transaction using a transactional batch enqueue into the existing PG job mechanism. Identify work by asset or item, revision, kind and relevant parameters. Keep priority and retry policy outside content identity. Never commit a change that silently loses required work if [asynchronous enqueue](../../internal/core/ingest/scanner_probe.go) fails. Reconcile missing required artifacts from durable facts after restore or worker loss, even when file attributes are unchanged. Respect permanent errors and explicit origin wake boundaries.

Reuse the first successful foreground index build. Store its immutable result asynchronously within a byte budget and attach it only if the source revision still matches. If deferred persistence fails, preserve the work obligation. Do not lose chapter, subtitle or metadata work by deduplicating only the index. Keep origin access limited to explicit ingest/reprobe and active playback or download misses as defined in the [cold-origin RFC](rfc-cold-origin-decoupling.md).

### 8.3 Search is a projection, not a publication barrier for playback

Retain one application-written transactional outbox and zero triggers. Separate **cache invalidated** from **search visible**. Process idempotent detail, asset and personal-cache invalidations without waiting for [Tantivy commit](../../internal/core/catalog/search_engine.go). Emit search-visible notifications only after that commit succeeds. Track independent progress and retry for each consumer of the same log. A failed search commit must not block later media invalidations. Never prune past a consumer without a defined reset and rebuild path.

Preserve the composite cursor and out-of-order transaction protection. Test an unrelated older transaction holding the visibility boundary while one catalog change commits and no other notification follows. When committed work is known to be unsettled, retry with bounded backoff rather than waiting solely for the safety poll. Do not replace the fence with a maximum sequence number. Report invalidation age, search visibility lag and rebuild state separately from liveness. Search can report unavailable; browsing cached details and playing permitted known assets must remain independent.

### 8.4 Backup is a recovery contract

A recoverable set contains the database snapshot, non-reproducible referenced objects, manual curation and restore metadata. Original media remain read-only and external. Classify objects by provenance, not extension: a custom poster may be irreplaceable while a generated thumbnail is not.

- Pin referenced objects against GC across snapshot release and export, with crash-safe cleanup. [Backup](../../internal/platform/backup/backup.go) must fail a full export missing required data. List missing rebuildable objects explicitly as degraded and record the rebuild obligation. A metadata-only export must identify itself. Verify reference closure as well as archive integrity.
- Restore offline into an isolated target, preflight before switching, keep the previous target available for rollback. Assign a fresh dataset generation transactionally, invalidate old delivery namespaces and require every replica to open a clean, matching search generation. Removing [one local cursor](../../internal/platform/backup/restore.go) is not a cluster reset. Do not serve obsolete search results while rebuilding.
- Rehearse snapshot A → add B, change artwork and progress → restore A with old index volumes and shared cache retained. Verify absence of B, exact required artwork, permissions, collections, progress and offline browse. Missing custom artwork must fail; a missing rebuildable artifact must have a named remediation. Admin should offer preflight and rehearsal before activation, not a one-click wrapper around forced overwrite.

## 9. Hardware and deployment decisions

Qualify an entire path, not a device name. Distinguish discovery, context creation, frame import/render, encode, and verified decoded output. The [encoder](../../cmd/goby-gpu-helper/crates/goby-video/src/video/encoder.rs) can allocate a CUDA pool yet select a VA-API encoder pixel format via a hardware boolean. Derive the format from a typed output pool; verify frames, device and encoder agree before admitting the route. This is a review finding, not evidence that every NVIDIA system fails.

Extend the [GPU matrix](../../cmd/goby-worker/gpu_matrix_e2e_test.go) and [quality gate](../../cmd/goby/media_quality_gate_test.go) on appropriate dedicated hardware. Include HDR10 with PGS, authentic Dolby Vision P5 with dynamic metadata, consecutive interlaced seeks, and HDR preservation with text and bitmap overlays. Check actual decode/filter/encode backends, fallback and copies, nonblank pixels, color signaling, subtitle brightness, closed GOPs and A/V drift below one frame where the existing gate applies. A synthetic flag on HDR10 is not P5 evidence. Profile per-frame synchronization, surface import and shader-cache writes before changing synchronization or resource lifetime.

Keep homogeneous nodes as the baseline. Independent enablement of search, background work and delivery is an **experiment**, not a new distributed topology. Split roles only if measurements show that replicating search or jobs materially limits delivery. Test a single hot title and a uniform catalog before changing asset affinity. Scale compute, network egress and search against their own limits. Application replicas alone do not make PostgreSQL or object storage highly available.

## 10. Acceptance and observability

### 10.1 Required regression matrix

Each row describes a **new acceptance condition**. Linked suites are starting points, not claims that these tests already exist. Record failing behavior on the baseline and retain positive controls. A mock can prove an ordering invariant but cannot certify a decoder, device or production deployment.

| Gate | Scenario and pass condition | Extend |
|---|---|---|
| G1 Selection | E1–E3 in both orders, pinned vs Auto, direct flags, empty encoder intersection, alternate language, required subtitles, incompatible edition. No unauthorized conversion or accidental edition swap; compatible sources survive. | [Planner](../../internal/core/playback/planner_test.go), [Web API](../../internal/api/v1/apiv1_test.go), [Emby](../../internal/compat/emby/emby_test.go) |
| G2 Time | E4–E5, both grid orders, 8,000/8,100/8,249/8,250 ms, index unavailable then restored, ordered parts, start/reseek/track switch. Zero mismatched keys; verify actual frames, audio and cues against logical bounds, not only headers. | [Window tests](../../internal/mediaplane/wave2_m2_test.go), [seek E2E](../../cmd/goby/step4_vod_seek_e2e_test.go), [Web tests](../../web/player/e2e) |
| G3 Packaging | E6, 32 MiB boundary, oversized single sample, split network reads, truncated retry. One request for the valid multi-fragment control, no identical retries on deterministic oversize, correct final frame and bounded queues. | [CMAF](../../internal/kernel/cmaf/cmaf_test.go), [framer](../../web/player/src/lib/mediaframe/cmafFramer.ts), [pump](../../web/player/src/lib/mediaframe/segmentPump.test.ts) |
| G4 Demand | E7 via progressive HTTP and whole-segment reads. Either viewer exits/seeks before and after first write; cached jump; slow reader; last departure; stale peer command; worker crash. Remaining consumers receive complete compatible output, no partial cache entry, leaked slot or obsolete callback. | [Scheduler](../../internal/core/compute/compute_test.go), [simulation](../../internal/core/compute/scheduler_dst_test.go), [two-node chaos](../../cmd/goby/chaos_dst_test.go) |
| G5 Cost | E8 and E13. One overlapping remote miss per output in the controlled cold case, zero speculative GETs blocking first write. Also test remote hit, peer fill during queueing, slow L2 and evictions. No producer mutation visible to readers; measure duplicate encoding and total bytes. | [Tiered storage](../../internal/platform/segcache/tiered_store_test.go), [media plane](../../internal/mediaplane/mediaplane_test.go) |
| G6 Web | E9 plus repeated buffered/unbuffered seeks, pause, quota exhaustion, missing Worker, network handoff and cold-only low buffer. Observe playback crossing the old buffer edge, body cancellation, actual selected audio, subtitle timing and recovery. | [Seek tests](../../web/player/src/lib/mediaframe/seekCoordinator.test.ts), [player engine](../../web/player/src/lib/mediaframe/msePlayer.test.ts), [Playwright](../../web/player/playwright.config.ts) |
| G7 State | E10–E11, dual tabs, stop before seek timer, duplicate stop across nodes, old progress after commit, intentional rewind/replay and manual unwatch. No false completion, double count, resurrected stream or unrelated cancellation. | [Controller](../../web/player/src/pages/player/playerStore.test.ts), [playstate](../../internal/core/playstate/playstate_test.go), [PG rollups](../../cmd/goby/pg17_nextup_rollup_test.go) |
| G8 Library | E12, change only remote version evidence, prefix rename, split/merge then replace and rescan twice, queue failure, worker loss and concurrent foreground build. Scope-bounded work, durable curation, no orphaned obligations, no stale revision publication. | [Scanner](../../internal/core/ingest/ingest_test.go), [PG ingest](../../internal/core/ingest/pg_repo_pg17_test.go), [probe](../../cmd/goby/rust_probe_test.go) |
| G9 Recovery | Block search commit while replacing an asset, hold an older transaction, restart past log retention, then rehearse restore with old volumes. Cache invalidation proceeds independently, search converges, required objects resolve, zero unintended cold-origin accesses. | [Projection](../../cmd/goby/pg17_phase_a_test.go), [Tantivy](../../cmd/goby/pg17_tantivy_test.go), [backup](../../internal/platform/backup/backup_test.go), [cold origin](../../cmd/goby/cold_origin_test.go) |
| G10 Execution | Section 9 matrix, software reference and local/remote parity. Verify actual backends, not just output existence. Test seek reuse and failure before/after first output. | [Worker matrix](../../cmd/goby-worker/gpu_matrix_e2e_test.go), [media quality](../../cmd/goby/media_quality_gate_test.go) |

### 10.2 Measure useful work

Use local synthetic fixtures only, including delayed object-store and disconnected-origin simulations. Never use NAS mounts for verification without explicit prior approval. No GPU stress testing on the PVE host. Use `test-env` for Linux work with shared Go caches; isolate and remove temporary instances, data, caches, images and rules after each run. Use dedicated approved hardware for hardware claims.

Run fixed offered load for unit cost, then increase load to find capacity at the **same** quality, tail latency, failure and stall limits. Pin inputs, workload seed, host limits, client build, actual executor and cache state. Record the baseline commit and candidate. Warm up separately; report repetitions and variance. Include timeouts and failed sessions in counts, not just successful percentiles. Compare cold/warm, local/delayed origin, foreground alone/with background work and one/multiple nodes.

| Workload | Change independently | Primary measurements |
|---|---|---|
| Large files and libraries | File size, GOP, number of items, prefix vs full scan, sidecars and changed fraction | CPU to catalog-visible, playable and fully materialized; origin opens/bytes; repeated probes; warm unchanged cost |
| Large user base | Registered users and history size, holding active users and media constant | CPU per successful start, resume and confirmed stop; SQL calls and rows; long-series rollup cost |
| Concurrent viewing | Active viewers, same vs different titles, rate, audio mix and cache locality | Total CPU seconds per successful viewing hour, sustainable streams, first presented frame p95/p99, stalls and failures |
| Continuous concurrent seek | Scrub frequency, distance, overlap and unaffected sequential viewers | Last committed seek to correct presented frame followed by continued playback, p95/p99; wasted CPU/bytes, cancellation lag and bystander stalls |

Account for Go, PostgreSQL, Tantivy, helpers and remote workers together. Track stable/peak memory, queue bytes, GPU utilization, egress and browser effort separately. Match completion durability and rendered output before comparing throughput. A performance change requires reproducible improvement in its target workload beyond run variance without a material regression in the others. Set numerical budgets from measured Linux baselines before rollout; do not promote exploratory timings to SLOs.

Sample attempts across planning, candidate exclusion, queueing, source read, first complete fragment, browser presentation, stalls and terminal outcome. Use local monotonic intervals, not subtraction of clock readings across machines. Distinguish cache tier, actual track action, requested vs executed backend, discarded work and reason. Extend [Admin playback diagnostics](../../web/admin/src/pages/PlaybackPage.tsx) so an operator can explain a slow or failed viewing. Keep IDs in short-lived restricted traces, not aggregate labels. Third-party transport measurements are not presented-frame measurements.

### 10.3 Release evidence

Run `./scripts/verify-arch.sh`, `go test -race ./...`, Rust workspace tests, both Web unit/build suites and affected integration suites on the supported environments. Extend [CI](../../.github/workflows/ci.yml) to use the same helper build dependencies as the [server image](../../deploy/oci/Dockerfile), including libplacebo development headers, and make the built helpers available to integration jobs. Record executed, skipped, failed and unsupported paths separately. A required path that skipped does not pass.

Test the shipped Player and Admin against a live backend. Use Chromium, Firefox and WebKit for coverage, plus real Safari/iOS MMS for lifecycle and quota claims. Exercise actual GBRA/WASM decoding, non-buffered seek, MSE + GPU subtitles, hot track changes and disabled conversion. Verify representative third-party Emby clients using their actual profiles and observed playback, not only simulated HTTP shape. Require the appropriate evidence before advertising a route.

## 11. Delivery, rollback and decision log

P0 means incorrect content or state, lost work or broken playback. P1 means measured efficiency or operational improvement after correctness. Waves are dependency boundaries, not a requirement to serialize unrelated work.

| Wave | Deliverable | Dependencies and exit |
|---|---|---|
| 0 — Witnesses and containment | Capture E1–E13 as focused failures; prevent in-range 404 completion, post-stop timers, incompatible grid reuse and mismatched hardware frame formats. | Start immediately. Keep a passing control for every failing case. No broad rewrite. |
| 1A — Asset truth | Scoped reconciliation, manual ownership, revision-fenced materialization, transactional jobs, recovery generations and independent invalidation. | Parallel with 1B/1C. G8–G9, including old-volume restore and GC overlap. |
| 1B — Playback truth | Playback IDs, event ordering, terminal receipts, demand subscriptions and cached-jump notification. | Parallel with 1A/1C. G4 and G7 at the HTTP boundary. |
| 1C — Media truth | Timeline and output descriptor, logical windows, short tails and bounded fragments. | Parallel with 1A/1B. G2–G3. Preserve valid cross-language sharing. |
| 2 — Planner and Web cutover | Use 1A equivalence, 1B lifecycle and 1C outputs. Ship candidate selection, per-track actions, dual Web paths, deterministic recovery and Emby translation. | Shadow-plan from hot metadata only; G1–G7 before changing defaults. Roll out each route independently. |
| 3 — Cost and execution | Coalesced remote reads, bounded ownership, adaptive lookahead, batch and capacity alignment, ABR and validated hardware routes. | Prototype alongside earlier waves; enable after G4–G6, G10 and matched-load comparisons. |
| 4 — Release | Verify deployment, recovery, clients and four workloads on the same candidate. Remove evaluation-only paths. | Publish gate results, remaining exclusions and reproducible baselines. Do not call v6 implemented until gates pass. |

- **Schema and rollout:** update the pre-GA [schema baseline](../../internal/platform/pg/migrations/0001_baseline.sql), write-boundary guards, recovery manifest and table coverage together. Document the required offline data transition and rehearse it on an isolated copy before replacing a populated database. Never infer that editing a baseline upgrades an existing installation. Do not add legacy compatibility layers by default.
- **Shadow planning:** compare proposed and actual decisions without extra origin reads, tickets, reservations, worker calls or playback state. Enable equivalent-source selection, simple direct play and track reuse separately. Remove temporary dual planning after evaluation.
- **Rollback:** drain incompatible tasks and stop issuing affected plans. Revert the affected route to a known correct implementation or mark it unavailable; never re-enable false completion or unsafe reuse. Coordinate server and first-party Web releases. Rotate incompatible output namespaces and renegotiate. For incompatible persistent changes restore the rehearsed pre-cutover snapshot and matching binaries; do not attach old binaries to a new schema. Account for writes since the snapshot before any rollback.
- **Deferred pending evidence:** role-specific replicas, distributed producer ownership, persistent hot renditions, broader surface reuse, higher-precision WASM output and Vulkan Video. Revisit only for a demonstrated workload or fidelity gap. No mandatory full-library preprocessing, database replacement, all-Rust rewrite, general WebCodecs playback rewrite, native client or reintroduced peer mesh.

The first implementation milestone is a reproducible failing case and a working control for each P0 path. A new architecture diagram, a passing mock or a higher request rate cannot substitute for correct content and durable viewing state.
