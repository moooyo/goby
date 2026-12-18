import assert from 'node:assert/strict';
import { test } from 'node:test';
import { DanmakuLayout } from './layout.ts';
import type { DanmakuComment } from './source.ts';

const comment = (time: number, mode: DanmakuComment['mode'] = 'scroll', text = 'sample'): DanmakuComment => (
  { time, mode, text, color: '#ffffff' }
);
const widthOf = (text: string) => text.length * 10;

test('scrolling comments move in presentation time and are bounded by available lanes', () => {
  const layout = new DanmakuLayout(Array.from({ length: 10 }, () => comment(1)), 350, 60, 20);
  assert.deepEqual(layout.frame(0, widthOf), []);
  const initial = layout.frame(1, widthOf);
  assert.equal(initial.length, 1);
  assert.equal(initial[0]?.x, 350);
  assert.equal(layout.frame(2, widthOf)[0]?.x, 300);
  assert.deepEqual(layout.frame(10, widthOf), []);
});

test('seeking rebuilds only visible-range comments and discards stale overlays', () => {
  const layout = new DanmakuLayout([comment(1), comment(22, 'top'), comment(23, 'bottom')], 350, 100, 20);
  assert.equal(layout.frame(1, widthOf).length, 1);
  layout.seek(24);
  assert.deepEqual(layout.frame(24, widthOf).map((mark) => [mark.comment.mode, mark.x, mark.y]), [
    ['top', 145, 10],
    ['bottom', 145, 90],
  ]);
  layout.seek(0);
  assert.deepEqual(layout.frame(0, widthOf), []);
  assert.equal(layout.frame(1, widthOf).length, 1);
});
