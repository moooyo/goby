import assert from 'node:assert/strict';
import test from 'node:test';
import { breakpointWidth, isResponsiveValue, resolveResponsive, spacing, themeColor } from './responsive.ts';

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

test('isResponsiveValue and resolveResponsive resolve breakpoint objects and arrays', () => {
  assert.equal(isResponsiveValue({ sm: 'row' }), true);
  assert.equal(isResponsiveValue(['column', 'row']), true);
  assert.equal(isResponsiveValue('row'), false);
  assert.equal(isResponsiveValue({ other: 1 }), false);
  assert.equal(resolveResponsive({ xs: 'column', sm: 'row' }, 500), 'column');
  assert.equal(resolveResponsive({ xs: 'column', sm: 'row' }, 640), 'row');
  assert.equal(resolveResponsive(['column', 'row'], 700), 'row');
  assert.equal(resolveResponsive([1, null, 2], 700), 1);
  assert.equal(resolveResponsive([1, null, 2], 1000), 2);
});

test('spacing and themeColor convert numeric rhythm and semantic color tokens', () => {
  assert.equal(spacing(2), 16);
  assert.equal(spacing(1.5), 12);
  assert.equal(spacing('10px'), '10px');
  assert.equal(spacing(undefined), undefined);
  assert.equal(themeColor('text.secondary'), 'var(--ink2)');
  assert.equal(themeColor('error.main'), 'var(--err)');
  assert.equal(themeColor('inherit'), 'inherit');
  assert.equal(themeColor(undefined), undefined);
});
