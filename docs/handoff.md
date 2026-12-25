# Engineering handoff — Single-instance architecture (v12/v13)

## Current runtime topology

Goby is a single-instance Linux media server (`goby`, `CGO_ENABLED=0`) paired with PostgreSQL 17 and two locally managed, loopback-only Rust worker binaries (`goby-video-worker` for GPU/SW video CMAF + `libplacebo`/`libass`, and `goby-cpu-worker` for pure-Rust Tier-1 MKV/MP4 indexing & CMAF/GBRA remuxing, concurrent audio transcoding, BIF/image/subtitle jobs, and HarfBuzz/WOFF2 font subsetting). Full-text/CJK/prefix catalog search runs in-process in pure Go (`internal/platform/search`) with zero external search daemon. Release OCI builds (`-tags embed_ui`) embed both Web Player (`/`) and Web Admin (`/admin/`) SPAs inside `internal/webui`.

See [architecture](architecture/README.md) for current contracts, [v12 benchmarks](benchmarks/v12-architecture-review-hardening-and-optimization.md) and [capacity evidence](benchmarks/execution-boundaries.md) for measured baselines, the [CI workflow](../.github/workflows/ci.yml) for automated release gates, and the [OCI deployment guide](../deploy/oci/README.md) for container operations and backup/restore.

## Baseline verification commands

Run all verification on Linux (`test-env` or CI) using shared Go build/module caches and disposable local scratch directories. Never read, stat, mount, or benchmark against any NAS path, and never run GPU transcode load tests on the virtualization host.

### 1. Architecture guardrails, static checks, and build

```bash
./scripts/verify-arch.sh
CGO_ENABLED=0 go build -mod=readonly -o /dev/null ./cmd/goby
```

`verify-arch.sh` runs `internal/archlint` and `internal/kernel/helperwire` tests, `go vet` across `./cmd/...`, `./internal/...`, and `-tags e2e ./tests/e2e` (plus `-tags embed_ui ./internal/webui` when built UI assets exist), compiles `-tags e2e ./tests/e2e`, and compile-checks all standalone `scripts/*.go` tools.

### 2. Go unit, PostgreSQL 17 repository, and race suite

```bash
# Pure unit + race suite (no PG17 required)
go test -mod=readonly -race ./...

# Full unit + PG17 repository + race suite against an isolated disposable PostgreSQL 17 database
GOBY_PG17_TEST_URL="postgres://goby:pass@127.0.0.1:5432/goby_test?sslmode=disable" \
  go test -mod=readonly -race -count=1 ./internal/... ./cmd/goby/...
```

Opt-in scale/cost tests (`GOBY_RUN_GRID_COST`, `GOBY_RUN_MIXED_DELIVERY`, `GOBY_RUN_DIRECT_SCALING`, `GOBY_RUN_STATE_COST`, `GOBY_RUN_SCALE_BENCH`, `GOBY_RUN_CACHE_SOAK`) remain env-gated and skip during normal `-race` runs.

### 3. Rust media workers (`goby-video-worker` & `goby-cpu-worker`)

```bash
cd cmd/goby-media-worker
GOBY_REQUIRE_ALL_NATIVE_DEPS=1 cargo test --workspace --locked
GOBY_REQUIRE_ALL_NATIVE_DEPS=1 cargo build --release --locked --bins
```

Verify with `ldd` that `goby-video-worker` links `libass` and `libva` and `goby-cpu-worker` links `libharfbuzz-subset` and `libwoff2enc` with zero missing shared libraries.

### 4. End-to-end PG17 + FFmpeg + Rust worker suite

Against a disposable PostgreSQL 17 container with compiled Rust workers and `ffmpeg` on `PATH`:

```bash
GOBY_PG17_TEST_URL="postgres://goby:pass@127.0.0.1:5432/goby_test?sslmode=disable" \
GOBY_MEDIA_WORKER_BIN="$PWD/cmd/goby-media-worker/target/release/goby-video-worker" \
GOBY_CPU_WORKER_BIN="$PWD/cmd/goby-media-worker/target/release/goby-cpu-worker" \
  go test -mod=readonly -tags e2e -count=1 -timeout 15m ./tests/e2e
```

### 5. Web frontends (`web/shared`, `web/player`, `web/admin`)

```bash
cd web
npm ci --no-audit --no-fund
npm run typecheck
npm run test:unit
npm run build
```

## Disposable operational & scale drills

Each script provisions isolated local containers and synthetic fixtures and removes temporary containers, networks, volumes, and scratch files on exit:

- **50k-item catalog scale benchmark:** [`scripts/run-catalog-scale-bench.sh`](../scripts/run-catalog-scale-bench.sh) (restarts the benchmark node after SQL seeding so startup in-process search `FullRebuild` indexes all seeded rows before W1–W5 workloads run).
- **Backup/restore & cache-reset rehearsal:** [`scripts/run-recovery-rehearsal.sh`](../scripts/run-recovery-rehearsal.sh).
- **Playwright real-browser playback & timeline continuity E2E:** [`scripts/run-browser-playback-e2e.sh`](../scripts/run-browser-playback-e2e.sh) (probes `goby-video-worker --probe-hw --backend software` to select a supported Tier-3 software video codec automatically).

## Open qualification & licensing scope

- Software worker verification does not certify hardware GPU drivers (`vaapi`, `qsv`, `nvenc`, `vulkan`). Validate GPU overlays on dedicated target hardware outside the virtualization host.
- External redistribution remains unapproved until Goby's project license is selected and the open exact-version notice items listed in [`THIRD_PARTY_NOTICES.md`](../THIRD_PARTY_NOTICES.md) (including LGPL FFmpeg 7.1.1 WASM and `jassub` / `rvfc-polyfill`) are closed.
