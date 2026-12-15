# Playback, delivery and compute

[Architecture](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Library and storage](library-and-storage.md)

A play has three lifetimes. The **viewing instance** represents the viewer's intent and durable progress. A **request** obtains bytes under a scoped grant. A **producer** performs work that may serve several requests and outlive the first subscriber. A request ending does not stop the play. A viewer leaving does not necessarily stop the producer. A producer finishing does not mark the work watched.

## From a selection to an executable plan

The browser negotiates through `POST /api/v1/playback/sessions`. The [native handler](../../internal/api/v1/playback.go) obtains the principal, validates the selection and cooperates with the [session facade](../../internal/core/playback/facade.go) and playstate service. The [Emby adapter](../../internal/compat/emby) translates a device profile and protocol-specific requests into the same domain operations.

1. **Resolve identity and scope.** Use the requested item, version or physical asset, the caller's grants and restrictions, and the intended start position. An asset pin is binding. An ordered version uses the selected part of its logical timeline. Pending technical evidence triggers an on-demand probe; missing facts are never treated as compatibility.
2. **Determine eligible alternatives.** An automatic choice can consider equivalent presentations by checking edition, duration, window and requested track meaning. Stream index 2 on another file need not be the same language, commentary or subtitle role. A feasible explicit pin does not enter a cost competition.
3. **Plan each candidate.** The [planner](../../internal/core/playback/planner.go) tests container and codec combinations, level and pixel constraints, bit depth, HDR and Dolby Vision evidence, dimensions, bitrate, audio channel support, subtitles, client delivery modes and available hardware/software encoders.
4. **Choose permitted work.** Prefer a feasible source according to policy. When server conversion is forbidden, try legal direct, copy or client-side actions; never silently encode or burn subtitles. An impossible intersection fails at planning time rather than re-planning during delivery.
5. **Admit and return one presentation.** Enforce the active-session policy and return the current identifiers, logical duration and position, asset revision, selected tracks, plan tier, signed grant, URLs, video download limit and any native stream manifest.

### Track actions and delivery tiers

Tier describes the resulting plan, not a fallback ladder climbed during delivery. Audio, picture, subtitles and transport are chosen independently.

| Tier | Picture | Audio and subtitles | Data path |
| --- | --- | --- | --- |
| 0 `direct_play` | Original file | Browser/device handles compatible embedded streams; eligible external captions remain separate | Original file, HTTP byte ranges, no server media conversion |
| 1 `cmaf_remux` | Copy indexed samples | Copy compatible audio or use negotiated client-side WASM audio; external subtitles | Unified pure-Go container indexer & fMP4 packager ([internal/kernel/cmaf](../../internal/kernel/cmaf)) without video encoding |
| 2 `demuxed_hybrid` | Copy compatible video | Server converts audio separately via `goby-media-worker`; external subtitles | Preserve the video path and compute only the audio output |
| 3 `window_transcode` | Encode a bounded presentation window | Plan compatible audio independently; burn-in is a picture transformation | Local `goby-media-worker` (`--profile gpu` / `--profile cpu`), progressive `mediaframe.v1` output |

External subtitle rendering is preferred when feasible. A subwindow cannot be implemented by handing out unrestricted direct-file bytes and trusting the player to stop.

## Time coordinates

Domain positions use milliseconds; convert at protocol boundaries. Let `[s,e)` be the visible interval in a physical source, `a` the decode anchor at or before `s`, `S` an absolute source timestamp, and `p` the accumulated duration of earlier parts. For an anchored fragment stream:

| Coordinate | Value | Used by |
| --- | --- | --- |
| Source | `S` | Sample lookup, keyframes and physical track timing |
| Element | `M = S - a` | Media element and fragment decode timeline |
| Visible part | `U = M - (s - a)` | Part-relative progress, clipped to the visible interval |
| Logical work | `P = p + U` | Resume, completion, navigation and whole-version progress |

The [part resolver](../../internal/core/playback/parts.go) checks ordering, asset membership, duration and bounds. The presentation's server-confirmed duration governs completion. The default transcode grid is 4,000 ms (configurable from 1,000 to 10,000 ms) and is bound into both the plan and segment cache key.

## The byte path

The media plane checks the requested route, signed grant, current account state and `media_revision` before serving data. A cached immutable object is never an authorization decision. If a remux route encounters an unsupported container (`cmaf.ErrUnsupported`), it returns HTTP 422 explicitly rather than secretly re-planning inside delivery.

### Original files

[Original delivery](../../internal/mediaplane/direct_delivery.go) preserves HTTP range and conditional semantics via `ServeContent`. Both Native (`/api/v1/playback/sessions`, `/api/v1/items/{id}/download`) and Emby (`PlaybackInfo`) embed immutable route facts (`LibraryID`, `RelPath`, `FileSize`, `ETag`, `Container`, `MediaRevision`) inside signed [capability tickets](../../internal/kernel/ticket/ticket.go). On steady-state Range and download requests, `mediaplane` confines `RelPath`, resolves the storage backend via `PGAssetResolver`'s epoch-fenced `BackendForLibrary` cache (without exposing `storage_uri` in URLs), and serves bytes with **zero database or asset-resolver lookups**. POSIX sources use independently positioned handles to keep kernel `sendfile(2)` safe under concurrent seeks.

The [block cache](../../internal/mediaplane/block_cache.go) (`BlockReadAheadCache`) is bypassed for local POSIX origins—which read directly through the OS page cache and `sendfile(2)` without double-buffering—and accelerates remote backends (S3, WebDAV) across **64 independent SLRU page shards** mapping `(asset, media_revision, path, page_index)` to immutable 64 KiB pages (default 128 MiB retained, up to 2 MiB adaptive read-ahead). Cold pages register before origin I/O so overlapping readers coalesce onto in-flight loads, each waiter cancels independently, and one-pass downloads do not pollute the hot protected set.

### Packaged media

The [CMAF kernel](../../internal/kernel/cmaf) and [delivery handlers](../../internal/mediaplane/cmaf_delivery.go) produce initialization and media fragments. On an in-memory container index cache miss, `MediaIndexBuilder` ([internal/kernel/cmaf](../../internal/kernel/cmaf)) parses MP4 (`moov`) or MKV (`Cues`/`Cluster`) directly into an in-memory `(*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits)` with zero binary index serialization or disk blob persistence; local POSIX remux reads bypass `BlockReadAheadCache` via confined OS file handles while remote origins share the 64-sharded `BlockReadAheadCache`. For local POSIX sources, Tier 2 and Tier 3 transcode jobs bypass `DemuxWindowReader` (and Tier 3 skips Go container indexing altogether), passing a confined read-only `*os.File` FD directly to `goby-media-worker` via `SCM_RIGHTS`. Inside `goby-media-worker`, the pure-Rust zero-copy CMAF writer (`goby-mediaframe`, replacing `libavformat` output muxing) emits `init` and `moof+mdat` fragments directly into the shared Arena FD.

[Segment identity](../../internal/platform/segcache/segcache.go) keys on `(asset, media_revision, timeline, profile, track, segment_index)`. The server keeps a bounded local segment ring supporting zero-copy shared Arena file descriptors (`PutArenaSegment`) and optional NVMe disk spill. Warm hits serve via `OpenSegment` -> `SegmentHandle.WriteTo` (using independent `/proc/self/fd` descriptors on Linux to invoke kernel `sendfile(2)` without copying segment bytes into Go heap), while still updating local session intent so superseded producers can yield promptly.

| Resource | Default or rule | When constrained |
| --- | --- | --- |
| In-flight origin bytes | `GOBY_ORIGIN_INFLIGHT_MB`, 32 MiB | Bound read-ahead extent, wait cancellably and recheck shared work |
| Foreground origin calls | `GOBY_ORIGIN_REQUESTS`, 16 | Speculative reads yield to foreground demand |
| Remux assembly and cache fills | `GOBY_REMUX_INFLIGHT_MB`, 64 MiB | Abandon optional cache fill and continue streaming |
| Viewer video downloads | Server-side Go middleware (`GOBY_MAX_DOWNLOADS_PER_USER`, optional bandwidth token bucket) | Enforce concurrent download and bitrate caps across both `/media/v1/*` and Emby routes |
| Compute slots | Configured `goby-media-worker` pool capacity | Queue by 2-tier EDF deadline and return overload when exhausted |

## Producer and local worker lifecycle

The [scheduler](../../internal/core/compute/scheduler.go) owns active transcode streams and subscriptions. On demand, it checks cached output, a covering running stream, and a compatible pending start before taking a slot. Session intent revision (`IntentRevision`) immediately detaches stale streams on seek—with **zero blind server-side `SeekDebounce` sleep**—without cancelling a producer still serving another viewer.

The [slot pool](../../internal/core/compute/slot_pool.go) implements strict 2-tier earliest-deadline-first (EDF) scheduling:

1. **Tier 1 (Immediate playhead demand):** Scheduled strictly ahead of background prefetch, ordered by request deadline (FIFO tie-break). Under contention or rapid back-to-back seeks within `SeekBurstWindow` (default 300 ms), batch size clamps to a single segment so fast seeks return first-frame immediately without wasting encoder time on discarded lookahead.
2. **Tier 2 (Prefetch):** Runs only when no immediate demand is waiting.

### Execution and IPC

| Boundary | Input and control | Output |
| --- | --- | --- |
| Server to `goby-media-worker` | Single-slot [gpupool](../../internal/kernel/gpupool) (`--profile gpu\|cpu`; `subset_font` executes on `--profile cpu`), [helperwire](../../internal/kernel/helperwire) Unix socket, passed `in` / `out` / optional shared `arena` FD (`memfd_create` on Linux, unlinked temp file fallback) via `SCM_RIGHTS` | Structured JSON/binary results or `mediaframe.v1` stream emitted by the pure-Rust zero-copy CMAF writer (`goby-mediaframe`) as 40-byte `FlagArenaOffset` descriptors on `out` pipe with contiguous payloads written directly to `arena` FD |
| Server to browser | Native plan, stateless signed direct URL, HLS manifest or independent CMAF segment URLs | Ordinary file bytes, HLS or standard fMP4 init/media fragments via `sendfile(2)` |

When a stream is cancelled or preempted, single-slot `gpupool` signals cancellation and enforces a 250 ms `SIGKILL` deadline so a stale encode frees GPU/CPU capacity immediately while in-flight Arena FD readers finish safely via ref-counting.

The [frame definition](../../internal/kernel/mediaframe/mediaframe.go) uses a fixed 32-byte big-endian header (`INIT`, `PART`, `SEG_DONE`, `EOS`, `ERROR`, `HEARTBEAT`, payload cap 32 MiB). When `FlagArenaOffset` (`0x40`) is set, the pure-Rust [goby-mediaframe](../../cmd/goby-media-worker/crates/goby-mediaframe) CMAF writer (replacing `libavformat` output muxing, `#![forbid(unsafe_code)]`) writes `init`/`moof+mdat` bytes directly to the shared `arena` FD and sends only the 32-byte header plus an 8-byte offset on the control output pipe, preserving sub-100 ms progressive TTFS while allowing Go to fan out via `sendfile(2)` and commit contiguous completed segments to `segcache` with zero heap copying. Once a downstream HTTP response has written bytes, a failed producer is terminated cleanly rather than splicing an alternate encoder mid-stream.

## Browser ownership

The [player](../../web/player/src/pages/player) negotiates capabilities and renders the chosen plan.

**Adapter lifecycle.** [PlayerController](../../web/player/src/pages/player/playerStore.ts) owns `<video>` mounting (`mountVideo`) and drives a unified [PlaybackAdapter](../../web/player/src/pages/player/playbackAdapter.ts) (`DirectPlaybackAdapter`, `MsePlaybackAdapter`, `SafariHlsPlaybackAdapter`) directly without a React `useEffect` render round-trip. [SessionNegotiator](../../web/player/src/pages/player/sessionNegotiator.ts) tracks fallback eligibility in an explicit `RecoveryBudget`.

**Direct playback.** Native `<video>` fetches direct byte ranges straight from the authorized media URL without any Service Worker interception.

**MSE, MMS, explicit FSM and single-point seek coalescing.** [msePlayer.ts](../../web/player/src/lib/mediaframe/msePlayer.ts) runs as an effect interpreter driven by the pure, DOM-free finite state machine in [mseFsm.ts](../../web/player/src/lib/mediaframe/mseFsm.ts) (verified by deterministic simulation tests in [mseFsm.dst.test.ts](../../web/player/src/lib/mediaframe/mseFsm.dst.test.ts)), guarding all asynchronous callbacks with monotonic per-track and global epochs. The [segment pump](../../web/player/src/lib/mediaframe/segmentPump.ts) manages prefetches and caller pulls in a single ref-counted `inflight` table (`SegmentFetchStore`), fetching independent remux segments ahead while keeping live video transcode appends sequential. Pointer drags preview locally via `ScrubCommitTracker` and commit once on release; the [seek coordinator](../../web/player/src/lib/mediaframe/seekCoordinator.ts) commits isolated and buffered seeks immediately (0 ms) and coalesces rapid unbuffered discrete seek bursts in a single 60 ms client window while immediately aborting obsolete pulls.

**Audio and subtitles.** Compatible audio is copied; negotiated raw audio is decoded in a [WASM worker](../../web/player/src/lib/mediaframe/wasmAudioWorker.ts) backed by content-hashed WASM assets served with gzip and immutable caching via [internal/webui](../../internal/webui). [Subtitle adapters](../../web/player/src/lib/subtitles) render text, ASS, PGS and VobSub tracks with frame-accurate GPU compositing on the client (including off-thread bitmap Worker decoding with lazy on-demand VobSub `ImageBitmap` decoding and bounded LRU eviction).

## What gets persisted

| Identifier or counter | Scope | Why it is distinct |
| --- | --- | --- |
| Auth session ID | Login and device | One login can start multiple independent plays |
| Playback ID | One viewing instance (string) | Admission, progress and stop identity |
| Intent revision | Ordered playback decisions | Rejects superseded transcode requests on seek |
| Plan revision | Server-selected presentation | Rejects observations for a replaced plan |
| Media revision | Physical asset | A changed file invalidates previously derived indexes and segments |

The [state service](../../internal/core/playstate/playstate.go) tracks active sessions across 64×64 sharded in-memory tables, updates the 64-shard `playstateoverlay`, coalesces progress updates in memory, and flushes durably to `user_item_state` / `user_container_state`. Normal stop auto-completes at 90% of server-confirmed duration (or ≥80% and within 2 seconds of the end on explicit completion). Manual watched state is an independent user action.
