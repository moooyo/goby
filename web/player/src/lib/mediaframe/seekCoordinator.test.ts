import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamTrackDTO } from '../../../../shared/nativeSdk.ts';
import {
  bufferedAheadSec,
  buildSegmentUrl,
  computeDisjointRangesToEvict,
  computeInitialPullPosition,
  computeRewindTargetSec,
  DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  findBufferGapTarget,
  findContiguousBufferedEndSec,
  findContiguousBufferedRange,
  isTimeBuffered,
  isTimeBufferedAcross,
  SeekCoordinator,
} from './seekCoordinator.ts';

function makeTimeRanges(ranges: Array<[number, number]>): TimeRanges {
  return {
    get length() {
      return ranges.length;
    },
    start(index: number) {
      return ranges[index]![0];
    },
    end(index: number) {
      return ranges[index]![1];
    },
  };
}

test('bufferedAheadSec measures remaining buffer in active range with 0.5s leading tolerance', () => {
  const br = makeTimeRanges([
    [0.2, 10],
    [20, 35],
  ]);
  assert.equal(bufferedAheadSec(br, 0), 10);
  assert.equal(bufferedAheadSec(br, 4), 6);
  assert.equal(bufferedAheadSec(br, 15), 0);
  assert.ok(Math.abs(bufferedAheadSec(br, 19.6) - 15.4) < 1e-9);
  assert.equal(bufferedAheadSec(br, 35.1), 0);
});

test('isTimeBuffered and isTimeBufferedAcross enforce leading boundary and tail margin', () => {
  const shortRange = makeTimeRanges([[5.0, 5.15]]);
  assert.equal(isTimeBuffered(shortRange, 4.99), false);
  assert.equal(isTimeBuffered(shortRange, 5.05), true);
  assert.equal(isTimeBuffered(shortRange, 5.15), false);

  const normalRange = makeTimeRanges([[40, 60]]);
  assert.equal(isTimeBuffered(normalRange, 5), false);
  assert.equal(isTimeBuffered(normalRange, 40), true);
  assert.equal(isTimeBuffered(normalRange, 59.85), true);
  assert.equal(isTimeBuffered(normalRange, 59.9), false);

  assert.equal(isTimeBufferedAcross([], 45), false);
  assert.equal(
    isTimeBufferedAcross([normalRange, makeTimeRanges([[38, 55]])], 50),
    true,
  );
  assert.equal(
    isTimeBufferedAcross([normalRange, makeTimeRanges([[38, 49]])], 50),
    false,
  );
});

test('computeDisjointRangesToEvict identifies islands outside keep window with 0.5s margin', () => {
  const br = makeTimeRanges([
    [0, 60],
    [130, 200],
    [250, 270],
    [400, 420],
  ]);
  // Window around 160s with behind=30, ahead=45 -> keep [130, 205], margin [129.5, 205.5].
  assert.deepEqual(computeDisjointRangesToEvict(br, 160, 30, 45), [
    { start: 0, end: 60 },
    { start: 250, end: 270 },
    { start: 400, end: 420 },
  ]);
});

test('computeRewindTargetSec clamps rewindSec to active buffered end and >= nowSec', () => {
  const br = makeTimeRanges([[9, 16]]);
  assert.equal(computeRewindTargetSec(br, 10, 16), 16);
  assert.equal(computeRewindTargetSec(br, 10, 22), 16);
  assert.equal(computeRewindTargetSec(br, 10, 8), 10);
  assert.equal(computeRewindTargetSec(makeTimeRanges([]), 10, 16), 10);
});

test('findBufferGapTarget jumps small multi-track PTS gaps and refuses oversized or uncovered gaps', () => {
  // Single track 42ms initial MKV PTS gap.
  const t1 = findBufferGapTarget([makeTimeRanges([[0.042, 4.0]])], 0);
  assert.ok(t1 !== null && Math.abs(t1 - 0.052) < 1e-6);

  // Two tracks: video starts at 0.08s, audio starts at 0.02s -> jump past 0.08s where both cover.
  const t2 = findBufferGapTarget(
    [makeTimeRanges([[0.08, 4.0]]), makeTimeRanges([[0.02, 4.0]])],
    0,
  );
  assert.ok(t2 !== null && Math.abs(t2 - 0.09) < 1e-6);

  // Gap larger than 1.5s is never jumped.
  assert.equal(findBufferGapTarget([makeTimeRanges([[2.0, 6.0]])], 0), null);

  // Disjoint tracks where candidateStart is not covered by track 2.
  assert.equal(
    findBufferGapTarget(
      [makeTimeRanges([[0.5, 4.0]]), makeTimeRanges([[0, 0.4]])],
      0,
    ),
    null,
  );

  // Seam between two adjacent ranges when sitting at the trailing edge.
  const tSeam = findBufferGapTarget(
    [
      makeTimeRanges([
        [0, 4.0],
        [4.12, 8.0],
      ]),
    ],
    3.99,
  );
  assert.ok(tSeam !== null && Math.abs(tSeam - 4.13) < 1e-6);

  // Very short span (<= 0.02s) nudges to midpoint rather than overshooting range end.
  const tShort = findBufferGapTarget([makeTimeRanges([[0.1, 0.11]])], 0);
  assert.ok(tShort !== null && Math.abs(tShort - 0.105) < 1e-6);
});

test('computeInitialPullPosition and buildSegmentUrl resolve grid vs variable-GOP seek URLs', () => {
  const gridTrack: NativeStreamTrackDTO = {
    codec: 'avc1.640028',
    init_url: '/media/v1/init.mp4',
    segment_url_template: '/media/v1/seg/{index}.m4s',
  };
  const varGopTrack: NativeStreamTrackDTO = {
    ...gridTrack,
    seek_url_template: '/media/v1/seg/at.m4s?from_ms={ms}',
  };

  assert.deepEqual(
    computeInitialPullPosition({ duration_ms: 12_000, grid_duration_ms: 4000 }, gridTrack, 50_000),
    { segIdx: 2, pendingSeekMs: null, knownTotalSegs: 3 },
  );

  assert.deepEqual(
    computeInitialPullPosition({ duration_ms: 12_000, grid_duration_ms: 4000 }, varGopTrack, 0),
    { segIdx: 0, pendingSeekMs: null, knownTotalSegs: Number.POSITIVE_INFINITY },
  );
  assert.deepEqual(
    computeInitialPullPosition({ duration_ms: 12_000, grid_duration_ms: 4000 }, varGopTrack, 9_500),
    { segIdx: 2, pendingSeekMs: 9500, knownTotalSegs: Number.POSITIVE_INFINITY },
  );

  const resolve = (p: string) => `http://localhost${p}`;
  assert.equal(
    buildSegmentUrl(varGopTrack, 2, 9500, resolve),
    'http://localhost/media/v1/seg/at.m4s?from_ms=9500',
  );
  assert.equal(
    buildSegmentUrl(varGopTrack, 2, null, resolve),
    'http://localhost/media/v1/seg/2.m4s',
  );
});

test('SeekCoordinator tracks monotonic seekEpoch, suppresses startup/gap seeks, and coalesces rapid bursts', async () => {
  let clockMs = 1000;
  const coord = new SeekCoordinator({
    rapidSeekDebounceMs: 25,
    nowMs: () => clockMs,
  });

  const committed: Array<{ sec: number; epoch: number }> = [];
  let abortCount = 0;

  // Startup initial seek suppression.
  coord.setPendingInitialSeek(20);
  assert.equal(
    coord.handleSeeking(20.1, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'ignored_initial',
  );
  assert.equal(committed.length, 0);

  // Gap jump applies target, enforces cooldown, and suppresses self-triggered seeking.
  let appliedTime = 0;
  assert.equal(
    coord.tryJumpBufferGap([makeTimeRanges([[0.05, 4.0]])], 0, (t) => {
      appliedTime = t;
    }),
    true,
  );
  assert.ok(appliedTime > 0.05);
  assert.equal(
    coord.handleSeeking(appliedTime, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'ignored_gap_jump',
  );
  // Cooldown prevents immediate second gap jump.
  clockMs += 100;
  assert.equal(
    coord.tryJumpBufferGap([makeTimeRanges([[0.2, 4.0]])], 0.1, () => {
      assert.fail('should not jump during cooldown');
    }),
    false,
  );

  // Isolated unbuffered seek commits immediately with epoch 1.
  clockMs += 1000;
  assert.equal(
    coord.handleSeeking(100, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'committed',
  );
  assert.deepEqual(committed, [{ sec: 100, epoch: 1 }]);

  // Rapid follow-ups within 180ms burst window abort in-flight and coalesce onto 160s.
  clockMs += 30;
  assert.equal(
    coord.handleSeeking(120, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'debounced',
  );
  clockMs += 30;
  assert.equal(
    coord.handleSeeking(160, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'debounced',
  );
  assert.equal(abortCount, 2);

  await new Promise((r) => setTimeout(r, 45));
  assert.equal(committed.length, 2);
  assert.equal(committed[1]!.sec, 160);
  assert.ok(committed[1]!.epoch > committed[0]!.epoch);

  // Buffered seek cancels a pending debounced seek.
  clockMs += 1000;
  coord.handleSeeking(200, {
    isBuffered: () => false,
    onAbortInFlight: () => {},
    onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
  });
  clockMs += 20;
  coord.handleSeeking(240, {
    isBuffered: () => false,
    onAbortInFlight: () => {},
    onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
  });
  assert.equal(
    coord.handleSeeking(205, {
      isBuffered: () => true,
      onAbortInFlight: () => {},
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'buffered',
  );
  await new Promise((r) => setTimeout(r, 45));
  assert.equal(committed.length, 3);
  assert.equal(committed[2]!.sec, 200);

  coord.destroy();
});

test('findContiguousBufferedRange selects exact island and SeekCoordinator notifies onBufferedSeek for both immediate and debounced buffered landings', async () => {
  const islands = makeTimeRanges([
    [0, 2],
    [10, 12],
  ]);
  assert.deepEqual(findContiguousBufferedRange(islands, 1.1), { start: 0, end: 2 });
  assert.equal(findContiguousBufferedEndSec(islands, 1.1), 2);
  assert.equal(findContiguousBufferedEndSec(islands, 5.0), null);
  assert.equal(findContiguousBufferedEndSec(islands, 10.5), 12);

  // Short-tail computeInitialPullPosition: knownSegmentCount (X-Goby-Seg-Count) and seek_url_template.
  const fixedWithSeek: NativeStreamTrackDTO = {
    codec: 'avc1.640028',
    init_url: '/media/v1/init.mp4',
    segment_url_template: '/media/v1/seg/{index}.m4s',
    seek_url_template: '/media/v1/seg/at.m4s?from_ms={ms}',
  };
  assert.deepEqual(
    computeInitialPullPosition({ duration_ms: 8100, grid_duration_ms: 4000 }, fixedWithSeek, 8050),
    { segIdx: 2, pendingSeekMs: 8050, knownTotalSegs: Number.POSITIVE_INFINITY },
  );
  const fixedNoSeek: NativeStreamTrackDTO = {
    codec: 'avc1.640028',
    init_url: '/media/v1/init.mp4',
    segment_url_template: '/media/v1/seg/{index}.m4s',
  };
  assert.deepEqual(
    computeInitialPullPosition(
      { duration_ms: 8249, grid_duration_ms: 4000 },
      fixedNoSeek,
      8200,
      2,
    ),
    { segIdx: 1, pendingSeekMs: null, knownTotalSegs: 2 },
  );
  assert.deepEqual(
    computeInitialPullPosition(
      { duration_ms: 8250, grid_duration_ms: 4000 },
      fixedNoSeek,
      8200,
      3,
    ),
    { segIdx: 2, pendingSeekMs: null, knownTotalSegs: 3 },
  );

  // SeekCoordinator onBufferedSeek fires both on immediate buffered return and when debounced target becomes buffered.
  let clockMs = 1000;
  const coord = new SeekCoordinator({
    rapidSeekDebounceMs: 20,
    nowMs: () => clockMs,
  });
  const bufferedLandings: Array<{ sec: number; hadPendingAbort: boolean }> = [];
  let target10Buffered = false;

  coord.handleSeeking(8.1, {
    isBuffered: () => false,
    onAbortInFlight: () => {},
    onCommitSeek: () => {},
  });
  clockMs += 20;
  coord.handleSeeking(10.1, {
    isBuffered: () => false,
    onAbortInFlight: () => {},
    onCommitSeek: () => {},
    onBufferedSeek: (sec, hadPendingAbort) => bufferedLandings.push({ sec, hadPendingAbort }),
  });
  clockMs += 20;
  coord.handleSeeking(1.1, {
    isBuffered: () => true,
    onAbortInFlight: () => {},
    onCommitSeek: () => {},
    onBufferedSeek: (sec, hadPendingAbort) => bufferedLandings.push({ sec, hadPendingAbort }),
  });
  assert.deepEqual(bufferedLandings, [{ sec: 1.1, hadPendingAbort: true }]);

  // Now test debounced target becoming buffered before timer expires.
  clockMs += 1000;
  coord.handleSeeking(8.1, {
    isBuffered: () => false,
    onAbortInFlight: () => {},
    onCommitSeek: () => {},
  });
  clockMs += 20;
  coord.handleSeeking(10.1, {
    isBuffered: () => target10Buffered,
    onAbortInFlight: () => {},
    onCommitSeek: () => assert.fail('should not commit buffered target'),
    onBufferedSeek: (sec, hadPendingAbort) => bufferedLandings.push({ sec, hadPendingAbort }),
  });
  target10Buffered = true;
  await new Promise((r) => setTimeout(r, 40));
  assert.deepEqual(bufferedLandings, [
    { sec: 1.1, hadPendingAbort: true },
    { sec: 10.1, hadPendingAbort: true },
  ]);

  coord.destroy();
});

test('SeekCoordinator single-point default 60ms coalescing: isolated immediate, buffered immediate cancels pending debounce, rapid burst aborts immediately and commits once', async () => {
  assert.equal(DEFAULT_RAPID_SEEK_DEBOUNCE_MS, 60);

  let clockMs = 1000;
  const coord = new SeekCoordinator({
    nowMs: () => clockMs,
  });

  const committed: Array<{ sec: number; epoch: number }> = [];
  const bufferedLandings: Array<{ sec: number; hadPendingAbort: boolean; epoch: number }> = [];
  let abortCount = 0;

  // 1. Isolated unbuffered seek commits synchronously (0ms delay).
  assert.equal(
    coord.handleSeeking(100, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'committed',
  );
  assert.deepEqual(committed, [{ sec: 100, epoch: 1 }]);
  assert.equal(abortCount, 0);

  // 2. Rapid unbuffered burst aborts in-flight immediately and coalesces into one commit after 60ms.
  clockMs += 25;
  assert.equal(
    coord.handleSeeking(130, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'debounced',
  );
  clockMs += 25;
  assert.equal(
    coord.handleSeeking(180, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'debounced',
  );
  assert.equal(abortCount, 2);
  assert.equal(committed.length, 1);

  await new Promise((r) => setTimeout(r, 30));
  assert.equal(committed.length, 1, 'rapid burst must not commit before default 60ms debounce');

  await new Promise((r) => setTimeout(r, 55));
  assert.equal(committed.length, 2);
  assert.equal(committed[1]!.sec, 180);
  assert.ok(committed[1]!.epoch > committed[0]!.epoch);

  // 3. Buffered seek during a pending rapid unbuffered burst commits immediately (0ms),
  //    cancels the pending debounce timer, and advances seekEpoch cleanly.
  clockMs += 500;
  assert.equal(
    coord.handleSeeking(220, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'committed',
  );
  clockMs += 20;
  assert.equal(
    coord.handleSeeking(260, {
      isBuffered: () => false,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
    }),
    'debounced',
  );
  const epochBeforeBuffered = coord.getSeekEpoch();
  assert.equal(
    coord.handleSeeking(50, {
      isBuffered: () => true,
      onAbortInFlight: () => {
        abortCount += 1;
      },
      onCommitSeek: (sec, epoch) => committed.push({ sec, epoch }),
      onBufferedSeek: (sec, hadPendingAbort) =>
        bufferedLandings.push({ sec, hadPendingAbort, epoch: coord.getSeekEpoch() }),
    }),
    'buffered',
  );
  assert.equal(bufferedLandings.length, 1);
  assert.deepEqual(bufferedLandings[0], {
    sec: 50,
    hadPendingAbort: true,
    epoch: epochBeforeBuffered + 1,
  });

  // Pending 260s debounce timer was cancelled and must never fire.
  await new Promise((r) => setTimeout(r, 90));
  assert.equal(committed.length, 3);
  assert.equal(committed[2]!.sec, 220);

  coord.destroy();
});
