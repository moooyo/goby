import assert from 'node:assert/strict';
import test from 'node:test';
import { DownloadMeter, effectiveDownloads } from './downloadMeter.ts';

test('aggregate overlapping transfers over wall time, then expire old bytes', () => {
  let now = 100;
  const meter = new DownloadMeter(() => now);
  for (const n of [0, -1, NaN, Infinity]) meter.record(n);
  assert.equal(meter.label(), '—');
  meter.record(800_000);
  now += 400;
  meter.record(700_000);
  now += 600;
  assert.equal(meter.label(), '1.50 MB/s');
  now = 2100;
  assert.equal(meter.label(), '378.4 kB/s');
  now = 2500;
  assert.equal(meter.label(), '0 B/s');
  meter.record(175);
  assert.equal(meter.label(), '100 B/s');
});

test('parallelism requires both player opt-in and affirmative server permission', () => {
  for (const limit of [undefined, NaN, 0, 1, 2.5, 9]) assert.equal(effectiveDownloads(4, limit), 1);
  for (const preference of [NaN, 0, 1, 1.5]) assert.equal(effectiveDownloads(preference, 4), 1);
  for (const limit of [1, 2, 3, 4]) {
    for (const preference of [1, 2, 3, 4]) {
      assert.equal(effectiveDownloads(preference, limit), Math.min(preference, limit));
    }
  }
  assert.equal(effectiveDownloads(9, 4), 4);
});
