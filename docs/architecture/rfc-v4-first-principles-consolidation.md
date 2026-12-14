# Goby Architecture Specification (RFC v4.0): First-Principles Consolidation

- **Title**: Hardware-Orthogonal Short-Batch Compute, Provable Cache Coherence, Honest Multi-Node HA, and Lean Composition
- **Status**: Historical Baseline — Implemented Phases A–D on `main` (Superseded by [RFC v5.0 & Post-v5.0 Simplification](rfc-v5-production-hardening-and-modularization.md), which later retired P2P `PeerStore`/Compute Owner mesh, MPEG-TS output delivery, NATS bus, `ServeProgressive`, and `goby_cqrs_*` metrics)
- **Date**: 2026-12-13
- **Related**:
  - [Orthogonal Convergence Specification (RFC v3.0)](rfc-v3-orthogonal-convergence.md)
  - [Clean-Room Architecture Specification (RFC v2.0)](clean-room-architecture-rfc.md)
  - [Unified 32-Byte Media Framing Protocol (`mediaframe.v1`)](rfc-mediaframe-v1.md)
  - [Embedded Node-Local Rust Tantivy Search & Facet Offload](rfc-tantivy-search.md)
  - [Clean-Room PostgreSQL 17 & Scale Benchmarks](../benchmarks/clean-room-scale-benchmark.md)
- **Foundational Premise**: Goby is pre-GA with zero legacy compatibility requirements. After rapid evolution from Clean-Room through v2.0, Tantivy, `mediaframe.v1`, v3.0, and external Chunked CMAF unification (`75f11ec7`), Goby's headline benchmark numbers are strong — yet a line-by-line code audit of `main` reveals mid-cycle architectural entropy across compute resource matching, cache coherence, multi-node HA honesty, search outbox lifecycle, high-concurrency write amplification, and composition-root boundaries. Performance priority remains **CPU & throughput headroom > memory overhead**.

---

## 1. Preserved Invariants: Five Foundational Bets

RFC v4.0 is a consolidation, not a rewrite. The following five architectural bets are proven and remain permanent invariants:

1. **`CGO_ENABLED=0` Go Control & Zero-Copy Delivery + Isolated Rust Fault Domains**: Go owns scheduling, auth, pure-Go remux, and `sendfile(2)` delivery; untrusted C `libav*` and GPU drivers live in 1:1 isolated Rust OS processes communicating over `SOCK_SEQPACKET` + `os.Root`-confined `SCM_RIGHTS` read-only file descriptors.
2. **Four-Layer Media Identity Graph + Read-Only Media Roots + Content-Addressed `BlobStore`**: `catalog_items` / `catalog_orderings` / `media_versions` / `media_assets` + `playable_segments` decouple watch history from physical files; media roots remain strictly read-only; derived artifacts live in SHA-256 CAS outside PostgreSQL.
3. **Zero-DB-RTT Decision-Bound Capability Tickets**: RBAC, concurrency limits, and tier planning run once at session creation; hot segment delivery validates HMAC signatures and monotonic `auth_gen` purely in memory.
4. **Four-Tier Progressive Execution + Track-Decoupled Deterministic Grid**: Direct Play -> Pure-Go CMAF/MPEG-TS Remux -> Demuxed Hybrid -> 4s Deterministic-Grid Transcode, with stateless self-describing profile tokens and decoupled video/audio cache keys for cross-user and cross-language reuse.
5. **Standard Chunked CMAF External Delivery**: Retiring `/media/v1/assets/{id}/stream` in `75f11ec7` and unifying `web/player` and Emby clients onto standard `init.mp4` + progressive chunked `{N}.m4s` segments (`+ at.m4s?from_ms=` for variable-GOP seeks) eliminates custom external streaming protocols, shares cache keys across all clients, and restores CDN/browser compatibility.

---

## 2. First-Principles Audit: Six Structural Fault Lines on `main`

A full source audit of `main` identified six concrete fault lines where implementation reality diverges from architectural intent:

### 2.1 Compute Resource Mismatch, Hidden Latency & Feature Cliffs

| Observed Defect on `main` | Evidence | Structural Impact |
| --- | --- | --- |
| **Default pool starvation + GPU pool running CPU-only audio** | `cmd/goby/config.go:224-240`, `internal/kernel/gpupool/pool.go:23`, `cmd/goby/node.go:545-577`, `internal/core/compute/runners.go:170-178` | `WarmPoolSize` defaults to `2` while `Scheduler.MaxPoolSlots` defaults to `8`. Local `HelperPoolRunner` runs in continuous mode (does not implement `BatchRunner`), pinning processes across pauses, and CPU-only `audio_cmaf` runs on the GPU-warm `warmPool` (each PID holds VA-API + Vulkan contexts and a 32-surface 4K P010 pool, `hw.rs:415`). **One Tier 3 viewer with transcoded audio pins 2/2 helpers; the 2nd viewer hits HTTP 503 after 3s.** |
| **1-chunk TTFS self-sabotage in `MediaFrameMuxSink`** | `cmd/goby-gpu-helper/src/mediaframe.rs:298-340` | Every completed `moof+mdat` is held in `self.pending_part` until the *next* fragment arrives just to stamp `FLAG_FINAL_PART`. The `250ms` first-chunk TTFS optimization (`pipeline.rs:41-47`) cannot flush until the 2nd (`500ms`) chunk finishes encoding (~750ms of video), wasting hundreds of milliseconds on every cold start and seek. |
| **Bitmap subtitle burn-in (PGS/VobSub) HTTP 500 dead-end** | `internal/core/playback/planner.go:575-596`, `internal/kernel/gpupool/slot_manager.go:587-589`, `cmd/goby-gpu-helper/src/video/pipeline.rs:87-96`, `cmd/goby/node.go:574-577` | Planner still emits `SubtitleBurnIn` for VobSub and non-PGS clients, but `HelperSupportsJob` and Rust reject it while CLI FFmpeg fallback is `nil` in production -> unconditional HTTP 500. Text ASS burn-in also forces full GPU `hwdownload` -> CPU -> `hwupload` (`filters.rs:370-410`), disables session/graph reuse (`session.rs:100-105`), and drops embedded MKV ASS fonts (`filters.rs:395-398`). |
| **~10 byte copies, double wire framing & 2× `segcache` write amplification** | `cmd/goby-gpu-helper/src/mediaframe.rs:176,228,329`, `cmd/goby-worker/server.go:654`, `internal/core/compute/stream_runner.go:216-219`, `internal/mediaplane/cmaf_delivery.go:596`, `internal/mediaplane/llhls.go:855-858` | `goby-worker` re-encodes `[32B mediaframe][payload]` inside an 8B `workerwire.SegmentFrame`; `Scheduler` unconditionally clones freshly allocated chunks; and every cold Tier 3 segment sets `publishLLHLS: true`, writing every 500ms part as a separate `segcache` entry *in addition* to the `SegmentBundle` (2× cache footprint with zero LL-HLS clients). |
| **Remote worker transport & session-reuse gap** | `cmd/goby-worker/server.go:458-470`, `cmd/goby-gpu-helper/src/session.rs:91-99`, `cmd/goby-gpu-helper/src/audio.rs:1245-1288` | `demux_stream` relies on HTTP/1.1 `EnableFullDuplex()` (deadlocks behind buffering L7 proxies); non-seekable pipe inputs disable `CachedStreamSession`, forcing full demux/codec/filtergraph cold init on every 16s remote short batch; `audio_cmaf` never reuses sessions at all. |
| **Browser 422 dead-end on unindexable MKVs & cold-transcode ABR misread** | `web/player/src/lib/mediaframe/msePlayer.ts:109-111,1006-1020`, `internal/mediaplane/hls_manifests.go:152-160`, `web/player/src/lib/usePlaybackEngine.ts:419-476` | `web/player` bypasses `master.m3u8` and hits `/remux/video/init.mp4` directly; cue-less MKVs return HTTP 422 with no Tier 3 renegotiation and no non-Safari HLS fallback. On `X-Goby-Cache: MISS`, ABR measures encoder pacing as network bandwidth, triggering spurious down-switches that spawn new cold transcodes. |

### 2.2 Inverted HA Segment Hierarchy & 12-Layer Cache Coherence Debt

| Observed Defect on `main` | Evidence | Structural Impact |
| --- | --- | --- |
| **Inverted `PeerStore(TieredStore(RingStore))` wrapping** | `cmd/goby/node_lifecycle.go:114-121`, `cmd/goby/node.go:318-335`, `internal/platform/segcache/peer_store.go:199-228,292-318` | Cold reads hit **S3 L2 before LAN Peer**; cold writes upload to S3 from the requester **and again** from the peer owner (2× S3 writes); `DeletePrefix` runs S3 `ListObjectsV2` + `DeleteObjects` **N times** across N replicas. |
| **Fragmented invalidation across 12 per-node caches** | `cmd/goby/node_jobs.go:404-436`, `cmd/goby/node.go:1034-1045`, `cmd/goby/node_asset_cache.go:318-486`, `internal/core/catalog/home_cache.go:14`, `internal/core/catalog/pg_home.go:142-156`, `internal/core/catalog/service_browse.go:734-743` | `build_media_index` emits `"asset_only": true` so peers skip `DetailCache` invalidation (up to 10m stale), while the local node runs `RefreshLibrary` per asset (wiping the entire library's `DetailCache` and all users' `HomeCache`). `pgAssetResolver` has no singleflight, no epoch fence, no TTL, executes 3 sequential SQL RTTs, and evicts FIFO instead of LRU. `userHomeCache` lacks singleflight, uses a global `catalogGen`, and collides ~8 users/bucket across 256 `userPlaystateGen` buckets at 2k users. `homeLatestCache` checks `MAX(seq)` without an MVCC `xmin` fence. `GetDetails` and `ResolveToken` misses lack singleflight. |

### 2.3 Search Outbox Lifecycle & Dual-Engine Semantic Drift

| Observed Defect on `main` | Evidence | Structural Impact |
| --- | --- | --- |
| **Unbounded `search_outbox` growth** | `internal/platform/pg/migrations/0001_baseline.sql:169-182,838-1165` | 16+ triggers append to `search_outbox` on every catalog mutation (even when `GOBY_SEARCH_BACKEND=pg`), with **zero retention pruning** anywhere in production despite `search_outbox_created_at_idx`. |
| **Missing `playable_segments` sync & projection** | `0001_baseline.sql:978-1087`, `internal/core/catalog/pg_search_store.go:39-47` | Triggers and search doc SQL join only `media_assets.version_id`. Episodes 2..N of multi-episode files (`S01E01-E02.mkv`) never enqueue outbox updates on Phase 2 probe/`MarkMissing` and never receive `video_codecs`/`max_height` in Tantivy. |
| **Tantivy vs. PG semantic divergences** | `internal/core/catalog/pg_queries.go:305-323,670-676`, `cmd/goby-search/src/engine.rs:459-467,620,1383-1390`, `internal/core/catalog/service_browse.go:815-837` | Four silent behavioral mismatches: (1) container `Watched` checks `user_container_state` in Tantivy but only `user_item_state` in PG / `isPureUserStateGridFilter`; (2) `NameStartsWith` collapses to 1 ASCII char or `#` in Tantivy; (3) `CommunityRating ASC` sorts NULLs first (`0.0`) in Tantivy instead of `NULLS LAST`; (4) PG search fallback has no `pg_trgm` index (full scan) and omits entities/tags/genres. |
| **Missing on-disk index format version & cold-pod rebuild cost** | `cmd/goby-search/src/engine.rs:102-120`, `internal/platform/search/client.go:197-202`, `internal/core/catalog/search_engine.go:29,591-642` | `SCHEMA_VERSION` validates wire IPC only, not on-disk index directories: tokenizer or `summary_json` changes silently keep stale docs. Ephemeral HA pods must full-rebuild from PG inside a single 120s commit window. |

### 2.4 High-Concurrency Write Amplification & Lock Contention

| Observed Defect on `main` | Evidence | Structural Impact |
| --- | --- | --- |
| **2,000-user `Stopped` storm 7× slower than Emby (`2.204s` vs `0.312s`)** | `internal/core/playstate/pg_store.go:813-849`, `internal/core/playstate/playstate.go:358-400`, `internal/platform/bus/pgbus.go:505,623-650` | Every `ReportStopped` synchronously recomputes full parent season + series rollups across all ordering schemes even on non-completion mid-episode pauses, writes an unbatched `playback_events` row, and opens a 2nd PG transaction via `PGBus.Publish` (`PublishTx` is dead code). |
| **Single unsharded global `Index.userMu` mutex** | `internal/core/catalog/mem_index.go:113,443-464,608` | Every catalog read (`Home`/`Browse`/`Search`/`Detail`) and every playstate heartbeat contends on one global mutex while calling `maps.Clone(u.deltas)`. |
| **Cross-node `SetFavorite` / `SetWatched(false)` drops & RBAC rollup mismatch** | `internal/core/playstate/playstate.go:730-743`, `internal/core/catalog/identity_graph.go:245-258`, `internal/core/catalog/pg_home.go:683-686` | `recordPeerCritical` drops peer favorite/unwatch events because they do not advance `last_played_at`; `MergeItems` drops column-level LWW timestamps; global `container_item_counts.total_count` prevents restricted users from ever reaching `watched=true` on mixed-rating series. |

### 2.5 Fail-Closed Security & Stateful HA Leaks

| Observed Defect on `main` | Evidence | Structural Impact |
| --- | --- | --- |
| **UI preference save revokes all active playback tickets** | `internal/core/identity/service.go:713-748` | `UpdateOwnPreferences` routes through `UpdateUserPolicy`, bumping `auth_gen` and broadcasting `TopicRevocation` across every active stream for that user. |
| **Open WebSockets ignore `RevocationPolicy`** | `internal/api/v1/events.go:171-187`, `internal/compat/emby/adapter.go:295-311` | Revoking a user's library grant or admin role leaves open Native and Emby WebSockets receiving live signals for revoked libraries/admin topics until disconnect. |
| **Key rotation split-brain & runtime DDL** | `cmd/goby/node_keys.go:58-67,341-352,417` | Creates `goby_security_key_rings` outside migrations (breaks least-privilege DB roles), uses `>=` allowing concurrent rotation clobbering, truncates >2 epochs, and has no periodic reconciliation loop if `TopicKeyRotation` fails to publish. |
| **Unenforced HA storage/bus/limiter invariants** | `cmd/goby/node_lifecycle.go:123-134`, `cmd/goby/node_asset_cache.go:26-73`, `internal/platform/bus/nats_bus.go:225-232`, `internal/core/identity/ratelimit.go:95-106`, `internal/platform/cluster/lease.go:189-207` | HA mode silently allows local `BlobDir` (404s across nodes); `storage_backends`/`library_roots` are unused dead tables (POSIX-only media roots); `NATSBus` defaults JetStream `Replicas=1`; `LoginRateLimiter` and `max_active_sessions` are node-local/ephemeral; duplicate `InternalURL` lease check is non-atomic. |

### 2.6 Composition Root Sprawl & Historical Strata

| Observed Defect on `main` | Evidence | Structural Impact |
| --- | --- | --- |
| **`cmd/goby` as a second monolith (~10,500 non-test LOC)** | `cmd/goby/node*.go`, `cmd/goby/bootstrap.go`, `internal/platform/backup/backup.go:174`, `internal/core/catalog/pg_repo.go:181-196` | Raw SQL repositories (`pgAssetResolver`, `pgSecurityKeyStore`, `pgLibraryAdmin`, `pgMediaCurator`, `listPGLiveBlobKeys`) live in `package main`, bypassing `archlint`, duplicating `listPGLiveBlobKeys`, and producing two divergent `ListLibraries` queries (both omitting `WHERE l.deleted_at IS NULL` and running full `COUNT(*)` scans instead of reading `library_item_counts`). |
| **Dead abstractions, double hardware probe & doc drift** | `internal/core/catalog/mem_index.go`, `internal/kernel/cmaf/test_builder_*.go`, `internal/api/admin/ops.go:51-81`, `cmd/goby/node_lifecycle.go:142-158`, `cmd/goby/node.go:501-507`, `README.md` | ~1,020 LOC `mem_index.go` + `!pgDirect` branches + `GOBY_CQRS_MAX_MB` persist solely for test stubs; 3,180 LOC retired Go index builders remain in `kernel/cmaf`; 3 redundant runner interfaces (`BackendRunner` / `Progressive*` / `MediaFrame*`) add glue; `admin/ops.go` uses a global `weak.Pointer` `sync.Map` side-table for a same-package struct; startup probes GPU hardware twice; `README.md` and RFCs still reference the retired `/media/v1/assets/{id}/stream` endpoint. |

---

## 3. Target Architecture (RFC v4.0): Five Orthogonal Pillars

```mermaid
flowchart LR
  subgraph Edge["Thin Edge (Zero SQL · Zero Business State)"]
    UI["Embedded Player & Admin SPAs\nStandard Chunked CMAF · Unified WS Client"]
    API["/api/v1 · /admin/v1 · /media/v1\nThin compat/emby Adapter · Policy-Aware WS Hub"]
  end

  subgraph Core["Lean Go Control & Delivery Plane (CGO_ENABLED=0 · cmd/goby < 2k LOC)"]
    CACHES["3 Provable Cache Primitives\n(Singleflight + Epoch Fence + Bounded LRU)\n1. Auth/Revocation  2. Catalog/Asset  3. SegCache"]
    SCHED["Unified Short-Batch Scheduler\n(Single Stream Interface · Local == Remote Semantics)"]
    SEG["Corrected Tiered Segment Cache\nL1 RAM/NVMe -> LAN Peer Owner -> S3 L2"]
  end

  subgraph Compute["Hardware-Orthogonal Isolated Compute Plane (Zero CLI FFmpeg)"]
    GPU["GPU Interactive Pool (1:1 Fault Domain)\nShort-Batch + CachedStreamSession Affinity\nHardware Video + PGS/VobSub Overlay Burn-In"]
    CPU["Lightweight CPU Pool (Zero GPU/VRAM · Scale-to-Zero)\nAudio Transcode · Probe+Index · BIF · Sub Extract · SIMD Image"]
    SRCH["Node-Local Tantivy (goby-search)\nVersioned On-Disk Schema · Optional S3 Snapshot Bootstrap"]
  end

  subgraph Truth["Strong Transactional Truth"]
    PG["PostgreSQL 17\nTransactional PublishTx · Flip-Only Rollups\nMicro-Batched Telemetry · Pruned search_outbox"]
    OBJ["CAS BlobStore (Local Single-Node / Mandatory S3 in HA)\nMulti-Backend Read-Only Storage (POSIX / S3)"]
  end

  Edge --> Core
  Core --> GPU & CPU & SRCH & PG & OBJ
  PG -->|"search_outbox (xmin + GC)"| SRCH
```

### Pillar 1 — Hardware-Orthogonal Short-Batch Compute & Complete Zero-CLI Engine

1. **Split GPU Video Pool from Lightweight CPU Pool**:
   - Route `audio_cmaf` (and all software-only `probe`, `build_index`, `extract_subs`, `build_bif`, `resize_image`) to a dedicated **CPU Pool** (`hw_backend=software`, zero VA-API/Vulkan device initialization, zero VRAM, elastic scale-to-zero).
   - Reserve `warmPool` exclusively for GPU-accelerated video transcodes (`window_cmaf`, `progressive`) and align its default capacity with `MaxPoolSlots` (default `min(4, max(2, NumCPU/2))` or explicit hardware slot cap).
2. **Unify Local & Remote onto Short-Batch (`4×4s = 16s`) + `CachedStreamSession` Affinity**:
   - Make `HelperPoolRunner` implement short-batch execution identical to `RemoteWorkerRunner`: encode 4 deterministic segments at full GPU speed, release the slot immediately, and keep the helper's `CachedStreamSession` warm with stream-key affinity so consecutive batches and seeks resume without reopening demuxers, decoders, or filtergraphs.
   - Eliminates slot pinning during paused playback and lets 4 GPU helpers comfortably serve 16–32 concurrent live viewers.
   - Add `CachedStreamSession` reuse to `audio::run_audio_cmaf` as well.
3. **Complete Zero-CLI Media Coverage (Bitmap Subtitle Burn-In & ASS Fonts)**:
   - Implement `libavfilter` bitmap subtitle overlay (`overlay` / `overlay_vaapi` / `overlay_cuda`) inside `cmd/goby-gpu-helper/src/video/` for PGS (`hdmv_pgs_subtitle`) and VobSub (`dvd_subtitle`), and attach extracted MKV font directories (`fontsdir=`) to `subtitles=` for ASS text burn-in.
   - Enforce a hard contract test: every `SubtitleBurnIn` decision emitted by `playback.Plan` must be executable by `goby-gpu-helper` with zero HTTP 500 dead-ends.
   - Remove the duplicate startup `ProbeHardware` call in `cmd/goby/node_lifecycle.go` / `node.go`.

### Pillar 2 — Zero-Redundancy Internal Framing & Resilient Chunked CMAF

1. **Eliminate the 1-Chunk TTFS Penalty**:
   - In `cmd/goby-gpu-helper/src/mediaframe.rs`, flush every completed `moof+mdat` `TYPE_PART` immediately upon arrival (removing `self.pending_part` buffering). Emit `TYPE_SEG_DONE` when `seg_index` advances or on EOS, and consume `TYPE_SEG_DONE` in Go `Scheduler` to finalize `SegmentBundle` commits.
2. **Collapse Triple Interfaces & Double Framing**:
   - Unify `BackendRunner` / `ProgressiveBackendRunner` / `MediaFrameBackendRunner` into a single `StreamRunner` interface emitting `mediaframe.v1` events.
   - Stream raw `mediaframe.v1` directly as the HTTP response body of `POST /worker/v1/transcode/window`, retiring `workerwire.SegmentFrame` double-wrapping and removing the redundant `chunkCopy` in `stream_runner.go`.
   - Replace HTTP/1.1 `EnableFullDuplex()` on `goby-worker` with `h2c` (already supported by Go) or signed `range_url` pulls so remote workers work reliably through standard L7 proxies and can keep seekable inputs eligible for `CachedStreamSession` (or keyed demux cache).
3. **Stop Unconditional LL-HLS Double-Caching**:
   - Remove `publishLLHLS: true` duplicate per-part `segcache.Put` writes on normal Tier 3 CMAF delivery; serve LL-HLS `#EXT-X-PART` slices directly from in-flight subscribers (live) or zero-copy `SegmentBundle` (`"GP"`) offsets (warm).
4. **Close Browser Playback & ABR Failure Modes**:
   - Check/validate Tier 1/2 indexability (or include a signed Tier 3 fallback template in `NativeStreamManifestDTO`) so `web/player` seamlessly renegotiates to Tier 3 on HTTP 422 (cue-less MKVs) instead of hard-failing on Chrome/Firefox/Edge.
   - Restrict `ThroughputAbrController` bandwidth sampling to `X-Goby-Cache: HIT` segments (or post-buffer-fill steady state) so slow cold software transcodes never trigger spurious down-switch loops.
   - Add optional 1-segment lookahead pipelining on warm HIT streams for high-RTT networks.
   - Retire the 3,180 LOC of Go `internal/kernel/cmaf/test_builder_*.go` parsers in favor of Rust-generated golden `goby.idx.v2` fixtures, and populate `PrebuiltInits` in `codec.rs` (or formalize Go-side synthesis as the sole contract).

### Pillar 3 — Three Provable Cache Primitives & Honest `L1 -> LAN Peer -> S3 L2` HA

1. **Fix Segment Cache Wrapping Order**:
   - Enforce **`L1 RingStore -> LAN PeerStore (Ring Owner + Backup) -> S3 L2`**:
     - `PeerStore` wraps only the local `RingStore` (`L1`).
     - Only the ring owner (or an outer `TieredStore` wrapping `PeerStore` with owner-gated S3 writeback & single-shot S3 `DeletePrefix`) touches S3.
     - Eliminates S3-before-LAN latency, 2× S3 uploads, and N-way S3 delete storms.
2. **Converge 12 Fragmented Caches into 3 Uniform Primitives**:
   - Every node-local cache uses one shared bounded generic primitive (`Singleflight + Generation/Epoch Fence + True LRU + Bounded TTL`):
     1. **Auth & Revocation Cache**: `tokenCache` (with singleflight on cold misses) + `RevocationCache` (with 2m staleness fuse and 30s reconciliation).
     2. **Catalog & Asset Metadata Cache**: Unified `DetailCache` + `AssetCache` (singleflight, epoch fence, true LRU, 1-RTT `pgx.Batch` load, safety TTL) + scoped `HomeCache` (per-library `libraryCatalogGen[libID]` + exact per-user `userPlaystateGen` map/4096-shard table + singleflight, replacing `homeLatestCache`'s non-MVCC `MAX(seq)` check).
     3. **Segment & Blob Cache**: `SegCache` (`L1 -> LAN Peer -> S3 L2`) + bounded `storageCache` LRU.
   - **Targeted Cross-Node Invalidation**: `build_media_index` and `media_analysis` include affected `item_ids` in `TopicCatalogDelta` so both local and peer nodes execute surgical `InvalidateDetail(itemID)` + `InvalidateAsset(assetID)` — never full-library `RefreshLibrary` wipes and never 10-minute peer staleness.
   - **Delete Legacy `mem_index.go` Dual-Track**: Move test stubs to `_test.go`, delete `!s.pgDirect` branches and `GOBY_CQRS_MAX_MB`, and replace the single global `Index.userMu` with a 64-shard lightweight write-through playstate overlay (no `maps.Clone` under a global lock).

### Pillar 4 — Bounded Search Outbox, Parity-Locked Tantivy & Fast-Path Playstate

1. **Bounded `search_outbox` + Complete `playable_segments` Coverage**:
   - Add an advisory-locked periodic pruner job deleting `search_outbox` rows older than a configurable retention window (default `24h`, keeping at least the last 10,000 rows) using `search_outbox_created_at_idx`. Persist the minimum retained `seq` watermark; any node whose local `sync.seq` predates the pruned watermark automatically triggers `FullRebuild`.
   - Add `search_outbox` triggers on `playable_segments` and union `playable_segments` into `media_assets` / `media_streams` triggers and `pg_search_store.go`'s `vid` LATERAL join so multi-episode files stay 100% indexed.
2. **Parity-Locked Search & Versioned On-Disk Index**:
   - Persist `index_format_version` (combining Tantivy schema + tokenizer + `StoredSummary` version) inside `<GOBY_SEARCH_INDEX_DIR>/format.ver`; mismatch triggers deterministic clean rebuild.
   - Fix all 4 Tantivy <-> PG divergences: union `user_container_state` in `pg_queries.go` `Watched` filters; support multi-char/Unicode `NameStartsWith` via `sort_title_key` prefix matching in Tantivy; store optional presence bit / sentinel for `community_rating` so `ASC` respects `NULLS LAST`; add `pg_trgm` GIN fallback (or document `pg` backend as minimal emergency fallback only).
   - Add optional **S3 Tantivy Snapshot Bootstrap** for HA clusters: lease holder periodically uploads a compact read-only snapshot + `(txid, seq)` cursor so newly autoscaled pods boot in seconds and replay only the tail of `search_outbox`.
3. **Fast-Path Playstate & Transactional Event Delivery**:
   - Wire `PGBus.PublishTx(ctx, tx, ...)` into `playstate`, `identity`, `catalog/identity_graph`, and `node_keys` transactions — halving PG transactions under stop storms and closing split-tx event loss windows.
   - In `RecordStoppedState`, **recompute `user_container_state` only when `watched` state flips** (or on first completion / last-watched change); skip full season+series recomputation on ordinary mid-episode pauses.
   - Buffer `playback_events` telemetry through a bounded async micro-batch `UNNEST` writer (flushing every 1s or 256 events, drained on graceful shutdown) to eliminate 2,000 synchronous post-commit inserts during stop storms.
   - Fix `recordPeerCritical` to compare per-field LWW timestamps (`watched_updated_at`, `favorite_updated_at`, `position_updated_at`) instead of `last_played_at`, preserve LWW timestamps in `MergeItems`, and support RBAC-aware container completion (or query-time cap) when a user has `MaxParentalRating` / `BlockedTags` active.
   - Fix bulk ingest gaps: populate `codec_level`, `bitrate_bps`, `frame_rate` from Rust probe; add partial unique index `media_versions (item_id) WHERE is_default`; fix `RelocateAssets` to return all affected `ItemID`s across `playable_segments`.

### Pillar 5 — Fail-Closed Security Closure & Lean Composition Root

1. **Close Security & HA Startup Invariants**:
   - Persist `UpdateOwnPreferences` via a dedicated `UpdateUserUIPrefs` query that refreshes `tokenCache` / UI views **without** incrementing `auth_gen` or revoking media capability tickets.
   - Handle `RevocationPolicy` in both `/api/v1/events` and `compat/emby` WebSocket hubs (either immediately refresh cached principal/grants or close sockets with a reconnect code so clients re-authorize).
   - Move `goby_security_key_rings` into baseline migration `0001_baseline.sql` (zero runtime DDL), tighten `SaveKeyRing` to `active_epoch > existing`, support N-epoch verification rings, and add a 60s periodic key-ring reconciliation loop alongside `TopicKeyRotation`.
   - Enforce **fail-fast HA startup guards**: reject multi-node mesh (`InternalURL != ""` or `PeerURLs` set) with local-only `BlobDir` unless explicitly overridden with `GOBY_ALLOW_SHARED_FS_BLOBS=true`; wrap `PGLeaseStore.UpsertLease` URL conflict check in a serializable/unique constraint; make `NATSBus` JetStream replicas configurable (`GOBY_NATS_REPLICAS`, auto-capped to cluster size); wire SSRF-safe `netguard` Dialer onto `workerClient` with explicit internal peer allowlist; decide whether `storage_backends`/`library_roots` are wired into multi-root POSIX+S3 loading or dropped from the baseline schema.
2. **Shrink `cmd/goby` Below 2,000 Non-Test LOC & Extend `archlint`**:
   - Move all raw SQL persistence out of `cmd/goby` into `internal/core/*` and `internal/platform/*`:
     - `pgAssetResolver`, `pgExternalSubtitleStore`, `pgMediaIndexStore`, `pgMediaCurator` -> `internal/core/catalog` or `internal/core/media`
     - `listPGLiveBlobKeys` -> single shared implementation in `internal/platform/blob` (reused by GC and `platform/backup`)
     - `pgSecurityKeyStore` -> `internal/core/identity`
     - `pgLibraryAdmin` -> `internal/core/catalog` (single `ListLibraries` reading `library_item_counts` with `WHERE l.deleted_at IS NULL`)
   - Extend `internal/archlint` to include `cmd/goby` (no `pgx` imports in `cmd/goby`, max 2,500 non-test LOC).
   - Replace the `weak.Pointer` `sync.Map` side-table in `internal/api/admin/ops.go` with a direct struct field on `adminapi.Handler`.
   - Sync `README.md` and RFCs (`rfc-mediaframe-v1.md`, `clean-room-architecture-rfc.md`, `rfc-v3-orthogonal-convergence.md`) to reflect Chunked CMAF external delivery and `1:1` helper isolation accurately.

---

## 4. Expected Net Simplification & Complexity Budget

| Consolidated / Retired Artifact | Est. LOC / Overhead Removed | Class of Failure Eliminated |
| --- | ---: | --- |
| `internal/kernel/cmaf/test_builder_*.go` (retired Go index builders) | ~3,180 LOC | Dual-language MP4/MKV parser maintenance |
| `internal/core/catalog/mem_index.go` prod stubs + `!pgDirect` branches | ~2,000 LOC | Global `Index.userMu` contention & dual codepaths |
| Triple Runner interfaces + `workerwire.SegmentFrame` + `llhls.go` fallback parser | ~1,400 LOC | Double wire framing, extra copies & adapter boilerplate |
| `cmd/goby` SQL repositories extracted & deduplicated | ~2,500 LOC net from `cmd/goby` | Composition-root monolith, duplicate `ListLibraries` & `listPGLiveBlobKeys` |
| Unconditional LL-HLS per-part `segcache.Put` | **-50% Tier 3 cache RAM/disk** | Silent 2× segment cache eviction pressure |
| `PeerStore(TieredStore)` inversion fix | **-50% S3 writes, -80%+ HA S3 deletes** | Cross-node S3 amplification & WAN-before-LAN stalls |
| `pending_part` buffering removal in `mediaframe.rs` | **~250–500ms TTFS reduction** | Self-inflicted cold-start & seek latency penalty |

---

## 5. Phased Delivery Plan & Verification Gates

Phases B and C touch largely disjoint subsystems and can proceed in parallel once Phase A stabilizes production-critical defects.

| Phase | Scope | Concrete Exit Gate |
| --- | --- | --- |
| **Phase A — High-Severity Stop-Bleeding** *(Delivered `4d832580`)* | Fixed `PeerStore`/`TieredStore` wrapping order (`L1 -> LAN Peer -> S3 L2`); added `search_outbox` retention pruner + `playable_segments` triggers/join; stopped `UpdateOwnPreferences` from bumping `auth_gen`; enforced `RevocationPolicy` closure on Native & Emby WS hubs; split `audio_cmaf` onto CPU pool & aligned default `WarmPoolSize=4`; added `force_transcode` Tier 3 fallback on `web/player` HTTP 422 (cue-less MKVs) and guarded ABR against cold `MISS` pacing; fixed `ListLibraries` `deleted_at IS NULL` + `library_item_counts`. | Real PG17 (`TestPG17PhaseAStopBleedingInvariants`), `web/player` 12/12 + build, `go test -race`, `./scripts/verify-arch.sh` green. |
| **Phase B — Compute Completeness & Zero-Copy Pipeline** *(Delivered `43099897`)* | Removed `mediaframe.rs` `pending_part` 1-chunk delay (immediate `TYPE_PART` + `TYPE_SEG_DONE`); stopped unconditional LL-HLS double-caching; converted local `HelperPoolRunner` to 4-segment short-batch + added `CachedAudioSession` reuse; implemented PGS/VobSub/DVB bitmap burn-in (`bitmap_sub.rs`) + ASS `fontsdir` in `goby-gpu-helper`; streamed verbatim `mediaframe.v1` from `goby-worker` over `h2c`; removed redundant `chunkCopy` & duplicate startup `ProbeHardware`. | Rust `goby-gpu-helper` 58/58 `cargo test` green; real `libx264` SSIM=`0.9975`/PSNR=`47.25 dB`, continuous seek, and real PGS bitmap burn-in E2E (`YMAX 236 -> 16`) green. |
| **Phase C — Provable Caches, Search Parity & Fast-Path Writes** *(Delivered `59de504b`)* | Hardened `pgAssetResolver` (singleflight, shard epoch fence, 10m TTL, true LRU, 1-RTT `pgx.Batch`) & surgical `item_ids` invalidation from `build_media_index`/`media_analysis`; hardened `userHomeCache` (4096 playstate buckets, per-library catalog gen, singleflight), `homeLatestCache` MVCC `xmin` fence, and `GetDetails`/`ResolveToken` singleflight; flip-only `RecordStoppedState` rollups + async micro-batched `playback_events` + transactional `PGBus.PublishTx`; fixed `recordPeerCritical` LWW & `MergeItems`/`SplitVersion` timestamps; closed Tantivy/PG search parity gaps + `format.ver`; populated `codec_level`/`bitrate_bps`/`frame_rate` & multi-episode `RelocateAssets`; migrated `goby_security_key_rings`, tightened `SaveKeyRing`, added 60s sync loop, atomic `PGLeaseStore` lock, `GOBY_NATS_REPLICAS`, and HA blob fail-fast. | Rust `goby-search` 11/11 + `goby-gpu-helper` 58/58 green; real PG17 + live `goby-search` parity & `TestPG17GoMaintainedNextUpRollups` green. |
| **Phase D — Architectural Diet & Governance Closure** *(Delivered on `main`)* | Sharded `Index.userMu` into 64 overlays; wired `netguard` SSRF-safe Dialer onto `workerClient`; removed `admin/ops.go` `weak.Pointer` hack, dead `GOBY_CQRS_MAX_MB`, and dead `storage_backends`/`library_roots` tables; extracted & deduplicated SQL repositories (`blob.ListPGLiveBlobKeys`, `identity.PGSecurityKeyStore`, `catalog` library-admin & curator repos) out of `cmd/goby`; synced `README.md`, `deploy/oci/README.md`, and RFC headers. | `./scripts/verify-arch.sh` and full Go + Rust verification suites green. |

---

## 6. Deferred Optional Enhancements (Demand-Driven)

The following items were explicitly evaluated during Phase D consolidation and deferred until concrete workload demand justifies their operational footprint:

1. **S3 Tantivy Index Snapshot Bootstrap**: Only material for elastic multi-node autoscaling at 100k+ items (10k cold index build currently completes in ~200 ms).
2. **Distributed `LoginRateLimiter` & Exact Cross-Node `max_active_sessions`**: Node-local rate limits and ephemeral session sync suffice for trusted homelab/private deployments; back with PG/Redis only if public multi-node abuse or strict seat metering is required.
3. **RBAC-Aware Container Completion Counts**: Global `container_item_counts.total_count` can under-report completion for restricted child accounts on mixed-rating series; handle via query-time filtered counts if multi-rating mixed series become common.
4. **1-Segment High-RTT Lookahead Pipelining in `web/player`**: Sequential segment pull is optimal on LAN/low-RTT links; add 1-segment overlap only if high-RTT WAN telemetry shows stall sensitivity.

