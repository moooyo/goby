import assert from 'node:assert/strict';
import test from 'node:test';

import { buildLowLatencyHlsConfig, ScrubCommitTracker } from './playbackTuning.ts';

test('buildLowLatencyHlsConfig tunes VOD prefetch and buffer bounds without progressive timestamp drift', () => {
  const cold = buildLowLatencyHlsConfig(0);
  assert.equal(cold.autoStartLoad, true);
  assert.equal(cold.progressive, false);
  assert.equal(cold.startFragPrefetch, true);
  assert.equal(cold.maxBufferLength, 20);
  assert.equal(cold.maxMaxBufferLength, 32);
  assert.equal(cold.backBufferLength, 45);
  assert.equal(cold.startPosition, -1);

  const resume = buildLowLatencyHlsConfig(142.5);
  assert.equal(resume.startPosition, 142.5);
  assert.equal(resume.progressive, false);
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
