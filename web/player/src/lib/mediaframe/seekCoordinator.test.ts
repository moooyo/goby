import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamTrackDTO } from '@goby/shared/nativeSdk';
import {
  bufferedAheadSec,
  buildSegmentUrl,
  computeDisjointRangesToEvict,
  computeInitialPullPosition,
  computeRewindTargetSec,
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

test('SeekCoordinator suppresses startup/gap seeks, enforces gap-jump cooldown, and clears markers on playing/destroy', () => {
  let clockMs = 1000;
  const coord = new SeekCoordinator({
    nowMs: () => clockMs,
  });

  // Startup initial seek suppression.
  coord.setPendingInitialSeek(20);
  assert.equal(coord.shouldIgnoreSeeking(20.1), 'ignored_initial');
  assert.equal(coord.shouldIgnoreSeeking(20.1), null);

  // Non-matching seek clears pending initial seek marker.
  coord.setPendingInitialSeek(20);
  assert.equal(coord.shouldIgnoreSeeking(45), null);
  assert.equal(coord.shouldIgnoreSeeking(20), null);

  // Gap jump applies target, enforces cooldown, and suppresses self-triggered seeking.
  coord.markStallPendingGapCheck(true);
  assert.equal(coord.isStallPendingGapCheck(), true);
  let appliedTime = 0;
  assert.equal(
    coord.tryJumpBufferGap([makeTimeRanges([[0.05, 4.0]])], 0, (t) => {
      appliedTime = t;
    }),
    true,
  );
  assert.ok(appliedTime > 0.05);
  assert.equal(coord.isStallPendingGapCheck(), false);
  assert.equal(coord.shouldIgnoreSeeking(appliedTime), 'ignored_gap_jump');

  // Cooldown prevents immediate second gap jump.
  clockMs += 100;
  assert.equal(
    coord.tryJumpBufferGap([makeTimeRanges([[0.2, 4.0]])], 0.1, () => {
      assert.fail('should not jump during cooldown');
    }),
    false,
  );

  // Advancing past cooldown and calling onPlaying clears gap jump marker.
  clockMs += 600;
  coord.onPlaying(appliedTime + 1);
  assert.equal(coord.shouldIgnoreSeeking(appliedTime), null);

  // Destroy disables subsequent gap jumps.
  coord.destroy();
  assert.equal(
    coord.tryJumpBufferGap([makeTimeRanges([[1.2, 4.0]])], 1.0, () => {
      assert.fail('should not jump after destroy');
    }),
    false,
  );
});

test('findContiguousBufferedRange selects exact island and computeInitialPullPosition handles short tails', () => {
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
});
