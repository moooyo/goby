# Playback, delivery and compute

[Architecture](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Library and storage](library-and-storage.md)

A play has three lifetimes. The **viewing instance** represents the viewer's intent and durable progress. A **request** obtains bytes under a scoped grant. A **producer** performs work that may serve several requests and outlive the first subscriber. A request ending does not stop the play. A viewer leaving does not necessarily stop the producer. A producer finishing does not mark the work watched.

## From a selection to an executable plan

The browser negotiates through `POST /api/v1/playback/sessions`. Both the [native handler](../../internal/api/v1/playback.go) and the [Emby adapter](../../internal/compat/emby) translate caller requests into the single shared [playback.SessionFacade](../../internal/core/playback/facade.go) and playstate service.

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
| 1 `cmaf_remux` | Copy indexed samples | Copy compatible audio or use negotiated client-side direct-PCM `AudioWorklet` WASM audio (`GBRA`, with FLAC-in-MSE fallback); external subtitles | Pure-Rust `#![forbid(unsafe_code)]` `pread` MKV/MP4 indexer & fMP4/GBRA remuxer with in-worker LRU index cache (`goby-cpu-worker` + `goby-mediaframe`, FFmpeg fallback for exotic/fragmented containers) writing directly to `segcache` `memfd` Arena without video encoding |
| 2 `demuxed_hybrid` | Copy compatible video | Server converts audio concurrently via 16-slot `AudioSessionPool` inside `goby-cpu-worker` (reusing `SwrCtx`/`AvAudioFifo`/scratch buffers); external subtitles | Preserve the video path and compute only the audio output |
| 3 `window_transcode` | Encode a bounded presentation window (or continuous in-place `OpSeek` stream) | Plan compatible audio independently; burn-in is a picture transformation | Local `goby-video-worker` (isolated GPU fault domain, unified 3-stage async pipeline with recycled `AvFrame` rings, in-place `OpSeek` keeping `enc_ctx` live, safe Rust `libplacebo` atlas/VA-API/QSV/CUDA/DoVi texture pools, and warm non-embedded-font `ASS_Library` pooling), progressive `mediaframe.v1` output |

External subtitle rendering is preferred when feasible. A subwindow cannot be implemented by handing out unrestricted direct-file bytes and trusting the player to stop.

## Time coordinates

Domain positions use milliseconds; convert at protocol boundaries. Let `[s,e)` be the visible interval in a physical source, `a` the decode anchor at or before `s`, `S` an absolute source timestamp, and `p` the accumulated duration of earlier parts. For an anchored fragment stream:

| Coordinate | Value | Used by |
| --- | --- | --- |
| Source | `S` | Sample lookup, keyframes and physical track timing |
| Element | `M = S - a` | Media element and fragment decode timeline |
| Visible part | `U = M - (s - a)` | Part-relative progress, clipped to the visible interval |
| Logical work | `P = p + U` | Resume, completion, navigation and whole-version progress |

The [part resolver](../../internal/core/playback/parts.go) checks ordering, asset membership, duration and bounds. The presentation's server-confirmed duration governs completion. The default transcode grid is 4,000 ms (configurable from 1,000 to 10,000 ms) and is bound into both the plan and segment cache key. Tier 3 video and companion audio use the same [fixed-grid schedule](../../internal/kernel/cmaf/fixed_grid.go) for HLS durations, numbered requests, and time-based seeks. The schedule folds a trailing interval shorter than 250 ms into the preceding segment rather than advertising another segment. In a subwindow, segment IDs are relative to the window and fragment timestamps stay on the source timeline. Tier 1/2 retain the source GOP schedule.

A finite video batch or in-place seek stops at the actual end of its final scheduled slot, not the next nominal grid tick, and cannot emit another segment ID. Standalone audio uses explicit source-time windows for batches that include a folded tail. AAC retains encoder priming: at 48 kHz, the FFmpeg AAC encoder can extend the packaged timeline by 1,024 samples (about 21.3 ms). Do not cut the last encoded packet to remove a delay introduced at the beginning of encoding; it can contain valid source samples.

A track edit list (`edts/elst`) can skip initial priming in a continuous AAC track, but a shared init segment cannot describe a new encoder delay at each independently encoded batch. A roll sample group (`sgpd/sbgp`) describes the earlier access units needed for decoding, not the PCM samples to discard. Do not change packaging on the strength of a duration discrepancy alone. Validate pulse-to-frame alignment at the start, end, and batch seams, including a cold seek and a cached replay, in both MSE and native HLS before changing the init or fragment timing.

Native MediaFrame and HLS share the rendition ladder, codec declarations for encoded video, and canonical per-track audio transcode profiles. HLS reconstructs the negotiated primary audio policy from the signed grant without keeping a session registry. It emits CMAF audio renditions but not Native's client-decoded GBRA audio. Native additionally applies the receiver's track capabilities; HLS uses indexed muxability to verify source-audio copy routes.

## The byte path

The media plane checks the requested route, signed grant, current account state and `media_revision` before serving data. A cached immutable object is never an authorization decision. If a remux route encounters an unsupported container (`cmaf.ErrUnsupported`), it returns HTTP 422 explicitly rather than secretly re-planning inside delivery.

### Original files

[Original delivery](../../internal/mediaplane/direct_delivery.go) preserves HTTP range and conditional semantics via `ServeContent`. Both Native (`/api/v1/playback/sessions`, `/api/v1/items/{id}/download`) and Emby (`PlaybackInfo`) embed immutable route facts (`LibraryID`, `RelPath`, `FileSize`, `ETag`, `Container`, `MediaRevision`) inside signed [capability tickets](../../internal/kernel/ticket/ticket.go). On steady-state Range and download requests, `mediaplane` confines `RelPath`, resolves the storage backend via `PGAssetResolver`'s epoch-fenced `BackendForLibrary` cache (without exposing `storage_uri` in URLs), and serves bytes with **zero database or asset-resolver lookups**. POSIX sources use independently positioned handles to keep kernel `sendfile(2)` safe under concurrent seeks.

The [block cache](../../internal/mediaplane/block_cache.go) (`BlockReadAheadCache`) is bypassed for local POSIX origins—which read directly through the OS page cache and `sendfile(2)` without double-buffering—and is lazily initialized only when remote backends (S3, WebDAV) are mounted, sharing weighted `ShardedSIEVE` 64 KiB immutable pages (default 128 MiB retained, up to 2 MiB adaptive read-ahead). Cold pages register before origin I/O so overlapping readers coalesce onto in-flight loads, each waiter cancels independently, and one-pass downloads do not pollute the hot set.

### Packaged media

The [delivery handlers](../../internal/mediaplane/cmaf_delivery.go) and [remux stream layer](../../internal/mediaplane/remux_stream.go) delegate Tier-1 indexing, `init.mp4` generation, fMP4 segment remuxing, `GBRA` raw-audio packing, and embedded MKV subtitle/PGS extraction through `mediaplane.RemuxEngine` to [RustRemuxEngine](../../internal/core/media/rust_remux.go) (`goby-cpu-worker` + `goby-mediaframe`). [internal/kernel/cmaf](../../internal/kernel/cmaf) retains only lean Go types, binary index serialization, the `GBRA` header verifier, and HLS `.m3u8` formatting; likewise, [internal/kernel/subtitle](../../internal/kernel/subtitle) relies on `goby-cpu-worker`'s authoritative `.ass-fonts.json` / `.pgs-manifest.json` sidecars and HarfBuzz `scan_font_names` (retiring duplicate Go ASS/SFNT/PGS runtime fallback parsers). On an in-memory `ShardedSIEVE` index cache miss, `goby-cpu-worker` parses MP4 (`moov`) or MKV (`Cues`/`Cluster`) directly over either a confined read-only `*os.File` FD (`SCM_RIGHTS`) for local POSIX origins or the node's single nonce-protected loopback [Range proxy](../../internal/core/media/remote_range_bridge.go) for remote S3/WebDAV origins. Playback leases use `BlockReadAheadCache`; probe and maintenance leases use the same listener with bounded origin reads. Tier-1 remux segments and `GBRA` audio fragments stream directly into `segcache` `memfd` `ArenaFile`s (`FALLOC_FL_PUNCH_HOLE`), while Tier-2/Tier-3 transcode jobs run in `goby-cpu-worker` / `goby-video-worker` emitting `goby-mediaframe` `init` and `moof+mdat` fragments straight into shared Arena FDs.

[Segment identity](../../internal/platform/segcache/segcache.go) keys on `(asset, media_revision, timeline, profile, track, segment_index)`. The server keeps a bounded local segment ring supporting zero-copy shared Arena file descriptors (`PutArenaSegment`) and optional NVMe disk spill. Warm hits serve via `OpenSegment` -> `SegmentHandle.WriteTo` (using independent `/proc/self/fd` descriptors on Linux to invoke kernel `sendfile(2)` without copying segment bytes into Go heap), while still updating local session intent so superseded producers can yield promptly.

| Resource | Default or rule | When constrained |
| --- | --- | --- |
| In-flight origin bytes | `GOBY_ORIGIN_INFLIGHT_MB`, 32 MiB | Bound read-ahead extent, wait cancellably and recheck shared work |
| Foreground origin calls | `GOBY_ORIGIN_REQUESTS`, 16 | Speculative reads yield to foreground demand |
| Viewer video downloads | Server-side Go middleware (`GOBY_MAX_DOWNLOADS_PER_USER`, optional bandwidth token bucket) | Enforce concurrent download and bitrate caps across both `/media/v1/*` and Emby routes |
| Compute slots | Configured `goby-media-worker` pool capacity | Queue by 2-tier EDF deadline and return overload when exhausted |

## Producer and local worker lifecycle

The [scheduler](../../internal/core/compute/scheduler.go) (`compute.Scheduler`) is the single owner of transcode streams, subscriptions, slot accounting, 2-tier EDF queues, warm-stream affinity, and cross-seek `*gpupool.Handle` reuse (retiring `SeekHandoff` context smuggling and duplicate `helperSupportsPipeline` validation). `gpupool.Pool` is a pure process supervisor responsible only for worker lifecycle and `*gpupool.Handle` checkout/release. On demand, the scheduler checks cached output, a covering running stream, and a compatible pending start before taking a slot. Session intent revision (`IntentRevision`) immediately detaches stale streams on seek—with **zero blind server-side `SeekDebounce` sleep**—without cancelling a producer still serving another viewer.

The [slot pool](../../internal/core/compute/slot_pool.go) implements strict 2-tier earliest-deadline-first (EDF) scheduling:

1. **Tier 1 (Immediate playhead demand):** Scheduled strictly ahead of background prefetch, ordered by request deadline (FIFO tie-break). Under contention or rapid back-to-back seeks within `SeekBurstWindow` (default 300 ms), batch size clamps to a single segment so fast seeks return first-frame immediately without wasting encoder time on discarded lookahead.
2. **Tier 2 (Prefetch):** Runs only when no immediate demand is waiting.

### Execution and IPC

| Boundary | Input and control | Output |
| --- | --- | --- |
| Server to `goby-video-worker` / `goby-cpu-worker` | Pure-supervisor `VideoPool` (`goby-video-worker`) and lane-multiplexed `CPUPool` (`goby-cpu-worker`) via [gpupool](../../internal/kernel/gpupool) driven by `compute.Scheduler`, over local [helperwire](../../internal/kernel/helperwire) Unix socket (Go↔Rust wire types code-generated from [schema.json](../../internal/kernel/helperwire/schema.json) via [gen-helperwire.go](../../scripts/gen-helperwire.go), verified by `idl_parity_test.go`), resident 8 MiB `memfd` Slab IPC for small payloads + passed `in` / `out` / shared `arena` FD (`memfd_create` on Linux) via `SCM_RIGHTS` | Structured JSON/binary results over resident Slab or `mediaframe.v1` stream emitted by `goby-mediaframe` as 40-byte `FlagArenaOffset` descriptors on `out` pipe with contiguous payloads written directly to `arena` FD |
| Server to browser | Native plan, stateless signed direct URL, HLS manifest or independent CMAF segment URLs | Ordinary file bytes, HLS or standard fMP4 init/media fragments via `sendfile(2)` |

Inside `goby-video-worker`, a unified single 3-stage async transcode pipeline carries `Arc<BitmapCue>` directly on `DecodedFrameMsg`; stateful RGBA/R8 subtitle atlas and VA-API texture-pool bookkeeping live in safe Rust ([atlas.rs](../../cmd/goby-media-worker/crates/goby-placebo/src/atlas.rs), [tex_pool.rs](../../cmd/goby-media-worker/crates/goby-placebo/src/tex_pool.rs)) rather than `placebo_shims.c`, CPU subtitle burn-in uses unified BT.709 YUV blending ([yuv_blend.rs](../../cmd/goby-media-worker/crates/goby-sub-render/src/yuv_blend.rs)), and `goby-cpu-jobs` shares subtitle formatting in [sub_format.rs](../../cmd/goby-media-worker/crates/goby-cpu-jobs/src/sub_format.rs). When a stream is cancelled or preempted, `gpupool.Pool` signals cancellation and enforces a 250 ms `SIGKILL` deadline so a stale encode frees GPU/CPU capacity immediately while in-flight Arena FD readers finish safely via ref-counting.

The [frame definition](../../internal/kernel/mediaframe/mediaframe.go) uses a fixed 32-byte big-endian header (`INIT`, `PART`, `SEG_DONE`, `EOS`, `ERROR`, `HEARTBEAT`, payload cap 32 MiB). When `FlagArenaOffset` (`0x40`) is set, the pure-Rust [goby-mediaframe](../../cmd/goby-media-worker/crates/goby-mediaframe) CMAF writer (replacing `libavformat` output muxing, `#![forbid(unsafe_code)]`) writes `init`/`moof+mdat` bytes directly to the shared `arena` FD and sends only the 32-byte header plus an 8-byte offset on the control output pipe, preserving sub-100 ms progressive TTFS while allowing Go to fan out via `sendfile(2)` and commit contiguous completed segments to `segcache` with zero heap copying. Once a downstream HTTP response has written bytes, a failed producer is terminated cleanly rather than splicing an alternate encoder mid-stream.

## Browser ownership

The [player](../../web/player/src/pages/player) negotiates capabilities and renders the chosen plan. Heavy MSE, ASS/JASSUB, PGS, and VobSub engines, the dynamic bitmap [workerClient.ts](../../web/player/src/lib/subtitles/bitmap/workerClient.ts) fallback, and optional chrome overlays (`DanmakuControls`, `DanmakuOverlay`, `PlayerEpisodeDrawer`, `PlayerStatsOverlay`, `AmbientLight`, and `danmaku.css`) are lazy code-split on demand (`PlayerPage-*.js` reduced by `-13.9%` raw / `-14.2%` gzip from `206.00 kB` to `177.28 kB` / `50.35 kB` gzip in v12, with zero main-thread parser duplication). [PlayerUIContext](../../web/player/src/pages/player/playerUIContext.tsx) eliminates deep prop drilling across player chrome components, while [web/shared/primitives.css](../../web/shared/primitives.css) and [modalFocusTrap.ts](../../web/shared/modalFocusTrap.ts) unify shared UI primitives across `web/player` and `web/admin` under `archlint` isolation.

**Adapter lifecycle.** [PlayerController](../../web/player/src/pages/player/playerStore.ts) owns `<video>` mounting (`mountVideo`) and drives a unified [PlaybackAdapter](../../web/player/src/pages/player/playbackAdapter.ts) (`DirectPlaybackAdapter`, `MsePlaybackAdapter`, `SafariHlsPlaybackAdapter`) directly without a React `useEffect` render round-trip, preloading `msePlayer` in parallel with `POST /api/v1/playback/sessions` and consuming inlined `init_mp4_b64` init segments when warm. [PlayerUIContext](../../web/player/src/pages/player/playerUIContext.tsx) isolates high-churn HUD/countdown state into `PlayerHudContext`. [SessionNegotiator](../../web/player/src/pages/player/sessionNegotiator.ts) tracks fallback eligibility in an explicit `RecoveryBudget`.

**Direct playback.** Native `<video>` fetches direct byte ranges straight from the authorized media URL without any Service Worker interception.

**MSE, MMS, split segment pumps, explicit FSM and single-point seek coalescing.** [msePlayer.ts](../../web/player/src/lib/mediaframe/msePlayer.ts) runs as an effect interpreter driven by the pure, DOM-free finite state machine in [mseFsm.ts](../../web/player/src/lib/mediaframe/mseFsm.ts) (verified by deterministic simulation tests in [mseFsm.dst.test.ts](../../web/player/src/lib/mediaframe/mseFsm.dst.test.ts)), using a dedicated seek intent ID for the coalescing timer and independent per-track epochs for asynchronous fetch and append work. Eviction can invalidate pulls without clearing the most recent seek intent. The shared [segment pump harness](../../web/player/src/lib/mediaframe/segmentPump.ts) dispatches to dedicated [cmafSegmentPump.ts](../../web/player/src/lib/mediaframe/cmafSegmentPump.ts) and [wasmAudioSegmentPump.ts](../../web/player/src/lib/mediaframe/wasmAudioSegmentPump.ts) over unified [MediaTransport](../../web/player/src/lib/mediaframe/mediaTransport.ts), managing prefetches and caller pulls in a single ref-counted `inflight` table while fetching independent remux segments ahead and keeping live video transcode appends sequential. Pointer drags preview locally via `ScrubCommitTracker` and commit once on release; the [seek coordinator](../../web/player/src/lib/mediaframe/seekCoordinator.ts) commits isolated and buffered seeks immediately (0 ms) and coalesces rapid unbuffered discrete seek bursts in a single 60 ms client window while immediately aborting obsolete pulls.

**Audio and subtitles.** Compatible audio is copied; negotiated raw audio (`GBRA`) is decoded incrementally in a [WASM worker](../../web/player/src/lib/mediaframe/wasmAudioWorker.ts) (`goby_audio_wasm.c` streaming `goby_audio_feed_gbra_pcm_chunk`) directly to planar `Float32` PCM and streamed into a same-origin CSP-compliant `AudioWorklet` ring buffer ([pcmAudioEngine.ts](../../web/player/src/lib/mediaframe/pcmAudioEngine.ts), with Hermite sample-rate resampling, pitch-preserving WSOLA time-stretching, lazy Night Mode dynamics chain, and automatic FLAC-in-MSE fallback) backed by content-hashed, build-time `.gz` precompressed WASM assets served via [internal/webui](../../internal/webui). [Subtitle adapters](../../web/player/src/lib/subtitles) render PGS and VobSub tracks through a hardware-accelerated Canvas 2D `ImageBitmap` compositor ([gpuCompositor.ts](../../web/player/src/lib/subtitles/gpuCompositor.ts)) with off-thread bitmap Worker decoding (`decodeCore.ts` split eliminating duplicate worker chunks), live PGS ticket refresh across renegotiations, and bounded LRU eviction; ASS tracks load JASSUB lazily; primary and secondary WebVTT captions share `VideoFrameSync` and a unified DOM overlay.

## What gets persisted

| Identifier or counter | Scope | Why it is distinct |
| --- | --- | --- |
| Auth session ID | Login and device | One login can start multiple independent plays |
| Playback ID | One viewing instance (string) | Admission, progress and stop identity |
| Intent revision | Ordered playback decisions | Rejects superseded transcode requests on seek |
| Plan revision | Server-selected presentation | Rejects observations for a replaced plan |
| Media revision | Physical asset | A changed file invalidates previously derived indexes and segments |

The [state service](../../internal/core/playstate/playstate.go) tracks active sessions across 64×64 sharded in-memory tables, updates the 64-shard `playstateoverlay`, coalesces progress updates in memory, and flushes durably to `user_item_state` / `user_container_state`. Normal stop auto-completes at 90% of server-confirmed duration (or ≥80% and within 2 seconds of the end on explicit completion). Manual watched state is an independent user action.
