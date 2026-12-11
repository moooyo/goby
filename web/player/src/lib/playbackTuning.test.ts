import assert from 'node:assert/strict';
import test from 'node:test';

import {
  buildLowLatencyHlsConfig,
  createProgressiveVodStreamController,
  patchTransmuxerForProgressiveVod,
  ScrubCommitTracker,
  type ProgressiveTransmuxerLike,
} from './playbackTuning.ts';

test('buildLowLatencyHlsConfig enables progressive CMAF streaming, LL-HLS mode, and streamController patch', () => {
  class DummyStreamController {
    transmuxer: ProgressiveTransmuxerLike | null = null;
    _handleFragmentLoadProgress(_data: unknown): void {}
  }

  const cold = buildLowLatencyHlsConfig(0, DummyStreamController as never);
  assert.equal(cold.autoStartLoad, true);
  assert.equal(cold.progressive, true);
  assert.equal(cold.lowLatencyMode, true);
  assert.equal(cold.startFragPrefetch, true);
  assert.equal(cold.maxBufferLength, 20);
  assert.equal(cold.maxMaxBufferLength, 32);
  assert.equal(cold.backBufferLength, 45);
  assert.equal(cold.startPosition, -1);
  assert.ok(cold.streamController);
  assert.notEqual(cold.streamController, DummyStreamController as never);

  const resume = buildLowLatencyHlsConfig(142.5);
  assert.equal(resume.startPosition, 142.5);
  assert.equal(resume.progressive, true);
  assert.equal(resume.streamController, undefined);
});

test('createProgressiveVodStreamController keeps accurateTimeOffset on chunk 1 and LL-HLS parts, clears on VOD chunks 2..N', () => {
  const seenAccurate: Array<{ id: number | undefined; hasPart: boolean; accurate: boolean }> = [];

  class FakeStreamController {
    transmuxer: ProgressiveTransmuxerLike | null = null;

    _handleFragmentLoadProgress(data: { id: number; part?: unknown; accurate: boolean }): void {
      if (!this.transmuxer) {
        this.transmuxer = {
          push: (_d, _init, _ac, _vc, _frag, part, _dur, accurateTimeOffset, chunkMeta) => {
            seenAccurate.push({
              id: chunkMeta?.id,
              hasPart: Boolean(part),
              accurate: accurateTimeOffset,
            });
          },
        };
      }
      this.transmuxer.push(
        new ArrayBuffer(8),
        undefined,
        undefined,
        'avc1.640028',
        { sn: 0, start: 0 },
        data.part ?? null,
        60,
        data.accurate,
        { id: data.id, part: data.part ? 0 : -1 },
        undefined,
      );
    }
  }

  const Wrapped = createProgressiveVodStreamController(FakeStreamController);
  const ctrl = new Wrapped();

  // Chunk 1 creates transmuxer lazily and preserves accurateTimeOffset=true.
  ctrl._handleFragmentLoadProgress({ id: 1, accurate: true });
  // Chunks 2..3 of the same VOD segment must clear accurateTimeOffset to false.
  ctrl._handleFragmentLoadProgress({ id: 2, accurate: true });
  ctrl._handleFragmentLoadProgress({ id: 3, accurate: true });
  // LL-HLS partial segments (part != null) keep accurateTimeOffset untouched.
  ctrl._handleFragmentLoadProgress({ id: 2, part: { index: 1, start: 0.25 }, accurate: true });
  // Patching twice is idempotent.
  patchTransmuxerForProgressiveVod(ctrl.transmuxer);
  ctrl._handleFragmentLoadProgress({ id: 4, accurate: true });

  assert.deepEqual(seenAccurate, [
    { id: 1, hasPart: false, accurate: true },
    { id: 2, hasPart: false, accurate: false },
    { id: 3, hasPart: false, accurate: false },
    { id: 2, hasPart: true, accurate: true },
    { id: 4, hasPart: false, accurate: false },
  ]);
});

test('ScrubCommitTracker defers pointer drag seeks until release and commits keyboard changes immediately', () => {
  const tracker = new ScrubCommitTracker();
  assert.equal(tracker.isDragging(), false);

  // Keyboard / non-pointer input commits immediately.
  assert.equal(tracker.handleChange(15_000), 15_000);
  assert.equal(tracker.commitPointerDrag(), null);

  // Pointer drag suppresses intermediate seeks and commits once on release.
  tracker.beginPointerDrag(15_000);
  assert.equal(tracker.isDragging(), true);
  assert.equal(tracker.handleChange(30_000), null);
  assert.equal(tracker.handleChange(60_000), null);
  assert.equal(tracker.handleChange(95_000), null);
  assert.equal(tracker.commitPointerDrag(), 95_000);
  assert.equal(tracker.isDragging(), false);

  // Duplicate pointerup/blur after commit is a safe no-op.
  assert.equal(tracker.commitPointerDrag(), null);

  // Negative values clamp to 0.
  assert.equal(tracker.handleChange(-500), 0);
});
