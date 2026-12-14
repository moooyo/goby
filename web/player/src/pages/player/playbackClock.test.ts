import assert from 'node:assert/strict';
import test from 'node:test';
import { PlaybackClock } from './playbackClock.ts';

test('PlaybackClock deduplicates emits, supports reset, and unsubscribes cleanly', () => {
  const clock = new PlaybackClock();
  const seenA: number[] = [];
  const seenB: number[] = [];

  const unsubA = clock.subscribe((ms) => seenA.push(ms));
  const unsubB = clock.subscribe((ms) => seenB.push(ms));

  assert.equal(clock.getPositionMs(), 0);

  // Emitting 0 again is a no-op
  clock.emit(0);
  assert.deepEqual(seenA, []);

  // Clamping and rounding
  clock.emit(1234.6);
  clock.emit(1235);
  assert.equal(clock.getPositionMs(), 1235);
  assert.deepEqual(seenA, [1235]);
  assert.deepEqual(seenB, [1235]);

  unsubA();
  clock.emit(2500);
  assert.deepEqual(seenA, [1235]);
  assert.deepEqual(seenB, [1235, 2500]);

  // Negative/NaN values clamp to 0
  clock.emit(-50);
  assert.equal(clock.getPositionMs(), 0);
  assert.deepEqual(seenB, [1235, 2500, 0]);

  // Reset notifies listeners even when value stays 0
  clock.reset(0);
  assert.deepEqual(seenB, [1235, 2500, 0, 0]);

  unsubB();
  clock.emit(9000);
  assert.deepEqual(seenB, [1235, 2500, 0, 0]);
});
