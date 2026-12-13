import assert from 'node:assert/strict';
import test from 'node:test';
import {
  formatVideoFitLabel,
  formatVideoFitShortBadge,
  nextVideoFitMode,
  resolveLongPressBoostRate,
} from './videoFit.ts';

test('nextVideoFitMode cycles contain -> cover -> fill -> contain with clear labels', () => {
  assert.equal(nextVideoFitMode('contain'), 'cover');
  assert.equal(nextVideoFitMode('cover'), 'fill');
  assert.equal(nextVideoFitMode('fill'), 'contain');

  assert.equal(formatVideoFitLabel('contain'), 'Fit');
  assert.equal(formatVideoFitLabel('cover'), 'Fill (Crop)');
  assert.equal(formatVideoFitLabel('fill'), 'Stretch');

  assert.equal(formatVideoFitShortBadge('contain'), '');
  assert.equal(formatVideoFitShortBadge('cover'), 'Fill');
  assert.equal(formatVideoFitShortBadge('fill'), 'Stretch');
});

test('resolveLongPressBoostRate boosts normal speeds to 2x and preserves >= 2x rates', () => {
  assert.equal(resolveLongPressBoostRate(1), 2);
  assert.equal(resolveLongPressBoostRate(1.5), 2);
  assert.equal(resolveLongPressBoostRate(2), 2);
  assert.equal(resolveLongPressBoostRate(2.5), 2.5);
  assert.equal(resolveLongPressBoostRate(0), 2);
});
