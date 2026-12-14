# Playback state pressure: idle leases, progress and terminal retries

Compared with `45ed6534`, the large savings are in **idle and sparse renewals** and **known terminal retries**, not in continuously updating every viewer. This measures the playback service against real PostgreSQL 17, not simultaneous video delivery, decode capacity or browser latency.

## Changes and correctness boundaries

- Snapshot only local playback IDs whose expiry input, state, sequence or revisions changed. Detach before I/O; a concurrent report queues a new update. On failure retry current local state, not a detached snapshot of a released or peer-owned stream. Derive expiry from the last observed heartbeat, never the flush clock. A conservative oldest timestamp avoids unnecessary expiration scans.
- Serialize drains without holding the active or progress lock over storage calls. Within a playback, positive event sequences order buffered progress and retries even across a backward clock step. This does not replace the database timestamp and ownership fences for already committed writes. Peer terminal announcements remove pending work by user and item only if the playback ID also matches.
- PostgreSQL avoids new tuple versions when no lease field can advance. An old report may extend expiry but cannot roll back the state. A state-only transition remains valid; a presented lease cannot revert to planned.
- Stop pipelines separate statements inside the original transaction. Keep the advisory lock ahead of the receipt lookup, then validate and lock the lease before deleting it and locking the item. A local terminal marker is only a hint: a retry without a tracked stream must still read the durable receipt and match user, item and login. A missing receipt falls back to the transaction. There is no new receipt cache, schema change or extension of the seven-day retention period.

## Reproduce

Use a **disposable, isolated PostgreSQL 17 cluster only**. The tests reset the public schema. Set `GOBY_PG17_TEST_URL` to the test database. Copy `pg17_state_cost_test.go` to the baseline's `cmd/goby` directory for a comparison. For Linux CPU measurements compile the test executable first, mount the PostgreSQL cgroup v2 `cpu.stat` read-only in the test container and set `GOBY_BENCH_PG_CPU_STAT` to its path. The test process must see its own cgroup at `/sys/fs/cgroup`. Without the extra counter the test still checks state and reports wall time and WAL.

```sh
CGO_ENABLED=0 go test -mod=readonly -c -o /tmp/state.test ./cmd/goby
for n in 1024 4096; do
  GOMAXPROCS=4 GOBY_RUN_STATE_COST=1 GOBY_STATE_VIEWERS=$n \
    /tmp/state.test -test.v -test.timeout=10m -test.run '^TestPG17StateCost$'
done
```

Linux amd64, shared host, same four CPUs for both containers, 2 GiB for the Go process and 3 GiB for PostgreSQL with 256 MiB shared buffers. Each scale used a fresh cluster. The final run order was baseline/candidate/candidate/baseline/baseline/candidate, resetting and seeding each time. Each cell is the median of three observations per arm. CPU sums the Go service and in-process driver plus PostgreSQL `usage_usec` deltas **before** taking the median. WAL is the cluster-wide insert LSN difference, including unrelated background writes inside the isolated cluster. Zero sampled CPU in a few microseconds is below counter resolution, not free execution.

Each run creates 20,000 synthetic catalog items and one user, login ID, item and playback ID per viewer. The driver uses 32 workers for admission, first presentation, full reports and stops. It calls the service directly, without HTTP authentication, event bus, periodic timers or media processing. Flushes are explicit; logical timestamps advance independently of elapsed time.

- Admit with a one-stream cap, then confirm first presentation and flush. Idle performs 12 flushes with no new reports. Sparse rotates every tenth viewer over ten flushes, one new report per instance in total, submitted serially.
- Full and mixed each send six more reports per viewer, flushing after each round. Mixed concurrently reads 20 pages of 1,000 search documents using the separate background pool. Wall time includes both tasks. This is not a full index build, media scan or subtitle extraction.
- Stop every instance at a short position and replay each stop once. Check lease sequences, active ownership and positions, then verify zero leases, one receipt per viewer, the exact final positions and no completion increments.

## Final measurements

Before → after, totals per phase. WAL uses decimal MB; tiny differences in the read-only replay phase are given in bytes.

| Instances | Phase | CPU ms | Wall ms | WAL |
| ---: | --- | ---: | ---: | ---: |
| 1,024 | Admit | 673.7 → 571.9 | 210.5 → 196.8 | 0.66 → 0.65 MB |
| 1,024 | Present | 470.2 → 513.9 | 180.3 → 199.3 | 1.82 → 1.83 MB |
| 1,024 | Idle | 96.3 → 0 | 104.1 → 0.006 | 5.36 → 0 MB |
| 1,024 | Sparse | 91.4 → 42.8 | 104.8 → 57.9 | 4.56 → 1.02 MB |
| 1,024 | Full | 135.7 → 139.1 | 160.7 → 157.1 | 6.71 → 6.83 MB |
| 1,024 | Mixed | 284.8 → 300.5 | 157.2 → 164.8 | 6.62 → 6.57 MB |
| 1,024 | Stop | 1,249.8 → 1,116.8 | 395.7 → 350.5 | 1.78 → 1.78 MB |
| 1,024 | Replay | 238.1 → 72.3 | 73.0 → 22.7 | 120 → 0 B |
| 4,096 | Admit | 1,955.3 → 1,722.3 | 652.6 → 582.0 | 2.72 → 2.72 MB |
| 4,096 | Present | 1,640.2 → 1,469.9 | 636.6 → 645.0 | 7.37 → 7.34 MB |
| 4,096 | Idle | 384.0 → 0 | 410.5 → 0.005 | 24.13 → 0 MB |
| 4,096 | Sparse | 436.7 → 90.1 | 456.2 → 106.4 | 21.66 → 4.06 MB |
| 4,096 | Full | 561.9 → 501.0 | 618.5 → 563.5 | 27.77 → 27.68 MB |
| 4,096 | Mixed | 734.4 → 654.8 | 623.5 → 561.2 | 27.79 → 26.93 MB |
| 4,096 | Stop | 4,237.1 → 3,873.5 | 1,373.3 → 1,224.1 | 7.17 → 7.16 MB |
| 4,096 | Replay | 746.1 → 215.6 | 240.9 → 68.3 | 56 → 0 B |

At 4,096 instances sparse CPU fell 79.4% and WAL fell 81.3%. The previous candidate, run in reverse order before the clock-step retry fix, showed 76.9% and 81.7% reductions respectively. Idle generated no observed WAL in either comparison. Full updates still have to persist real changes. At 1,024 instances full and mixed CPU **rose** 2.5% and 5.5% in the final comparison; presentation CPU rose 9.3%. Admission and presentation varied across runs. Do not infer a general improvement in foreground isolation from these short samples.

The first batching experiment alone regressed 1,024 replay CPU from 176.7 to 255.7 ms. The durable read path reversed that regression. Final replay CPU fell 69.6% and 71.1% at the two scales. Median per-run replay p99 went from 5.06 to 2.27 ms and 4.57 to 1.76 ms. First stops used less aggregate CPU, but **first-stop p99 increased** from 29.23 to 30.87 ms and 21.05 to 22.00 ms. For mixed foreground reports the median of 18 per-round p99s went from 564 to 626 µs and 1,083 to 896 µs; these calls exclude the subsequent flush. Tail latency under sustained mixed load remains open.

The small `TestPG17PlaybackTransitions` CI case checks unchanged tuple versions, stale updates with later expiries, concurrent completion, mismatched principals, operation conflicts and expired receipts under both prepared and simple protocols. The larger pressure test is opt-in, not a timing assertion in CI. See the [mixed playback report](mixed-playback-scaling.md) for the subsequent full-heartbeat comparison and concurrent HTTP delivery tests.
