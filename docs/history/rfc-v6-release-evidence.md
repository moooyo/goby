# RFC v6 release-gate follow-up

2026-12-15 · Product baseline `324e364b` · [Accepted RFC](rfc-v6-capability-driven-playback.md) · [Prior evidence and cutover settings](rfc-v6-verification.md)

This record covers development builds, disposable PostgreSQL 17 databases and local synthetic media. It is not a production rollout, a hardware certification or an independent Emby comparison. No NAS, user library or production database was used.

## Playback and delivery

- **Selection and time (G1–G2).** The native planner resolves a validated ordered version before choosing one part and issuing a ticket. The lease and progress use the total logical duration. Part offsets, physical clip windows and decode preroll are separate. A physical asset pin never advances to a different file. Explicit edition groups are scoped to one item and do not remove track, window, policy or duration checks. A real database and Admin API run covered save, stale edit (409), undo and cache refresh. Undo applies to the latest edition edit, not arbitrary catalog surgery.
- **Packaging (G3).** [Kernel tests](../../internal/kernel/cmaf/stream_segment_test.go) and [HTTP tests](../../internal/mediaplane/remux_bounded_delivery_test.go) use virtual local MP4/MKV sources, including single GOPs larger than the 64 MiB cache ceiling. They check progressive delivery, box bounds, `tfdt`, sync flags, retained hot entries and sampled live heap, not process RSS. A single indivisible sample over the limit fails before output. A late read error interrupts the HTTP body rather than publishing a partial cache entry or reporting clean EOF. Bounded payload batches do not mean constant-size MKV frame metadata.
- **Demand (G4–G5).** Signed intent revisions flow through cold and cached transcode demand. The scheduler rejects stale cross-sender detach, seek and stop events and protects other subscribers. History is bounded independently of active work. Sender sequence orders events from that sender; equal-revision hints from different nodes do not establish causality. The node preserves valid work until idle expiry in that case. Revisions advance on renegotiation, not on each buffered seek. The RAM remux probe takes one shard lock, does not read spill or remote storage and does not count a failed probe as a cache miss.
- **State (G7).** Terminal receipts expire after seven days, in batches of 1,024 with PostgreSQL row locking and `SKIP LOCKED`. After removal, a late update still requires a matching live lease. An intermittent cross-node logout test exposed a gap between the WebSocket upgrade and registration. The adapter now rechecks identity after registration; the race-detector case passed eight consecutive runs. The initial warm-pool respawn count failure did not recur in six focused retries or the subsequent full run. No worker assertion was relaxed.

## Web (G6–G7)

The in-process compatibility route was enabled while serving production Web builds. Prior to the router fix it intercepted the WASM module, binary and Range Service Worker; a separate static server had masked the problem. Chrome now plays both stereo TrueHD and DTS MKVs beyond three seconds with one `cmaf_remux` plan each, `wasm_raw=true`, HTTP 200 GBRA and no server audio renegotiation. Independently, the shipped Worker decoded two blocks twice with a reset, yielding 192,000 frames at 48 kHz, two channels, 440 Hz left and 880 Hz right before, across and after the boundary. This checks stereo signal and length, not bit-perfect audio, multichannel layout, physical speakers or 24-bit output.

The [ordered presentation test](../../web/player/e2e/ordered-parts.spec.ts) samples the actual video element via canvas. It observed red → green → red → green across a natural handoff and two cross-file seeks, four revisions on one playback ID, and one completed stop at 12,000 ms per run. The following are **single observations**, not percentiles. They include UI, negotiation, loopback forwarding to the test server, decoding and browser polling until the expected color and advancing clock. They are not physical display timings.

| Engine | Play click to red | Left key to red | Right key to green |
| --- | ---: | ---: | ---: |
| Chrome | 805 ms | 162 ms | 48 ms |
| Firefox | 796 ms | 221 ms | 41 ms |
| Playwright WebKit | 1,218 ms | 496 ms | 215 ms |

Admin reported 12 local plans with delivery and accepted presentation observations across those three runs. Observed routes are not proof of the encoder, hardware, another node's work or successful display. A separate Chrome subtitle test checked ASS subset rendering, PGS window changes after a 65 s seek and VobSub pixels with mocked API responses and a real local video. That test does not certify GPU presentation timing.

### Reproduce

Use FFmpeg with libx264, TrueHD and DCA encoders and ffprobe. Run `./scripts/browser-release-fixtures.sh "$EMPTY_LOCAL_DIR"` with a new directory. Import only its `media/` child into a disposable movie library. Serve production Player and Admin (Admin base `/admin/`) with the Emby adapter enabled. Set `GOBY_PLAYER_URL`, `GOBY_E2E_USER` and `GOBY_E2E_PASS` in the test environment, never in logs. With Chrome and Playwright Firefox/WebKit installed:

```sh
GOBY_BROWSER_CHANNEL=chrome GOBY_CROSS_BROWSER=1 GOBY_ORDERED_FIXTURE=1 \
  npm --prefix web/player run test:e2e -- ordered-parts.spec.ts
GOBY_BROWSER_CHANNEL=chrome GOBY_AUDIO_LIVE=1 \
  npm --prefix web/player run test:e2e -- wasm-audio-live.spec.ts
GOBY_BROWSER_CHANNEL=chrome GOBY_AUDIO_FIXTURES="$EMPTY_LOCAL_DIR/audio" \
  GOBY_PLAYER_DIST="$SERVED_PLAYER_DIST" npm --prefix web/player run test:e2e -- wasm-audio-output.spec.ts
```

Use the actual matching production distribution for the Worker test. Missing fixture variables cause skips, which do not count as passes.

## Data recovery (G8–G9)

The Admin wizard is read-only. It does not execute shell commands, manage credentials, or restore a running node. See the [offline procedure](../../deploy/oci/README.md). `verify-backup` checks the archive; target CAS checks are a separate restore step. Job creation and dataset replacement commit together. CAS writes are outside the relational transaction.

- A full five-file snapshot was verified, the edition and download policy changed, then the snapshot restored while keeping two separate old search volumes. Both nodes detected the new generation and rebuilt. A second full archive restored the post-change state for a same-schema rollback rehearsal. Both replicas became ready, and the asset count, edition and policy returned to the expected values.
- A metadata-only five-file archive restored into an empty CAS scheduled five required index builds. All five jobs completed, their referenced files existed and another full archive verified without missing objects.
- A separate MKV with embedded ASS and a font restored with four missing derived objects. Three jobs completed: `build_media_index`, `media_analysis` and a merged `subtitle_extract`. The replacement index, BIF, subtitle and font existed. A fresh full archive verified four blobs and zero missing rebuildable objects. The PG suite also covers shared fonts across assets, missing required references, generation monotonicity and clearing abandoned jobs.

These exercises used only the current pre-GA schema. They do not qualify a populated older database, external storage failover, production-volume migration or reconciliation of writes made after cutover.

## Matched-load measurements

The [opt-in scale test](../../cmd/goby/pg17_e2e_bench_test.go) resets the public schema. **Only use a new disposable database.** The baseline received the same benchmark file, with no product changes. A 4-CPU Linux cgroup included the Go service, HTTP driver, search and local child processes; a separate 2-CPU cgroup held PG17. No remote worker participated. CPU is the sum of both `usage_usec` deltas, not wall time. The seek interval includes a final playstate flush for CPU; HTTP throughput excludes the flush. The workload mixes Emby adapter progress writes and native time-addressed remux requests, not a third-party client.

Use `GOBY_PG17_TEST_URL`, `GOBY_SEARCH_BIN`, `GOBY_RUN_SCALE_BENCH=1`, `GOBY_BENCH_LOCAL_MP4` (the same local 8 s 320×180 AV1/AAC sample, at most 1 MiB) and `GOBY_BENCH_REQUESTS_PER_VIEWER=200`. For the longer run set `GOBY_BENCH_MEDIA_REQUESTS_PER_VIEWER=2000`, `GOBY_BENCH_MEDIA_ROUNDS=3` and `GOBY_BENCH_PG_CPU_STAT` to a read-only mount of the isolated PG cgroup's `cpu.stat`. Run `go test -count=1 -v -timeout 10m -run '^TestPG17ScaleBenchmarks$' ./cmd/goby` in each isolated environment, serially. The local counter is the application's cgroup v2 `cpu.stat`. Keep media fixtures outside build scratch.

Short runs (20,000 requests per phase) showed an early hot-delivery regression: median 63,103 → 54,963 requests/s. Removing repeated diagnostic writes and sample estimation from RAM hits still left high variance (36,080–58,358 requests/s). The next candidate also combined the resident check and retrieval under one shard lock and read cache capacity at construction. The following longer comparison used 100 separately negotiated native playback tickets. Each media phase ran three 200,000-request rounds **within one fixture setup per build**, baseline first. Values are medians of the three rounds, with zero HTTP errors. The runs predate the unrelated WebSocket recheck, explicit control-message cleanup and HDR filter change.

| Phase | Baseline requests/s | Candidate requests/s | Baseline → candidate p99 | Combined CPU seconds per round |
| --- | ---: | ---: | ---: | ---: |
| Hot remux | 62,899 | 63,960 | 5.48 → 5.35 ms | 11.441 → 11.176 |
| Progress and jumps | 70,907 | 72,793 | 5.28 → 5.14 ms | 10.383 → 10.128 |

The setup registered 10,000 files with **all probes pending**; registration was 1.888 → 1.512 s (4.140 → 3.868 CPU s) and a no-change scan 91 → 82 ms (0.227 → 0.208 CPU s). With 49,950 catalog entries, 5,000 registered users and 200,000 history rows, 100 sequential playback negotiations including the first warm-up took **223 → 289 ms** (0.232 → 0.301 CPU s); native browse/search fell from 5,807 to 5,470 requests/s. Those are single setup observations, not a statistically established regression or a start latency distribution. They warrant independent repeats. No broad speedup is claimed: the hot object is shared, the driver is in-process, and no browser or hardware transcode is part of this load.

## Software execution and verification (G10)

The [media quality gate](../../cmd/goby/media_quality_gate_test.go) found that burning ASS directly onto preserved 10-bit PQ video produced peak white (Y=940). The fallback now renders a separate transparent text layer, converts its SDR colors using a 203-nit reference white and overlays it on the HDR frame. The real encoded HEVC fixture retained BT.2020/PQ, measured Y=572 during the cue and Y=65 after it cleared, with no change to the allowed test range. The software filter graph requires the corresponding FFmpeg filters, including zscale. This does not qualify HLG, HDR bitmap preservation or a native vendor renderer. HDR10-to-SDR PGS, SDR text and bitmap burn-in, SSIM/PSNR, timing, seek and metadata checks also passed.

[Stateful software VOD](../../cmd/goby/step4_vod_seek_e2e_test.go) used 60 s local H.264 MP4/MKV, 10-bit HEVC MP4 and AV1 MP4 fixtures plus an Opus output case. Each H.264 and HEVC seek sequence validated 14 uncached jumps. Four sessions × ten jumps had zero errors and 40 reuse hits in 44 requests with both adaptive and zero debounce. Adaptive first-chunk p95 was 175.8 ms; complete-segment p95 was 1,290.6 ms. This was a functional software run, not an isolated capacity test or a presented-frame timing. The first launch preceded helper staging and failed to start; the complete rerun with the rebuilt helper passed.

Architecture checks, `go vet`, Go race tests (47 distinct packages with tests), 97 Rust helper tests, 11 search tests, 232 Player and 66 Admin unit tests and production builds passed. The final Linux PG17/helper selection had 54 top-level passes without skips. Chrome production builds passed 11 Player tests, an additional subtitle test and 10 Admin tests. The live browser cases above ran separately. These are local and isolated Linux results, not hosted CI results.

## Rollout decision

Keep `GOBY_AUTO_OPTIMIZE_SOURCE`, `GOBY_WEB_SIMPLE_DIRECT` and `GOBY_REUSE_TRANSCODE_AUDIO` independently **off**. The planner test changes one setting at a time: the cheaper equivalent remux is selected only when permitted, the direct setting alone leaves the primary on transcode while recording a direct alternative, and enabling audio reuse can copy a compatible track during video conversion. Each comparison mints one ticket. None of the three has adequate per-route viewing-hour cost, real-device playback and failure evidence to change the default.

For hardware qualification, use `TestMultiVendorGPUMatrixE2E` on authorized, dedicated Intel VA-API/QSV, NVIDIA CUDA/NVENC and AMD VA-API hosts, with `GOBY_GPU_MATRIX_E2E=1`, `GOBY_GPU_HELPER` and a verified local `GOBY_GPU_MATRIX_DOVI_P5_FIXTURE`. Require observed execution, matching local/remote results, interlaced seeks and subtitle timing. Real Safari/iOS MMS, representative third-party Emby clients, independent Emby server comparison, bystander stalls, discarded bytes and cost per hour remain open. Do not infer coverage from simulated profiles, WebKit or software-only tests.
