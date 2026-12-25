# Engineering handoff — 2026-12-15

## Delivered

The implementation is on `main` at `e62d2b43`. It separates server roles, constrains foreground and background work, shares remote reads and eligible completed encode windows, scans by ordered partitions, reconciles account changes behind an MVCC watermark, pages the admin directory, and adds differential CAS archives and disk-backed GC marks. The [architecture](architecture/README.md) describes current behavior without requiring the archived RFCs. This documentation pass changes no runtime defaults or schema.

## Evidence and limits

The implementation pass completed architecture checks, `go vet`, race tests in 47 local packages and 11 Linux packages, Linux server and worker builds, 35 PG17/helper integration cases, a separate real software worker reuse case, 68 Admin unit tests, the Admin build and three Chrome scenarios. The [measurement record](benchmarks/execution-boundaries.md) contains the comparison arms and limitations. No test cluster or fixture is left running. These are prior implementation results, not a claim that all qualification was repeated for a docs change.

For this documentation-only closeout, `./scripts/verify-arch.sh` (architecture lint and Go vet) and `CGO_ENABLED=0` builds of both Go entry points passed on Linux. The eleven historical records were compared byte-for-byte with their originals. The temporary verification checkout was removed. The full performance suite was not rerun.

The 100,000-playback state test used 32 drivers. The 1,024-reader test used 150 seconds of TCP reads against a sparse local file and controlled removal of one delivery node. Neither establishes production streaming capacity or real multi-host failover. At 4,096 independent readers, doubling 64 KiB requests from 2 to 4 Hz produced missed deadlines. The same nominal throughput with larger ranges varied across runs. Do not advertise a stable 1 GiB/s tier.

## Next session

Begin with the overloaded software case, not a new architecture revision. Compare against `e62d2b43` on the same CPU set. Look at queue delay versus actual encode time in [slot arbitration](../internal/core/compute/slot_pool.go) and [stream execution](../internal/core/compute/stream_runner.go) (note: this historical 2026-12-15 multi-role handoff has been superseded by the single-instance v6–v12 convergence documented in [architecture](architecture/README.md)). The final three-pair medians regressed for sequential and jumping users. Preserve demand sharing, cancellation isolation and zero unconsumed segments.

From the repository root on the Linux test host, start with these checks. Use shared Go caches and a fresh local scratch area, never network-mounted media.

```bash
GOPROXY=off ./scripts/verify-arch.sh
GOPROXY=off go test -mod=readonly -race -count=1 ./internal/core/compute ./internal/mediaplane ./internal/core/ingest
GOPROXY=off go test -mod=readonly -run '^$' -bench '^BenchmarkBlockCacheLargeOffsetContinuousSeek$' -benchmem ./internal/mediaplane
```

For the real software test, rebuild the release helpers and set `GOBY_GPU_HELPER_BIN` and `GOBY_CPU_HELPER_BIN` to their local executables. Put their directory on PATH. Set `GOBY_COST_MP4` to a synthetic 160-second H.264/AAC clip at 24 fps with a two-second GOP. Set `GOBY_COST_BACKGROUND` to the local fixture directory containing the short `sample.mp4` and subtitle-bearing `caption.mkv`. Compare alternating baseline and candidate runs. Require the `COST` and `BACKGROUND` lines and no test skips.

```bash
GOMAXPROCS=4 GOBY_COST_SATURATED=1 GOPROXY=off go test -mod=readonly -v -count=1 -timeout=4m -run '^TestSoftwareJumpOutputCost$/^time_addressed_true_resume_false$' ./cmd/goby
```

Then isolate the remaining issues:

1. Repeat the [paced HTTP experiment](benchmarks/execution-boundaries.md#4096-http-readers) with identical app memory, file-cache conditions, driver limits and equal per-reader throughput. Count late responses even if every byte matches.
2. Profile directory-tree reconciliation in [internal/core/ingest](../internal/core/ingest) (replacing the retired partitioned scanner). Measure trusted delta input separately. Check peak live memory on a very large flat directory and unfinished administrative pagination before claiming all collections are bounded.
3. Provision storage and a supervised test window before the 10-million-item, 100-million-history and 24–72 hour trials. Exercise real multi-host disconnection separately. Browser/device, hardware-specific decode and encode, third-party client parity and populated pre-release schema conversion need independent evidence. Do not run GPU load on the virtualization host.

**Destructive test boundary:** only after provisioning an isolated disposable PostgreSQL 17 cluster and setting `GOBY_PG17_TEST_URL` exclusively for that cluster, use the following commands one at a time. They reset or truncate data. Provide a real local `GOBY_SEARCH_BIN` for the role tests. The longer setting is opt-in; choose the duration and test timeout together. Stop the cluster and remove only the test's scratch data, images and fixtures on exit.

```bash
GOPROXY=off go test -mod=readonly -count=1 -run '^$' -bench '^BenchmarkPG17IngestLargeScale$' -benchtime=1x -benchmem ./internal/core/ingest
GOBY_ROLE_SOAK=150s GOBY_ROLE_VIEWERS=1024 GOPROXY=off go test -mod=readonly -count=1 -v -timeout=6m -run '^TestPG17RoleSoak$' ./cmd/goby
```

Use the [CI workflow](../.github/workflows/ci.yml) for release gates, and the [offline deployment runbook](../deploy/oci/README.md) for upgrade and recovery prerequisites. No production deployment or data conversion is part of this handoff.
