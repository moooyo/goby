import assert from 'node:assert/strict';
import test from 'node:test';
import { breakpointWidth, hasResponsiveSx, isResponsiveValue, resolveResponsive, sxStyle } from './sx.ts';

test('breakpointWidth maps arbitrary viewport widths to active breakpoint thresholds', () => {
  assert.equal(breakpointWidth(320), 0);
  assert.equal(breakpointWidth(639), 0);
  assert.equal(breakpointWidth(640), 640);
  assert.equal(breakpointWidth(999), 640);
  assert.equal(breakpointWidth(1000), 1000);
  assert.equal(breakpointWidth(1240), 1240);
  assert.equal(breakpointWidth(1440), 1240);
  assert.equal(breakpointWidth(1536), 1536);
  assert.equal(breakpointWidth(2560), 1536);
});

test('hasResponsiveSx detects responsive objects, arrays, functions, and ignores static or selector entries', () => {
  assert.equal(hasResponsiveSx(undefined), false);
  assert.equal(hasResponsiveSx(null), false);
  assert.equal(hasResponsiveSx(false), false);
  assert.equal(hasResponsiveSx({ mt: 2, display: 'flex', color: 'text.secondary' }), false);
  assert.equal(hasResponsiveSx([{ p: 1 }, false, { gap: 2 }]), false);
  assert.equal(hasResponsiveSx({ '&:hover': { px: { xs: 1, sm: 2 } } }), false);
  assert.equal(hasResponsiveSx({ p: { xs: 1, sm: 2 } }), true);
  assert.equal(hasResponsiveSx({ px: [1, 2] }), true);
  assert.equal(hasResponsiveSx([{ m: 0 }, { minWidth: { sm: 190 } }]), true);
  assert.equal(hasResponsiveSx({ '&': { gap: { md: 3 } } }), true);
  assert.equal(hasResponsiveSx(() => ({ mt: { lg: 4 } })), true);
  assert.equal(hasResponsiveSx(() => ({ mt: 4 })), false);
  assert.equal(isResponsiveValue({ sm: 'row' }), true);
  assert.equal(isResponsiveValue(['column', 'row']), true);
  assert.equal(isResponsiveValue('row'), false);
  assert.equal(isResponsiveValue({ other: 1 }), false);
});

test('sxStyle resolves responsive breakpoints identically using breakpointWidth thresholds', () => {
  const input = { p: { xs: 1, sm: 2, md: 3 }, gap: [1, null, 2], color: 'primary.main' };
  for (const width of [375, 640, 820, 1000, 1440, 1920]) {
    assert.deepEqual(sxStyle(input, width), sxStyle(input, breakpointWidth(width)));
  }
  assert.equal(resolveResponsive({ xs: 'column', sm: 'row' }, 500), 'column');
  assert.equal(resolveResponsive({ xs: 'column', sm: 'row' }, 640), 'row');
  assert.equal(resolveResponsive(['column', 'row'], 700), 'row');
});
