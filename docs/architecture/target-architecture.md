# Goby target architecture (simplified single-instance design)

[Current implementation](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Library and storage](library-and-storage.md) · [Playback](playback.md)

This document defines the target architecture for Goby when designed from first principles without multi-replica high availability (HA) or strong distributed consistency requirements. The [current architecture chapters](README.md) describe the code shipped at `e62d2b43`; this document is the blueprint that supersedes them as modules are simplified and consolidated.

## Premises and non-goals

Goby is a high-performance, self-hosted media server for Web Player, Web Admin, and third-party Emby-compatible clients. The target design optimizes for four performance workloads—with **CPU efficiency prioritized over memory**:

1. Large-library discovery, rescan, metadata ingest, and immediate playback.
2. Large registered user populations with deep watch histories.
3. High concurrent playback across direct delivery, remuxing, and transcoding.
4. Concurrent continuous seeking with minimal wasted encode work.

The following operational assumptions explicitly govern what the architecture **does not** build:

- **Single-instance control plane.** One `goby` instance owns all catalog writes, identity, planning, search projection, playstate, and job scheduling. Brief restarts (seconds) and offline maintenance windows are acceptable.
- **Eventual and bounded consistency.** Losing 10–30 seconds of live watch progress on a hard crash, allowing an already-signed media URL to remain valid for 2–5 minutes after account revocation, or refreshing library counts and search projections asynchronously is acceptable.
- **Standard external backup and ingress tooling.** WAL-incremental backups, TLS termination, and edge rate limiting belong to standard infrastructure (`pgBackRest`, `restic`, Caddy/Nginx), not custom in-app engines.
- **Web-only first-party playback.** First-party playback remains strictly `web/player` (WASM audio + frame-accurate client GPU subtitle compositing on MSE/MMS). Third-party support stays confined to the one-way Emby compatibility adapter.

## What stays unchanged (essential complexity)

Simplification targets distributed coordination and duplicate implementations, not media-domain correctness. The following foundations are preserved verbatim:

- **Logical catalog vs. physical evidence.** `catalog_items`, `media_versions`, `playable_segments`, and `media_assets` remain distinct so multi-disc films, multi-episode files, curated editions, and watch history stay independent of filesystem paths.
- **Selection separated from execution.** Source equivalence, track mapping by meaning, and the four-coordinate timeline (`Source S`, `Element M`, `Visible part U`, `Logical work P`) stay intact.
- **Native media process isolation.** `goby` remains a `CGO_ENABLED=0` Go binary. FFmpeg/libav, `libplacebo`, Vulkan Video, and GPU drivers execute strictly inside isolated Rust worker subprocesses so native crashes never kill the HTTP server.
- **Demand-driven byte and compute sharing.** The 64 KiB page-aligned block cache with singleflight in-flight sharing, multi-viewer transcode producer sharing, per-viewer seek cancellation isolation, and zero-unconsumed-segment execution stay intact.
- **One-way package layering.** `kernel` / `platform` / `core` / `mediaplane` / `api` / `compat` dependency rules remain enforced by `archlint`.

## System topology

```mermaid
flowchart LR
    Clients["Web Player, Web Admin, Emby clients"] --> Goby["goby (single Go control plane + HTTP + embedded UI)"]
    Goby --> PG[("PostgreSQL 17 (sole transaction authority + small custom assets)")]
    Goby -->|"in-process dirty queue + timestamp sweep"| Search["goby-search (local single-node Tantivy)"]
    Goby --> Origin[("Read-only source media: POSIX / S3 / WebDAV")]
    Goby --> Cache["Local NVMe rebuildable cache (pages, segments, indexes, derivatives)"]
    Goby -->|"unified mediaframe.v1 (local UDS or remote TLS)"| Worker["goby-media-worker (unified Rust media executor)"]
    Worker --> Origin
    PG -.->|"pgBackRest / restic"| Backup[("Standard external backup")]
```

### Binary and protocol consolidation

The backend converges from **6 executables and 4 custom wire protocols** to **3 executables and 2 protocols**, deployed as a **2-container default stack** (`goby` + `postgres:17`), with an optional remote `goby-media-worker` container only when offloading GPU/CPU encode to another host:

| Unit | Owns | Interface |
| --- | --- | --- |
| `goby` (Go, `CGO_ENABLED=0`) | Control plane, Native/Admin/Emby HTTP APIs, embedded Web Player and Web Admin static assets, direct HTTP range delivery, pure-Go MKV/MP4 indexing and CMAF remux, in-memory playstate, compute and job scheduling | Public HTTP/2, PostgreSQL 17, local search IPC, `mediaframe.v1` client |
| `goby-search` (Rust) | Single local Tantivy index for low-latency CJK and fuzzy catalog search | Local UDS/loopback RPC; kept separate from `goby-media-worker` so GPU/decoder faults never affect search |
| `goby-media-worker` (Rust) | Unified supervisor + warm isolated subprocess pool for deep probing (`libavformat`), video/audio transcode (`libplacebo` → Vulkan Video / software), exotic container demux, BIF/thumbnails, subtitle extraction, and ASS font subsetting | Single `mediaframe.v1` protocol over local UDS or remote TLS HTTP/2 |

The six server node roles (`all`, `api`, `delivery`, `index`, `ingest`, `maintenance`), Go `cmd/goby-worker`, `internal/kernel/gpupool`, `helperwire`, `workerwire`, and the three separate Rust helper executables (`goby-gpu-helper`, `goby-cpu-helper`, `goby-font-helper`) are removed. Local and remote media execution become 100% protocol-identical.

## Architectural decision: MKV/MP4 parsing and indexing stay in pure Go

Today MKV and MP4 format logic is split across two languages: Rust `cmd/goby-gpu-helper/crates/goby-index` (6,840 LOC, currently locked in by `TestNoGoMediaIndexBuilderInProductionCode`) parses containers to emit `goby.idx.v2`, while Go `internal/kernel/cmaf` (~11,500 LOC) still deserializes `goby.idx.v2` (`index_codec.go`), parses MKV Clusters/SimpleBlocks/lacing (`reader_mkv.go`, `mkv_window.go`), walks MP4 sample tables (`reader_mp4.go`), parses codec headers (`codec.go`), and muxes fMP4 (`mux.go`, `stream_segment.go`) at runtime. This split pays the maintenance cost of both languages plus a cross-language binary index contract.

**Decision:** Consolidate MKV, WebM, MP4, and MOV container parsing, on-demand sample indexing, and Tier 1/Tier 2 CMAF remuxing in **pure Go** (`internal/kernel/cmaf`). Retire `TestNoGoMediaIndexBuilderInProductionCode`, delete Rust `crates/goby-index`, and replace the cross-language `goby.idx.v2` wire contract with a Go-internal local cache format.

**Rationale (aligned with CPU > memory and high-concurrency goals):**

- **Zero IPC on the hottest media path.** Tier 1 (`cmaf_remux`) and Tier 2 (`demuxed_hybrid`) serve thousands of concurrent viewers and continuous seeks directly from Go's in-process 64 KiB `block_cache` and OS page cache to `http.ResponseWriter` without socket copies, context switches, or worker-pool slot contention. Moving remux into Rust would eliminate Go `internal/kernel/cmaf`, but at the cost of IPC serialization and losing direct in-process `block_cache` sharing on the highest-concurrency path.
- **Memory safety without subprocess overhead.** Pure-Go bounds-checked header parsing cannot segfault the server on malformed files, unlike C `libavformat` (which stays isolated inside `goby-media-worker`).
- **On-demand sub-10ms indexing.** Reading MP4 `moov` or MKV `Cues` lazily on first playback and caching the Go-native index on local NVMe makes newly scanned media immediately remux-playable without background index jobs, `LoopbackRangeProxy`, or CAS uploads.
- **Clean fallback boundary.** MP4/MOV/MKV/WebM cover the overwhelming majority of libraries. Rare legacy containers (MPEG-TS, AVI, WMV) and all deep codec/HDR/Dolby Vision probing and actual transcoding route to `goby-media-worker` (`libavformat` + `libplacebo`).

## Control plane, identity, and consistency

Because one `goby` instance owns all writes:

- **In-process invalidation replaces distributed buses.** Catalog, library, metadata, and account mutations invalidate in-memory caches directly after PG commit. Delete `cluster_events`, `cluster_events_state`, `internal/platform/bus`, and multi-stage startup watermark choreography.
- **Simplified identity and sessions.** Replace multi-key rotation rings (`goby_security_key_rings`, `keyring_manager`), `revocations`, `users.auth_state_txid` MVCC `xmin` reconciliation, and custom rate-limiter infrastructure with:
  - A single signing secret from configuration (with optional `PREVIOUS_SECRET` for manual rotation).
  - Opaque session tokens persisted in `auth_sessions` behind a 30–60s in-process LRU (evicted synchronously on logout or account disable).
  - Standard `golang.org/x/time/rate` (or reverse-proxy rate limiting) for login protection.
- **Stateless signed media URLs.** Playback negotiation mints a 2–5 minute HMAC-signed grant embedding the immutable route descriptor `(asset_id, storage_id, rel_path, media_revision, size, etag, allowed_actions)`. Media delivery validates the signature and serves bytes directly without querying `catalog` or `detail_cache`. Replacing a file bumps `media_revision`, which naturally mints a new URL and cache key.
- **SSE replaces WebSockets.** Replace `internal/platform/wshub` with standard HTTP Server-Sent Events (`text/event-stream`) for lightweight Admin/Player refresh hints (scan progress, job completion).

## Single-node Tantivy search

Keep `goby-search` as a local single-node Tantivy sidecar, while removing `search_outbox`, `search_outbox_state`, MVCC transaction-aware cursors, dual-consumer invalidation promotion (8,192-key budget), and the `index` role:

1. **Fast path (near-real-time).** After committing a catalog or metadata change, `goby` pushes the affected `item_id` or `library_id` into a bounded, coalescing in-process queue. A background goroutine flushes batches every 200ms–1s by reading current committed rows from PG and committing to local Tantivy.
2. **Crash and out-of-order safety net.** `catalog_items` carries a `search_updated_at` timestamp; `goby-search` stores `last_indexed_at`. On startup and every 5 minutes, a lightweight sweep indexes `WHERE search_updated_at >= last_indexed_at - interval '10 seconds'` using idempotent document upserts (the 10s overlap absorbs concurrent commit ordering without transaction-ID watermarks).
3. **Recovery.** If the local index directory is missing, corrupt, or behind a restored database, `goby` triggers an asynchronous full rebuild from PG.

## Playstate and watch history

Playstate moves from a distributed lease/receipt ledger to an in-memory coordinator backed by batched PostgreSQL writes:

- **In-memory active sessions and admission.** Delete `playback_active_leases` and its lease-reaper loop. Active playback tracking and concurrency limits live strictly in `goby` memory. After a restart, the next client heartbeat seamlessly re-registers or resumes.
- **Idempotent stop without a receipt table.** Delete `playback_terminal_receipts` (7-day retention table). Record `last_playback_id` and terminal status directly on `user_item_state`; repeated stops for the same `playback_id` return `200 OK` idempotently without double-counting completion.
- **Collapsed versioning.** Retain only `playback_id`, monotonic per-play `seq`, and `user_item_state.active_playback_id` (latest active presenter wins; delayed stops from a superseded `playback_id` cannot overwrite newer progress). Remove separate persisted `intent_revision`, `plan_revision`, and `resume_owner_version` state machines.
- **Coalesced bulk flushes.** Heartbeats update in-memory state only. Dirty `(user_id, item_id)` rows flush to PG in bulk `UNNEST`/`COPY` batches every 10–30 seconds and promptly on stop, reducing playstate WAL volume by 1–2 orders of magnitude.
- **Asynchronous container rollups.** `user_container_state` (Next Up / unwatched counts) updates asynchronously on stop or manual watched toggles rather than inside hot progress transactions.

## Storage, caching, and backup

### Two physical classes instead of one CAS

Replace the unified content-addressed blob store (`internal/platform/blob`), disk-backed pin-protected mark-sweep GC (`mark_index.go`, `gc.go`, `gc_pins.go`), custom Full/Metadata/Differential backup/verify/restore engine (`internal/platform/backup`), and global `dataset_generation` with a strict split:

1. **Rebuildable local derivatives (never backed up, never DB-GC'd).** Media sample indexes, extracted subtitles, thumbnails/BIF, resized artwork variants, and transcoded segments live in plain local NVMe cache directories keyed by `(asset_id, media_revision, kind)` under simple LRU/mtime disk budgets. Deleting this directory is always safe and non-destructive.
2. **Irreplaceable small curated objects.** User-uploaded posters, backdrops, avatars, and manual metadata overrides are stored either directly in a dedicated PostgreSQL TOAST table (`custom_blobs`) or a simple 1:1 object directory referenced by row key with soft-delete cleanup.

**Backup and restore.** Because all authoritative state lives in PostgreSQL (plus optional static custom-asset directory), operators use standard `pgBackRest` (true WAL-incremental backups) or `pg_dump` + `restic`. Restoring an installation simply restores PG and wipes the local derivative cache and Tantivy directory so both rebuild cleanly.

### Three-layer cache model

Collapse the current 7–8 overlapping cache layers into three clear layers:

1. **Origin read cache:** OS page cache for POSIX + Go's 64 KiB page-aligned singleflight `block_cache` for remote S3/WebDAV origins.
2. **Local NVMe segment and derivative cache:** Single-node memory ring + local disk spill. Delete the S3 shared segment tier (`internal/platform/segcache/tiered_store.go`), worker 30s `window_cache`, and rendezvous worker affinity keys.
3. **Thin API read cache:** Simple short-TTL in-process cache for hot home/browse reads, invalidated synchronously on write. Delete the 4-level epoch-fenced `detail_cache` (`Route`/`Source`/`Presentation`/`Full`) because `/media/v1/` no longer queries catalog cache on Range requests.

## Playback delivery, rate limiting, and compute execution

### Delivery paths and server-side rate limiting

- **Two Web Player delivery paths.** First-party playback uses strictly **Direct HTTP File** (native `<video>` HTTP Range) or **Unified Track-Independent CMAF/MSE** (video copy or window-encode; audio copy, client WASM, or server encode; client GPU subtitles or burn-in).
- **Thin HLS shell only.** Isolate HLS `.m3u8` generation strictly as a thin formatting layer over the same CMAF segment endpoints for Emby third-party clients and legacy Safari, with zero hidden fallback re-planning inside delivery handlers.
- **Remove the Service Worker Range bridge completely.** Delete `/goby-range-sw.js`, `web/player/src/lib/directRange.ts`, the Player parallel-direct-range setting, and the Admin live buffering-policy controls. Native `<video>` handles direct byte ranges without Service Worker interception or 2 MiB chunk reassembly; ahead buffering for packaged playback stays inside the MSE/MMS CMAF `segmentPump.ts` with zero Service Worker dependency.
- **Server-side rate limiting lives strictly on the server.** Enforce per-user concurrent media downloads and optional token-bucket bandwidth limits directly in Go HTTP middleware inside `goby`. Delete `playback_buffering_policy`, its revision/bus sync (`internal/core/playstate/buffering.go`), and ingress asset-affinity requirements.

### Unified `goby-media-worker` design

Replace Go `cmd/goby-worker`, Go `internal/kernel/gpupool`, the three Rust helper binaries (`goby-gpu-helper`, `goby-cpu-helper`, `goby-font-helper`), and the dual wire layers (`helperwire` + `workerwire`) with **one Rust binary (`goby-media-worker`)** built from a single Cargo workspace (`cmd/goby-media-worker/`):

```mermaid
flowchart LR
    Goby["goby (single Go worker client)"] -->|"HTTP/2 + mediaframe.v1 (local UDS or remote TLS)"| Sup["goby-media-worker serve (crash-safe Rust supervisor)"]
    Sup -->|"internal pipe"| GPU["exec --profile gpu (PersistentHwState: window_cmaf, audio_cmaf)"]
    Sup -->|"internal pipe"| CPU["exec --profile cpu (no GPU init: probe, audio_cmaf, bif, markers, subs, imaging)"]
    Sup -->|"internal pipe"| Font["exec --profile font (no GPU/libav: subset_font)"]
```

#### Single binary, three isolated child profiles

The `goby-media-worker` executable runs in two modes via self-exec (`std::env::current_exe()`):

- **`goby-media-worker serve`**: Runs the HTTP/2 server, hardware capability probe, warm child pool, slot accounting, and (in remote mode) periodic 5-second memory heartbeats to `goby`. The supervisor process **never** initializes Vulkan/VAAPI/NVENC/QSV drivers or runs `libav` decoding/encoding in-process, keeping it tiny (~10 MiB RSS) and immune to native media crashes.
- **`goby-media-worker exec --profile <gpu|cpu|font>`**: Isolated child subprocesses managed exclusively by the Rust supervisor:
  - `gpu`: Holds `PersistentHwState` (`goby-video`, `goby-placebo`, `goby-audio`), serves `window_cmaf` and `audio_cmaf`, keeps a bounded warm pool (default `min_warm=1`), reaps idle children, and recycles after `max_jobs` (e.g., 256) to bound driver memory leaks.
  - `cpu`: Skips GPU initialization completely (zero VRAM footprint), holds `AudioSessionCache` (`goby-audio`, `goby-cpu-jobs`, `goby-libav`), and serves `probe`, `audio_cmaf`, `bif`, `detect_markers`, `extract_subs`, `imaging`, and exotic container demux.
  - `font`: Skips both GPU and `libav` initialization (`goby-font-subset`) and serves `subset_font`.

A segfault or driver hang inside any child kills only that child; the supervisor emits a structured `mediaframe.v1` `ERROR` frame (or HTTP error), respawns with bounded backoff, and leaves `goby` and other active jobs unaffected.

#### Unified HTTP/2 + `mediaframe.v1` contract

Local (`--listen unix:///run/goby/worker.sock`, `0600` socket permissions) and remote (`--listen https://0.0.0.0:9443` with TLS + static Bearer token or mTLS) expose the exact same four endpoints, eliminating HMAC nonce-replay shards, clock-skew checks, and key-epoch rotation headers:

| Endpoint | Purpose | Transport |
| --- | --- | --- |
| `GET /v1/capabilities` | Hardware codec matrix, total/free slots per profile, draining state | JSON |
| `POST /v1/stream` | `window_cmaf` / `audio_cmaf` streaming encode | JSON `X-Goby-Spec` + optional `demux_stream`/subtitle body → `application/vnd.goby.mediaframe.v1` stream |
| `POST /v1/jobs/{kind}` | Bounded one-shot jobs (`probe`, `bif`, `detect_markers`, `extract_subs`, `imaging`, `subset_font`) | JSON spec (or inline bytes) → JSON metadata or binary output |
| `POST /v1/drain`, `GET /healthz` | Withdraw new capacity while active jobs finish; liveness | JSON / HTTP status |

**Fast cancellation:** When `goby` cancels an HTTP/2 `POST /v1/stream` request (stale seek with zero remaining subscribers), the supervisor flips the child's `CancelState` immediately and sends `SIGKILL` if the child does not exit or abort within 250ms, reclaiming the encode slot promptly.

#### Source media access without `LoopbackRangeProxy`

Delete `internal/core/media/range_proxy.go` (`LoopbackRangeProxy`, which currently spawns an ephemeral `127.0.0.1:0` HTTP server per helper job):

- **Local POSIX:** Pass the read-only file path directly to the local worker (zero-copy via OS page cache).
- **S3 / WebDAV:** Pass a short-lived **Presigned URL** (for S3) directly in the job spec so `goby-media-worker` reads source ranges without Go-in-the-middle byte copying.
- **Fallback (remote worker reading POSIX on `goby`, or private WebDAV credentials):** Serve through **one** shared internal range route on `goby` (`GET /internal/range/{signed_token}`) backed by `block_cache` / `ServeContent`, or push bounded windows as the `POST /v1/stream` `demux_stream` request body.

#### Consolidation deletion inventory (~14,000 LOC removed)

- **Go removed (~6,950 LOC):** `cmd/goby-worker/`, `internal/kernel/gpupool/`, `internal/kernel/helperwire/`, `internal/kernel/workerwire/`, `internal/mediaplane/compute/adapter.go`, `internal/core/media/range_proxy.go`, and `internal/kernel/ffmpeg/` (replaced by one thin ~300-LOC `internal/kernel/workerclient` package holding the HTTP/2 client and request/capability DTOs).
- **Rust removed (~7,360 LOC):** `crates/goby-index/` (6,840 LOC), `bins/goby-gpu-helper/`, `bins/goby-cpu-helper/`, `bins/goby-font-helper/` (523 LOC), and the external Go-facing portions of `crates/goby-helper-wire/` (shrunk to a minimal internal supervisor↔child pipe protocol).

### Simplified compute scheduling

- **Two-rule compute scheduler.** Replace the multi-class credit, burst-rescue, and cost-estimation heuristics in `internal/core/compute/slot_pool.go` with:
  1. **Strict two-tier priority:** `immediate playhead demand` ordered by Earliest Deadline First (EDF), strictly ahead of speculative `prefetch`.
  2. **Small work units + immediate cancellation:** Force single-segment batches (e.g., 2s GOP/segments) whenever slots are contested, and immediately cancel the HTTP/2 `POST /v1/stream` call when a seek obsoletes it and zero other subscribers remain.
- **In-memory worker registry.** Delete the `compute_workers` PG table; remote `goby-media-worker` instances register via 5-second heartbeats held strictly in `goby` memory.

## Library ingest, catalog maintenance, and testing

- **Directory-tree scan reconciliation.** Replace the cross-backend UTF-8 `COLLATE "C"` global merge-join, ancestor-closing partition state machine, and resumable `libraries.scan_cursor` checkpoints (`scanner.go`, `partition.go`, `missing_paths.go`) with directory-by-directory reconciliation (`WHERE library_id = $1 AND parent_dir = $2`). Track seen `asset_id`s during a clean full scan in a compact in-memory sorted `uint64` slice or Roaring Bitmap (a few MB for 10M files, zero PG WAL writes for unchanged files), diff active IDs at EOF in batches, and run a single post-pass `(size, partial_hash)` move matcher between missing and newly discovered files.
- **Deterministic background job caps.** Keep the PG `jobs` table for crash durability, but remove the 5-signal local Governor (`internal/platform/obs/governor.go`). Use fixed per-kind concurrency limits and simply pause low-priority background jobs whenever active foreground transcode slots > 0.
- **Asynchronous catalog counts and lean metadata.** Refresh `library_item_counts` and `container_item_counts` asynchronously after scan completion (or via 60s cached `COUNT(*)`) to remove write-time hot-row lock contention. Simplify `identity_graph` merges/splits so they do not lock tens of thousands of user playstate rows or maintain undo chains. Keep one-way read-only `.nfo` import and drop the proprietary `.goby.json` bidirectional export codec (`internal/kernel/metacodec`, `service_export.go`).
- **Real PG17 tests instead of hand-written memory DBs.** Delete hand-written in-memory PostgreSQL emulators (`catalogtest/memory_repo.go`, `identity/memory_repo.go`, `playstate/memory_store.go`, `catalog/mem_index.go`) and run repository tests against fast ephemeral PG17 template databases / per-test rolled-back transactions.

## Schema and removal inventory

### Tables removed from the 37-table baseline (~25 tables remaining)

| Removed table(s) | Reason |
| --- | --- |
| `cluster_events`, `cluster_events_state` | Single-instance control plane uses synchronous in-process invalidation |
| `search_outbox`, `search_outbox_state` | Replaced by in-process dirty queue + `search_updated_at` catch-up sweep |
| `playback_active_leases`, `playback_terminal_receipts` | Active plays live in memory; idempotent stop lives on `user_item_state` |
| `playback_buffering_policy` | Replaced by server-side Go middleware limits and static config |
| `goby_security_key_rings`, `revocations` | Replaced by config secret + PG `auth_sessions` with short-TTL memory LRU |
| `compute_workers` | Transient worker heartbeats live in memory |
| `library_item_counts`, `container_item_counts` | Replaced by async post-scan refresh or short-TTL cached counts |

### Recommended phased execution order

Each phase preserves a passing build and working server on `main`:

1. **Phase 1 — Control-plane, SW bridge & schema pruning:** Remove 6 node roles (`roles.go`), `cluster_events`/`internal/platform/bus`, `revocations`, `goby_security_key_rings`/`keyring_manager`, `auth_state_txid` MVCC reconciliation, `playback_buffering_policy`, `/goby-range-sw.js` and `web/player/src/lib/directRange.ts` (replacing with server-side Go middleware limits), `wshub` (replace with SSE), and `compute_workers`.
2. **Phase 2 — Playstate & search simplification:** Move active leases to memory, fold stop idempotency into `user_item_state`, enable 10–30s batched progress flushes, and switch `goby-search` from `search_outbox` to in-process queue + `search_updated_at` sweep.
3. **Phase 3 — Storage, cache & backup teardown:** Split derivatives into local NVMe cache dirs, move small custom blobs out of CAS, remove `internal/platform/blob` GC, `internal/platform/backup`, `dataset_generation`, S3 segment tier, worker `window_cache`, and 4-level `detail_cache` (move route facts into signed media URLs).
4. **Phase 4 — Unified media executor & pure-Go indexing:** Delete Rust `crates/goby-index` and `index_codec` (pure-Go on-demand MP4/MKV indexing); consolidate `cmd/goby-worker` + 3 Rust helpers + `internal/kernel/gpupool` into single Rust `goby-media-worker` speaking `mediaframe.v1`; delete `LoopbackRangeProxy`; simplify `slot_pool.go` to EDF + immediate stale-seek cancellation.
5. **Phase 5 — Ingest, catalog & test cleanup:** Replace byte-ordered partitioned scan/cursor with directory-tree reconciliation + seen-ID bitmap; simplify `identity_graph`, `.nfo`-only import, and replace hand-written memory repos with PG17 template tests; embed Web Player and Admin UI into single `goby` image.
