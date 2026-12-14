# Goby Architecture Specification (RFC): Direct `libplacebo` GPU Video Pipeline (Step 1) & Native Vulkan Video Evolution Path

- **Title**: Replacing `AVFilterGraph` with Direct `libplacebo` GPU Frame Processing in `goby-gpu-helper` (Step 1 of Two-Step Video Pipeline Evolution)
- **Status**: Implemented (Phases 1–4 Default Cutover Complete; Step 2 Native Vulkan Video Deferred Pending Driver Graduation Criteria)
- **Date**: 2026-12-14
- **Related**:
  - [Production Hardening & Modularization Specification (RFC v5.0)](rfc-v5-production-hardening-and-modularization.md)
  - [First-Principles Consolidation Specification (RFC v4.0)](rfc-v4-first-principles-consolidation.md)
  - [Unified 32-Byte Media Framing Protocol (`mediaframe.v1`)](rfc-mediaframe-v1.md)
- **Foundational Premise**: Goby is pre-GA with zero legacy compatibility debt and a strict performance priority of **CPU & throughput headroom > memory overhead**. RFC v5.0 isolated GPU video transcoding into the dedicated `goby-gpu-helper` binary (`1 Process = 1 Fault Domain`) while keeping the Go control and delivery plane strictly `CGO_ENABLED=0`. This RFC specifies **Step 1** of the two-step video pipeline evolution: retiring FFmpeg's `AVFilterGraph` from the GPU video hot path in favor of direct `libplacebo` C API calls (scaling, HDR/Dolby Vision tone-mapping, GPU compute deinterlacing, and GPU subtitle compositing in one render pass), while retaining `libavformat` demuxing/muxing and `libavcodec` hardware decode/encode — establishing a clean interface boundary for **Step 2** (native Vulkan Video decode/encode once multi-vendor driver rate-control and 10-bit codec maturity catch up).

---

## 1. Problem Statement & Measured Complexity of the Current `AVFilterGraph` Pipeline

The `crates/goby-video` crate currently totals **7,812 LOC** across seven files:

| File | LOC | Primary Responsibility Today |
| --- | --- | --- |
| `crates/goby-video/src/hw.rs` | 1,689 | `PersistentHwState`, 26-field `CachedVideoGraph` / 22-field `VideoGraphKey`, multi-vendor device derivation, AMD quirk guard, 1-frame `AVFilterGraph` micro-probes & warmup |
| `crates/goby-video/src/video/filters.rs` | 1,568 | 460-LOC string-DSL filtergraph builder (`build_filter_descr_ex`), fragile per-node `hw_device_ctx` patching (`configure_filter_graph`), vendor-specific HDR/deinterlace/subtitle permutations |
| `crates/goby-video/src/video/pipeline.rs` | 1,374 | `run_window_cmaf`, dual-filtergraph `HdrTonemapPreBlend` workaround for HDR bitmap subtitles, SW-decode override on bitmap burn-in |
| `crates/goby-video/src/video/encoder.rs` | 1,295 | `VideoEncPipe`, `AVFilterGraph` checkout/return, monotonic PTS-offset rewriting, 32-frame `buffersink` drain loops, `AVCodecContext` encoder setup |
| `crates/goby-video/src/video/bitmap_sub.rs` | 1,106 | PGS/VobSub/DVB `AVSubtitle` decode + ~400 LOC of scalar CPU YUV420P/NV12/YUV420P10LE/P010LE alpha-blending loops |
| `crates/goby-video/src/video/mod.rs` | 533 | Module wiring and filter-string unit tests |
| `crates/goby-video/src/session.rs` | 247 | 25-field `StreamSessionKey` & `CachedStreamSession` (ineligible for interlaced and subtitle burn-in jobs) |

Auditing this implementation exposes six structural failure modes directly caused by routing GPU video processing through FFmpeg's `AVFilterGraph`:

### 1.1 Fragile 22-Field Filtergraph Cache & Monotonic-PTS Gymnastics

- `VideoGraphKey` (`hw.rs:54-77`) must match **22 fields** (`stream_key`, raw pointer address `hw_frames_data`, `filter_descr`, `width`, `height`, `format`, `sw_format`, 4 color attributes, 6 rational timebase/SAR/framerate components, `use_vulkan_hdr`, `preserve_hdr`, `vaapi_vulkan_reverse_hwmap`, `source_interlaced`, `threads`), wrapped in a 26-field `CachedVideoGraph` (`hw.rs:24-51`).
- Because `AVFilterGraph` captures hidden references to the decoder's `AVHWFramesContext` pool, `PersistentHwState` must maintain a manual `dec_frames_epoch: Cell<u64>` counter (`hw.rs:138, 506-508`) and tie graph validity to the exact pointer address `cached_dec_frames_data_addr()` (`encoder.rs:490-495`).
- Because `buffersrc` rejects non-monotonic timestamps on backward seeks, `VideoEncPipe::push_frame_to_graph` (`encoder.rs:869-897`) and `pull_and_encode` (`encoder.rs:1062-1072`) must compute and subtract synthetic `pts_offset` deltas, invalidate the graph near `i64::MAX / 4` (`encoder.rs:543-554`), and run a 32-iteration `av_buffersink_get_frame` drain loop in both `take_for_session` (`encoder.rs:347-364`) and `Drop` (`encoder.rs:1171-1190`).

### 1.2 Combinatorial Filter-String DSL & Node-by-Node `hw_device_ctx` Patching

- `build_filter_descr_ex` (`filters.rs:612-1072`, 460 LOC) builds comma-delimited FFmpeg filter strings across `5` backends (`vaapi`, `cuda`/`nvenc`, `qsv`, `videotoolbox`, `software`) x `{HW, SW} decode` x `{HW, SW} encode` x `{SDR, HDR10/HLG, DoVi, PreserveHDR}` x `{progressive, interlaced}` x `{none, text ASS/SRT, bitmap PGS/VobSub}`. Every new feature multiplies string branches and path-escaping edge cases (`escape_ffmpeg_filter_path`, `filters.rs:135-147`).
- `configure_filter_graph` (`filters.rs:481-545`) cannot express multi-device ownership cleanly through `avfilter_graph_parse_ptr`. Instead, it walks `(*graph).filters`, string-matches filter names (`"libplacebo"`, `"hwmap"`), counts `hwmaps_before_placebo`, and manually overwrites `(*fc).hw_device_ctx` per node to stitch `vaapi_parent_ctx -> vulkan_ctx -> hw_device_ctx` for QSV two-stage `hwmap` and VA-API reverse `hwmap`.
- Every tone-mapped graph appends five chained `sidedata=mode=delete` filter nodes (`HDR_SIDEDATA_STRIP`, `filters.rs:156-160`) merely to strip HDR frame side-data before encoding.

### 1.3 Cross-API `hwmap` Driver Quirks & Mandatory PCIe Round-Trips

- **AMD `gfx1150` reverse `hwmap` failure**: On Strix Point / Strix Halo (`0x1002:0x150e`, `0x1002:0x1586`; `is_known_bad_amd_vaapi_quirk`, `hw.rs:795-803`), FFmpeg's `hwmap=derive_device=vaapi:reverse=1` causes GPU hangs or blank/corrupted frames because `vf_libplacebo` allocates Vulkan images with DRM modifiers that radeonsi VA-API cannot reverse-import for encode. Goby must run a startup 64x64 micro-probe (`micro_probe_vaapi_vulkan_reverse_hwmap`, `hw.rs:1191-1214`) and fall back to **`hwdownload,format=nv12,...,hwupload=extra_hw_frames=64`** (`filters.rs:733-746`), incurring a full-frame VRAM -> RAM -> VRAM copy plus a 64-surface upload pool.
- **Intel QSV Vulkan HDR round-trip**: `filters.rs:747-764` maps `QSV -> VA-API -> Vulkan` for `libplacebo`, then unconditionally forces `hwdownload,format=nv12,...,hwupload=extra_hw_frames=64` back into QSV VRAM because FFmpeg lacks reliable two-stage reverse `hwmap` back to `AV_PIX_FMT_QSV`.
- **NVIDIA CUDA Vulkan HDR round-trip**: When Dolby Vision or Vulkan `libplacebo` is selected on an NVIDIA host (`filters.rs:765-780`), the graph hits the generic `else if decoded_hw` branch and emits `hwdownload,format=p010le,libplacebo=...,format=nv12` — downloading 10-bit 4K frames over PCIe, uploading them to Vulkan, and downloading SDR `nv12` back to CPU RAM for NVENC.
- **AMD `gfx1150` interlaced fallback**: Because `deinterlace_vaapi` triggers Mesa VA-API VPP hangs on `gfx1150` (`micro_probe_deinterlace_vaapi`, `hw.rs:1173-1189`), interlaced streams fall back to `hwdownload -> CPU bwdif -> hwupload=extra_hw_frames=64 -> scale_vaapi` (`filters.rs:860-874`).

### 1.4 Subtitle Burn-In Forces Software Decode, Dual Filtergraphs & CPU Alpha-Blending

- **Bitmap subtitles (PGS / VobSub / DVBSub)**:
  - `pipeline.rs:132` hard-disables hardware video decoding whenever bitmap burn-in is requested (`let want_hw_decode = !burn_bitmap && is_hw_backend_name(&job.decode_backend)`), pushing 4K HEVC/AV1 decoding onto CPU cores.
  - When the source is HDR/DoVi (`should_tonemap_before_bitmap_burn`, `filters.rs:170-172`), `pipeline.rs` instantiates **two separate `AVFilterGraph` instances per job**: `HdrTonemapPreBlend` (`pipeline.rs:457-559`) to tone-map and download frames to CPU RAM, followed by `BitmapSubtitleBurner::composite_onto_frame` (`bitmap_sub.rs:325-462`) executing scalar nearest-neighbor CPU RGB->YUV alpha blending (`composite_cue_{yuv420p,nv12,yuv420p10le,p010le}`, `bitmap_sub.rs:677-887`), followed by a second `AVFilterGraph` in `VideoEncPipe` (`format=nv12,hwupload=extra_hw_frames=64`) to re-upload the frame for hardware encoding.
- **Text subtitles (ASS / SRT)**:
  - `build_text_subtitle_filter` (`filters.rs:174-185`) injects FFmpeg's CPU-only `subtitles=` filter, unconditionally forcing `hwdownload` after `libplacebo` (even when `vaapi_vulkan_reverse_hwmap == true`, `filters.rs:721-745`), CPU `libass` blending, and `hwupload=extra_hw_frames=64`.
- **HDR preservation gap**: Neither path supports luminance-calibrated SDR subtitle compositing onto 10-bit PQ/HLG `PreserveHDR` output frames.

### 1.5 Seek Latency & Session Reuse Disqualification

- `StreamSessionKey::from_job` (`session.rs:62-67`) and `VideoEncPipe::init` (`encoder.rs:500-505`) unconditionally reject `CachedStreamSession` and `CachedVideoGraph` reuse whenever `source_interlaced`, `burn_subtitle_path`, or `burn_subtitle_codec` is active. Every seek on an interlaced or burned-subtitle stream tears down and reconstructs the demuxer, decoder, 1–2 `AVFilterGraph`s, and hardware encoder.

### 1.6 Ad-Hoc Shader Warmup Without `pl_cache`

- `hw.rs:241-249` only redirects Mesa's `XDG_CACHE_HOME`, and `warmup_gpu_caches` (`hw.rs:1525-1553`) runs a single 64x64 `AVFilterGraph` frame through `vf_libplacebo` without persisting `libplacebo`'s own compiled SPIR-V shader/LUT/pipeline cache (`pl_cache`) across helper restarts or worker replicas.

---

## 2. Target Step-1 Architecture

Step 1 replaces `AVFilterGraph` on the GPU video hot path with a single, synchronous, stateless-per-job **`PlFrameProcessor`** backed by direct `libplacebo` C API calls inside a new workspace crate (`crates/goby-placebo`), while keeping `libavformat` and `libavcodec` untouched for container I/O and hardware/software codec execution.

```mermaid
flowchart LR
  subgraph Demux["libavformat (Unchanged)"]
    IN["AvFormatInput\nPOSIX FD / Range Proxy"]
  end

  subgraph Decode["libavcodec Decode (HW Always Enabled)"]
    VDEC["HW Video Decoder\nVA-API · CUDA/NVDEC · QSV · SW\n(AVFrame + DoVi/HDR Side Data)"]
    SDEC["Subtitle Decoders\nPGS/VobSub (libavcodec)\nASS/SRT (Direct libass)"]
  end

  subgraph Placebo["Direct libplacebo GPU Pass (crates/goby-placebo · Zero AVFilterGraph)"]
    IMP["Zero-Copy Input Map\nVA-API/QSV -> DMA-BUF\nCUDA -> AVVkFrame\nSW -> pl_tex_upload"]
    OVL["Cue-Cached GPU Overlays\nPGS RGBA8 pl_tex (NORMAL)\nASS R8 Atlas (MONOCHROME)"]
    REND["Single pl_renderer Pass\n1. Compute Deinterlace (BWDIF/YADIF)\n2. Scale + SAR + Crop\n3. HDR10/HLG/DoVi BT.2390 Tone-Map\n4. GPU Subtitle pl_overlay Blend"]
    CACHE["Persistent pl_cache\nGOBY_GPU_CACHE_DIR\nSPIR-V + LUTs on Disk"]
    OUTP["Pooled Output Surface Ring\nVA-API/QSV DMA-BUF Targets\nCUDA Mapped AVVkFrame Targets"]
  end

  subgraph Encode["libavcodec Encode & CMAF Mux (Unchanged)"]
    VENC["HW/SW Video Encoder\nVA-API · NVENC · QSV · libx264/265/svtav1\nDeterministic Closed-GOP Grid"]
    MUX["AvFormatOutput\nChunked fMP4 + mediaframe.v1"]
  end

  IN --> VDEC & SDEC
  VDEC --> IMP --> REND
  SDEC -->|"Upload Only on Cue/Glyph Change"| OVL --> REND
  CACHE <--> REND
  REND --> OUTP --> VENC --> MUX
```

### 2.1 Explicit Scope Boundaries

| Layer | Step-1 Ownership | Rationale |
| --- | --- | --- |
| **Go Control & Delivery Plane** | Unchanged (`CGO_ENABLED=0`, pure-Go Tier 1 CMAF remux, `SOCK_SEQPACKET` + `mediaframe.v1` IPC) | Zero CGO contamination; identical helper wire protocol (`HelloPayload` / `JobStartPayload`). |
| **Demux & Mux (`libavformat`)** | Unchanged (`AvFormatInput`, `AvFormatOutput`, custom 256 KiB AVIO) | Broad container compatibility (MKV, MP4, TS/M2TS, HTTP Range) already battle-tested. |
| **Video Decode & Encode (`libavcodec`)** | Unchanged (`VA-API`, `CUDA`/`NVDEC`+`NVENC`, `QSV`, `VideoToolbox`, `libx264`/`libx265`/`libsvtav1`) | Preserves mature H.264/HEVC/AV1 8-bit & 10-bit rate-control quality, VBV conformance, and `AV_CODEC_CAP_ENCODER_FLUSH` session reuse until Step 2 Vulkan Video reaches parity. |
| **GPU Frame Processing (Scale, Format, Color, HDR/DoVi, Deinterlace, Subtitle Burn-In)** | **Direct `libplacebo` (`crates/goby-placebo`)** | Eliminates `AVFilterGraph`, string-DSL assembly, `hwmap` reverse-derivation bugs, dual filtergraphs, and CPU subtitle round-trips. |
| **Pure-CPU Fallback (No Vulkan ICD)** | **Minimal isolated CPU path** (only on `runtime-slim` CPU-only nodes without a Vulkan device) | Keeps `runtime-slim` ~300 MB smaller (no Mesa LLVM `lavapipe`). Uses direct `libswscale` (or thin CPU-only `bwdif`/`zscale` helper) + existing `BitmapSubtitleBurner` / `libass` CPU blend strictly when `hw.pl_ctx.is_none()`. |

### 2.2 Deinterlacing Policy Without `AVFilterGraph`

`libplacebo` v7 (`<libplacebo/renderer.h>`) provides GPU compute deinterlacing directly inside `pl_renderer` via `pl_deinterlace_params`:

- **GPU hosts (AMD VA-API, Intel QSV/VA-API, NVIDIA CUDA)**:
  - Set `pl_render_params.deinterlace_params = &deint` with `algo = PL_DEINTERLACE_BWDIF` (or `PL_DEINTERLACE_YADIF` on low-power iGPUs) whenever `job.source_interlaced` is true and the decoded `AVFrame` carries `AV_FRAME_FLAG_INTERLACED` (`pl_frame.field` set to `PL_FIELD_TOP` / `PL_FIELD_BOTTOM` from `AV_FRAME_FLAG_TOP_FIELD_FIRST`).
  - `pl_renderer` maintains the temporal reference texture internally in VRAM, fusing deinterlacing + scaling + tone-mapping + subtitle compositing into the same Vulkan command buffer.
  - **Fixes AMD `gfx1150` interlaced zero-copy**: Because deinterlacing executes as a RADV compute shader rather than VA-API VPP (`deinterlace_vaapi`), AMD `gfx1150` no longer needs `hwdownload -> CPU bwdif -> hwupload` (`filters.rs:860-874`).
  - **Unlocks `CachedStreamSession` reuse for interlaced seeks**: Calling `pl_renderer_flush_cache(renderer)` on seek clears the temporal deinterlace history cleanly in microseconds, removing the `source_interlaced` exclusion from `StreamSessionKey::from_job` (`session.rs:62`) once verified.
- **CPU-only hosts (no Vulkan ICD)**:
  - Retain a narrow software `bwdif` fallback path exclusively when `hw.pl_ctx.is_none()` and `job.source_interlaced == true`.

### 2.3 Exact Passthrough Fast Path (Zero GPU Shader Overhead)

When a job requires **none** of: scaling (`target_w/h == frame_w/h`), pixel-format/bit-depth conversion (`src_sw_fmt == want_sw`), HDR tone-mapping, deinterlacing, or subtitle burn-in — and `decoded_hw` matches `encode_backend` — `pipeline.rs` forwards the decoded `AVFrame` **directly** from `avcodec_receive_frame` to `avcodec_send_frame` (replacing today's `"null"` `AVFilterGraph` with zero filter overhead).

---

## 3. Hardware Frame Zero-Copy Interop Matrix & `libplacebo/utils/libav.h` Evaluation

### 3.1 Debian Trixie Package & ABI Verification (`deploy/oci/Dockerfile`)

Both `deploy/oci/Dockerfile` and `deploy/oci/Dockerfile.worker` build and run on **`debian:trixie-slim`** shipping FFmpeg 7.1 (`libavformat61`, `libavcodec61`, `libavfilter10`, `libavutil59`, `libswresample5`).

- **Debian Trixie `libplacebo` version**: Debian Trixie ships **`libplacebo` 7.349.0** (`libplacebo-dev` at build time, runtime shared library `libplacebo349`, `PL_API_VER == 349`). Notably, `libplacebo349` is **already present transitively** in `runtime-slim` because Debian's `libavfilter10` links against it; installing `libplacebo-dev` in `helper-builder` and pinning `libplacebo349` explicitly in `runtime-slim` adds near-zero OCI image delta.
- **Subtitle & DRM build headers**:
  - `libass-dev` (build) / `libass9` (runtime, also already linked transitively by `libavfilter10`) provides direct `<ass/ass.h>` rendering without `libavfilter`.
  - `libvulkan-dev` and `libdrm-dev` (build-time headers only) expose Vulkan/DRM modifier constants needed when compiling the C interop shim. `libvulkan1` (~150 KB ICD loader) is already installed in `runtime-slim` (`deploy/oci/Dockerfile:89`).

### 3.2 Critical Evaluation: `libplacebo/utils/libav.h` vs Manual DMA-BUF Import

`libplacebo` 7.349.0 ships the header-only utility `<libplacebo/utils/libav.h>` (instantiated once via `#define PL_LIBAV_IMPLEMENTATION 1` inside a single C translation unit, `crates/goby-placebo/placebo_shims.c`). Evaluating it across **input mapping**, **output surface allocation**, and **vendor coverage** reveals a clear hybrid sweet spot:

| Concern | `<libplacebo/utils/libav.h>` Built-In Capability | Gaps / Pitfalls | Step-1 Design Choice |
| --- | --- | --- | --- |
| **Metadata & Side Data** (`pl_frame_from_avframe`, `pl_color_space_from_avframe`, `pl_color_repr_from_avframe`, `pl_map_avdovi_metadata`) | Extracts primaries, transfer, matrix, range, chroma location, HDR10 `mdcv`/`clli`, HDR10+ dynamic metadata, `AV_FRAME_DATA_DOVI_METADATA` (Profiles 5/7/8.1), and interlace field flags accurately across FFmpeg 7.1. | None; actively maintained by upstream `libplacebo` / `mpv`. | **Use directly** via thin C shim in `placebo_shims.c`. Eliminates all manual HDR/DoVi struct translation. |
| **Input Mapping: VA-API & DRM_PRIME** (`pl_map_avframe_ex` / `pl_unmap_avframe`) | Maps `AV_PIX_FMT_DRM_PRIME` via `VK_EXT_external_memory_dma_buf` + `VK_EXT_image_drm_format_modifier`; maps `AV_PIX_FMT_VAAPI` by deriving `AV_PIX_FMT_DRM_PRIME` (`av_hwframe_map` -> `vaExportSurfaceHandle`) and importing DMA-BUF FDs. | Exporting + importing DMA-BUF FDs on every frame adds minor `ioctl`/`vkCreateImage` overhead if uncached, though still far faster than `hwdownload`. | **Use `pl_map_avframe_ex` for Phase 1**, then add a **surface-ID -> `pl_tex` import cache** keyed by `(VASurfaceID, dec_frames_epoch)` in Phase 2 so the 32-surface decoder pool (`hw.rs:490`) imports each DMA-BUF once per stream instead of every frame. |
| **Input/Output Mapping: `AV_PIX_FMT_VULKAN` (`AVVkFrame`)** (`pl_map_avframe_ex`, `pl_vulkan_hold_ex` / `pl_vulkan_release_ex`) | Native zero-copy wrapping of `AVVkFrame` images with Vulkan timeline semaphore synchronization (`sem` / `sem_value`) and image layout transitions. | Requires `libplacebo` and `libavutil` to share the **same `VkDevice`** (`pl_vulkan_import`). | **Use directly** for NVIDIA CUDA (via `libavutil` derived `AV_PIX_FMT_VULKAN`) AND as the exact zero-copy path for **Step 2 (Vulkan Video)**. |
| **Input Mapping: Software `AVFrame`** (`pl_map_avframe_ex` / `pl_download_avframe`) | Uploads/downloads `YUV420P`, `NV12`, `P010LE`, `YUV420P10LE` planes into managed `pl_tex` arrays automatically. | None. | **Use directly** for SW decode -> GPU render and GPU render -> SW encode (`libx264`/`libx265`/`libsvtav1`). |
| **Output Target: VA-API / QSV Encoder Surfaces** | `pl_map_avframe_ex` supports read-only mapping of VA-API frames; FFmpeg's `vf_libplacebo` reverse-`hwmap` fails on AMD `gfx1150` because Vulkan allocates the image with an incompatible DRM modifier. | **Allocation ownership must be flipped**: VA-API must own the encoder `AVHWFramesContext` pool so the driver picks a VA-API-encodable DRM modifier. | **Custom `OutputSurfacePool` (explicit DMA-BUF target import)**: allocate `AV_PIX_FMT_VAAPI` `AVHWFramesContext` (`initial_pool_size = 8..16`), map each pooled surface once to `AV_PIX_FMT_DRM_PRIME` (`AV_HWFRAME_MAP_WRITE` / `vaExportSurfaceHandle`), and import its `VADRMPRIMESurfaceDescriptor` (FDs, planes, strides, offsets, `drm_format_modifier`) into a persistent `pl_tex` (`PL_HANDLE_DMA_BUF`, `renderable = true`, `storable = true`). |
| **NVIDIA CUDA (`AV_PIX_FMT_CUDA`)** | `pl_map_avframe_ex` does **not** directly accept `AV_PIX_FMT_CUDA` (`CUdeviceptr`). | Requires either `libavutil` CUDA <-> Vulkan derivation or direct `libcuda.so.1` external memory interop. | **Use Option A (Recommended)**: share `VkDevice` via `pl_vulkan_import` on `hw.vulkan_ctx` (already derived from CUDA in `hw.rs:380-398`), zero-copy `av_hwframe_map` `CUDA <-> VULKAN` (`VK_EXT_external_memory_opaque_fd` + `VK_KHR_external_semaphore_fd` inside `libavutil/hwcontext_vulkan.c`), then `pl_map_avframe_ex` on the `AVVkFrame`. Keep Option B (direct `cuImportExternalMemory` + `PL_HANDLE_FD`) documented as an escape hatch if any NVIDIA driver build rejects `av_hwframe_map`. |

#### Why Flipping VA-API Output Ownership Solves AMD `gfx1150`

In the legacy `AVFilterGraph` pipeline (`filters.rs:726-731`), `vf_libplacebo` allocates an `AV_PIX_FMT_VULKAN` image and asks `hwmap=derive_device=vaapi:reverse=1` to reverse-import it into VA-API. On Mesa RADV/radeonsi `gfx1150`, RADV selects a tiled/DCC DRM modifier that radeonsi VA-API VCN encode either rejects or misreads as blank/corrupted luma.

By flipping allocation ownership in `OutputSurfacePool`:
1. `av_hwframe_ctx_init` creates an `AV_PIX_FMT_VAAPI` pool (`NV12` or `P010LE`) directly on `hw.hw_device_ctx` (or `hw.vaapi_parent_ctx` for Intel QSV). The VA-API driver selects a DRM modifier guaranteed compatible with VCN / Intel Media encode.
2. Each surface is exported once via `av_hwframe_map(..., AV_PIX_FMT_DRM_PRIME, AV_HWFRAME_MAP_DIRECT)` (wrapping `vaExportSurfaceHandle` -> `VADRMPRIMESurfaceDescriptor`), yielding per-plane DMA-BUF FDs, offsets, pitches, and the exact `uint64_t drm_format_modifier`.
3. `goby-placebo` queries `pl_gpu` DRM modifier support (`VK_EXT_image_drm_format_modifier` format properties for `COLOR_ATTACHMENT_BIT` / `STORAGE_BIT`) and imports each plane into a writable `pl_tex` (`import_handle = PL_HANDLE_DMA_BUF`).
4. `pl_render_image` renders Y and UV planes directly into the VA-API surface and calls `pl_gpu_finish` (or exports a `sync_file` / implicit DMA-BUF fence via `pl_tex_export` / `DMA_BUF_IOCTL_SYNC`) before submitting the `AV_PIX_FMT_VAAPI` `AVFrame` to `avcodec_send_frame`.
5. **Deterministic safety net**: Startup still executes a 1-frame 64x64 direct-`libplacebo` micro-probe verified by `is_non_blank_luma` (`hw.rs:922-925`). If a driver reports a non-renderable modifier (e.g., compressed-only VCN tiling where RADV cannot render directly), `OutputSurfacePool` tries linear-modifier VA-API allocation (`VA_SURFACE_ATTRIB_USAGE_HINT_EXPORT`) first, and only falls back to staged `pl_download_avframe` -> `av_hwframe_transfer_data` if both fail — never silently producing blank frames.

### 3.3 Complete Multi-Vendor Zero-Copy Interop Matrix

| Platform / Backend | Decode Output (`AVFrame`) | Input -> `libplacebo` (`pl_frame`) | `libplacebo` -> Encode Input (`AVFrame`) | Encode Context | Zero-Copy End-to-End? |
| --- | --- | --- | --- | --- | --- |
| **AMD VA-API (Mesa RADV + radeonsi)** | `AV_PIX_FMT_VAAPI` (32-surface cached pool) | Cached `VAAPI -> DRM_PRIME` DMA-BUF import (`pl_tex`) | `OutputSurfacePool` (`VAAPI`-allocated DMA-BUF target `pl_tex`) | `h264_vaapi`, `hevc_vaapi`, `av1_vaapi` | **Yes** (including `gfx1150` once modifier probe passes; linear/staged fallback guarded by `is_non_blank_luma`) |
| **Intel QSV / VA-API (Mesa ANV + `intel-media-va-driver`)** | `AV_PIX_FMT_QSV` (or `AV_PIX_FMT_VAAPI`) | `QSV -> VAAPI` (`vaapi_parent_ctx`, handle alias) -> `DRM_PRIME` DMA-BUF import | `OutputSurfacePool` (`VAAPI` DMA-BUF target) -> `av_hwframe_map` to `AV_PIX_FMT_QSV` | `h264_qsv`, `hevc_qsv`, `av1_qsv` (with `low_power=1`) | **Yes** (retires today's QSV `hwdownload`/`hwupload` round-trip in `filters.rs:747-764`) |
| **NVIDIA CUDA (NVDEC + NVENC)** | `AV_PIX_FMT_CUDA` | `av_hwframe_map` -> `AV_PIX_FMT_VULKAN` (`AVVkFrame` via shared `VkDevice` from `pl_vulkan_import`) -> `pl_map_avframe_ex` | Render into mapped `AV_PIX_FMT_VULKAN` target derived from NVENC `AV_PIX_FMT_CUDA` `AVHWFramesContext` -> pass `AV_PIX_FMT_CUDA` to NVENC | `h264_nvenc`, `hevc_nvenc`, `av1_nvenc` | **Yes** (retires today's CUDA `hwdownload` round-trip for DoVi/Vulkan HDR in `filters.rs:765-780`, and unifies `tonemap_cuda` + `scale_cuda` + `yadif_cuda` + subtitles) |
| **SW Decode -> HW Encode** (e.g., unsupported HW codec) | `YUV420P` / `YUV420P10LE` / `NV12` / `P010LE` | `pl_map_avframe_ex` (single host -> VRAM upload) | Vendor zero-copy `OutputSurfacePool` above | VA-API / NVENC / QSV | **Half-zero-copy** (1 upload only; no round-trip) |
| **HW Decode -> SW Encode** (`libx264` / `libx265` / `libsvtav1`) | `VAAPI` / `QSV` / `CUDA` | Vendor zero-copy import above | `pl_download_avframe` -> CPU `YUV420P` / `YUV420P10LE` | `libx264`, `libx265`, `libsvtav1` | **Half-zero-copy** (1 download only; GPU handles deinterlace, scale, HDR, subtitles) |
| **Apple VideoToolbox (macOS dev only)** | `AV_PIX_FMT_VIDEOTOOLBOX` | Download `NV12`/`P010LE` -> `pl_map_avframe_ex` (MoltenVK) or CPU fallback | `pl_download_avframe` -> `NV12`/`P010LE` | `h264_videotoolbox`, `hevc_videotoolbox` | Dev-only fallback (not a Linux OCI production target) |
| **Pure CPU (`runtime-slim`, no Vulkan ICD)** | CPU YUV | **Bypass `goby-placebo`** (`hw.pl_ctx.is_none()`) | Direct CPU path (`swscale` / CPU fallback + existing subtitle blend) | `libx264`, `libx265`, `libsvtav1` | N/A (CPU-only) |

---

## 4. Unified GPU Operations Inside One `pl_renderer` Pass

Every processed video frame executes a single `pl_render_image(renderer, &src_frame, &dst_frame, &render_params)` call, collapsing up to seven legacy filter nodes into one fused Vulkan render pipeline.

### 4.1 Scaling, Sample Aspect Ratio (SAR), and Crop

- Populate `src_frame.crop` (`pl_rect2df`) from `AVFrame.{crop_left, crop_top, crop_right, crop_bottom}` and `dst_frame.crop` from `(target_width, target_height)` while respecting `AVFrame.sample_aspect_ratio` (normalizing anamorphic DVD/Blu-ray sources to square pixels `1:1` when scaling, matching existing `VideoEncPipe` behavior).
- Configure `pl_render_params` filter presets by lane/concurrency profile:
  - **Default interactive transcode**: `upscaler = &pl_filter_spline36`, `downscaler = &pl_filter_hermite` (or `pl_filter_mitchell` / `pl_filter_lanczos` when `target_height >= 1080`), with `antiringing_strength = 0.0` and `skip_anti_aliasing = false` for clean downscaling without ringing.
  - **High-concurrency / fast preset** (configurable via `GOBY_PLACEBO_PRESET=fast|balanced|quality`): `pl_render_fast_params` (`pl_filter_bilinear` / fast linear) to maximize concurrent 4K stream density when GPU shader utilization becomes the bottleneck.

### 4.2 HDR10, HLG, Dolby Vision (P5 / P7 / P8.1) & `PreserveHDR`

- **Input color & dynamic metadata**: `pl_frame_from_avframe` + `pl_map_avdovi_metadata` automatically populate `src_frame.color` (`BT.2020`, `PQ` / `HLG`, `mdcv` / `clli` luminance bounds, HDR10+ per-frame peaks) and `src_frame.repr.dovi` (`pl_dovi_metadata` for Dolby Vision Profiles 5, 7, and 8.1). Because FFmpeg 7.1's HEVC/AV1 bitstream parsers attach `AV_FRAME_DATA_DOVI_METADATA` onto hardware-decoded frames, Dolby Vision streams can decode in hardware whenever the GPU supports 10-bit HEVC/AV1 decode — eliminating unnecessary software 4K HEVC decoding.
- **HDR -> SDR tone-mapping (`!preserve_hdr`)**:
  - Target `dst_frame.color = pl_color_space_bt709`, `dst_frame.repr = { sys: PL_COLOR_SYSTEM_BT_709, levels: PL_COLOR_LEVELS_LIMITED, bits: 8|10 }`.
  - `pl_color_map_params`: `tone_mapping_function = &pl_tone_map_bt2390`, `gamut_mapping = &pl_gamut_map_perceptual` (or `pl_gamut_map_softclip`), `tone_constants` defaults.
  - `pl_peak_detect_params`: `smoothing_period = 20.0`, `scene_threshold_low = 1.0`, `scene_threshold_high = 3.0` (exact parity with `LIBPLACEBO_PEAK_DETECT_OPTS` in `filters.rs:187-188`). Calling `pl_renderer_flush_cache` on seek resets the peak-detection rolling buffer so post-seek scenes never inherit stale peak brightness from pre-seek scenes.
  - **Direct side-data stripping**: Replace the five `HDR_SIDEDATA_STRIP` filter nodes (`filters.rs:156-160`) with a 6-line Rust helper calling `av_frame_remove_side_data` on the output `AVFrame` for `MASTERING_DISPLAY_METADATA`, `CONTENT_LIGHT_LEVEL`, `DYNAMIC_HDR_PLUS`, `DOVI_RPU_BUFFER`, and `DOVI_METADATA`, plus `pl_avframe_set_color` to stamp BT.709 MPEG VUI fields cleanly.
- **HDR Passthrough (`PreserveHDR`)**:
  - Target `dst_frame.color` keeps `BT.2020` + `PQ` (`SMPTE2084`) or `HLG` (`ARIB_STD_B67`) with 10-bit `P010LE` (`dst_depth = 10`).
  - `pl_render_image` scales in linear HDR light and composites SDR subtitle overlays calibrated to reference white (`203 nits` via `pl_overlay.color = pl_color_space_srgb`), preventing blown-out 10,000-nit subtitles while `copy_hdr_static_side_data` (`encoder.rs:68-135`) forwards `mdcv` and `clli` to the output stream.

### 4.3 GPU Subtitle Compositing (`pl_overlay` / `pl_overlay_part`)

Both bitmap and text subtitle burn-in move completely into `dst_frame.overlays` inside the single `pl_render_image` pass — keeping `want_hw_decode = true`, deleting `HdrTonemapPreBlend` (`pipeline.rs:457-559`), and making subtitle-burned streams eligible for `CachedStreamSession` reuse across seeks.

#### A. PGS / VobSub / DVBSub Bitmap Subtitles (`PL_OVERLAY_NORMAL`)

- Retain `BitmapSubtitleBurner`'s `libavcodec` `avcodec_decode_subtitle2` + palette decoding (`decode_palette_bitmap`, `bitmap_sub.rs:466-501`) and cue timing (`ActiveCue::is_active_at`, `bitmap_sub.rs:52-54`).
- Assign each newly decoded `ActiveCue` a monotonic `cue_id: u64`.
- On the GPU path (`GpuBitmapOverlayCache`):
  - Only when `cue_id` changes (typically once every 2–5 seconds, **< 1% of video frames**), upload each `DecodedBitmapRect`'s `RGBA8` buffer into a pooled `PL_FMT_UNORM` 4-channel `pl_tex` (or pack multiple rects into one dynamic `RGBA8` atlas texture).
  - Map each rect from `(cue.canvas_w, cue.canvas_h)` to `(target_w, target_h)` as a `pl_overlay_part` (`src`, `dst`) attached to a `pl_overlay` with `mode = PL_OVERLAY_NORMAL`, `repr.alpha = PL_ALPHA_INDEPENDENT`, `color = pl_color_space_srgb`.
  - GPU bilinear/bicubic sampling replaces the scalar nearest-neighbor CPU loops (`bitmap_sub.rs:677-887`), improving visual sharpness on scaled DVD VobSub / 1080p PGS -> 4K or 720p outputs while cutting CPU burn-in overhead to near zero.

#### B. ASS / SRT Text Subtitles via Direct `libass` (`PL_OVERLAY_MONOCHROME`)

- Replace FFmpeg's `subtitles=filename='...':fontsdir='...'` filter string (`filters.rs:174-185`) with direct `<ass/ass.h>` calls encapsulated in `goby-placebo`:
  1. Initialize `ASS_Library` + `ASS_Renderer` once per job (or cached per `CachedStreamSession` with `ass_set_fonts_dir` pointed at `job.burn_subtitle_fonts_dir` and `ass_set_frame_size(target_w, target_h)`).
  2. For `.srt` / `.vtt` inputs, convert or load via `libavcodec` subtitle decoder (`AV_CODEC_ID_SUBRIP`/`WEBVTT` -> ASS dialogue events via `ass_process_chunk`) or `ass_read_file` for `.ass`/`.ssa` files — matching FFmpeg `vf_subtitles`'s exact behavior without invoking `libavfilter`.
  3. On each video frame at `frame_ms = frame_us / 1000`, call `ass_render_frame(renderer, track, frame_ms, &detect_change)`:
     - If `detect_change == 0`: **zero CPU rasterization, zero GPU upload** — simply reuse the already-uploaded `R8` glyph atlas `pl_tex` and `Vec<pl_overlay_part>`!
     - If `detect_change != 0`: row-pack the linked list of `ASS_Image` 8-bit alpha bitmaps into a reusable `R8` (`1-channel UNORM`) `pl_tex` atlas (growing geometrically to avoid per-frame reallocations), and emit one `pl_overlay_part` per `ASS_Image` with `src` (atlas rect), `dst` (`[dst_x, dst_y, dst_x + w, dst_y + h]`), and linear/sRGB RGBA tint derived from `img->color` (`0xRRGGBBAA` where `alpha = (255 - (color & 0xFF)) / 255.0`).
     - Attach a single `pl_overlay` with `mode = PL_OVERLAY_MONOCHROME`, `repr.alpha = PL_ALPHA_INDEPENDENT`, `color = pl_color_space_srgb`.
  4. On seek inside a warm `CachedStreamSession`, `ass_render_frame` is purely a function of timestamp `frame_ms` — requiring zero teardown or re-parsing of the `.ass` file or font cache!

### 4.4 Persistent On-Disk `pl_cache`

- During `PersistentHwState::init`, construct a `pl_cache` (`pl_cache_create`, `max_object_size = 4 MiB`, `max_total_size = 64 MiB`), attach it to `pl_gpu` via `pl_gpu_set_cache(gpu, cache)`, and load `{GOBY_GPU_CACHE_DIR}/pl_cache.{fingerprint}.bin` via `pl_cache_load_ex` (keyed by the existing driver/PCI/libav fingerprint in `hw.rs:808-844` extended with `PL_API_VER`).
- Flush the cache atomically (`pl_cache_save_ex` -> write `.tmp.<pid>` -> `rename`) at the end of `--warmup`, on `on_idle()` when dirty (`cache_dirty` flag), and on graceful helper shutdown.
- `warmup_gpu_caches` (`hw.rs:1525-1553`) pre-renders representative 64x64 passes (SDR scale, HDR10 BT.2390 + peak detect, DoVi P5, BWDIF deinterlace, RGBA + MONOCHROME overlay) directly through `PlFrameProcessor`, populating `pl_cache.{fingerprint}.bin` before the first user hits play.

---

## 5. Crate, FFI & State Lifecycle Design

### 5.1 Workspace Architecture (12-Member Cargo Workspace)

Add one new library crate **`crates/goby-placebo`** to `cmd/goby-gpu-helper/Cargo.toml`:

```
cmd/goby-gpu-helper/
├── crates/
│   ├── goby-helper-wire/    # Unchanged
│   ├── goby-mediaframe/     # Unchanged (#![forbid(unsafe_code)])
│   ├── goby-index/          # Unchanged (#![forbid(unsafe_code)])
│   ├── goby-libav/          # Unchanged (Step 1 Phase 4 can drop libavfilter from goby-gpu-helper link)
│   ├── goby-placebo/        # NEW: safe Rust wrapper over libplacebo (+ optional libass) + C interop shim
│   │   ├── build.rs         # pkg-config(libplacebo, libass, libavutil) + clang shim + bindgen CLI
│   │   ├── wrapper.h        # <libplacebo/{log,vulkan,gpu,cache,renderer,utils/libav}.h>, <ass/ass.h>
│   │   ├── placebo_shims.c  # #define PL_LIBAV_IMPLEMENTATION 1 + inline/macro C11 wrappers
│   │   └── src/
│   │       ├── lib.rs       # Public safe API: PlGpuContext, PlFrameProcessor, RenderRequest
│   │       ├── device.rs    # PlLog, PlVulkan (import/create), PlCache disk load/save
│   │       ├── interop.rs   # Input AvFrame map/cache (VAAPI/QSV DMA-BUF, CUDA AVVkFrame, SW)
│   │       ├── pool.rs      # OutputSurfacePool (VAAPI/QSV/CUDA pooled encoder targets)
│   │       ├── overlay.rs   # GpuBitmapOverlayCache (PGS/VobSub) + AssOverlayAtlas (libass)
│   │       └── probe.rs     # Direct 1-frame 64x64 micro-probe & shader warmup
│   ├── goby-audio/          # Unchanged
│   ├── goby-video/          # Depends on goby-placebo; retires GPU AVFilterGraph paths
│   ├── goby-cpu-jobs/       # Unchanged (ZERO libplacebo / Vulkan dependency)
│   └── goby-font-subset/    # Unchanged (ZERO libplacebo / libav* dependency)
└── bins/
    ├── goby-gpu-helper/     # Links goby-video -> goby-placebo
    ├── goby-cpu-helper/     # Unchanged (zero GPU/Vulkan libs)
    └── goby-font-helper/    # Unchanged (zero GPU/Vulkan/libav libs)
```

- **Build consistency**: `crates/goby-placebo/build.rs` mirrors `crates/goby-libav/build.rs` (`pkg-config` + `clang -O2 -std=c11 -Wall -Wextra -Werror -fPIC` compiling `placebo_shims.c` into `libplacebo_shims.a` + `bindgen` CLI with strict `--allowlist-function`, `--allowlist-type`, `--allowlist-var` filters). Zero new Rust crates from crates.io are required, preserving `--locked` offline builds and minimal binary size.
- **Strict isolation**: Neither `goby-cpu-helper`, `goby-font-helper`, `goby-search`, nor the Go `goby`/`goby-worker` binaries gain any `libplacebo`, Vulkan, or `libass` dependency.

### 5.2 `PersistentHwState` & `VideoEncPipe` Simplification

Replacing `CachedVideoGraph` with a persistent `PlGpuContext` collapses state management dramatically:

| Concept | Legacy `AVFilterGraph` (`hw.rs` / `encoder.rs`) | Direct `libplacebo` (`goby-placebo`) |
| --- | --- | --- |
| **Per-stream cache key** | `VideoGraphKey`: **22 fields** (`hw.rs:54-77`) | `OutputPoolKey`: **4 fields** (`hw_type`, `sw_fmt`, `width`, `height`) |
| **Resident GPU processor** | 1 `AVFilterGraph` per stream (rebuilt on any of 22 field mismatches, interlaced, or subtitles) | 1 process-wide **`PlGpuContext`** (`pl_log` + `pl_vulkan` + `pl_cache` + `pl_renderer`) reused across **all** streams, codecs, resolutions, HDR modes, and subtitles |
| **Seek reset** | PTS offset rewriting (`pts_offset`), `i64::MAX/4` guard, 32-frame `buffersink` drain loop, `dec_frames_epoch` tracking | Single call: **`pl_renderer_flush_cache(renderer)`** (clears peak-detect & deinterlace temporal buffers) |
| **Frame execution** | Asynchronous push/pull (`buffersrc_add_frame` + `while buffersink_get_frame`) | Synchronous 1-call **`processor.render(&in_frame, &mut out_frame, &req)`** |
| **Subtitle burn-in** | 2 filtergraphs (`HdrTonemapPreBlend` + `VideoEncPipe`) + SW decode + CPU YUV blend | Attached `OverlayList` passed into the same `processor.render(...)` call |

#### Safe Rust `Drop` Ordering Invariant

`PersistentHwState` (`hw.rs:124-139`) preserves strict top-to-bottom Rust field drop ordering so every `libplacebo` and `libav*` child resource is destroyed **before** the Vulkan / VA-API / CUDA device it borrows:

1. `cached_stream: RefCell<Option<CachedStreamSession>>` (encoders, decoders, `AssOverlayAtlas`, `GpuBitmapOverlayCache`, `AvFormatInput`)
2. `audio_cache: AudioSessionCache`
3. `pl_output_pool: RefCell<Option<OutputSurfacePool>>` (pooled `pl_tex` render targets + `AVHWFramesContext` refs)
4. `pl_input_tex_cache: RefCell<InputTexCache>` (cached DMA-BUF input `pl_tex` imports tied to decoder pool)
5. `cached_dec_hw_frames: RefCell<Option<CachedDecHwFrames>>` (32-surface VA-API decoder pool)
6. `pl_ctx: Option<PlGpuContext>` (`pl_renderer` -> `pl_cache` flush & destroy -> `pl_vulkan` -> `pl_log`)
7. `vulkan_ctx: Option<AvBufferRef>` (borrowed by `pl_vulkan_import` — MUST outlive `pl_ctx`!)
8. `hw_device_ctx: Option<AvBufferRef>` (`VAAPI` / `CUDA` / `QSV`)
9. `vaapi_parent_ctx: Option<AvBufferRef>` (drops last)

### 5.3 OCI Image Updates (`deploy/oci/Dockerfile` & `Dockerfile.worker`)

- **`helper-builder` stage**: add `libplacebo-dev`, `libass-dev`, `libvulkan-dev`, `libdrm-dev` to `apt-get install`.
- **`runtime-slim` stage**: explicitly pin `libplacebo349` and `libass9` (already transitively pulled by `libavfilter10`; explicit pinning documents runtime ownership and prepares for eventually dropping `libavfilter10` from `goby-gpu-helper`).
- **`runtime-gpu` stage**: unchanged (`libva2`, `libva-drm2`, `libvulkan1`, `mesa-va-drivers`, `mesa-vulkan-drivers`, optional Intel QSV packages).

---

## 6. Phased Rollout, Verification Gates & Step-2 Path to Native Vulkan Video

### 6.1 Phased Implementation Plan

To ensure zero regressions during delivery, rollout proceeds in four verifiable phases behind an environment toggle (`GOBY_VIDEO_PIPELINE=placebo|avfilter`, defaulting to `avfilter` during Phases 1–3 and flipping to `placebo` in Phase 4 before removing legacy GPU `AVFilterGraph` code):

| Phase | Deliverables | Key Risk Retired |
| --- | --- | --- |
| **Phase 1: `goby-placebo` Foundation + VA-API & QSV Zero-Copy** | Add `crates/goby-placebo` (`build.rs`, `placebo_shims.c` with `PL_LIBAV_IMPLEMENTATION`, `PlGpuContext`, `OutputSurfacePool`). Implement SDR scaling/format conversion (`P010LE -> NV12`), HDR10/HLG/DoVi BT.2390 tone-mapping (`pl_peak_detect_params`), `PreserveHDR` scaling, and VA-API/QSV DMA-BUF zero-copy output targets with startup `is_non_blank_luma` micro-probe. | Proves flipped VA-API surface ownership eliminates AMD `gfx1150` reverse-`hwmap` failures and QSV `hwdownload`/`hwupload` round-trips. |
| **Phase 2: NVIDIA CUDA Interop, GPU Compute Deinterlace & Disk `pl_cache`** | Wire `pl_vulkan_import` on `hw.vulkan_ctx` + `AV_PIX_FMT_CUDA <-> AV_PIX_FMT_VULKAN` zero-copy mapping for NVDEC/NVENC. Enable `PL_DEINTERLACE_BWDIF` / `PL_DEINTERLACE_YADIF` + `pl_renderer_flush_cache` on seek. Add `pl_cache.{fingerprint}.bin` load/save and multi-pass `--warmup`. Add `(VASurfaceID, epoch)` input `pl_tex` cache. | Unifies all 3 Linux GPU vendors (AMD, Intel, NVIDIA) on one code path and unlocks interlaced `CachedStreamSession` reuse. |
| **Phase 3: Unified GPU Subtitle Compositing (PGS/VobSub + Direct `libass`)** | Add `GpuBitmapOverlayCache` (`PL_OVERLAY_NORMAL`) and `AssOverlayAtlas` (`libass` + `PL_OVERLAY_MONOCHROME`, `detect_change` skip). Re-enable `want_hw_decode = true` for bitmap burn-in, delete `HdrTonemapPreBlend`, add HDR-aware 203-nit subtitle compositing for `PreserveHDR`, and enable `CachedStreamSession` reuse for burned-subtitle seeks. | Eliminates 4K SW decode fallback, dual filtergraphs, CPU alpha-blending loops, and subtitle seek rebuild penalties. |
| **Phase 4: Default Cutover & Legacy `AVFilterGraph` Retirement** | Flip default to direct `libplacebo`. Delete `CachedVideoGraph` (26 fields), `VideoGraphKey` (22 fields), `build_filter_descr_ex` GPU branches, `configure_filter_graph` node-patching, `vaapi_vulkan_reverse_hwmap` wire plumbing, and `HdrTonemapPreBlend`. Retain only a minimal CPU-only fallback for non-Vulkan hosts. Update `ProbeFilterCap` (`hw.rs:676-693`) to report direct `libplacebo` capabilities cleanly. | Realizes full LOC reduction (~2,000+ net LOC removed from `crates/goby-video`) and single-path maintainability. |

### 6.2 Permanent Verification & Performance Gates

Every phase must pass four verification gates using **strictly local synthetic fixtures** (zero NAS mount access, zero PVE host GPU stress testing):

1. **Architecture & Build Gate (`./scripts/verify-arch.sh` + Rust workspace `cargo test`)**:
   - All 12 workspace crates compile cleanly with `cargo build --release --locked` inside `debian:trixie-slim`.
   - `goby-cpu-helper` and `goby-font-helper` verify zero linkage to `libplacebo` / `libvulkan` / `libass` via `ldd`.
   - `CGO_ENABLED=0` Go binaries and `internal/archlint` remain 100% green.
2. **Media Quality & A/V Sync Regression Gate (`cmd/goby/media_quality_gate_test.go`)**:
   - **SSIM & PSNR parity**: Direct `libplacebo` SDR scale and HDR10/HLG/DoVi -> BT.709 tone-mapped outputs must match or exceed existing `media_quality_gate_test.go` SSIM/PSNR thresholds with zero clipping, gamut inversion, or blank-luma regressions.
   - **Deterministic closed-GOP & A/V sync**: Keyframes land on exact `grid_duration_ms` boundaries, 250ms first-chunk TTFS framing (`resolve_first_chunk_duration_ms`) stays intact, and A/V drift remains `< 1 frame`.
3. **Expanded Multi-Vendor GPU Matrix E2E (`cmd/goby-worker/gpu_matrix_e2e_test.go`)**:
   - Retain all 7 existing cases (`TestMultiVendorGPUMatrixE2E`) across AMD VA-API (including `gfx1150`), Intel QSV/VA-API, and NVIDIA CUDA/NVENC, and add:
     - **Case 8**: 4K HDR10 + PGS bitmap subtitle burn-in -> 1080p SDR (verifying HW decode active, zero `HdrTonemapPreBlend`, non-blank subtitle pixels in BT.709 range).
     - **Case 9**: Dolby Vision Profile 5 (`IPTPQc2`) -> 1080p SDR (verifying zero green/magenta chroma corruption).
     - **Case 10**: 1080i interlaced + consecutive seeks (verifying `PL_DEINTERLACE_BWDIF` zero-copy and `CachedStreamSession` reuse with zero stale tail frames).
     - **Case 11**: `PreserveHDR` 10-bit HEVC + ASS/PGS subtitle burn-in (verifying BT.2020 + PQ + `mdcv`/`clli` preserved and subtitle luma bounded near SDR reference white).
4. **Core Performance Targets (Aligned with CPU > Memory Priority)**:
   - **Consecutive seek TTFS**: `<=` current `CachedStreamSession` baseline on progressive streams, and **`>= 40%` TTFS reduction** on interlaced and subtitle-burned streams (via session reuse + zero filtergraph rebuild).
   - **4K HDR10 + PGS/ASS burn-in CPU utilization**: **`>= 60%` CPU reduction** on GPU hosts (eliminating SW 4K HEVC decode, dual filtergraphs, and CPU YUV alpha-blending).
   - **Cold helper first-HDR-frame latency**: **`>= 50%` reduction** when warm `pl_cache.{fingerprint}.bin` is present on disk.

### 6.3 Step-2 Forward Path: Native Vulkan Video Decode & Encode

Step 1 deliberately positions `PlGpuContext` (`VkDevice` + `pl_vulkan` + `pl_renderer`) as the stable center of `goby-video`, with `AV_PIX_FMT_VULKAN` (`AVVkFrame` + timeline `VkSemaphore`) already wired as a first-class input/output surface type.

```mermaid
flowchart LR
  subgraph Step1["Step 1 (This RFC)"]
    D1["libavcodec Decode\nVA-API / NVDEC / QSV"] -->|"DMA-BUF / AVVkFrame"| P1["Direct libplacebo\npl_renderer (VkDevice)"]
    P1 -->|"DMA-BUF / AVVkFrame"| E1["libavcodec Encode\nVA-API / NVENC / QSV"]
  end

  subgraph Step2["Step 2 (Future — Zero Changes to goby-placebo)"]
    D2["Vulkan Video Decode\nVK_KHR_video_decode_*"] -->|"Native VkImage + Timeline Sem"| P2["Direct libplacebo\npl_renderer (Same VkDevice)"]
    P2 -->|"Native VkImage + Timeline Sem"| E2["Vulkan Video Encode\nVK_KHR_video_encode_*"]
  end
```

#### Why Step 2 Is Deferred Today

- **Encoder rate-control & 10-bit maturity**: `VK_KHR_video_encode_h265` (Main10) and `VK_KHR_video_encode_av1` across Mesa RADV, Mesa ANV, and NVIDIA Linux drivers do not yet uniformly match `vaapi`/`nvenc`/`qsv` VBV rate-control quality, deterministic closed-GOP IDR enforcement, or 10-bit HDR metadata signaling.
- **Codec tail**: Legacy codecs (MPEG-2, VP9 10-bit, VC-1) and software fallback encoders (`libx264`, `libx265`, `libsvtav1`) still depend on `libavcodec`.

#### Explicit Step-2 Go / No-Go Graduation Criteria

Step 2 (enabling `h264_vulkan` / `hevc_vulkan` / `av1_vulkan` via `libavcodec` or a native Rust Vulkan Video backend) will be promoted to default **only when all four criteria pass on target Debian OCI runtimes**:

1. **Driver & Codec Coverage**: Stable `VK_KHR_video_decode_{h264,h265,av1}` (8/10-bit) and `VK_KHR_video_encode_{h264,h265,av1}` (8/10-bit) ship out of the box in Mesa RADV, Mesa ANV, and NVIDIA Linux drivers without experimental flags.
2. **Quality & GOP Parity**: Vulkan Video encoders pass `media_quality_gate_test.go` within `<= 0.5 dB` PSNR and `<= 0.005` SSIM of `vaapi`/`nvenc`/`qsv` at identical target bitrates, with 100% deterministic closed-GOP IDR placement on `grid_duration_ms` boundaries.
3. **Throughput & Stability**: Concurrent 4K HDR10 -> 1080p SDR stream density and continuous-seek TTFS match or exceed Step 1 with zero driver hangs across all 11 GPU matrix E2E cases.
4. **Zero `goby-placebo` Rewrite**: Switching an endpoint from VA-API/CUDA/QSV to Vulkan Video requires **zero changes inside `crates/goby-placebo`**, reusing the exact `AV_PIX_FMT_VULKAN` (`pl_vulkan_hold_ex` / `pl_vulkan_release_ex`) interop path delivered in Step 1.
