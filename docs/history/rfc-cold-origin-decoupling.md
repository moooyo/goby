# Goby Architecture Specification: Hot-Plane / Cold-Origin Decoupling

- **Title**: Hot-Plane / Cold-Origin Decoupling, Lazy POSIX Descriptor Lifecycle & Zero-Wakeup Steady State
- **Status**: Implemented on `main` (`9ef55744`)
- **Date**: 2026-12-14
- **Related**:
  - [RFC v5.0: Zero-Trigger Truth, Modular Media Workspace, Multi-Backend Storage & Multi-Vendor GPU Hardening](rfc-v5-production-hardening-and-modularization.md)
  - [Clean-Room Architecture Specification (RFC v2.0)](clean-room-architecture-rfc.md)

---

## 1. Problem & Core Invariant

Goby stores all canonical metadata in PostgreSQL 17 and all derived media artifacts (artwork, sidecar and extracted embedded subtitles, ASS font attachments, `trickplay.bif`, and precomputed `goby.idx.v2` container indexes) in content-addressed `BlobStore` (`GOBY_BLOB_DIR` or S3). Media storage roots are strictly read-only.

Despite local metadata decoupling, a full audit of `main` surfaced five structural leaks that still touched mounted media storage (NAS / SMB / NFS / `autofs` / local HDD arrays) when no user was playing media:

1. **Eager `os.OpenRoot` & Permanent Directory FDs**: `ConfinedCache.BackendForURI` called `ResolveStorageDir` (`filepath.EvalSymlinks`) and `os.OpenRoot` eagerly at lookup time and held the directory descriptor open until process shutdown—blocking `autofs` / `systemd.automount` unmounts and leaving stale handles across SMB/NFS reconnects. `CreateLibrary` also ran `EvalSymlinks` unconditionally on library creation.
2. **Coupled Asset Metadata & Storage Resolution**: `AssetResolver.ResolveAsset` returned `(AssetMeta, storage.Backend, error)` together, forcing pure hot-plane delivery paths (ticket revision checks, `ServeTrickplayBIF`, `ServeSubtitlePlaylist`, `ServeSubtitleVTT` on `BlobStore` hits, `ServeSubtitleFont`, PGS `BlobStore` windows, L2 `goby.idx.v2` manifest generation, and `SegCache` hits) to resolve storage backends even when zero origin bytes were read.
3. **Browse-Path On-Demand Probing**: `catalog.Service.GetDetailStatic` invoked `OnDemandProbeItem` for any active asset in `probe_source = 'pending'`, turning pure catalog browsing and Emby metadata sync into origin disk wake-up triggers.
4. **Conflated Sidecar Import & Online Scraping**: `KindMetadataImport` combined read-only disk sidecar discovery with online TMDB scraping. Admin `RescrapeItem` passed `SidecarHintsKnown: false`, issuing 20+ speculative `backend.Stat` syscalls before falling back to TMDB.
5. **Fragmented Ingest Wake-Ups & Indefinite Retries**: Phase 2 `KindBuildMediaIndex` re-enqueued a separate low-priority `KindSubtitleExtract` job to re-open the same media file later, and deterministic job errors retried on exponential backoff long after ingest finished.

### The Cold-Origin Invariant

> **Hot Plane** (PostgreSQL + `BlobStore` + `SegCache` + in-memory LRU caches + Tantivy) operates 100% independently of mounted media storage—even when media mounts are asleep or unmounted.
>
> **Cold Origin** (`storage.Backend` over POSIX / S3 / WebDAV) is touched **only** along three explicit, intentional boundaries:
> 1. **Active Playback / Download on Cache Miss** (after `BlobStore`, `IndexCache`, and `SegCache` miss);
> 2. **Library Ingest** (`library_scan` and its single coalesced asset materialization window);
> 3. **Explicit Origin Sidecar Re-import / Reprobe**.

### Rejected Alternative: Cross-Cutting `OriginGate` Wrapper

An explicit `OriginGate` / `OriginLease` / `AccessIntent` / per-library `OriginPolicy` middleware layer was considered and **explicitly rejected**:
- Requiring every storage caller to pass intent enums and balance `Acquire()` / `defer lease.Release()` adds cross-cutting ceremony and leak risk across domain packages.
- All origin access already converges on the single `storage.Backend` interface. Hiding descriptor lifecycle inside `POSIXBackend` and cutting the five upstream couplings delivers the exact same zero-wakeup, zero-idle-FD guarantee with zero new public abstractions.

---

## 2. Target Architecture

```mermaid
flowchart LR
    subgraph HOT["Hot Plane (Always Online · 0 Origin I/O)"]
        BROWSE["Browse / Search / Detail (API v1 & Emby)"]
        META_NET["Online metadata_scrape / Edit / Export / Backup / BlobGC"]
        MP_META["MediaPlane Hot Routes (Auth / Blob / Image / BIF / Sub / Font)"]
        MP_CACHE["L1/L2 IndexCache & SegCache Hits"]
    end

    subgraph BOUNDARY["Only 3 Legitimate Origin-Read Paths"]
        PLAY["Playback & Download (Cache Miss + Pending Fallback Probe)"]
        INGEST["Library Scan -> Coalesced Phase 2 Materialization"]
        SIDECAR["sidecar_import (Known Local Sidecars)"]
    end

    subgraph STORAGE["storage.BackendRegistry (POSIX / S3 / WebDAV)"]
        POSIX["Lazy POSIXBackend (os.OpenRoot + 60s Idle-TTL Close + ESTALE Self-Heal)"]
    end

    BROWSE & META_NET & MP_META & MP_CACHE -->|"0 storage calls"| HOT
    PLAY & INGEST & SIDECAR --> POSIX
```

---

## 3. Component Design

### 3.1 Lazy, Self-Healing `POSIXBackend` & Unified `BackendRegistry`
- **Zero-syscall validation (`internal/platform/storage/confined_cache.go`)**: `ValidateStorageURI(mediaRoot, storageURI)` performs pure lexical validation for local paths, `file://`, `s3://`, `webdav://`, and `webdavs://` without issuing `stat`/`lstat`/`open` syscalls. `CreateLibrary` (`internal/api/admin/library_admin.go`) and `ConfinedCache.BackendForURI` use lexical validation so libraries can be created and configured while mounts are offline.
- **Lazy `os.OpenRoot` with ref-counted idle reclamation (`internal/platform/storage/posix.go`)**:
  - `NewPOSIXBackend` and `NewConfinedPOSIXBackend` perform zero syscalls at construction.
  - Physical I/O (`Stat`, `OpenRange`, `OpenReaderAt`, `OpenSeekable`, `Walk`, `WalkStreamFiltered`, `ConfinedPath`) acquires an internal ref-counted `rootHandle`. On cold open, `NewConfinedPOSIXBackend` enforces symlink confinement via `ResolveStorageDir` before calling `os.OpenRoot`.
  - Returned `*os.File` handles from `OpenRange` / `OpenReaderAt` / `OpenSeekable` own independent kernel FDs, so the `rootHandle` reference is released immediately after open without disrupting `sendfile(2)` streaming.
  - When active references drop to zero, a resettable `idleTTL` timer (default `60s`, configurable via `SetIdleTTL`) closes `os.Root`, returning the backend to zero open directory FDs so NAS volumes can spin down and `autofs` can unmount cleanly.
  - Encountering `ESTALE`, `EIO`, `ENOTCONN`, or `EBADF` retires the broken `rootHandle` immediately so the next I/O opens a fresh `os.Root`.
- **Unified PG node wiring & lightweight telemetry**: `NewPGNode` (`cmd/goby/node_lifecycle.go`) wires `storage.BackendRegistry` (implementing `storage.BackendOpener`) across `PGAssetResolver` and `ResolveLibraryTarget`. Cumulative lazy root opens are exported via `storage.POSIXRootOpens()` and rendered as `goby_storage_posix_root_opens_total` on `GET /admin/v1/metrics`.

### 3.2 Pure `AssetMetaResolver` & Cache-First `mediaplane`
- **Interface split (`internal/core/media/types.go`, `pg_store.go`)**: `AssetMeta` carries `StorageURI string`. `PGAssetResolver` implements `AssetMetaResolver` (`ResolveAssetMeta`) using only PostgreSQL and its 16-shard LRU cache—never calling `BackendForURI`—and exposes `BackendForURI` for lazy origin lookup.
- **Hot-plane & cache-first delivery (`internal/mediaplane/`)**:
  - `authorizeAssetRequest`, `ServeTrickplayBIF`, `ServeSubtitlePlaylist`, `ServeSubtitleVTT` (when `BlobKey` is populated), `ServeSubtitleFont`, `ServeDownload` header resolution, and `ServePGSManifest`/`ServePGSWindow` (when `BlobKey` is populated) call `resolveAssetMeta` exclusively.
  - `getOrLoadIndex(ctx, asset)` resolves `storage.Backend` only on L3 index miss (after L1 memory and L2 `BlobStore` `goby.idx.v2` miss), so Remux/Hybrid/TS manifests and `init.mp4` serve with zero origin access once indexed.
  - Segment delivery (`ServeRemuxSegment`, `ServeRemuxRawAudioSegment`, `ServeHybridAudioSegment`, `ServeTranscodeSegment`, `ServeRemuxTSSegment`, `ServeHybridTSSegment`, `ServeTranscodeTSSegment`, `ExtractEmbeddedSubtitle`, live `ServePGSWindow`) checks `SegCache` / `imageL2` first and resolves `storage.Backend` only inside the cache-miss compute closure.

### 3.3 Playback-Boundary On-Demand Probing
- `catalog.Service` no longer holds an `OnDemandProber` hook (`internal/core/catalog/service.go`, `service_browse.go`), keeping all catalog read paths strictly hot-plane.
- Fallback probing for `probe_source = 'pending'` assets lives exclusively on `playback.SessionFacade` (`internal/core/playback/facade.go`), covering both native `/api/v1/playback/sessions` (`PlanSingle`) and Emby `/Items/{id}/PlaybackInfo` (`PlanAllSources`) in one protocol-neutral boundary.

### 3.4 Orthogonal Metadata Jobs, Coalesced Materialization & Non-Retryable Errors
- **Split `sidecar_import` vs `metadata_scrape` (`internal/core/jobs/jobs.go`, `handlers/handlers.go`)**:
  - `KindSidecarImport` (`sidecar_import`): enqueued by `ingest.Scanner` only when local `.goby.json`/`.nfo`/poster/backdrop sidecars were discovered during the directory walk (deduplicated per canonical work across multi-version/multi-part assets so one version's sidecar suppresses redundant `metadata_scrape`), or explicitly via `POST /admin/v1/items/{itemId}/reimport-sidecars` (`SidecarOnly: true`, strictly reading local media sidecars with zero online scraper fallback).
  - `KindMetadataScrape` (`metadata_scrape`): pure hot-plane online scraping (PostgreSQL + external scraper + `BlobStore`), holding no dependency on `TargetResolver` or `storage.Backend`. `MediaDiagnosticsAdmin.RescrapeItem` (`internal/api/admin/diagnostics_adapter.go`) enqueues `KindMetadataScrape`, guaranteeing zero disk access when administrators trigger Auto-Scrape.
- **Single-window embedded subtitle extraction**: In `KindBuildMediaIndex`, when Phase 2 Rust probing (`EnsureAssetProbedEx(..., enqueueEmbeddedSubs=false)`) discovers extractable embedded subtitle tracks and ASS font attachments, `handlers.go` extracts them inline during the same job execution while the media file is hot in OS page cache and the disk is already awake, rather than scheduling a deferred `KindSubtitleExtract` wake-up. (Playback-triggered on-demand probing keeps `enqueueEmbeddedSubs=true` so playback startup remains low-latency.)
- **Permanent error classification (`internal/core/jobs/jobs.go`, `queue.go`)**: `jobs.PermanentError(err)` / `jobs.NoRetry` transitions deterministic failures directly to `StateFailed` on the first attempt, preventing background retry storms against sleeping media mounts.

---

## 4. Permanent Guardrails & Verification

1. **Static `archlint` boundary (`internal/archlint/clean_room_archlint_test.go`)**: Prohibits hot-plane packages (`internal/core/catalog`, `playstate`, `collections`, `identity`, `playback`, and `internal/platform/backup`) from importing `internal/platform/storage`.
2. **Lazy open, idle FD close & stale-mount self-heal (`internal/platform/storage/storage_test.go`)**: `TestPOSIXBackendLazyOpenIdleCloseAndSelfHeal` verifies zero opens at construction, lazy symlink rejection on first I/O, warm root reuse, automatic descriptor close after `idleTTL`, seamless reopen, and immediate eviction on `syscall.ESTALE`.
3. **Permanent job failure (`internal/core/jobs/jobs_test.go`)**: `TestRunnerPermanentErrorSkipsRetries` verifies `jobs.PermanentError` runs once and never retries.
4. **End-to-end steady-state zero-origin-access (`cmd/goby/cold_origin_test.go`)**: `TestSteadyStateZeroColdOriginAccess` wires a `denyAllOriginBackend` + separated `coldOriginAssetResolver` into a full `Node` and exercises startup, API v1 and Emby browsing/search/detail (including `pending` items), artwork/resized images/BIF/subtitles/ASS fonts/L2-indexed Remux manifests, offline `CreateLibrary`, metadata edits, online TMDB `metadata_scrape`, library metadata export, OpenMetrics scraping, and `blob_gc`—asserting **0 `BackendForURI` opens** and **0 storage I/O calls**.
