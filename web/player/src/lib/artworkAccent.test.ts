import assert from 'node:assert/strict';
import test from 'node:test';
import { artworkAccentFromPixels } from './artworkAccent.ts';

const samples = (rgb: number[], count: number) => Array.from({ length: count }, () => rgb).flat();
const palette = (hex: number[], count = 40) => new Uint8ClampedArray(samples([...hex, 255], count));

test('extracts artwork hue while lifting darker blue accents for legibility', () => {
  assert.match(artworkAccentFromPixels(palette([10, 160, 35]))!, /^hsl\(130 70% 66%\)$/);
  assert.match(artworkAccentFromPixels(palette([30, 42, 159]))!, /^hsl\(234 68% 7[02468]%\)$/);
});

test('ignores gray pixels and colored fully transparent pixels', () => {
  assert.equal(artworkAccentFromPixels(palette([50, 50, 50])), undefined);
  assert.equal(artworkAccentFromPixels(new Uint8ClampedArray(samples([0, 100, 235, 0], 24))), undefined);
});

test('a small bright area does not override the dominant qualifying color', () => {
  const mixed = new Uint8ClampedArray([...samples([40, 155, 110, 255], 30), ...samples([245, 90, 15, 255], 4)]);
  assert.match(artworkAccentFromPixels(mixed)!, /^hsl\(157 59% 66%\)$/);
});
