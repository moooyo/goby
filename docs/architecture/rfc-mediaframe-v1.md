# RFC: `mediaframe.v1` — Unified 32-Byte Structured Media Frame Protocol

- **Status**: Implemented as Internal IPC & Cache Bundle Protocol (`main`; external browser delivery unified onto standard Chunked CMAF in `75f11ec7`, zero-delay `TYPE_PART` + `TYPE_SEG_DONE` and verbatim `h2c` worker transport delivered in RFC v4.0)
- **Date**: 2026-12-12 (Updated 2026-12-13)
- **Scope**: `goby-media-engine` (Rust) <-> `goby` / `goby-worker` (Go) <-> `segcache` (`SegmentBundle`) (external clients consume standard Chunked CMAF / HLS / MPEG-TS)
- **Related**:
  - [First-Principles Consolidation Specification (RFC v4.0)](rfc-v4-first-principles-consolidation.md)
  - [Clean-Room Architecture Specification (RFC v2.0)](clean-room-architecture-rfc.md)

---

## 1. Motivation & Problem Statement

Prior to `mediaframe.v1`, Goby's media compute and delivery path re-parsed and rewrote ISO BMFF (`fMP4`/CMAF) boxes up to four times between libav and the browser:

1. Rust `goby-media-engine` (`video.rs` / `audio.rs`) emitted an opaque raw fMP4 byte stream onto an `os.Pipe`, losing structured timing, segment/part indices, and IDR flags at the process boundary.
2. Go `internal/kernel/cmaf/stream` (via the now-deleted `RebaseFragmentTiming`, `AudioScheduleAligner`, and `ConsumeCMAFStream` paths) parsed every `moof`/`mdat` box off the pipe, computed rebase deltas, promoted `tfdt` v0->v1, rewrote `mfhd.sequence_number`, and patched `trun.data_offset`.
3. `internal/mediaplane/llhls.go` parsed those same `moof`/`mdat` chunks again (with a hardcoded 90 kHz timescale) to infer `#EXT-X-PART` durations and `INDEPENDENT=YES` markers, storing per-part state inside a node-local `llhlsTracker` that broke under non-sticky multi-node L7 load balancers.
4. `web/player` ran `hls.js` over LL-HLS for VOD playback, requiring private-API monkey-patches (`_handleFragmentLoadProgress`, `transmuxer.push`, `BUFFER_CODECS` `av01` rewrite) to keep `SourceBuffer.timestampOffset` from drifting during progressive 250ms/500ms chunk delivery.

**Goal ("One Wire, Zero Reparse"):** Define a single 32-byte big-endian binary framing format (`mediaframe.v1`) emitted once by the Rust media engine (`cmd/goby-gpu-helper/src/mediaframe.rs`) with authoritative timing, forwarded untouched through Go `segcache` and native HTTP/2 streaming (`/media/v1/assets/{assetId}/stream`) into `web/player`'s native MSE / `ManagedMediaSource` `SourceBuffer` (with `hls.js` completely removed), while allowing HLS/LL-HLS compatibility endpoints to render playlists solely from the 32-byte metadata without ever inspecting fMP4 boxes.

---

## 2. Design Principles

1. **Single Authoritative Clock**: Only the producer (Rust `goby-media-engine`, or Pure-Go Tier 1 `kernel/cmaf` remuxer) stamps `start_us`, `duration_us`, `seg_index`, `part_index`, and `IDR`. Downstream layers treat payloads as opaque immutable byte slices.
2. **Zero-Allocation Parsing**: Fixed 32-byte big-endian header, naturally 8-byte aligned. Go parses it via `encoding/binary.BigEndian`; TypeScript parses it directly with a `DataView` over the `ReadableStream` chunk buffer.
3. **Epoch-Safe Continuous Seeking**: Every seek bumps a monotonic `stream_epoch` (`uint32`). Late frames from preempted transcodes are deterministically discarded at every hop without race conditions.
4. **Protocol Neutrality**: The same framed stream feeds:
   - Native `web/player` MSE / `ManagedMediaSource` (raw passthrough of `[32B header][payload]`).
   - Standard VOD HLS / Emby clients (playlist metadata derived from headers; segment HTTP body is concatenated `PART` payloads).
   - Remote `goby-worker` -> `goby` compute-owner transport (replacing `workerwire.SegmentFrame` fragmentation/rebasing).
5. **Multi-Session Micro-Sharded Rust Engines (Delivered in Phase 4)**: Multiplexes up to 8 concurrent transcode sessions per resident `goby-gpu-helper` process (`GOBY_HELPER_SESSIONS` / `GOBY_WORKER_HELPER_SESSIONS`, default `4`) over a single anonymous `socketpair` with per-job `SCM_RIGHTS` output pipe FDs and a shared warm `AVHWDeviceContext`.

---

## 3. Wire Format (`mediaframe.v1`)

A stream consists of zero or more back-to-back **Frames**. Each Frame is a fixed **32-byte big-endian header** immediately followed by `payload_len` bytes of payload.

```text
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|       magic (0x47, 0x46)      |ver|frame_type |     flags     |  Bytes 0..3
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                         stream_epoch                          |  Bytes 4..7
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                           seg_index                           |  Bytes 8..11
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|          part_index           |           reserved            |  Bytes 12..15
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                                                               |
+                      start_us (int64 BE)                      +  Bytes 16..23
|                                                               |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                          duration_us                          |  Bytes 24..27
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                          payload_len                          |  Bytes 28..31
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                      payload (payload_len bytes)              |
+---------------------------------------------------------------+
```

### Canonical 32-Byte Header Layout (Big-Endian)

| Offset | Size | Field | Type | Description |
| --- | --- | --- | --- | --- |
| `0..2` | 2 B | `magic` | `[2]byte` | ASCII `"GF"` (`0x47, 0x46`) — Goby Frame sync magic |
| `2` | 1 B | `ver_type` | `uint8` | High 4 bits: version (`0x1`); Low 4 bits: `frame_type` (`0..15`) |
| `3` | 1 B | `flags` | `uint8` | Bitmask: `0x01 IDR`, `0x02 DISCONT`, `0x04 CACHED`, `0x08 FINAL_PART`, `0x10 AUDIO`, `0x20 VIDEO` |
| `4..8` | 4 B | `stream_epoch` | `uint32` | Monotonic seek/session generation; client & Go drop frames with `epoch < active_epoch` |
| `8..12` | 4 B | `seg_index` | `uint32` | Deterministic-grid segment index (`0`-based; `0xFFFFFFFF` for `INIT` / `EOS` / `ERROR`) |
| `12..14` | 2 B | `part_index` | `uint16` | Atomic CMAF part index within `seg_index` (`0`-based; `0xFFFF` for non-part frames) |
| `14..16` | 2 B | `reserved` | `uint16` | Must be `0` in v1; ignored on read unless a future version bit is set |
| `16..24` | 8 B | `start_us` | `int64` | Presentation start timestamp in microseconds (matches `tfdt` in `moof` to within 1 tick) |
| `24..28` | 4 B | `duration_us` | `uint32` | Exact frame/part duration in microseconds (up to ~4,294 s) |
| `28..32` | 4 B | `payload_len` | `uint32` | Payload byte length immediately following the 32-byte header (hard cap: `32 MiB`) |

**Alignment**: All 4-byte and 8-byte integer fields (`stream_epoch`, `seg_index`, `start_us`, `duration_us`, `payload_len`) are naturally aligned to their word widths within the 32-byte header, enabling zero-copy `DataView` / `binary.BigEndian` reads with no unaligned loads.

---

## 4. Frame Types & Payload Semantics

The low nibble of byte 2 (`ver_type & 0x0F`) defines `frame_type`:

| Value | Name | Payload | Semantics |
| --- | --- | --- | --- |
| `0x1` | `INIT` | Raw CMAF initialization segment (`ftyp` + `moov`) | Must precede the first `PART` after stream open or codec/profile switch. `seg_index = 0xFFFFFFFF`, `part_index = 0xFFFF`. |
| `0x2` | `PART` | Single self-contained atomic `moof` + `mdat` fragment | Ready for direct `SourceBuffer.appendBuffer(payload)`. First part of every deterministic-grid segment MUST set `FLAG_IDR` (`0x01`) and begin with an IDR frame; the final part of a segment sets `FLAG_FINAL_PART` (`0x08`). |
| `0x3` | `SEG_DONE` | Empty (`payload_len = 0`) | Optional explicit boundary marker emitted after all `PART`s of `seg_index` have been flushed. `start_us` and `duration_us` summarize the completed parent segment for `segcache` commit and HLS `#EXTINF`. |
| `0x4` | `EOS` | Empty (`payload_len = 0`) | Clean end of requested range or end of media (`mediaSource.endOfStream()` when `FLAG_FINAL_PART` is set to denote EOF of the full asset). |
| `0x5` | `ERROR` | UTF-8 JSON `{"code":"...","message":"...","retryable":bool}` | Terminal in-band error after HTTP 200 streaming headers have already been sent. |
| `0x6` | `HEARTBEAT` | Empty (`payload_len = 0`) | Keep-alive emitted if a cold hardware init or slow remote range read exceeds 1 s before the first `PART`, preventing proxy idle timeouts. |

### Timing Invariants

1. **Exact `tfdt` Agreement**: Inside every `PART` payload, the `moof/traf/tfdt` timestamp (converted from the track `mdhd` timescale) MUST match header `start_us` within 1 timescale tick. Go never rewrites `tfdt`, `mfhd`, or `trun`.
2. **Grid Alignment**: For deterministic-grid Tier 3 transcode (`grid_ms = 4000`), `seg_index = floor(start_us / (grid_ms * 1000))`. The first `PART` (`part_index = 0`) of any newly seeked segment uses a `250ms` target duration (`FLAG_IDR` set) for sub-second TTFS, followed by `500ms` steady-state parts.
3. **Track Independence**: Video (`FLAG_VIDEO = 0x20`) and audio (`FLAG_AUDIO = 0x10`) streams are carried independently so cross-language audio segments remain 100% cache-reusable and audio track switches never reset video `SourceBuffer`.

---

## 5. End-to-End Architecture

```mermaid
flowchart LR
  subgraph Engine["Plane 2: Rust goby-media-engine (Micro-Sharded Multi-Session)"]
    SESS["SessionActor LRU\n(Shared GPU ctx + hw_frames)"]
    MUX["libav fMP4 Fragmenter\n-> Emit 32B mediaframe.v1"]
    SESS --> MUX
  end

  subgraph Go["Plane 1: Go Control & Zero-Copy MediaPlane"]
    CACHE["segcache (RingStore / PeerStore / S3)\nStores immutable PART payloads + PartMeta"]
    NATIVE["GET /media/v1/assets/{assetId}/stream\nZero-reparse [32B][payload] HTTP/2 stream"]
    HLS["Compat HLS / Emby\nRender .m3u8 from PartMeta\nServe concatenated PART bytes"]
  end

  subgraph Client["Clients"]
    MSE["web/player\nNative MSE / ManagedMediaSource\n(zero hls.js)"]
    COMPAT["iOS < 17.1 / AirPlay / Emby Clients\nStandard VOD HLS / MPEG-TS"]
  end

  MUX -->|"fd pipe / UDS / HTTP/2"| CACHE
  CACHE --> NATIVE --> MSE
  CACHE --> HLS --> COMPAT
```

### 5.1 Rust `goby-media-engine` Producer Contract

- `video.rs` and `audio.rs` wrap their `AVIOContext` write callback in `MediaFrameMuxSink` (`cmd/goby-gpu-helper/src/mediaframe.rs`), capturing each flushed `ftyp+moov` (`INIT`) and each flushed `moof+mdat` (`PART`) between muxer flush boundaries and handling Hybrid audio alignment in Rust (replacing the deleted Go `AudioScheduleAligner` and `ConsumeCMAFStream` paths).
- Because `video.rs` already computes `frame_us`, `rel_us`, forced IDR placement, and chunk duration before flushing, it emits `[32B Header][exact box bytes]` atomically to the output fd.
- In the delivered Phase 4 multi-session shared-GPU engine (`1..8` concurrent sessions per resident `goby-gpu-helper` process, default `4`, configured via `GOBY_HELPER_SESSIONS` / `GOBY_WORKER_HELPER_SESSIONS`), worker threads share one warm `SharedHwDevice` (`AVHWDeviceContext` + Vulkan derivations) with stream-key affinity (`CachedStreamSession`) and per-job isolated `CancelState`, each binding its own `SCM_RIGHTS` output pipe fd over a single multiplexed control `socketpair`.

### 5.2 Go `mediaplane` & `segcache` Consumer Contract

- `internal/kernel/mediaframe` (pure stdlib, ~200 LOC) provides `EncodeHeader`, `DecodeHeader`, `Reader`, and `Writer`.
- `segcache` stores completed segments alongside a compact `SegmentIndex` (`[]PartMeta{PartIndex, Flags, StartUS, DurationUS, Offset, Length}`), so warm hits stream back out as `mediaframe.v1` frames at memory speed with zero fMP4 parsing and zero `llhlsTracker` state.
- **Native Streaming Endpoint**:
  - `GET /media/v1/assets/{assetId}/stream?ticket=...&track=video&from_ms=120000&epoch=7`
  - Response: `200 OK`, `Content-Type: application/vnd.goby.mediaframe.v1`, `Cache-Control: no-store`, `X-Accel-Buffering: no`.
  - Streams `INIT` once, followed by `PART` frames starting from the grid segment covering `from_ms`. Cached segments flush immediately up to the client's TCP/HTTP/2 flow-control window; cache misses stream live 250ms/500ms `PART`s as Rust produces them.
  - Client disconnect (`r.Context().Done()`) propagates cancellation immediately to `compute.Scheduler` without detached runaway producers.
- **Compat HLS / Emby Endpoints**:
  - Unchanged external URLs and `.m3u8` semantics; internally read `PartMeta` and concatenate `PART` payloads instead of running `splitMOOFMDATParts` or `RebaseFragmentTiming`.

---

## 6. Native `web/player` MSE / `ManagedMediaSource` Contract

### 6.1 Session Bootstrap Manifest

`POST /api/v1/playback/sessions` continues to return existing HLS URLs for fallback/compat, and adds a lightweight `native_stream` block:

- `duration_ms`, `grid_duration_ms` (e.g., `4000`)
- `video`: `{ codec: "hvc1.1.6.L120.90", stream_url_template, profiles: [...] }`
- `audio`: `[{ track_index, language, codec: "mp4a.40.2", stream_url_template }, ...]`

No `.m3u8` polling occurs during native playback.

### 6.2 Client Playback & Seek Loop

1. **Open**: Instantiate `MediaSource` (or `ManagedMediaSource` on iOS 17.1+ Safari with `video.disableRemotePlayback = true`), create independent `video` and `audio` `SourceBuffer`s.
2. **Stream**: Open one `fetch(url, { signal })` per track, read chunks from `response.body.getReader()`, parse the 32-byte header with `DataView`, verify `stream_epoch === currentEpoch`, and queue `sourceBuffer.appendBuffer(payload)`.
3. **Seek**: Increment `currentEpoch`, call `abortController.abort()` on active track fetches, call `sourceBuffer.abort()` + `remove()` stale ranges outside the new target window, set `video.currentTime = targetSec`, and start new track fetches at `from_ms = targetMs`.
4. **Track / Quality Switch**:
   - Audio switch: abort and reopen only the audio fetch + audio `SourceBuffer`; video buffer is untouched.
   - Quality switch: reopen the video fetch at the next grid boundary; if the RFC 6381 codec family matches, feed the new `INIT` directly into the existing `SourceBuffer`; if the codec changes (e.g., H.264 -> AV1), invoke `sourceBuffer.changeType(newMime)` before feeding `INIT`.

### 6.3 Safari `ManagedMediaSource` Guardrails & Fallback

- Set `video.disableRemotePlayback = true` whenever using `ManagedMediaSource`; if the user explicitly clicks AirPlay, seamlessly hand off to the existing standard VOD `.m3u8` URL.
- Honor `mms.streaming`, `startstreaming`, and `endstreaming` events by pausing/resuming the `ReadableStream` reader loop (backpressuring HTTP/2 flow control instead of dropping connections).
- Maintain a tight client eviction window (`[currentTime - 15s, currentTime + 30s]` on mobile / MMS, `[currentTime - 30s, currentTime + 60s]` on desktop) and shrink the forward window on `QuotaExceededError`.
- Always signal HEVC as `hvc1.*` (never `hev1.*`) and probe via `ManagedMediaSource.isTypeSupported()`.
- Automatically fall back to standard VOD HLS (`<video src="...m3u8">`) on iOS < 17.1, restricted WebViews lacking both `MediaSource` and `ManagedMediaSource`, or explicit AirPlay mode.

---

## 7. Incremental Rollout & Verification Plan

| Phase | Deliverable | Legacy Code Retired | Verification Gate |
| --- | --- | --- | --- |
| **Phase 1: Kernel & Rust Producer** | **Delivered (`main`)** — Added stdlib `internal/kernel/mediaframe` (Go) and `cmd/goby-gpu-helper/src/mediaframe.rs` (`MediaFrameMuxSink`, Rust) with `output_framing: "mediaframe.v1"` in `JobStartPayload`. | Dual-path verification completed prior to Phase 2 cutover. | Golden byte-for-byte fMP4 tests + SSIM/PSNR/A-V sync quality gate (`media_quality_gate_test.go`). |
| **Phase 2: Go Zero-Reparse Cutover** | **Delivered (`main`)** — Switched `gpupool`, `goby-worker`, `segcache`, and `mediaplane` to consume `mediaframe.v1` directly with Hybrid audio alignment moved into Rust `mediaframe.rs`. | Deleted obsolete fMP4 rebasing, `AudioScheduleAligner`, `ConsumeCMAFStream`, `workerwire.SegmentFrame` reparsing, and `llhls.go` inline 90 kHz `moof` parser. | Multi-worker stress & continuous seek benchmark (`scripts/`), `go test -race ./...`, `./scripts/verify-arch.sh`. |
| **Phase 3: Native `/media/v1/assets/{assetId}/stream` + MSE/MMS Player** | **Delivered (`main`)** — Shipped native streaming passthrough endpoint and native MSE / Safari `ManagedMediaSource` engine in `web/player/src/lib/mediaframe/` as the default playback path (with Safari native HLS fallback). | Removed `hls.js` dependency and private-API monkey-patches from `web/player`. | Playwright E2E (Chromium, WebKit/Safari MMS), continuous scrub TTFS < 300ms, zero `429`/`409`/`500`, zero A-V drift. |
| **Phase 4: Multi-Session Micro-Sharded Rust Engine** | **Delivered (`main`)** — `goby-gpu-helper` shares warm `AVHWDeviceContext` + Vulkan derivations across up to 8 concurrent worker threads per process (`SharedHwDevice` + `JobDispatcher` stream-key affinity + per-job isolated `CancelState`); `gpupool.Pool` multiplexes sessions over a single socketpair (`ShardSlots`, `GOBY_HELPER_SESSIONS` / `GOBY_WORKER_HELPER_SESSIONS`, default 4 sessions/process). | Reduces per-slot helper OS processes & GPU device contexts by 75% (e.g. 4 slots -> 1 shared process). | Multi-session race tests (`gpupool`, Rust `cargo test`), live `test-env` 16-user concurrent Seek benchmark comparing 1×4 vs 4×1 sharding. |
