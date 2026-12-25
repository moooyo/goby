# v13 architecture review hardening & optimization benchmarks

Scope: Full-stack v13 All-A (D1-A through D6-A + P2 backlog) architecture review fixes, security hardening, 4-core-workload performance optimizations, package splits, and CI/OCI upgrades.

Baseline comparison: [v12 architecture review hardening & optimization](v12-architecture-review-hardening-and-optimization.md) (`cb387381` / `618eb1bb`).

All Linux measurements were executed sequentially on `test-env` (Linux `6.12.0-284.el10.x86_64`, `amd64`, AMD Ryzen AI 9 H 365 w/ Radeon 880M, `16` logical CPUs; Go `1.27.4`, Cargo `1.100.1`) against an identically configured disposable `postgres:17-bookworm` container on local `2 GiB` tmpfs (`shared_buffers=512MB`, `work_mem=16MB`, `effective_cache_size=2GB`, `max_connections=200`, `fsync=off`, `synchronous_commit=off`, `full_page_writes=off`), using purely synthetic local fixtures with **zero NAS access** and no GPU stress load.

---

## Summary of v13 All-A changes

- **P0 correctness & concurrency fixes**:
  - `compute`: epoch-checked `recordEmitForEpoch` / `windowBoundsForEpoch` in `emitArenaPart` so stale pre-seek fragments finishing across `segcache` writes cannot corrupt a newer `OpSeek` epoch or kill live streams.
  - `gpupool`: enforced total `inFlight < slotLimit()` in `canAcceptLocked` / `hasAnyCapacityLocked` (preventing 1+4=5 over-admission onto 4-slot `goby-cpu-worker` and unmapped HTTP 500 `busy` errors) + defensive `Code: "busy"` mapping.
  - `web/player`: decoupled Direct-PCM audio (`mseBacked: false`) from `MediaSource.endOfStream()` in `mseFsm.ts`, eliminating permanent EOF deadlock when video finishes before Direct-PCM audio.
- **D1-A · Concurrent playback & continuous seek (`compute`, `gpupool`, `segcache`, `goby-video`)**:
  - Explicit `jobSeq` (never wildcard `0`) in `helperLiveSeekController.SendSeek`; Rust Stage 2/3 tail-drain `OpSeek` abort preserving warm encoders; `libsvtav1` zero B-frames / zero lookahead (`pred-struct=1:lookahead=0`) + shrunk `enc_epoch_base` seek jump (`2×step` instead of `1.0s`); `BurnSubtitleCache` existing-dir eviction pin; Step 2b `OpSeek` fallback `intentStates` rollback; `mediaplane.Service.Close()` owned `RingStore` cleanup; lock-free `RLock` + off-lock `segcache.Resident` prefetch fast path (`maxSessionBatchTrackers=32768`); `managedArenaMaxRotate=256 MiB`, `<32 KiB` inline compaction, Linux `copy_file_range(2)`; prefetch `warmStreamKey` retention; single `PinBurnAssets`; skipped redundant `store.Stat` on non-conditional GETs; bounded 4-way cold SFNT font scan fan-out.
- **D2-A · Large-media ingest, Tier-1 Remux & Rust workers (`goby-cpu-jobs`, `goby-mediaframe`, `goby-audio`, `goby-libav`, `goby-placebo`, `goby-helper-wire`)**:
  - Exact nanosecond MKV audio `CodecDelay` in sample ticks + `elst` emission eliminating Segment 0/1 7 ms overlap; 7.1 E-AC-3 / Atmos dependent substream & half-rate `fscod == 3` `dec3` parsing; explicit BIF frame timestamps eliminating cumulative GOP>10s drift; `SwsScaler` geometry/format/flags ABA key; Intel QSV `PreserveHDR` `MDCV`/`CLL` side-data copy; MP4 `stz2` OOM & truncated `stts` guards + `raw_stbl` post-expansion reclamation; `SingleSlot` panic shutdown isolation; dynamic `analyze_timeline` packet budget for multi-TrueHD UHD Blu-rays; adaptive 8 KiB `BufferedPread` refill on skipped MKV video blocks; streaming MKV audio + extent-coalesced MKV video remux (eliminating double full-segment buffering); `AudioSessionPool` scaled 16→64 + idle `DemuxCache` trim; direct-append PGS `.sup` framing with 192 MiB aggregate job cap.
- **D3-A · PG17 data plane, large-user playstate & search (`pg` 0006, `ingest`, `catalog`, `metadata`, `jobs`, `collections`, `search`, `storage`, `blob`)**:
  - Migration `0006_v13_perf_and_revocation_tombstones.sql`: narrowed `user_item_state_last_played_idx` to `WHERE active_playback_id > 0 AND last_played_at IS NOT NULL` (restoring HOT updates on historical rows) and added `deleted_user_tombstones`.
  - Fixed live PG17 `42P10` SQL error (`SELECT DISTINCT ... ORDER BY ... COLLATE "C"`) in `search_suggestions.go`; stopped `AssetLocalIngestSweeper` swallowing transient embedded subtitle errors & skipping Step 3 on probed assets; protected Series/Season local sidecars from TMDB overwrite; fixed multi-episode `40P01` lock-order deadlock; preserved canonical casing on automated entity syncs + post-commit ordered peer search touch; moved 6 `collections` mutators into `FOR UPDATE` transactions; replaced N+1 `MergeItems`/`SplitVersion` rollup loops with set-based SQL; per-kind `LATERAL` Top-1 `jobs.ClaimNext`; monotonic `docID` search upserts + off-lock dense compaction; `POSIXBackend.WalkDirs` empty parent dedup + 2048-entry chunked `ReadDir`; WebDAV weak ETag `W/` preservation + 4 KiB error drain cap; `DiskReadThroughCache` `totalBytes` drift heal + `Close()` lifecycle wiring + foreground `ReadPool` for `PGCustomBlobStore`.
- **D4-A · Security boundaries, auth, playstate & Emby (`mediaplane`, `gpupool`, `identity`, `playstate`, `playback`, `api`, `emby`, `netguard`)**:
  - Strict non-active `detectBlobContentType` allowlist + `X-Content-Type-Options: nosniff` + `Content-Security-Policy: default-src 'none'; sandbox` closing stored same-origin XSS on `/media/v1/blobs`, images, and fonts.
  - Strict `gpupool.SanitizedHelperEnv` allowlist isolating `PGPASSWORD`, `GOBY_DATABASE_URL`, `GOBY_TICKET_SECRET`, `GOBY_S3_SECRET_KEY`, etc., from native C workers.
  - Stripped untrusted external `Artwork` / `CanonicalKey` in `ImportSidecarWithHints` & `ImportReader`; gated `CreateSession` atomically on `NOT disabled AND auth_gen = $9`; single-tx `ChangeOwnPasswordWithSession` (removing 3rd bcrypt); deterministic SHA-256 epoch `BuildTicketSigner` for zero-downtime key rotation; `DeleteUser` restart tombstones; Alibaba Cloud IMDS `100.100.100.200/32` block; SSE/WS post-register revocation re-check + 10s SSE write deadline + 15s `DecodeJSONBody` read deadline; O(1) single-shard `ReleaseLogin` / `RevocationPolicy` teardown & non-admin `/emby/Sessions` + zero-copy `CountActiveStreamsByTier`; paused-stream zero-PG-write optimization; `playback_events` `JOIN users/catalog_items`; `StopPlayback` concurrent-owner fencing; Emby `MaxActiveSessions` + `MaxBitrateBPS` + `Supports10Bit`/per-codec HDR/DV + `ParentId=<entityHex32>` + `ProbeOnly`.
- **D5-A · Web Player, Direct-PCM, Admin & WebUI (`web/**`, `internal/webui`)**:
  - Direct-PCM genuine 5.1/7.1 `ctx.destination.channelCount`, unmute & OS interruption `statechange` recovery, non-zero PTS gap jump, forward-then-backward scrub sync, 18s ring, mid-stream sample-rate reset, short-rewind audio-only restart (skipping video flush/re-fetch); `attaching` resume guard; Document PiP re-entry/unmount cleanup & `<link>` CSS; Safari `webkitpresentationmodechanged` + VTT sync; `QueryCache`/`useQuery` stale callback guards; PGS `MAX_PGS_DIM=4096` OOM guard; `userId`-scoped `trackMemory`/prefs/danmaku privacy; SSE 401 auth probe; Admin drawer entity-ID/unmount guards; Danmaku stalled rAF pause, PiP rAF owner, and CJK text bitmap cache; ASS `setOffset` single render; embedded WebUI gzip-only RAM deduplication, strict CSP (`base-uri 'none'; object-src 'none'; form-action 'self'`), disk `.gz` mtime + `ETag`, and `HEAD` gzip parity.
- **D6-A · OCI, CI, scripts, package budgets & docs**:
  - Emptied `GOBY_HW_BACKEND`/`GOBY_HW_DEVICE` in `goby.env.example` (verified Compose resolves `software` / `vaapi` / `qsv` / `nvenc` + NVIDIA `CUDA_CACHE_PATH`); fixed `Dockerfile` QSV `apt-get` error handling, added BuildKit cache mounts & `GOBY_REQUIRE_ALL_NATIVE_DEPS=1` + `ldd` assertions; added `go-pg17-race` (all 47 `pgtest` files), broad `./tests/e2e` (including `security_confinement_test.go`), and GPU OCI matrix to CI; fixed `run-catalog-scale-bench.sh`, `media-plane-driver.go`, `build-audio-wasm.sh`, `run-browser-playback-e2e.sh`, and `verify-arch.sh`; split `cmd/goby` (`1,996 → 1,598` non-test LOC) and `internal/core/catalog` (`11,666 → 9,176` LOC); tightened `archlint` and refreshed `docs/handoff.md` and `THIRD_PARTY_NOTICES.md`.

---

## Core 4-workload benchmark comparison (v12 vs v13)

### 1. Large-media ingest, search & mixed delivery (`10,000` items, `128` viewers)

| Workload | v12 (`cb387381`) | v13 | Delta |
| --- | ---: | ---: | --- |
| `ColdTV_5000eps` | `2,769.1 ms` · `145.7 MB` | `2,770.7 ms` · `147.8 MB` | Parity (`1,805 eps/s`) |
| `WarmTV_5000eps` (0 changes) | `57.1 ms` · `17.0 MB` | **`51.8 ms`** · `17.0 MB` | **`-9.3%` wall** (`96.4k eps/s`) |
| `ColdMovies_2000files_MultiVersionMultiPart` | `173.2 ms` · `37.4 MB` | `179.5 ms` · `37.7 MB` | Parity (`11.1k files/s`, includes Stage 0 multi-ep deadlock lock) |
| `BenchmarkUpsertChurnMonotonicDocID` | — | **`12.84 µs/op`** · `49 allocs` | 100% O(1) posting append fast path + off-lock dense compaction |
| `TestPG17MixedDelivery` · `delivery` (6,144 reqs) | `seq p99 22.00 ms` · `jump p99 21.04 ms` | **`seq p99 16.85 ms`** · **`jump p99 14.97 ms`** | **`-23.4%` seq p99 · `-28.8%` jump p99** |
| `TestPG17MixedDelivery` · `warm` (6,144 reqs) | `seq p99 5.94 ms` · `jump p99 6.12 ms` | **`seq p99 5.21 ms`** · **`jump p99 5.27 ms`** | **`-12.3%` seq p99 · `-13.9%` jump p99** |
| `TestPG17MixedDelivery` · `mutations` (60,000 IDs) | `wall 1,159 ms` · `catchup 570 ms` | **`wall 1,107 ms`** · **`catchup 539 ms`** | **`-4.5%` wall · `-5.4%` catchup** |

### 2. Large user-count playback (`TestPG17StateCost`, `10,240` viewers)

| Phase (`10,240` viewers) | v12 (`cb387381`) | v13 | Delta |
| --- | ---: | ---: | --- |
| `admit` | `7.82 ms` (p99 `517 µs`) | **`7.20 ms`** (p99 **`415 µs`**) | **`-7.9%` wall · `-19.7%` p99** |
| `sparse` | `82.96 ms` | **`73.70 ms`** | **`-11.2%` wall** |
| `stop` (10,240 sync stops) | `1,247.59 ms` · `13.21 MB` WAL · p99 `5.96 ms` | **`1,174.27 ms`** · **`12.18 MB` WAL** · p99 **`5.50 ms`** | **`-5.9%` wall · `-7.8%` WAL · `-7.7%` p99** (beats v11 `1,198 ms`) |
| `replay` | `0.70 ms` | **`0.62 ms`** | **`-11.4%` wall** |

### 3. High-concurrency multi-user playback (`TestPG17DirectScaling`, `256` viewers, `128` workers)

| Phase | v12 (`cb387381`) | v13 | Delta |
| --- | ---: | ---: | --- |
| `native_cold` (256 ranges) | `25.91 ms` / p99 `21.34 ms` | **`22.78 ms`** / p99 **`17.86 ms`** | **`-12.1%` wall · `-16.3%` p99** (`0` PG selects) |
| `native_hot` (1,024 ranges) | `10.15 ms` / p99 `4.13 ms` (`100,897/s`) | **`8.34 ms`** / p99 **`3.04 ms`** (**`122,796/s`**) | **`+21.7%` throughput · `-26.4%` p99** (`0` PG selects) |
| `emby_hot` (1,024 ranges) | `12.40 ms` / p99 `4.69 ms` | `12.67 ms` / p99 **`4.04 ms`** | **`-13.9%` p99** (`0` PG selects) |

### 4. Concurrent continuous seek scrubbing (`16` CPUs)

| Benchmark | v12 (`cb387381`) | v13 | Delta |
| --- | ---: | ---: | --- |
| `SchedulerDeadlineContention` | `5.74 µs/op` (`seek 83.5 µs`) | **`5.07 µs/op`** (**`seek 73.8 µs`**) | **`-11.7%` · `-11.6%` seek** |
| `SchedulerMixedSeekSequentialContention` | `6.04 µs/op` (`seek 88.7 µs`) | **`4.99 µs/op`** (**`seek 72.9 µs`**) | **`-17.4%` · `-17.8%` seek** |
| `SchedulerPlaybackPressure` | `0.046 ns/op` (`0 allocs`) | `0.046 ns/op` (`0 allocs`) | Parity |
| `BlockCache` `WarmSameBlockRepeatedReads` | `19.29 ns/op` (`212.3 GB/s`) | **`18.81 ns/op`** (**`217.7 GB/s`**) | **`-2.5%`** |
| `BlockCache` `ParallelLargeOffsetColdSeek64GiB` | `12.53 µs/op` (`2,615 MB/s`) | **`11.73 µs/op`** (**`2,793 MB/s`**) | **`+6.8%` throughput** |
| `BlockCache` `OverlappingColdReads` | `11.79 µs/op` (`16,676 MB/s`) | **`11.44 µs/op`** (**`17,187 MB/s`**) | **`+3.1%` throughput** |

---

## Verification & qualification summary

- **Architecture & contracts**: `./scripts/verify-arch.sh` passed both with and without `internal/webui/dist` (19/19 `archlint` tests, 6/6 `helperwire` IDL parity tests, `go vet` across `./cmd/...`, `./internal/...`, `-tags e2e ./tests/e2e`, `-tags embed_ui ./internal/webui`, and compile checks on all 6 `scripts/*.go` tools).
- **Rust 11-crate workspace**: `231 / 231` unit tests passed on `test-env`; release `goby-video-worker` (`1.2 MiB`) and `goby-cpu-worker` (`1.6 MiB`) built cleanly with zero unresolved shared libraries.
- **Full Go `-race` + PG17 + Rust worker suite**: All `52` Go packages passed `-race` against live PostgreSQL 17 (all 47 `pgtest` files executed), including `CGO_ENABLED=0` Linux builds (`36 MiB` base / `42 MiB` `-tags embed_ui`) and `go test -tags embed_ui -race ./internal/webui/...`.
- **Full `./tests/e2e` package**: Passed `100%` (`8.05s`) including `TestMediaQualityRegressionGate` (`SSIM=0.9957`, `PSNR=46.15 dB`, Tier-3 random-seek split A/V drift `0.00 ms`), all Rust remux/BIF/subtitle/marker E2E tests, and all 5 `security_confinement_test.go` tests.
- **Web SPA**: `npm run typecheck` (including `web/vite.config.ts`), `474 / 474` unit tests (`@goby/shared` 15, `@goby/player` 361, `@goby/admin` 98), and unified + standalone Vite builds passed.
- **Compose GPU overlays**: Verified `docker compose --env-file goby.env.example` resolves `software` (base), `vaapi` (AMD), `qsv` (Intel), and `nvenc` + `GOBY_HW_DEVICE=0` + `CUDA_CACHE_PATH=/var/cache/goby/gpu/nv` (NVIDIA).
- **Qualification limits**: As in v11/v12, RHEL 10 `test-env` lacks system `libx264`, `libva-devel`/`libwoff2-devel`, and system TTF fonts, so `TestPG17RealEncodedSegmentTail`, `TestRust*SubtitleBurnIn_EndToEnd`, `TestRealRustHelperFontSubsetEndToEnd`, and `GOBY_REQUIRE_ALL_NATIVE_DEPS=1` / `runtime-gpu` (`ENABLE_INTEL_QSV=1`) image builds are qualified in Debian Trixie GitHub Actions CI.
