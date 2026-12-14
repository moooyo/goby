# Goby Architecture Specification (RFC v3.0): Orthogonal Convergence

- **Title**: Minimal Orthogonal Primitives — Fault-Isolated Compute, True End-to-End Framing, Gap-Free Sync, and 2-Container Default Delivery
- **Status**: Implemented — Waves 0–4 Delivered on `main` (Subsequently consolidated by [RFC v4.0](rfc-v4-first-principles-consolidation.md))
- **Date**: 2026-12-13
- **Related**:
  - [Clean-Room Architecture Specification (RFC v2.0)](clean-room-architecture-rfc.md)
  - [Unified 32-Byte Media Framing Protocol (`mediaframe.v1`)](rfc-mediaframe-v1.md)
  - [Embedded Node-Local Rust Tantivy Search & Facet Offload](rfc-tantivy-search.md)
- **Foundational Premise**: Goby is pre-GA with zero legacy compatibility requirements. Prefer deleting dual-track code, squashing migrations, and shrinking fault domains over layering workarounds. Performance priority remains **CPU & throughput headroom > memory overhead**.

---

## 1. Motivation: Five Structural Fault Lines in v2.0

RFC v2.0 established strong foundations that RFC v3.0 preserves unchanged: the four-layer media identity graph, read-only `os.Root` media roots + SHA-256 CAS `BlobStore`, zero-DB-RTT decision-bound capability tickets (`sendfile(2)`), protocol-neutral Core, and deterministic 4s-grid track-decoupled transcoding.

A full codebase audit of `main` exposed five structural gaps where v2.0's implementation diverges from its stated guarantees:

| Area | Observed Fault Line on `main` | v3.0 Structural Resolution |
| --- | --- | --- |
| **Compute Isolation** | `1×4` shared-process Rust helpers (`goby-gpu-helper`) link C `libav*` + GPU drivers under `unsafe impl Sync`; any single crash, 1s cancel timeout, or control-thread `slot_free` block `SIGKILL`s all sibling user streams, `MaxJobsPerHelper` causes pool blackout, and `1×4` is **41% slower** than `4×1` on concurrent seek (`2.26s` vs `1.60s`). | **`1 Process = 1 Fault Domain`** (`4×1` default), strictly non-blocking control reader, shadow-spawn recycling, idle VRAM eviction, `SOCK_SEQPACKET` + pure FD passing. |
| **Media Pipeline & Player** | Pure-Go `kernel/probe` (5.1k LOC) diverges from Rust `probe.rs`; `mediaframe.v1` is stripped by `goby-worker` and re-fabricated with fake timestamps in `native_stream.go`; `llhlsTracker` stays node-local; dual infinite browser streams exhaust HTTP/1.1's 6-connection limit and confound ABR with encoder pacing; `ServeProgressive` corrupts MP4 streams; PGS burn-in & Vulkan deinterlace fail with no fallback. | **Single authoritative Rust media engine**, verbatim `mediaframe.v1` + `PartMeta` end-to-end into `segcache` (retiring `llhlsTracker`), and **4s grid-segmented progressive pull** in `web/player`. |
| **Data & Search Sync** | `nextval()` `search_seq` permanently skips late-committing MVCC transactions; 6 of 8 joined tables & hard deletes (`MergeItems`, `DeleteLibrary`) miss sync; `goby-search` never auto-restarts; `Watched=false` serializes full user ID lists as JSON and clones `HashSet` per segment; Go rollups (`0021`) lost row locking under `READ COMMITTED`; 65% of `0001`–`0021` SQL is self-canceling churn. | **Squashed single baseline schema**, transactional **`search_outbox` + `pg_snapshot_xmin()` fence**, auto-supervised `goby-search`, **PG17 streaming anti-join for user-state grids**, and locked shared rollups. |
| **HA & Security** | Default Compose HA sets identical `GOBY_INTERNAL_URL` (silently disabling `PeerStore` & Compute Owner routing); `rotate-keys` mutates only one replica's RAM; S3 Blob GC uses unconditional `DeleteObject` (multi-node TOCTOU); `RevocationCache` fails open up to 12h on PG disconnect and skips `AuthGen == 0`; SSRF & `TrustedProxies` boundaries have gaps. | **PG-persisted + bus-synced key epochs**, startup duplicate-URL fail-fast, **`RevocationCache` freshness fuse**, conditional `If-Match` S3 GC, unified SSRF-safe Dialer, and shared async WS Hub. |
| **Packaging & CI** | Forced 5-container split with two Nginx SPA containers broke `/api/v1/events` in `web/admin/nginx.conf` & `Caddyfile.example` and overwrote `X-Forwarded-Proto`; single-node GPU requires `goby-worker`; CI builds neither Rust crate nor any Dockerfile. | **Default 2-container single-node delivery** (`postgres` + `goby` with embedded UI & direct GPU), optional multi-node HA/CDN split, ARM64 + `goby backup/restore`, and full-stack CI. |

---

## 2. Target Architecture: Five Orthogonal Pillars

```mermaid
flowchart LR
  subgraph Node["goby (Default 2-Container Single-Node w/ Embedded UI · Scales Out to N Homogeneous Replicas)"]
    EDGE["Unified Edge\nEmbedded Player/Admin · /api/v1 · /admin/v1 · /media/v1\nThin compat/emby · Shared Async WS Hub"]
    CORE["Lean Go Control & Delivery (CGO_ENABLED=0)\nsendfile(2) · SegCache(PartMeta) · Verbatim mediaframe.v1\nLocked Rollups · PG-Synced Keys · Revocation Fuse"]
    MEDIA["goby-media-engine (1 Process = 1 Session)\nSOCK_SEQPACKET + Pure os.Root FD · Shadow Respawn\nAuthoritative Probe / Index / Transcode / Sub / BIF / Image"]
    SEARCH["goby-search (Auto-Supervised Local Tantivy)\nFull-Text · CJK · Static Multi-Facet\n(Single-Lib User-State Grids -> PG17 Anti-Join)"]
  end

  subgraph Truth["Two Clean Sources of Truth"]
    PG["PostgreSQL 17 (Squashed 0001_baseline.sql)\nTransactional Truth · search_outbox(xmin)\nSKIP LOCKED Jobs · Strict FG / BG Pools"]
    OBJ["CAS BlobStore (Conditional If-Match GC)\nRead-Only os.Root Media Roots"]
  end

  EDGE --> CORE
  CORE --> MEDIA & SEARCH & PG & OBJ
  PG -->|"Outbox + xmin Fence"| SEARCH
```

### Pillar 1 — Fault-Domain-Isolated Rust Media Engine (`1 Process = 1 Session`)

1. **Actor-per-Slot Process Model**: Default `GOBY_HELPER_SESSIONS=1` on both Interactive and Background lanes (e.g., 4 concurrent slots = 4 resident OS processes). Each helper process runs strictly **two threads**: a non-blocking control reader (updates atomic `CancelState` / replies `Pong` immediately, never waits on worker slots) and a single-threaded media executor. Remove `SharedHwDevice`, `unsafe impl Sync`, multi-thread `JobDispatcher`, and `ShardSlots`.
2. **Low-Latency Warmth Without VRAM Bloat**: Keep `AVHWDeviceContext` and `XDG_CACHE_HOME` shader caches warm across jobs, reclaim idle VA-API/Vulkan decoder surface pools after an idle TTL (default `60s`), and replace terminal `avcodec_send_frame(NULL)` drain with `avcodec_flush_buffers()` between deterministic batches so `CachedStreamSession` actually reuses open demuxers/decoders/encoders across consecutive VOD segments.
3. **Zero-Blackout Recycling & Hardened IPC**: On `MaxJobsPerHelper`, **shadow-spawn** a replacement helper into `idleList` *before* draining the old process. Upgrade Linux IPC from `SOCK_STREAM` to `SOCK_SEQPACKET` and pass media inputs strictly as `os.Root`-opened read-only `SCM_RIGHTS` file descriptors (eliminating `ConfinedPath` TOCTOU). Make `inputPump` cancel-interruptible.
4. **Crash Resilience & Poison-Asset Protection**: If a helper crashes (`EOF`/`EPIPE`) before emitting bytes, transparently retry once on a healthy slot; mark an asset bad after 2 consecutive crashes so a corrupt file cannot cycle the pool. Complete Rust support for bitmap subtitle burn-in (PGS/VobSub), VideoToolbox validation, and safe interlaced handling on Vulkan GPUs, and explicitly pass `output_framing = "raw_fmp4"` on `ServeProgressive`.

### Pillar 2 — Single Authoritative Media Kernel, Verbatim `mediaframe.v1`, and Segmented Progressive Pull

1. **Eliminate Go/Rust Media Duplication**: Fix `AV_DISPOSITION_ATTACHED_PIC` and interlace detection in `probe.rs`, route ingestion probing to the resident Rust Background Lane, and retire the 5,152-LOC pure-Go `internal/kernel/probe` package alongside dead `internal/kernel/cmaf/stream` (1,061 LOC). Pure-Go media code shrinks strictly to `sendfile(2)` direct play and the verified MP4/MKV CMAF/MPEG-TS remux fast path.
2. **True End-to-End `mediaframe.v1` + `PartMeta`**: Preserve Rust's 32-byte `mediaframe.v1` headers verbatim across `goby-worker` (retiring `workerwire.SegmentFrame` repackaging) and persist `(payload, []PartMeta{PartIndex, Flags, StartUS, DurationUS, Offset, Length})` in `segcache`. Both native streaming and compat HLS/LL-HLS render solely from `PartMeta` — deleting node-local `llhlsTracker`, `splitMOOFMDATParts`, and synthetic `250ms`/`500ms` timestamp fabrication. Emit `TypeHeartbeat` during cold init and send HTTP headers before blocking on slow initialization. Align local `HelperPoolRunner` with remote short-batch slot release and distinguish bad-input errors from unhealthy workers.
3. **Browser Delivery — 4s Grid-Segmented Progressive Pull**: Retain native MSE / Safari `ManagedMediaSource` in `web/player`, but replace the two infinite-duration `fetch()` streams with **per-segment (4s grid) progressive `mediaframe.v1` fetches** (still flushing the 250ms first part and 500ms steady parts inside each segment response for identical sub-100ms TTFS).
   - Eliminates HTTP/1.1 6-connection-per-origin starvation, proxy buffering/timeout kills, and runaway server transcoding.
   - Enables clean per-segment retry/reconnect, seamless ticket refresh, and accurate ABR (measuring throughput on `FlagCached` or post-first-byte intervals rather than encoder pacing).
   - Harden `msePlayer.ts` with buffer-hole jumping, safe `QuotaExceededError` recovery (evicting forward/behind and re-driving `drainOps`), zero-copy ring parsing, accurate RFC 6381 codecs (10-bit HEVC/AV1, `fLaC`), audio-only transcode planning (no fabricated video track), `h2c` server support, and dedicated unit + Playwright Chromium/WebKit tests.

### Pillar 3 — Gap-Free Search Sync, Clean Query Split, and Locked Transactional Rollups

1. **Schema Reset & Dead-Track Deletion**: Squash `0001`–`0021` into a single clean `0001_baseline.sql` (dropping orphaned columns like `search_text`). Delete production shard paths in `internal/core/catalog/mem_index.go` and `!s.pgDirect` branches in `catalog/service.go` (moving test stubs to `_test.go`).
2. **Transactional `search_outbox` + `pg_snapshot_xmin()` Fence**: Replace `nextval()` `search_seq` with `search_outbox(seq BIGSERIAL PRIMARY KEY, txid xid8 NOT NULL DEFAULT pg_current_xact_id(), op SMALLINT NOT NULL, item_id BIGINT, library_id BIGINT)`. Every mutation touching any of the 8 projected tables — including hard deletes (`MergeItems`, `DeleteLibrary`), `SplitVersion`, `MarkMissing`/`RelocateAssets`, `UpdateLibrary`, and entity renames — inserts an outbox row inside the same PG transaction. `SearchSyncer` consumes strictly `WHERE seq > $cursor AND txid < pg_snapshot_xmin(pg_current_snapshot())`, guaranteeing zero MVCC commit-order gaps and deterministic tombstone deletion, backed by periodic row-count/checksum reconciliation and `TopicEpochReset` handling.
3. **Auto-Supervised `goby-search` & Query-Boundary Split**:
   - Supervise `goby-search` with automatic exponential-backoff restart, thread-safe bounded `stderr`, word-level edge-prefix tokenization, and `NULLS LAST` handling for undated `premiere_date`.
   - Route `Resume`, `NextUp`, and single-library user-state grids (`Watched=true/false`, `Favorite=true`) directly to PG17 streaming indexed anti-joins (fixing `HomeResume`/`HomeNextUp` pre-filter truncation by indexing incomplete series state). Reserve Tantivy for full-text, CJK, and arbitrary multi-facet queries; pass hybrid user masks as `Arc<RoaringBitmap>` shared across segments without per-segment cloning.
4. **Correctness & Pool Isolation**: Consolidate the duplicated 130-LOC container rollup SQL into one shared helper using deterministic `SELECT ... FOR UPDATE` container locks + periodic reconciler; populate `container_item_counts` for music albums; move `SearchSyncer` and `MetadataRepo` onto `pools.Background`; clear `u.deltas` on `playstate.Flush()` with a short TTL and sharded locks; eliminate `homePG` N+1 queries.

### Pillar 4 — True Stateless HA & Fail-Closed Security

1. **Eliminate Single-Node Memory Truths**: Persist active/previous ticket and worker HMAC key epochs in PostgreSQL and broadcast updates over the event bus so `POST /admin/v1/security/rotate-keys` is cluster-atomic and survives restarts. Fail fast at startup if multiple live `cluster_nodes` advertise the same `GOBY_INTERNAL_URL`. Have `PeerStore.Get` fall back to the secondary clockwise ring owner on primary `404` to avoid cold re-transcodes during topology churn.
2. **Fail-Closed Revocation & Conditional Blob GC**: Add a staleness fuse to `RevocationCache` (if PG reconciliation fails past a bounded grace window, fail closed instead of accepting revoked tickets for up to 12h) and reject `AuthGen == 0` / `PolicyVersion == 0` in ticket signing and internal range forwarding. Use S3 conditional `If-Match` deletes in `S3Store.DeleteIfOlderThan` and enforce a minimum grace floor on `LocalCAS` to close multi-node GC deletion races.
3. **Unified Edge Security, WS Hub & Metadata Layer**:
   - Route all outbound Peer, Worker, and Metadata Provider HTTP clients through a single SSRF-safe `net.Dialer` (blocking loopback, RFC1918 unless explicitly allowlisted for internal cluster peers, link-local, and `169.254.169.254`) with redirects disabled.
   - Bind `X-Forwarded-Proto`, `X-Forwarded-Prefix`, and `LoginRateLimiter` strictly to `GOBY_TRUSTED_PROXIES`, and close the concurrent login `bcrypt` TOCTOU window.
   - Unify `/api/v1/events` and `compat/emby` onto one bounded-queue async WebSocket Hub and one `Origin` validator (plus one shared frontend WS client in `web/shared/`). Fix Emby `Stopped` session lease release, `handleTrickplayBIF` `PolicyVersion`, and progressive facade bypass.
   - Replace the 4 hand-rolled `singleflight` maps in `mediaplane` with one panic-safe, timeout-bounded, ref-counted implementation. Unify `core/metadata` `Scraper` and `MetadataProvider` with parallel search, circuit breakers, and artwork persistence on admin re-identify.

### Pillar 5 — 2-Container Default Packaging, Observability & Full-Stack CI

1. **Simple by Default, Scalable on Demand**: Lift the `archlint` `//go:embed` ban (retaining strict static-asset isolation and CSP checks) so `goby` embeds `web/player` and `web/admin` by default. Single-node deployment becomes **2 containers (`postgres` + `goby`)** with a direct-GPU Compose override and auto-generated persistent first-boot secrets — eliminating the broken Nginx/Caddy WS and `X-Forwarded-Proto` proxy layer by default while keeping independent CDN/Nginx and multi-node HA Compose stacks fully supported.
2. **Platform & Operations Completeness**: Add `SCMP_ARCH_AARCH64` to seccomp profiles and build multi-arch (`amd64` + `arm64`) OCI images; ship `goby backup` / `goby restore` for coordinated PG17 + BlobStore snapshots; fix `observability.go` to exclude `/media/v1/assets/{id}/stream` and `/download` from latency histograms and defer metrics across `ErrAbortHandler`; add authenticated `pprof` plus missing bus, cluster, GC, Tantivy lag, and job queue metrics.
3. **Executable Governance**: Expand `.github/workflows/ci.yml` and `scripts/verify-arch.sh` to compile and test both Rust crates (`cargo test`/`clippy`), build OCI Dockerfiles, validate proxy configs, and tighten `archlint` package/file budgets (including `cmd/goby`).

---

## 3. Expected Net Simplification

| Retired / Consolidated Artifact | Est. LOC Removed | Class of Failure Eliminated |
| --- | ---: | --- |
| `internal/kernel/probe` (pure-Go prober) | ~5,150 | Go/Rust probe drift & attached-pic misclassification |
| `catalog/mem_index.go` shards + `!pgDirect` + dead PG search SQL | ~2,500 | Triple query engine drift, global `userMu`, `homePG` N+1 |
| Migrations `0002`–`0021` self-canceling churn | ~2,100 | Clean-room install overhead & orphaned schema state |
| `internal/kernel/cmaf/stream` (dead in prod) | ~1,060 | Duplicate ISO BMFF box parser maintenance |
| `llhlsTracker` + `splitMOOFMDATParts` + `workerwire.SegmentFrame` | ~1,500 | Cross-node LL-HLS breakage & synthetic `mediaframe` metadata |
| Multi-thread `SharedHwDevice` / `JobDispatcher` / `ShardSlots` | ~800 | Multi-session C/GPU crash blast radius & driver deadlocks |
| 3 duplicate `singleflight`s + duplicate WS/Scraper/Nginx boilerplate | ~1,500 | Panic hangs, blocking Emby WS fan-out, proxy WS 403/404s |
| **Total Net Reduction** | **~14,500–18,000 LOC** | **Structural elimination across all 5 fault lines** |

---

## 4. Phased Delivery Plan & Verification Gates

Waves 2A, 2B, and 2C touch disjoint packages and execute in parallel once Wave 1 lands.

| Wave | Scope | Exit Gate |
| --- | --- | --- |
| **Wave 0: Guardrails & P0 Stop-Bleeding** | Full-stack CI (Go + Rust + OCI); `1 Process = 1 Session` default + non-blocking Rust control reader + shadow-spawn recycling; fix `ServeProgressive` framing, PGS/Vulkan-interlace rejection, audio-only video fabrication, `SearchSyncer`/`MetadataRepo` BG pool, Emby `Stopped`/WS/Trickplay, Admin re-ID artwork, `msePlayer` `QuotaExceededError` + RFC 6381, and proxy `/api/v1/events` + `X-Forwarded-Proto`. | Full Go + Rust + Web + OCI CI green; targeted regression test for every P0 bug. |
| **Wave 1: Architectural Diet** | Squash `0001`–`0021` into `0001_baseline.sql`; delete `mem_index.go` prod shards, `cmaf/stream`, dead PG search helpers; unify rollup SQL & panic-safe `singleflight`; fix `probe.rs` and retire `internal/kernel/probe`. | Net LOC reduction verified; `./scripts/verify-arch.sh`, `go test -race ./...`, and `test-env` PG17 cold-scan benchmark pass without regression. |
| **Wave 2A: Data & Search Consistency** *(parallel)* | `search_outbox` + `pg_snapshot_xmin()` sync across all 8 tables & hard deletes; auto-restarting `goby-search`; PG17 anti-join for user-state grids + `Arc<RoaringBitmap>` + fixed `HomeResume`/`HomeNextUp`; locked rollups + music album counts + flushed/TTL `u.deltas`. | `test-env` concurrent ingest + `MergeItems`/`DeleteLibrary` + `SIGKILL goby-search` chaos tests pass with zero missing/zombie docs. |
| **Wave 2B: Verbatim `mediaframe.v1` & Engine Hardening** *(parallel)* | Verbatim `mediaframe.v1` across `goby-worker` & `segcache(PartMeta)`; delete `llhlsTracker` & fake timestamps; `SOCK_SEQPACKET` + pure `os.Root` FD passing; idle VRAM TTL + `avcodec_flush_buffers` session reuse; crash single-retry + 2-strike poison breaker. | `test-env` 16-user continuous seek + helper `SIGKILL` chaos test (`0` × 429, `0` blackouts) + `media_quality_gate_test.go` SSIM/PSNR/A-V sync green. |
| **Wave 2C: Stateless HA & Fail-Closed Security** *(parallel)* | PG-synced key rotation; duplicate `GOBY_INTERNAL_URL` fail-fast; `PeerStore` backup-owner 404 fallback; `RevocationCache` freshness fuse + non-zero `AuthGen`; `S3Store` `If-Match` GC + `LocalCAS` grace floor; unified SSRF Dialer & `TrustedProxies` enforcement. | Extended `ha_cluster_test.go` & `security_confinement_test.go` (key rotation, partition revocation, SSRF, concurrent Blob GC) green. |
| **Wave 3: Segmented Pull Player, Unified Edge & Metadata** | 4s grid-segmented progressive pull in `web/player` + gap-jump, reconnect, ring parser, `h2c`, unit + Playwright tests; shared async WS Hub (`api/v1` + `compat/emby`) + `web/shared` WS client; unified parallel circuit-broken `core/metadata`. | Dual-tab WS E2E, Chromium/WebKit seek & network-drop E2E, and third-party Emby client regression suite green. |
| **Wave 4: 2-Container Delivery, Observability & Final Benchmark** | Default embedded UI in `goby` + 2-container direct-GPU Compose + auto bootstrap secrets; ARM64 seccomp/multi-arch OCI; `goby backup/restore`; `pprof` + full metrics + histogram fixes; rerun all 4 North Star benchmarks on `test-env`. | All 4 performance North Stars meet or exceed v2.0 baselines; docs & OpenAPI specs 100% synced with `main`. |
