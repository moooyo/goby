# Goby target architecture (simplified single-instance design)

[Current implementation](README.md) · [Runtime and consistency](clean-room-architecture-rfc.md) · [Library and storage](library-and-storage.md) · [Playback](playback.md)

This document defines the target architecture for Goby when designed from first principles without multi-replica high availability (HA) or strong distributed consistency requirements. **Status: Converged and superseded by v8 on `main`.** All initial single-instance simplification phases landed, and subsequent v6–v8 convergence further refined five areas described in the original blueprint below: (1) `goby-media-worker` split into two dedicated zero-network binaries (`goby-video-worker` running a unified 3-stage async pipeline with safe Rust `libplacebo` atlas/VA-API texture-pool state and lane-multiplexed `goby-cpu-worker` with resident 8 MiB `memfd` Slab IPC), coordinated under a single `compute.Scheduler` over a pure-supervisor `gpupool.Pool` and code-generated Go↔Rust `helperwire` IDL (`schema.json`); (2) `goby-search` uses a disk-backed `MmapDirectory` Tantivy index (`GOBY_SEARCH_DIR`, defaulting to `<GOBY_BLOB_DIR>/search`) with an atomic `goby_search_meta.json` watermark for zero-downtime warm restarts, bounded keyset incremental sweeps, and multi-threaded cold rebuilds; (3) Tier-1 MKV/MP4 indexing, CMAF remux, `GBRA` raw-audio packing, and embedded subtitle extraction (with authoritative `.ass-fonts.json` / `.pgs-manifest.json` sidecars and HarfBuzz `scan_font_names`) converged onto the canonical Rust engine (`goby-cpu-worker` + `goby-mediaframe`) writing directly into `segcache` `memfd` Arena FDs (`sendfile(2)`), retiring Go's duplicate container/CMAF and subtitle runtime fallback parsers; (4) PostgreSQL converged on single-source-of-truth `catalog_item_external_ids`, temp-table `pgx.CopyFrom` bulk ingest, `QueryExecModeExec` for dynamic facet queries, and 256-shard LRU `DiskReadThroughCache`; and (5) declarative `httpedge.Registry` auth middleware, shared `core/catalog` pushdown + `playback.SessionFacade` across `/api/v1` and `/emby`, and a lazy code-split Web Player (`-43.6%` `PlayerPage` chunk) with Canvas 2D `ImageBitmap` subtitles, 24-bit streaming WASM audio, `PlayerUIContext`, and shared `web/shared` UI primitives landed. See the [current architecture chapters](README.md) for the live v8 implementation; the sections below are retained as historical single-instance design rationale.

## Premises and non-goals

Goby is a high-performance, self-hosted media server for Web Player, Web Admin, and third-party Emby-compatible clients. The target design optimizes for four performance workloads—with **CPU efficiency prioritized over memory**:

1. Large-library discovery, rescan, metadata ingest, and immediate playback.
2. Large registered user populations with deep watch histories.
3. High concurrent playback across direct delivery, remuxing, and transcoding.
4. Concurrent continuous seeking with minimal wasted encode work.

The following operational assumptions explicitly govern what the architecture **does not** build:

- **Single-instance, single-host deployment.** One `goby` instance is the sole network server, owning all catalog writes, identity, planning, search projection, playstate, media delivery, and local media-compute subprocesses. There is no multi-node cluster and no remote GPU worker tier. Brief restarts (seconds) and offline maintenance windows are acceptable.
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
    Clients["Web Player, Web Admin, Emby clients"] --> Goby["goby (sole Go server: HTTP + control plane + embedded UI)"]
    Goby --> PG[("PostgreSQL 17 (sole transaction authority + small custom assets)")]
    Goby -->|"local subprocess (pipe/UDS)"| Search["goby-search (local Tantivy)"]
    Goby --> Origin[("Read-only source media: POSIX / S3 / WebDAV")]
    Goby --> Cache["Local NVMe rebuildable cache (pages, segments, indexes, derivatives)"]
    Goby -->|"local subprocess os/exec + pipe (mediaframe.v1)"| Worker["goby-media-worker (zero-network Rust media subprocess)"]
    Worker --> Origin
    PG -.->|"pgBackRest / restic"| Backup[("Standard external backup")]
```

### Binary and protocol consolidation

The backend converges from **6 executables and 4 custom wire protocols** to **1 network server (`goby`) + 2 local Rust subprocess binaries (`goby-search`, `goby-media-worker`)**, deployed strictly as a **2-container stack** (`goby` + `postgres:17`):

| Unit | Owns | Interface |
| --- | --- | --- |
| `goby` (Go, `CGO_ENABLED=0`) | Sole network server: Native/Admin/Emby HTTP APIs, embedded Web Player and Web Admin static assets, direct HTTP range delivery, pure-Go MKV/MP4 indexing and CMAF remux, in-memory playstate, local subprocess pool, compute and job scheduling | Public HTTP/2, PostgreSQL 17, local child pipes/UDS |
| `goby-search` (Rust, local child) | Single local Tantivy index for low-latency CJK and fuzzy catalog search | Spawned and supervised locally by `goby` over pipe/UDS; kept separate from `goby-media-worker` so GPU/decoder faults never affect search |
| `goby-media-worker` (Rust, local child) | Pure synchronous, zero-network native media executor (`--profile gpu|cpu`; `subset_font` executes on `--profile cpu`) for deep probing (`libavformat`), video/audio transcode (`libplacebo` → Vulkan Video / software) with pure-Rust zero-copy CMAF output (`goby-mediaframe`, replacing `libavformat` output muxing), exotic container demux, BIF/thumbnails, subtitle extraction, and ASS font subsetting | Supervised by single-slot `internal/kernel/gpupool` over local `helperwire` Unix sockets; JSON spec + `SCM_RIGHTS` FDs in, `mediaframe.v1` / Arena FD / JSON / binary out |

The six server node roles (`all`, `api`, `delivery`, `index`, `ingest`, `maintenance`), the entire remote worker tier (`cmd/goby-worker`, `workerwire`, `compute_workers`, `internal/core/compute/remote_runner.go`, `registry.go`, Admin Workers UI/API), and the three separate Rust helper executables (`goby-gpu-helper`, `goby-cpu-helper`, `goby-font-helper`) are removed. There is **no Rust HTTP/TLS/async server** anywhere in the system.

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
- **SSE replaces WebSockets for first-party UIs.** Replace `internal/platform/wshub` and `internal/api/v1/events.go` WS logic with standard HTTP Server-Sent Events (`text/event-stream`) for lightweight Admin/Player refresh hints (scan progress, job completion). Third-party Emby clients keep only a minimal KeepAlive-only `/embywebsocket` stub inside `internal/compat/emby`.
- **Keep outbound SSRF protection.** Retain `internal/platform/netguard` (244 LOC) for WebDAV and TMDB outbound HTTP safety.

### Startup, graceful shutdown, and retention

With multi-stage event-stream watermarking removed, the single-instance lifecycle is linear and guarantees zero watch-progress loss on clean restarts:

1. **Startup:** Open PostgreSQL pools → load the signing secret (auto-generating and persisting one on first boot if unset in env so restarts do not invalidate live 2–5 minute media URLs) → spawn local `goby-search` (triggering async timestamp catch-up) and run one-shot `goby-media-worker` hardware capability probing → start the HTTP listener and background job/retention loops.
2. **Graceful shutdown:** Stop accepting new HTTP requests → **synchronously flush all dirty in-memory playstate rows to PostgreSQL** → stop background jobs and cancel/reap local `goby-media-worker` and `goby-search` subprocesses → close PostgreSQL pools.
3. **Retention:** Without a separate `maintenance` node role, `goby` runs a lightweight daily cleanup loop pruning append-only `playback_events` and `audit_logs` beyond a configurable retention window (default 90 days).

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
- **Atomic watched-state rollups.** A completed stop or manual watched toggle updates `user_item_state` and the affected `user_container_state` rows in one PostgreSQL transaction. Next Up caches are invalidated after commit. Heartbeat progress still flushes in batches and does not update watched counts.

## Storage, caching, and backup

### Two physical classes instead of one CAS

Replace the unified content-addressed blob store (`internal/platform/blob`), disk-backed pin-protected mark-sweep GC (`mark_index.go`, `gc.go`, `gc_pins.go`), custom Full/Metadata/Differential backup/verify/restore engine (`internal/platform/backup`), and global `dataset_generation` with a strict split:

1. **Rebuildable local derivatives (never backed up, never DB-GC'd).** Media sample indexes, extracted subtitles, thumbnails/BIF, resized artwork variants, and transcoded segments live in plain local NVMe cache directories keyed by `(asset_id, media_revision, kind)` under simple LRU/mtime disk budgets. Deleting this directory is always safe and non-destructive.
2. **Irreplaceable small curated objects.** User-uploaded posters, backdrops, avatars, and manual metadata overrides are stored either directly in a dedicated PostgreSQL TOAST table (`custom_blobs`) or a simple 1:1 object directory referenced by row key with soft-delete cleanup.

**Backup and restore.** Because all authoritative state lives in PostgreSQL (plus optional static custom-asset directory), operators use standard `pgBackRest` (true WAL-incremental backups) or `pg_dump` + `restic`. Restoring an installation simply restores PG and wipes the local derivative cache and Tantivy directory so both rebuild cleanly.

### Three-layer cache model

Collapse the current 7–8 overlapping cache layers into three clear layers:

1. **Origin read cache:** Local POSIX sources bypass `BlockReadAheadCache` directly via the OS page cache; remote S3/WebDAV origins share Go's 64-sharded, 64 KiB page-aligned singleflight `BlockReadAheadCache`.
2. **Local NVMe segment and derivative cache:** Single-node memory ring + local disk spill. Delete the S3 shared segment tier (`internal/platform/segcache/tiered_store.go`), worker 30s `window_cache`, and rendezvous worker affinity keys.
3. **Thin API read cache:** Unified `catalog.Service` (no `catalog.Index` or `homeLatestCache`) with sharded `DetailCache`, `HomeCache`, and 64-shard `playstateoverlay`, invalidated synchronously on write. Delete the 4-level epoch-fenced `detail_cache` (`Route`/`Source`/`Presentation`/`Full`) because `/media/v1/` no longer queries catalog cache on Range requests.

## Playback delivery, rate limiting, and compute execution

### Delivery paths and server-side rate limiting

- **Two Web Player delivery paths.** First-party playback uses strictly **Direct HTTP File** (native `<video>` HTTP Range) or **Unified Track-Independent CMAF/MSE** (video copy or window-encode; audio copy, client WASM, or server encode; client GPU subtitles or burn-in).
- **Thin HLS shell only.** Isolate HLS `.m3u8` generation strictly as a thin formatting layer over the same CMAF segment endpoints for Emby third-party clients and legacy Safari, with zero hidden fallback re-planning inside delivery handlers.
- **Remove the Service Worker Range bridge completely.** Delete `/goby-range-sw.js`, `web/player/src/lib/directRange.ts`, the Player parallel-direct-range setting, and the Admin live buffering-policy controls. Native `<video>` handles direct byte ranges without Service Worker interception or 2 MiB chunk reassembly; ahead buffering for packaged playback stays inside the MSE/MMS CMAF `segmentPump.ts` with zero Service Worker dependency.
- **Server-side rate limiting lives strictly on the server (including Emby).** Enforce per-user concurrent media downloads and optional token-bucket bandwidth limits directly in Go HTTP middleware inside `goby`, wrapping **both** `/media/v1/*` and all Emby streaming/download routes with zero bypass. Delete `playback_buffering_policy`, its revision/bus sync (`internal/core/playstate/buffering.go`), and ingress asset-affinity requirements.

### Unified local `goby-media-worker` design (zero Rust server)

Because all media compute runs locally on the same host as `goby`, there is no remote worker protocol and no Rust network server (`tokio`, `hyper`, `rustls`, or a separate supervisor daemon are unnecessary). Replace Go `cmd/goby-worker`, `workerwire`, remote compute scheduling, and the three Rust helper binaries (`goby-gpu-helper`, `goby-cpu-helper`, `goby-font-helper`) with **one pure-synchronous, zero-network Rust executable (`goby-media-worker`)** managed directly by `goby` via `os/exec` and local pipes:

```mermaid
flowchart LR
    Goby["goby (sole Go server + single-slot gpupool)"] -->|"helperwire UDS + SCM_RIGHTS"| GPU["goby-media-worker --profile gpu (PersistentHwState: window_cmaf, audio_cmaf via pure-Rust goby-mediaframe)"]
    Goby -->|"helperwire UDS + SCM_RIGHTS"| CPU["goby-media-worker --profile cpu (no GPU init: probe, audio_cmaf, bif, markers, subs, imaging, subset_font)"]
```

#### One binary, two isolated local subprocess profiles

`goby` spawns warm child processes directly via single-slot `internal/kernel/gpupool` with `goby-media-worker --profile <gpu|cpu>` (plus one-shot CLI invocations for startup hardware-matrix probing and GPU shader warmup):

- **`--profile gpu`**: Initializes `PersistentHwState` (`goby-video`, `goby-placebo`, `goby-audio`, `goby-mediaframe`), serves `window_cmaf` and `audio_cmaf` using the pure-Rust zero-copy CMAF writer (`goby-mediaframe`, replacing `libavformat` output muxing). `goby` keeps a small warm pool (default `min_warm=1`), reaps idle children, and recycles a child after `max_jobs` (e.g., 256) to bound GPU driver memory leaks.
- **`--profile cpu`**: Skips GPU initialization completely (zero VRAM footprint), holds `AudioSessionCache` (`goby-audio`, `goby-cpu-jobs`, `goby-font-subset`, `goby-libav`, `goby-mediaframe`), and serves `probe`, `audio_cmaf`, `bif`, `detect_markers`, `extract_subs`, `imaging`, `subset_font`, and exotic container demux.

A segfault or driver hang inside any child kills only that child process; `goby` detects EOF/exit, surfaces a clean job error, respawns a replacement child with bounded backoff, and keeps the HTTP server and all other active jobs unaffected.

#### Minimal local worker contract (no network stack)

Single-slot `internal/kernel/gpupool` supervises each local `goby-media-worker` child (one active job per worker slot) over a local `helperwire` Unix domain socket with `SCM_RIGHTS` FD passing:

- **Control & streaming output:** `goby` sends a JSON job spec with `in`/`out`/`arena` FDs and reads either a `mediaframe.v1` stream (`window_cmaf`, `audio_cmaf`, emitting 40-byte `FlagArenaOffset` descriptors backed by zero-copy `goby-mediaframe` Arena FD writes) or a single JSON/binary result (`probe`, `bif`, `detect_markers`, `extract_subs`, `imaging`, `subset_font`).
- **Fast cancellation:** When a viewer seeks and zero other subscribers remain, `goby` signals cancellation and issues `SIGKILL` if the child does not abort within 250ms, reclaiming the encode slot immediately.

#### Source media access without `LoopbackRangeProxy`

Delete `internal/core/media/range_proxy.go` (`LoopbackRangeProxy`, which currently spawns an ephemeral `127.0.0.1:0` HTTP server per helper job):

- **Local POSIX:** Pass the read-only file path directly in the job spec (zero-copy via OS page cache).
- **S3 / WebDAV:** Pass a short-lived **Presigned URL** (for S3) directly in the job spec so `goby-media-worker` reads source ranges without Go-in-the-middle byte copying, or fall back to **one** shared internal local range endpoint on `goby` backed by `block_cache` / `ServeContent` when credentials must stay private inside `goby`.

#### Consolidation deletion inventory (~15,000+ LOC removed)

- **Go removed (~7,800+ LOC):** `cmd/goby-worker/`, `internal/kernel/workerwire/`, `internal/core/compute/remote_runner.go`, `internal/core/compute/registry.go`, Admin Workers API/UI, `internal/mediaplane/compute/adapter.go`, `internal/core/media/range_proxy.go`, `internal/kernel/ffmpeg/`, and multi-slot multiplexing in `internal/kernel/gpupool/` (simplified to single-slot local worker pools).
- **Rust removed (~8,400+ LOC):** `crates/goby-index/` (6,840 LOC), `bins/goby-gpu-helper/`, `bins/goby-cpu-helper/`, `bins/goby-font-helper/` (523 LOC), and most of `crates/goby-helper-wire/` (1,487 LOC → ~250 LOC simple synchronous pipe loop).

### Simplified compute scheduling

- **Two-rule local compute scheduler.** Replace the multi-class credit, burst-rescue, cost-estimation, and remote-affinity heuristics in `internal/core/compute/slot_pool.go` with:
  1. **Strict two-tier priority:** `immediate playhead demand` ordered by Earliest Deadline First (EDF), strictly ahead of speculative `prefetch`.
  2. **Small work units + immediate cancellation:** Force single-segment batches (e.g., 2s GOP/segments) whenever slots are contested, and immediately cancel/kill the local child job when a seek obsoletes it and zero other subscribers remain.

## Library ingest, catalog maintenance, and testing

- **Directory-tree scan reconciliation.** Replace the cross-backend UTF-8 `COLLATE "C"` global merge-join, ancestor-closing partition state machine, and resumable `libraries.scan_cursor` checkpoints (`scanner.go`, `partition.go`, `missing_paths.go`) with directory-by-directory reconciliation (`WHERE library_id = $1 AND parent_dir = $2`). Track seen `asset_id`s during a clean full scan in a compact in-memory sorted `uint64` slice or Roaring Bitmap (a few MB for 10M files, zero PG WAL writes for unchanged files), diff active IDs at EOF in batches, and run a single post-pass `(size, partial_hash)` move matcher between missing and newly discovered files.
- **Deterministic background job caps.** Keep the PG `jobs` table for crash durability, but remove the 5-signal local Governor (`internal/platform/obs/governor.go`). Use fixed per-kind concurrency limits and simply pause low-priority background jobs whenever active foreground transcode slots > 0.
- **Asynchronous catalog counts and lean metadata.** Refresh `library_item_counts` and `container_item_counts` asynchronously after scan completion (or via 60s cached `COUNT(*)`) to remove write-time hot-row lock contention. Simplify `identity_graph` merges/splits so they do not lock tens of thousands of user playstate rows or maintain undo chains. Keep one-way read-only `.nfo` import and drop the proprietary `.goby.json` bidirectional export codec (`internal/kernel/metacodec`, `service_export.go`).
- **Real PG17 tests instead of hand-written memory DBs.** Delete hand-written in-memory PostgreSQL emulators (`catalogtest/memory_repo.go`, `identity/memory_repo.go`, `playstate/memory_store.go`, `catalog/mem_index.go`) and run repository tests against fast ephemeral PG17 template databases / per-test rolled-back transactions.

## Emby compatibility adapter simplification

Keep `internal/compat/emby` strictly as a thin, one-way read-and-playback translation shell for modern third-party clients (Infuse, VidHub, Emby/Jellyfin apps, Kodi), shrinking it from ~7,300 LOC to ~3,000–3,500 LOC:

- **Remove Emby Remote Control / Cast / PlayTo and bus fanout.** Delete `topicEmbyRemoteControl`, the 16,384-entry 24-hour `remoteCaps` cache/pruner, `POST /emby/Sessions/{id}/Playing/{command}` relay, `bus.Bus` and `wshub` dependencies, and WebSocket `LibraryChanged`/`UserDataChanged` broadcast fanout. Return `204 No Content` for `POST /emby/Sessions/Capabilities[/Full]` and shrink `websocket.go` (388 LOC) to a ~40-line KeepAlive-only `/embywebsocket` stub.
- **Unify media delivery and rate limiting.** Route Emby stream, download, image, BIF, and subtitle delivery through the same signed-URL / `mediaplane` HTTP chain wrapped by the shared Go concurrency and token-bucket rate-limit middleware. Eliminate per-request `catalog.GetDetail` re-fetches and CAS `BlobKey` lookups in `subtitle_handlers.go`.
- **Trim `device_profile.go` (936 → ~300 LOC).** Focus translation on the four profile fields modern players rely on (`DirectPlayProfiles`, `MaxStreamingBitrate`, video `CodecProfiles` codec/profile/level/bit-depth, and `SubtitleProfiles` delivery method) mapped directly into `playback.ClientCapabilities`.
- **Keep Emby focused on consumption and playstate.** Retain browsing, search, playback, resume, played/favorite toggles, and read-only Collections/Playlists (`GET`), while replacing niche extras (`ThemeMedia`, `Intros`, `SpecialFeatures`, `LocalTrailers`, `DisplayPreferences`) with minimal empty/`204` stubs rather than hundreds of lines of DTO mapping.

## Frontend, API contracts, deployment, and `archlint` alignment

Backend simplification stays in lockstep with UI, OpenAPI, OCI packaging, and CI guardrails:

- **Admin UI and API cleanup.** Remove `web/admin/src/pages/WorkersPage.tsx` and `internal/api/v1/workers.go`; remove `internal/api/admin/buffering.go` and live parallel-buffering controls; remove the custom CAS backup/verify/restore command generator from `RecoveryPage.tsx` and `internal/api/admin/recovery.go`; trim multi-node, outbox, CAS-GC, and remote-worker sections from `DiagnosticsPage.tsx` and `internal/core/catalog/diagnostics/diagnostics.go`. Update `docs/api/v1-openapi.yaml`, `docs/api/admin-v1-openapi.yaml`, and `web/shared/generated/*` in the same commit whenever routes change.
- **Minimal OCI deployment (`deploy/oci/`), `internal/webui`, and API parity.** Embed Web Player (`/`) and Web Admin (`/admin`) inside the single `goby` binary/image via `internal/webui` with pooled gzip compression and immutable content-hashed assets (including hashed WASM audio binaries). Consolidate HTTP edge helpers in `internal/api/httpedge` and enforce OpenAPI ↔ Go DTO alignment via `TestOpenAPIGoSchemaParity`. Delete `Dockerfile.worker`, `compose.homogeneous-ha.yaml`, `compose.ha-proxy.override.yaml`, asset-affinity `Caddyfile.example` rules, and standalone frontend `nginx.conf` files, leaving **1 `Dockerfile`, 1 `compose.yaml` (`goby` + `postgres:17`), optional GPU device overrides, and `goby.env.example`**.
- **Retire obsolete `internal/archlint` guardrails in lockstep:**
  - Phase 1–5: Update `TestCleanRoomArchitectureGuardrails` as roles, bus, and CAS are removed.
  - Phase 2: Retire `TestOutboxWriteBoundaryAndZeroTriggersGuardrail` together with `internal/platform/pg/outbox.go`.
  - Phase 4: Retire `TestNoGoMediaIndexBuilderInProductionCode` when pure-Go MP4/MKV indexing replaces Rust `crates/goby-index`.
  - Phase 5: Retire `TestPlayerNginxProxyContract` and `TestAdminNginxAndCaddyProxyContracts` once Web UIs are embedded inside `goby`.

## Schema and removal inventory

### Tables removed from the 37-table baseline (~25 tables remaining)

| Removed table(s) | Reason |
| --- | --- |
| `cluster_events`, `cluster_events_state` | Single-instance control plane uses synchronous in-process invalidation |
| `search_outbox`, `search_outbox_state` | Replaced by in-process dirty queue + `search_updated_at` catch-up sweep |
| `playback_active_leases`, `playback_terminal_receipts` | Active plays live in memory; idempotent stop lives on `user_item_state` |
| `playback_buffering_policy` | Replaced by server-side Go middleware limits and static config |
| `goby_security_key_rings`, `revocations` | Replaced by config secret + PG `auth_sessions` with short-TTL memory LRU |
| `compute_workers` | No remote worker cluster; all media execution runs in local subprocesses |
| `library_item_counts`, `container_item_counts` | Replaced by async post-scan refresh or short-TTL cached counts |

### Recommended phased execution order

Each phase preserves a passing build and working server on `main`:

1. **Phase 1 — Control-plane, SW bridge, remote workers & Emby bus pruning:** Remove 6 node roles (`roles.go`), `cluster_events`/`internal/platform/bus`, `revocations`, `goby_security_key_rings`/`keyring_manager`, `auth_state_txid` MVCC reconciliation, `playback_buffering_policy`, `/goby-range-sw.js` and `web/player/src/lib/directRange.ts` (replacing with unified server-side Go middleware limits covering both `/media/v1/*` and Emby), `wshub` (replace with SSE for first-party UIs and ~40-LOC KeepAlive stub for Emby), Emby Remote Control/Cast (`topicEmbyRemoteControl`, `remoteCaps`), and the remote worker tier (`cmd/goby-worker`, `workerwire`, `compute_workers`, `remote_runner.go`, `registry.go`, `WorkersPage.tsx`, `api/v1/workers.go`); sync OpenAPI and generated TS SDK.
2. **Phase 2 — Playstate & search simplification:** Move active leases to memory (with synchronous dirty-progress flush on graceful shutdown), fold stop idempotency into `user_item_state`, enable 10–30s batched progress flushes, add daily 90-day retention pruning for `playback_events`/`audit_logs`, switch `goby-search` from `search_outbox` to in-process queue + `search_updated_at` sweep, and delete `internal/platform/pg/outbox.go` + `TestOutboxWriteBoundaryAndZeroTriggersGuardrail`.
3. **Phase 3 — Storage, cache & backup teardown:** Split derivatives into local NVMe cache dirs, move small custom blobs out of CAS, remove `internal/platform/blob` GC, `internal/platform/backup`, `dataset_generation`, S3 segment tier, `RecoveryPage.tsx` CAS command generator, and 4-level `detail_cache` (move route facts into signed media URLs shared by Native and Emby).
4. **Phase 4 — Local `goby-media-worker` & pure-Go indexing:** Delete Rust `crates/goby-index` and `index_codec` (pure-Go on-demand MP4/MKV indexing; retire `TestNoGoMediaIndexBuilderInProductionCode`); collapse 3 Rust helpers into one zero-network local `goby-media-worker --profile <gpu|cpu>` binary (with `subset_font` on `--profile cpu` and pure-Rust `goby-mediaframe` CMAF output) managed by single-slot `internal/kernel/gpupool`; delete `LoopbackRangeProxy`; simplify `slot_pool.go` to EDF + immediate stale-seek cancellation.
5. **Phase 5 — Ingest, catalog, Emby trim, embedded UI & test cleanup:** Replace byte-ordered partitioned scan/cursor with directory-tree reconciliation + seen-ID bitmap; simplify `identity_graph`, `.nfo`-only import, `DiagnosticsPage.tsx`, and Emby `device_profile.go`/niche extras; replace hand-written memory repos with PG17 template tests; embed Web Player and Admin UI via `internal/webui`, prune `deploy/oci/` to 2 containers, and retire Nginx/Caddy proxy archlint contracts.
