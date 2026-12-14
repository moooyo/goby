# Goby Architecture Specification (RFC v5.0): Zero-Trigger Truth, Modular Media Workspace, Multi-Backend Storage & Multi-Vendor GPU Hardening

- **Title**: Zero-Trigger Transactional Truth, Modular 3-Binary Rust Media Workspace, Multi-Backend Storage & Multi-Vendor GPU/Dolby Vision Hardening
- **Status**: Implemented — Waves 1–3 & Post-v5.0 First-Principles Simplification Delivered on `main` (Supersedes RFC v4.0)
- **Date**: 2026-12-14
- **Related**:
  - [Hot-Plane / Cold-Origin Decoupling Specification](rfc-cold-origin-decoupling.md)
  - [First-Principles Consolidation Specification (RFC v4.0)](rfc-v4-first-principles-consolidation.md)
  - [Orthogonal Convergence Specification (RFC v3.0)](rfc-v3-orthogonal-convergence.md)
  - [Clean-Room Architecture Specification (RFC v2.0)](clean-room-architecture-rfc.md)
  - [Unified 32-Byte Media Framing Protocol (`mediaframe.v1`)](rfc-mediaframe-v1.md)
  - [Embedded Node-Local Rust Tantivy Search & Facet Offload](rfc-tantivy-search.md)
  - [Clean-Room PostgreSQL 17 & Scale Benchmarks](../benchmarks/clean-room-scale-benchmark.md)
- **Foundational Premise**: Goby is pre-GA with zero legacy compatibility debt. RFC v4.0 (`4d832580`–`59de504b`) and the `cmd/goby` composition-root diet (`819b45e7`–`b8b55ffc`, shrinking `cmd/goby` from 10,233 to 1,899 non-test LOC locked by `internal/archlint`) established strong synthetic-benchmark performance on local ext4 storage and single-vendor AMD VA-API/Vulkan hardware. RFC v5.0 hardens Goby for hostile real-world deployments: high-latency NAS and cloud object storage (POSIX / S3 / WebDAV), zero-trigger PostgreSQL 17 write scalability, strictly isolated modular Rust helper binaries, and production-grade multi-vendor GPU (AMD / Intel QSV / NVIDIA CUDA / Apple VideoToolbox) and Dolby Vision fidelity. Performance priority remains **CPU & throughput headroom > memory overhead**.

---

## 1. Context & First-Principles Re-Examination

Moving from single-host local-SSD benchmarks to real production media libraries exposes four structural failure classes that RFC v4.0 did not close:

1. **NAS & Cloud I/O Amplification**: Sampling 4K MKV reorder depth by reading full block payloads pulled ~256 MiB of random reads per file; POSIX directory scans ran `root.Stat` on every non-media file; concurrent library scans lacked a global semaphore; SMB/NFS/S3 mtime jitter triggered false rescans; and remote storage backends (S3, WebDAV) had no unified block-aligned read-ahead cache or seekable Rust range path (hitting 16 MiB `probe` and 32 MiB `build_index` stdin pipe limits).
2. **PostgreSQL Trigger Tax & Lock Amplification**: Thirty-one `CREATE TRIGGER` hooks and 17 PL/pgSQL functions on `0001_baseline.sql` ran per-row `search_outbox` inserts, tag lowercasing, and mid-transaction `library_item_counts` updates — turning a single 512-episode ingest transaction into 3,132+ trigger-generated outbox rows and prolonged counter row locks.
3. **Monolithic Rust Helper & Latency Interference**: A single `goby-gpu-helper` binary compiled GPU `libav*`, CPU batch jobs, and HarfBuzz/WOFF2 font subsetting together, forcing `Dockerfile.worker` to ship unused subsystems and letting background `probe`/`build_index`/`extract_subs` jobs compete with interactive thumbnailing and ASS font subsetting.
4. **Multi-Vendor GPU, HDR/DoVi & Remux Edge Cases**: Subtitle burn-in ran before or bypassed HDR/DoVi tone-mapping; same-resolution 10-bit `P010LE -> 8-bit NV12` hardware paths emitted `"null"` passthrough; interlaced worker matching excluded NVIDIA/QSV; MP4 `elst` negative edit shifts produced `83.33ms` A/V start drift on `libx264` 2-B-frame B-pyramid files; and Dolby Vision lacked fine-grained profile (`P5` vs `P7`/`P8.1` BL compatibility) probing and multi-vendor GPU quirk gating.

### Empirically Tested & Rejected Architectural Hypotheses

Before committing to Waves 1–3, two tempting alternatives were evaluated against Goby's invariants and **explicitly rejected**:

| Rejected Hypothesis | Empirical & Structural Failure Mode | Adopted RFC v5.0 Solution |
| --- | --- | --- |
| **PostgreSQL Logical Replication (`pgoutput` WAL CDC) for `search_outbox`** | (1) Incompatible with PgBouncer transaction pooling and restricted managed PostgreSQL tiers lacking `REPLICATION` / `wal_level=logical`; (2) replication slots risk unbounded WAL retention bloat when ephemeral HA pods restart or scale down; (3) **4-layer `DELETE` reverse-lookup gap** — deleting a row in `media_assets`, `media_streams`, `playable_segments`, or `item_entities` loses the foreign-key join path needed to resolve parent `catalog_items.id` from WAL tuples alone. | **Application-Boundary Coalesced Array Outbox** (`internal/platform/pg/outbox.go`): `search_outbox` stores deduplicated `item_ids BIGINT[]` inside the same business transaction (`RecordSearchOutboxTx`), cutting 512-episode ingest outbox writes from **3,132+ rows to 1 row**, locked by `TestOutboxWriteBoundaryAndZeroTriggersGuardrail`. |
| **Per-Frame MKV Offsets in `goby.idx.v3` or Rust-IPC Tier 1 Remux** | (1) Persisting per-frame byte offsets for a 50 GiB 4K remux (~1.2M video+audio frames) requires full-file scanning during ingest/cold-start and bloats `goby.idx` blobs **50–100×**; (2) moving Tier 1 Remux over Rust IPC discards pure-Go zero-copy direct remux throughput and doubles helper process demand under high concurrency. | **Keep Pure-Go Zero-Copy Tier 1 Remux** (`internal/kernel/cmaf`) fed by compact cluster/cue `goby.idx.v2` built exclusively by Rust `crates/goby-index` (`#![forbid(unsafe_code)]`), while retiring **3,407 net LOC** of duplicate Go parsers (`internal/kernel/cmaf/cmaftest/{mp4,mkv}.go`, capped `<= 1,200 LOC` in `archlint`). |

---

## 2. Target Architecture (RFC v5.0)

```mermaid
flowchart LR
  subgraph Edge["Thin Edge (Zero SQL · Standard Chunked CMAF)"]
    UI["web/player & web/admin SPAs\ninit.mp4 + {N}.m4s · Zero LL-HLS"]
    API["/api/v1 · /admin/v1 · /media/v1\nThin compat/emby Adapter"]
  end

  subgraph Go["Go Control & Zero-Copy Delivery Plane (CGO_ENABLED=0 · cmd/goby <= 2k LOC)"]
    STOR["BackendRegistry (POSIX / S3 / WebDAV)\n+ BlockReadAheadCache (2–8 MiB Aligned · Async seg N+1)"]
    PROXY["Loopback Ephemeral Range Proxy\n(127.0.0.1 · Per-Job Scoped Token)"]
    REMUX["Pure-Go Tier 1 CMAF Remux\nRaw fMP4 segcache (L1 -> Shared S3 L2)\nEdge Proxy Asset-Affinity Hashing"]
    POOLS["5 Latency-Isolated Helper Pools\nWarmPool · AudioPool · FastCPUPool · BGPool · FontPool"]
  end

  subgraph Rust["11-Member Rust Media Workspace (1 Process = 1 Fault Domain · SingleSlotDispatcher)"]
    GPU["goby-gpu-helper (863 KB)\nAMD VA-API/Vulkan · Intel QSV · NVIDIA CUDA · VT\nlibplacebo DoVi/HDR · ASS & Bitmap Burn-In"]
    CPU["goby-cpu-helper (1.2 MB)\nAudio CMAF · Probe · #![forbid(unsafe_code)] goby-index\nBIF · Sub Extract · Markers · SIMD Image"]
    FONT["goby-font-helper (639 KB · Zero libav*)\nHarfBuzz + WOFF2 ASS Font Subsetting"]
  end

  subgraph Truth["Zero-Trigger Transactional Truth & Local Search"]
    PG["PostgreSQL 17 (0 Triggers · 0 Trigger Functions)\nCoalesced search_outbox (item_ids BIGINT[])\nCommit-End library_item_counts · PGBus.PublishTx"]
    SRCH["Node-Local Tantivy (goby-search)\nVersioned On-Disk Index"]
  end

  Edge --> Go
  STOR --> REMUX
  STOR --> PROXY
  POOLS -->|"SOCK_SEQPACKET + mediaframe.v1 / h2c"| GPU & CPU & FONT
  PROXY -.->|"Seekable HTTP Range (AVIO 256 KiB)"| GPU & CPU
  Go --> PG & SRCH
  PG -->|"Coalesced item_ids[] Outbox"| SRCH
```

---

## 3. Wave 1 (`5afc4e27`) — P0 Correctness Stop-Bleeding, NAS I/O Relief & Delivery Diet

Wave 1 eliminated production-blocking media rendering defects, stopped NAS read storms, and retired dead delivery and cache wrappers.

### 3.1 Track 1A — Multi-Vendor GPU, HDR/DoVi Subtitle Burn-In & Audio Correctness

| Defect Resolved | Root Cause on Pre-Wave-1 `main` | Delivered Fix (`5afc4e27`) |
| --- | --- | --- |
| **HDR/DoVi subtitle burn-in color corruption** | ASS/SRT and bitmap (PGS/VobSub/DVB) overlays either bypassed tone-mapping or blended SDR BT.709 graphics onto 10-bit PQ/IPTPQc2 frames. | Execute Vulkan `libplacebo` HDR/DoVi tone-mapping **before** ASS/SRT and bitmap (`bitmap_sub.rs`) subtitle burn-in across hardware and software filtergraphs (`filters.rs`, `pipeline.rs`). |
| **Same-resolution `P010LE -> NV12` broken passthrough** | When input and target resolution matched, the filter builder emitted `"null"`, failing to convert 10-bit hardware surfaces to 8-bit `NV12`. | Emit explicit hardware format conversion (`scale_cuda`, `vpp_qsv`, or `hwdownload+format` on VT/SW) whenever bit-depth/pixel format narrows even at 1:1 scale. |
| **Interlaced worker scheduling & NVIDIA Vulkan ICD** | Worker matching rejected NVIDIA CUDA (`yadif_cuda`) and Intel QSV (`vpp_qsv`) for interlaced sources; NVIDIA Compose override lacked the `graphics` driver capability needed for Vulkan ICD (`libplacebo`). | Updated `internal/core/compute/registry.go` (`registry_interlaced_test.go`) to schedule interlaced jobs onto CUDA and QSV workers; added `graphics` capability in `deploy/oci/compose.nvidia-gpu.override.yaml`. |
| **Multi-channel audio clipping & mid-stream layout crashes** | Fixed bitrates starved 5.1/7.1 AAC/Opus; multi-channel-to-stereo downmix lacked matrix gain/clipping protection; mid-stream channel layout changes broke `SwrContext`. | Channel-scaled default AAC/Opus bitrates (`internal/mediaplane/compute/adapter.go`), explicit stereo downmix matrix with clipping guard, and dynamic `SwrContext` rebuild on mid-stream format/layout changes (`audio.rs`). |

### 3.2 Track 1B — Retirement of Dead VOD LL-HLS & `"GP"` `SegmentBundle`

- **VOD LL-HLS Retired**: Deleted `internal/mediaplane/llhls.go` (-935 LOC) and `llhls_test.go` (-738 LOC), removed `BuildLLHLSPlaylist` from `internal/kernel/cmaf/hls/manifest.go`, pruned unused LL-HLS query parameters from `docs/api/v1-openapi.yaml`, and regenerated `web/shared/generated/v1Types.ts`.
- **Raw fMP4 in `segcache`**: Deleted `internal/kernel/mediaframe/bundle.go` (-267 LOC), retiring the `"GP"` `SegmentBundle` wrapper and `PartMeta` index envelope. `segcache` now stores raw immutable fMP4 bytes (`init.mp4` and `{N}.m4s`) directly — eliminating encode/decode overhead on every warm read while keeping `mediaframe.v1` intact as the internal Rust <-> Go <-> Worker streaming wire IPC protocol and preserving MPEG-TS remux delivery for legacy clients.

### 3.3 Track 1C — NAS I/O Relief & MKV Index Parity

- **Payload-Skipping Rust MKV Reorder Probe**: Rewrote `crates/goby-index/src/mkv.rs` reorder-depth sampling to seek past EBML block payloads instead of reading full video frames, cutting 4K remux probe traffic from **~256 MiB to `<1 MiB`** of random reads per file.
- **MKV Keyframe & Dolby Vision Parity**: Aligned `BlockGroup` `ReferenceBlock (0xFB)` keyframe detection with Go's pure-Go MKV reader, and emitted canonical `dvh1`/`dav1` `sample_entry_type` values for MKV Dolby Vision tracks.
- **Scanner & Storage Jitter Hardening**:
  - Added `FilteredStreamWalker` in `internal/platform/storage/posix.go` to skip `root.Stat` syscalls on non-media / non-sidecar files during directory traversal.
  - Bounded cross-library scan concurrency with a global semaphore in `internal/core/ingest/scanner.go`.
  - Added `ETag` change detection alongside configurable `MtimeTolerance` so SMB/NFS/S3 sub-second timestamp jitter never forces redundant full rescans.

---

## 4. Wave 2 (`79d1554d`) — Zero-Trigger PostgreSQL, 3-Binary Rust Workspace, 5-Pool Isolation & MP4 `elst` Sync

Wave 2 removed all database-side trigger logic, decomposed the Rust engine into a strict multi-crate workspace with 5 isolated Go helper pools, retired duplicate Go container parsers, and closed the last MP4 Tier 1 A/V sync defect.

### 4.1 Track 2A — Zero-Trigger PostgreSQL & Coalesced Transactional Outbox

- **Zero Triggers in Schema**: Removed all **31 `CREATE TRIGGER` statements** and **17 PL/pgSQL trigger functions** from `internal/platform/pg/migrations/0001_baseline.sql` (-558 LOC).
- **Coalesced Array Outbox (`internal/platform/pg/outbox.go`)**:
  - Upgraded `search_outbox` to carry deduplicated, ascending-sorted `item_ids BIGINT[]` per transaction (`RecordSearchOutboxTx`), collapsing a 512-episode ingest transaction from **3,132+ rows to 1 row**.
  - Added `ApplyLibraryItemCountDeltasTx` executing deterministic sorted `(library_id, kind)` key updates immediately before `tx.Commit()` to eliminate mid-transaction lock duration and cross-transaction deadlocks.
  - Moved tag normalization to Go (`NormalizeLowerTags`) and wired transactional cluster event publishing via `PGBus.PublishTx`.
- **Blessed Write Boundaries Locked by `archlint`**: Wired all production write paths (`internal/core/ingest`, `internal/core/metadata`, `internal/core/catalog`, `internal/core/media`, `internal/core/identity`, `internal/platform/backup`) and permanently enforced zero `CREATE TRIGGER` plus exclusive write ownership of the 10 search-projected tables via `TestOutboxWriteBoundaryAndZeroTriggersGuardrail` (`internal/archlint/clean_room_archlint_test.go`).

### 4.2 Track 2B — 11-Member Rust Workspace, 3 Minimal Binaries, 5-Pool Isolation & `cmaftest` Diet

`cmd/goby-gpu-helper/` was refactored into an **11-member Cargo workspace** (`8` library crates + `3` minimal binaries) sharing `SingleSlotDispatcher` (`1 Process = 1 Fault Domain`):

| Member | Type | Dependency Profile & Responsibility |
| --- | --- | --- |
| `crates/goby-helper-wire` | Library | `SOCK_SEQPACKET` + `SCM_RIGHTS` control framing, `CancelState`, `SingleSlotDispatcher` |
| `crates/goby-mediaframe` | Library | `#![forbid(unsafe_code)]`, zero-libav `mediaframe.v1` encoder/mux sink |
| `crates/goby-index` | Library | `#![forbid(unsafe_code)]`, zero-libav pure-Rust MP4/MKV `goby.idx.v2` indexer |
| `crates/goby-libav` | Library | Safe/thin `libav*` FFI bindings and C shims |
| `crates/goby-audio` | Library | `audio_cmaf` transcoding + `CachedAudioSession` reuse |
| `crates/goby-video` | Library | Multi-vendor GPU `hw.rs`, `libplacebo` filters, ASS & bitmap burn-in, `CachedStreamSession` |
| `crates/goby-cpu-jobs` | Library | `probe`, `build_bif`, `extract_subs`, `detect_markers`, SIMD `resize_image` |
| `crates/goby-font-subset` | Library | HarfBuzz + WOFF2 C/C++ shims for ASS font subsetting (zero `libav*`) |
| `bins/goby-gpu-helper` | Binary (~863 KB) | Interactive GPU/video transcoding (`window_cmaf`, hardware probe/warmup) |
| `bins/goby-cpu-helper` | Binary (~1.2 MB) | Audio transcoding + `goby-index` + all CPU media jobs (zero GPU/VRAM device init) |
| `bins/goby-font-helper` | Binary (~639 KB) | Zero-libav ASS font subsetting (`subset_font`) |

- **5 Latency-Isolated Go Pools (`internal/core/compute/runtime.go`)**:
  1. `WarmPool` (`goby-gpu-helper`) — interactive GPU video transcoding
  2. `AudioPool` (`goby-cpu-helper`) — interactive CPU-only `audio_cmaf`
  3. `FastCPUPool` (`goby-cpu-helper`) — interactive low-latency `resize_image` & playback L3-miss `build_index`
  4. `BGPool` (`goby-cpu-helper`) — background batch `probe`, ingest `build_index`, `extract_subs`, `build_bif`, `detect_markers`
  5. `FontPool` (`goby-font-helper`) — interactive ASS `subset_font` (zero `libav*` footprint)
  - `ResolveSiblingHelperBin` auto-discovers sibling binaries beside the primary helper binary with deterministic fallback for mock test harnesses.
  - `deploy/oci/Dockerfile.worker` now compiles and ships **only `goby-gpu-helper`**.
- **Duplicate Go Container Parser Retirement**: Deleted `internal/kernel/cmaf/cmaftest/mp4.go` (-1,368 LOC) and `mkv.go` (-2,132 LOC) for **-3,407 net LOC**, migrated unit tests to direct `BuiltIndex` fixtures and real FFmpeg E2E tests to real `goby-cpu-helper`, and permanently capped `cmaftest` at `<= 1,200` non-test LOC with zero `mp4.go`/`mkv.go` files in `TestNoGoMediaIndexBuilderInProductionCode`.

### 4.3 Track 2C — MP4 `elst` 83.33ms Tier 1 A/V Start Drift Fix

- **Root Cause**: On `libx264` 2-B-frame B-pyramid MP4s, `elst` carries a negative `editShift` equal to the 2-frame composition delay (`83.33ms` at 24fps). Applying the entire negative shift to composition time offsets produced `CTO < 0`, forcing signed `trun v1` and triggering `libavformat`'s implicit `dts_shift` offset on decode.
- **Delivered Fix**: Rust `crates/goby-index/src/mp4.rs` splits negative `editShift` across `ctsShift` (preserving `min CTO >= 0` so Go `mux.go` emits standard unsigned `trun v0`) and `dtsShift`, paired with monotonic prefix DTS clamping in Go `internal/kernel/cmaf/reader_mp4.go` — bringing Tier 1 Remux A/V start drift from **`83.33ms` to `0.00ms`**.

---

## 5. Wave 3 — Multi-Backend Storage, Unified `BlockReadAheadCache`, Fine-Grained DoVi & Multi-Vendor GPU Matrix

Wave 3 generalizes Goby's read-only media plane beyond local POSIX mounts and completes hardware/HDR fidelity across AMD, Intel, NVIDIA, and Apple platforms.

### 5.1 Track 3A — Multi-Backend Storage, Unified Block Cache & Loopback Range Proxy

1. **`BackendRegistry` (POSIX / S3 / WebDAV)**:
   - Unifies local `os.Root`-confined POSIX directories, S3-compatible object buckets (SigV4 range reads, `ListObjectsV2`, `ETag` change tracking), and WebDAV shares behind a single read-only `Storage` registry keyed by library root configuration.
   - Preserves Goby's strict **read-only media root invariant** across all backends.
2. **Unified `BlockReadAheadCache`**:
   - Replaces ad-hoc per-reader buffering with a bounded, block-aligned (`2–8 MiB`) shared read-ahead cache across Direct Play and Tier 1/2 video + audio remux readers.
   - Interleaved video and audio tracks from the same MKV/MP4 cluster hit the same cached blocks instead of issuing duplicate NAS/S3 range requests.
   - Schedules asynchronous `seg N+1` prefetching on sequential playback to hide SMB/NFS/WAN round-trip latency before the client requests the next segment.
3. **Loopback Ephemeral Range Proxy (`127.0.0.1`) & Rust AVIO Hardening**:
   - Exposes an ephemeral `127.0.0.1`-only HTTP range proxy guarded by a per-job scoped bearer token so `goby-gpu-helper` and `goby-cpu-helper` can seek directly into S3/WebDAV (and large non-FD) inputs without passing raw storage credentials to untrusted C `libav*` code.
   - Lifts the legacy 16 MiB `probe` and 32 MiB `build_index` stdin pipe size caps for remote assets.
   - Configures Rust `AVIO_BUF_SIZE = 256 KiB` buffered reads and `libavformat` HTTP reconnect options (`reconnect`, `reconnect_streamed`, `reconnect_delay_max`) so transient proxy/S3/WebDAV socket resets recover seamlessly.

### 5.2 Track 3B — Fine-Grained Dolby Vision / HDR & Multi-Vendor GPU Hardening

1. **Deep HDR, Dolby Vision, VFR & Interlace Probing**:
   - Probes full `AVDOVIDecoderConfigurationRecord` side data (`dv_profile`, `dv_bl_signal_compat_id`, `el_present`), HDR10+ dynamic metadata, and VFR timing flags.
   - Replaces container-header heuristics with true **frame-level interlace detection** (`AV_FRAME_FLAG_INTERLACED` sampling), eliminating MBAFF progressive false positives (unnecessary deinterlace cost) and DVD MPEG-2 interlace false negatives (combing artifacts).
2. **Fine-Grained Dolby Vision & `PreserveHDR` Execution Policy**:
   - **Profile 8.1 & Profile 7 (`bl_signal_compat_id == 1`)**: Supports HDR10 base-layer passthrough and `PreserveHDR` hardware/software transcodes forwarding `mdcv` (mastering display color volume) and `clli` (content light level) metadata to HDR-capable clients, plus a Profile 8.1/7 software tone-map fallback when Vulkan is absent.
   - **Profile 5 (`IPTPQc2`, non-backward-compatible)**: Strictly routed through `libplacebo` dynamic scene tone-mapping (`peak_detect=1`) so clients never receive green/magenta unmapped frames.
3. **Multi-Vendor GPU Matrix Hardening**:
   - **Intel QSV**: Derives Vulkan interop contexts from `vaapi_parent_ctx -> vulkan` for `libplacebo` tone-mapping and enables `low_power=1` (HuC/VDENC) where supported.
   - **NVIDIA CUDA**: Adds zero-copy `tonemap_cuda` path for SDR tone-mapping without host bounce and bundles `libvulkan1` into the `runtime-slim` OCI stage so Vulkan `libplacebo` works out of the box alongside `graphics` driver capabilities.
   - **Startup Micro-Probes & Quirk Cache**: Executes 1-frame startup hardware micro-probes cached in a driver-fingerprinted JSON quirk file (`GPUCacheDir`), runs a real 1-frame Vulkan shader pipeline warmup to eliminate first-viewer shader compilation stalls, and enforces consistent `max_b_frames=0` across hardware encoders for deterministic CMAF fragment timing.
   - **End-to-End Matrix Verification**: Locked by a 7-case `TestMultiVendorGPUMatrixE2E` suite covering multi-vendor hardware paths, DoVi P5/P7/P8.1 policies, `PreserveHDR`, `libplacebo` tone-mapping, and subtitle burn-in combinations.

---

## 6. Verification Gates & Explicit Deferrals

### 6.1 Permanent Verification Gates

| Gate | Scope & Enforced Invariant |
| --- | --- |
| `./scripts/verify-arch.sh` | Clean-room package DAG, `cmd/goby <= 2,000 LOC` & zero SQL/`pgx`, **zero `CREATE TRIGGER` & blessed outbox write boundaries** (`TestOutboxWriteBoundaryAndZeroTriggersGuardrail`), **zero Go container parsers & `cmaftest <= 1,200 LOC`** (`TestNoGoMediaIndexBuilderInProductionCode`), OpenAPI/TS SDK parity, zero workstation paths in docs (`TestNoWorkstationPathsInDocs`), and valid root markdown links (`TestRootMarkdownLinksValid`). |
| Rust Workspace `cargo test` (11 members) | Pure-Rust `#![forbid(unsafe_code)]` `goby-index` (MP4 `elst` split + MKV payload-skipping probe + DoVi `dvh1`/`dav1`) and `goby-mediaframe`, `goby-helper-wire` `SingleSlotDispatcher`, `goby-video`, `goby-audio`, `goby-cpu-jobs`, `goby-font-subset`. |
| Real PostgreSQL 17 + Tantivy E2E | Coalesced `item_ids BIGINT[]` outbox sync, commit-end `library_item_counts` delta concurrency, multi-episode `playable_segments` indexing, and search parity. |
| Real FFmpeg & Multi-Vendor GPU E2E | Tier 1 MP4 `elst` `0.00ms` A/V start drift, SSIM/PSNR quality gate, PGS/VobSub/ASS burn-in after tone-map, and 7-case `TestMultiVendorGPUMatrixE2E`. |

### 6.2 Explicit Deferrals

The following items were evaluated and intentionally deferred:

1. **Continuous `cargo-fuzz` CI Runner**: Extracting `goby-index` and `goby-mediaframe` into `#![forbid(unsafe_code)]`, zero-libav crates makes them directly fuzzable; standing up a dedicated continuous fuzzing runner is deferred until post-GA CI capacity is allocated.

*(Note: MPEG-TS output delivery was subsequently retired in Post-v5.0 Simplification below; first-party playback remains strictly `web/player` with no native companion client.)*

---

## 7. Post-v5.0 First-Principles Simplification & Frontend Modularization

Following Waves 1–3, a first-principles audit retired five layers of structural redundancy and modularized `web/player`, removing **~15k net backend LOC** while preserving every performance and correctness invariant:

1. **Inter-Node P2P Mesh Retirement (`e1d2df05`, `-7,611` net LOC)**:
   - Removed `internal/platform/cluster` (`Ring` + PG `cluster_nodes` lease table), `segcache.PeerStore`, `mediaplane/compute.Router`, `/internal/v1/*` peer endpoints, the dedicated `GOBY_INTERNAL_LISTEN_ADDR` listener, `GOBY_PEER_URLS`, `GOBY_ALLOW_SHARED_FS_BLOBS`, and P2P metrics (`goby_segcache_peer_hits_total`, `goby_compute_owner_*`, `goby_cluster_peers_active`).
   - Segment caching simplifies to **`L1 RingStore -> Shared S3 L2 TieredStore`**, while multi-replica cache/session locality moves to the edge reverse proxy via asset-affinity hashing (`deploy/oci/Caddyfile.example` `lb_policy header X-Goby-Asset-Id` over `/media/v1/assets/{assetId}/*`). `GOBY_INTERNAL_URL` remains strictly for remote `goby-worker` signed HTTP Range callbacks.
2. **MPEG-TS Output Delivery Retirement (`402e3aa7`, `-5,700` net LOC)**:
   - Removed `internal/kernel/mpegts`, `internal/mediaplane/remux_ts.go`, all 9 `/remux-ts/`, `/hybrid-ts/`, and `/transcode-ts/` MediaPlane & OpenAPI routes, Emby `remux-ts` sub-muxing, and `PreferMPEGTS` / `DeliveryContainer` planner branches.
   - All segmented delivery converges unconditionally on standard CMAF/fMP4; source `.ts`/`.m2ts` file ingest, probing, Direct Play MIME detection, and FFmpeg input decoding remain intact.
3. **Single Event Bus (`pg_outbox`) & Honest Catalog Metrics (`aff9ea8d`, `-1,643` net LOC)**:
   - Removed `internal/platform/bus/nats_bus.go`, `factory.go`, `GOBY_BUS_BACKEND`, `GOBY_NATS_*`, and `nats.go` dependencies; cross-node sync runs exclusively over PostgreSQL 17 `pg_outbox`.
   - Replaced the 8 permanently-zero legacy `goby_cqrs_*` shard metrics and dead `IndexStats` fields with live `goby_catalog_cached_users`, `goby_catalog_user_state_bytes`, and `goby_catalog_detail_cache_bytes`.
4. **Single-Stream `ServeProgressive` Retirement (`ad327f3c`, `-860` net LOC)**:
   - Removed `ffmpeg.ProgressiveSpec`, `mediaplane.ServeProgressive`, `Scheduler.AcquireDirectSlot`, and the Rust `"progressive"` / `output_container` code paths across Go and `cmd/goby-gpu-helper`. Emby `stream.{container}` serves Direct Play and returns `501 Not Implemented` when progressive transcoding (`Static=false`) is requested.
5. **Unified Bulk `UNNEST` Ingest & Strict Tantivy Fail-Fast (`66a106f2`, `6c58aecc`, `7bc6ed92`)**:
   - Consolidated `internal/core/ingest` dual row-by-row + bulk SQL paths into a single declarative graph builder + bounded bulk `UNNEST` pipeline covering movies, TV hierarchies, music albums/tracks, multi-episode slices, multi-part, and multi-version items in deterministic lock order.
   - Tightened `catalog.Service` so `Search` and static-facet `QueryLongTail` fail fast with `ErrSearchUnavailable` or the Tantivy error whenever Tantivy is attached (zero silent fallback), and deduplicated `QueryLibraryFallback` into `buildLongTailQuery`.
6. **`web/player` Architectural Modularization (`9145ba38`, `1866f000`, plus CSS & Subtitle Adapter split)**:
   - Extracted a React-free `PlayerController` explicit state machine (`web/player/src/pages/player/playerStore.ts`) consumed via `useSyncExternalStore`, cutting `usePlaybackEngine` from 819 -> 228 LOC (29 -> 9 options) and `usePlayerTracksAndQuality` from 349 -> 174 LOC.
   - Decomposed `web/player/src/lib/mediaframe/msePlayer.ts` (1,673 -> 782 LOC) into an acyclic module graph: `seekCoordinator.ts` -> `sourceBufferQueue.ts` & `segmentPump.ts` -> `msePlayer.ts`.
   - Modularized `web/player/src/styles.css` into ordered domain CSS partials and unified VTT / ASS (`jassub`) / PGS / VobSub rendering behind a single `SubtitleAdapter` lifecycle contract.
