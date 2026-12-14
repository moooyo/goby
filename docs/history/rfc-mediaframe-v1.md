# RFC: `mediaframe.v1` — Unified 32-Byte Structured Media Frame Protocol

- **Status**: Implemented Exclusively as Internal Rust <-> Go <-> Worker Wire IPC Protocol (`main`; external browser delivery unified onto standard Chunked CMAF in `75f11ec7`, zero-delay `TYPE_PART` + `TYPE_SEG_DONE` and verbatim `h2c` worker transport delivered in RFC v4.0, VOD LL-HLS + `"GP"` `SegmentBundle` retired in RFC v5.0 `5afc4e27`, and P2P mesh + MPEG-TS output delivery retired in `e1d2df05` / `402e3aa7`)
- **Date**: 2026-12-12 (Updated 2026-12-14)
- **Scope**: Internal Rust media helpers (`goby-gpu-helper` / `goby-cpu-helper` via `crates/goby-mediaframe`) <-> Go (`goby` / `goby-worker`). `segcache` stores raw immutable fMP4 bytes directly (`init.mp4` + `{N}.m4s`); external clients consume standard Chunked CMAF / VOD HLS (fMP4).
- **Related**:
  - [Production Hardening & Modularization Specification (RFC v5.0)](rfc-v5-production-hardening-and-modularization.md)
  - [First-Principles Consolidation Specification (RFC v4.0)](rfc-v4-first-principles-consolidation.md)
  - [Clean-Room Architecture Specification (RFC v2.0)](clean-room-architecture-rfc.md)

---

## 1. Motivation & Problem Statement

Prior to `mediaframe.v1`, Goby's media compute and delivery path re-parsed and rewrote ISO BMFF (`fMP4`/CMAF) boxes up to four times between libav and the browser:

1. Rust `goby-media-engine` (`video.rs` / `audio.rs`) emitted an opaque raw fMP4 byte stream onto an `os.Pipe`, losing structured timing, segment/part indices, and IDR flags at the process boundary.
2. Go `internal/kernel/cmaf/stream` (via the now-deleted `RebaseFragmentTiming`, `AudioScheduleAligner`, and `ConsumeCMAFStream` paths) parsed every `moof`/`mdat` box off the pipe, computed rebase deltas, promoted `tfdt` v0->v1, rewrote `mfhd.sequence_number`, and patched `trun.data_offset`.
3. `internal/mediaplane/llhls.go` parsed those same `moof`/`mdat` chunks again (with a hardcoded 90 kHz timescale) to infer `#EXT-X-PART` durations and `INDEPENDENT=YES` markers, storing per-part state inside a node-local `llhlsTracker` that broke under non-sticky multi-node L7 load balancers.
4. `web/player` ran `hls.js` over LL-HLS for VOD playback, requiring private-API monkey-patches (`_handleFragmentLoadProgress`, `transmuxer.push`, `BUFFER_CODECS` `av01` rewrite) to keep `SourceBuffer.timestampOffset` from drifting during progressive 250ms/500ms chunk delivery.

**Goal ("One Wire, Zero Reparse"):** Define a single 32-byte big-endian binary framing format (`mediaframe.v1`) emitted once by the Rust media workspace (`cmd/goby-gpu-helper/crates/goby-mediaframe`, `#![forbid(unsafe_code)]`) with authoritative timing, and streamed untouched over local `SCM_RIGHTS` pipe FDs and remote `goby-worker` `h2c` HTTP responses into Go `compute.Scheduler` and `mediaplane`.

> **Current Architectural Scope (RFC v4.0–v5.0):** External browser delivery was unified onto standard Chunked CMAF (`init.mp4` + `{N}.m4s` + `at.m4s?from_ms=`) in `75f11ec7` (retiring `/media/v1/assets/{assetId}/stream`), and VOD LL-HLS (`llhls.go`) plus the `"GP"` `SegmentBundle` / `PartMeta` cache wrapper were retired in RFC v5.0 Wave 1 (`5afc4e27`). Today, **`mediaframe.v1` serves exclusively as the internal zero-reparse Rust <-> Go <-> Worker streaming wire IPC protocol**, while `segcache` stores raw immutable fMP4 bytes directly.

---

## 2. Design Principles

1. **Single Authoritative Clock**: Only the producer (Rust `goby-gpu-helper` / `goby-cpu-helper`, or Pure-Go Tier 1 `kernel/cmaf` remuxer) stamps `start_us`, `duration_us`, `seg_index`, `part_index`, and `IDR`. Downstream layers treat payloads as opaque immutable byte slices.
2. **Zero-Allocation Parsing**: Fixed 32-byte big-endian header, naturally 8-byte aligned. Go parses it via `encoding/binary.BigEndian` (`internal/kernel/mediaframe`); Rust emits it via `crates/goby-mediaframe`.
3. **Epoch-Safe Continuous Seeking**: Every seek bumps a monotonic `stream_epoch` (`uint32`). Late frames from preempted transcodes are deterministically discarded at every hop without race conditions.
4. **Uniform Internal Compute Transport**: The same framed wire protocol feeds:
   - Local Go `gpupool` consumers over anonymous `SOCK_SEQPACKET` + `SCM_RIGHTS` output pipe FDs.
   - Remote `goby-worker` -> `goby` compute-owner `h2c` responses (verbatim `mediaframe.v1` body, retiring `workerwire.SegmentFrame` double-wrapping).
   - Go `compute.Scheduler` and `mediaplane` progressive Chunked CMAF (`init.mp4` + `{N}.m4s`) delivery, raw fMP4 `segcache` commits, and standard VOD HLS (fMP4) compatibility endpoints.
5. **Strict `1 Process = 1 Fault Domain` Isolation (RFC v3.0–v5.0)**: Although Phase 4 originally prototyped multi-session sharding (`1..8` sessions per helper process via `SharedHwDevice` and `GOBY_HELPER_SESSIONS`), Goby subsequently converged on strict `1 Process = 1 Fault Domain` (`SingleSlotDispatcher` in `crates/goby-helper-wire/src/dispatch.rs`) across three modular binaries (`goby-gpu-helper`, `goby-cpu-helper`, and zero-libav `goby-font-helper`) managed by five latency-isolated Go pools (`WarmPool`, `AudioPool`, `FastCPUPool`, `BGPool`, `FontPool`). A crash or hang in untrusted C `libav*` or GPU driver code terminates at most one isolated helper process without affecting sibling streams.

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
| `0x3` | `SEG_DONE` | Empty (`payload_len = 0`) | Explicit boundary marker emitted as soon as `seg_index` advances or on EOS (allowing `PART` frames to flush immediately without 1-chunk `pending_part` buffering). `start_us` and `duration_us` summarize the completed parent segment for raw fMP4 `segcache` commit. |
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
  subgraph Engine["Plane 2: Modular Rust Helpers (1 Process = 1 Fault Domain · SingleSlotDispatcher)"]
    GPU["goby-gpu-helper (WarmPool)\nGPU Video + libplacebo + Burn-In"]
    CPU["goby-cpu-helper (AudioPool)\nCPU Audio CMAF"]
    MUX["crates/goby-mediaframe\nImmediate TYPE_PART + TYPE_SEG_DONE"]
    GPU & CPU --> MUX
  end

  subgraph Go["Plane 1: Go Control & Zero-Copy MediaPlane"]
    SCHED["compute.Scheduler / goby-worker\nConsume 32B mediaframe.v1 (Zero Reparse)"]
    CACHE["segcache (L1 -> Shared S3 L2)\nStores Raw Immutable fMP4 Bytes (init.mp4 / {N}.m4s)"]
    CMAF["Standard Chunked CMAF\nGET /media/v1/.../init.mp4 & {N}.m4s"]
    HLS["Compat VOD HLS (fMP4)\nStandard .m3u8 + Raw fMP4 Segments"]
    SCHED --> CACHE
  end

  subgraph Client["External Clients (Zero Custom Wire Protocol)"]
    MSE["web/player\nNative MSE / ManagedMediaSource\n(Chunked CMAF · zero hls.js)"]
    COMPAT["iOS < 17.1 / AirPlay / Emby Clients\nStandard VOD HLS (fMP4)"]
  end

  MUX -->|"SCM_RIGHTS pipe FD / h2c"| SCHED
  CACHE --> CMAF --> MSE
  CACHE --> HLS --> COMPAT
```

### 5.1 Rust Producer Contract (`crates/goby-mediaframe`)

- `crates/goby-video` (`goby-gpu-helper`) and `crates/goby-audio` (`goby-cpu-helper`) wrap their `AVIOContext` write callback in `MediaFrameMuxSink` (`cmd/goby-gpu-helper/crates/goby-mediaframe/src/lib.rs`, `#![forbid(unsafe_code)]`), capturing each flushed `ftyp+moov` (`INIT`) and each flushed `moof+mdat` (`PART`) between muxer flush boundaries and handling Hybrid audio alignment in Rust.
- Since RFC v4.0 Phase B (`43099897`), `MediaFrameMuxSink` flushes every completed `PART` immediately (eliminating the earlier 1-chunk `pending_part` TTFS penalty) and emits `TYPE_SEG_DONE` when `seg_index` advances or on EOS.
- Each helper binary runs `SingleSlotDispatcher` (`cmd/goby-gpu-helper/crates/goby-helper-wire/src/dispatch.rs`), enforcing strict **`1 Process = 1 Fault Domain`** with `CachedStreamSession` / `CachedAudioSession` stream-key affinity across consecutive 4-segment short batches (`16s`) and per-job isolated `CancelState`. The earlier Phase 4 multi-session shared-GPU experiment (`1..8` sessions per process, `SharedHwDevice`, `GOBY_HELPER_SESSIONS`) was retired in RFC v3.0–v5.0 so a driver or `libav*` fault can never corrupt sibling streams.

### 5.2 Go `mediaplane`, `goby-worker` & `segcache` Consumer Contract

- `internal/kernel/mediaframe` (pure stdlib) provides `EncodeHeader`, `DecodeHeader`, `Reader`, and `Writer`.
- **Internal-Only Wire Scope**: `goby-worker` streams verbatim `mediaframe.v1` bytes as the `h2c` HTTP response body of `POST /worker/v1/transcode/window`, and Go `compute.Scheduler` demultiplexes `INIT`, `PART`, `SEG_DONE`, `EOS`, `ERROR`, and `HEARTBEAT` frames directly without reparsing ISO BMFF boxes.
- **Raw fMP4 `segcache` (No `SegmentBundle`)**: In RFC v5.0 Wave 1 (`5afc4e27`), the `"GP"` `SegmentBundle` cache wrapper (`internal/kernel/mediaframe/bundle.go`), `PartMeta` index envelope, and dead VOD LL-HLS code (`internal/mediaplane/llhls.go`) were retired. `compute.Scheduler` forwards live `PART` payloads directly to in-flight Chunked CMAF HTTP responses and commits concatenated raw immutable fMP4 segment bytes (`init.mp4` and `{N}.m4s`) into `segcache` on `TYPE_SEG_DONE`.
- **External Delivery Endpoints**:
  - External clients never speak `mediaframe.v1`; the legacy `/media/v1/assets/{assetId}/stream` endpoint was retired in `75f11ec7`.
  - Native `web/player` and modern Emby clients consume standard Chunked CMAF (`init.mp4`, progressive chunked `{N}.m4s`, and `at.m4s?from_ms=` for variable-GOP seeks), sharing identical raw fMP4 cache keys across all clients.
  - Fallback clients (iOS < 17.1, AirPlay, Emby HLS) consume standard VOD HLS (`.m3u8` backed by the same raw fMP4 segments). MPEG-TS output delivery was retired in `402e3aa7`.

---

## 6. External Client Convergence (Standard Chunked CMAF)

Phase 3 of this RFC originally shipped `/media/v1/assets/{assetId}/stream` with client-side `DataView` parsing of `mediaframe.v1` in `web/player`. In commit `75f11ec7` (solidified in RFC v4.0 and RFC v5.0), Goby retired that custom external streaming endpoint in favor of **standard Chunked CMAF (`init.mp4` + progressive `{N}.m4s`)**, preserving every zero-`hls.js` native MSE / Safari `ManagedMediaSource` benefit while restoring CDN/proxy compatibility and 100% cache sharing with Emby/HLS clients:

1. **Zero `hls.js` Native MSE / `ManagedMediaSource` Engine**: `web/player` fetches `init.mp4` and streams progressive `moof+mdat` chunks from `{N}.m4s` directly into independent video and audio `SourceBuffer`s (using `fetch` `ReadableStream` with monotonic seek cancellation).
2. **Safari `ManagedMediaSource` Guardrails & Fallback**:
   - Sets `video.disableRemotePlayback = true` under `ManagedMediaSource` and hands off seamlessly to standard VOD `.m3u8` on explicit AirPlay.
   - Honors `mms.streaming`, `startstreaming`, and `endstreaming` events via reader backpressure.
   - Maintains a tight eviction window (`[currentTime - 15s, currentTime + 30s]` on mobile / MMS, `[currentTime - 30s, currentTime + 60s]` on desktop) with `QuotaExceededError` shrink, always signals HEVC as `hvc1.*`, and falls back to standard VOD HLS on iOS < 17.1 or restricted WebViews.
3. **Resilient Tier 3 Renegotiation & Cache-Aware ABR**: Cue-less MKVs returning HTTP 422 on Tier 1/2 remux seamlessly renegotiate to Tier 3 (`force_transcode`), and `ThroughputAbrController` ignores cold `X-Goby-Cache: MISS` encoder pacing so cold transcodes never trigger spurious down-switches.

---

## 7. Rollout & Evolution History

| Phase | Deliverable & Current Status | Legacy Code Retired | Verification Gate |
| --- | --- | --- | --- |
| **Phase 1: Kernel & Rust Producer** | **Delivered (`main`)** — Added stdlib `internal/kernel/mediaframe` (Go) and Rust `MediaFrameMuxSink` with `output_framing: "mediaframe.v1"`. | Dual-path verification completed prior to Phase 2 cutover. | Golden byte-for-byte fMP4 tests + SSIM/PSNR/A-V sync quality gate (`media_quality_gate_test.go`). |
| **Phase 2: Go Zero-Reparse Cutover** | **Delivered (`main`)** — Switched `gpupool`, `goby-worker`, and `mediaplane` to consume `mediaframe.v1` directly with Hybrid audio alignment moved into Rust. | Deleted obsolete fMP4 rebasing, `AudioScheduleAligner`, `ConsumeCMAFStream`, `workerwire.SegmentFrame` reparsing, and inline 90 kHz `moof` parsing. | Multi-worker stress & continuous seek benchmark, `go test -race ./...`, `./scripts/verify-arch.sh`. |
| **Phase 3: External Streaming & MSE/MMS Player** | **Delivered & Externally Superseded (`75f11ec7`)** — Removed `hls.js` in favor of native MSE / Safari `ManagedMediaSource`; external `/media/v1/assets/{assetId}/stream` was subsequently unified onto standard Chunked CMAF (`init.mp4` + `{N}.m4s`). | Removed `hls.js` and later retired `/media/v1/assets/{assetId}/stream` so external delivery uses standard Chunked CMAF. | Playwright E2E (Chromium, WebKit/Safari MMS), continuous scrub TTFS < 300ms, zero A-V drift. |
| **Phase 4: Multi-Session Shared-GPU Experiment** | **Superseded by `1 Process = 1 Fault Domain` (RFC v3.0–v5.0)** — Multi-session sharding (`1..8` sessions/process, `SharedHwDevice`, `GOBY_HELPER_SESSIONS`) was replaced by `SingleSlotDispatcher` across modular helper binaries (`goby-gpu-helper`, `goby-cpu-helper`, `goby-font-helper`) and 5 Go pools. | Removed multi-session GPU fault sharing in favor of 1:1 process isolation + 4-segment short-batch `CachedStreamSession` reuse. | `SingleSlotDispatcher` Rust tests + Go `runtime_pools_test.go` + multi-viewer short-batch tests. |
| **Phase 5: RFC v4.0–v5.0 Internal Wire Hardening** | **Delivered (`43099897`, `5afc4e27`, `79d1554d`)** — Removed `pending_part` 1-chunk delay (immediate `TYPE_PART` + `TYPE_SEG_DONE`), shipped verbatim `mediaframe.v1` over `h2c` from `goby-worker`, retired VOD LL-HLS (`llhls.go`) and `"GP"` `SegmentBundle` (`segcache` stores raw fMP4), and extracted `#![forbid(unsafe_code)]` `crates/goby-mediaframe`. | Deleted `llhls.go` (-1,673 LOC w/ tests) and `bundle.go` (-267 LOC); removed `workerwire.SegmentFrame` double-wrapping. | Full Rust workspace `cargo test`, `go test -race ./...`, `./scripts/verify-arch.sh`. |
