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

test('scroll speed changes distance and restores slow comments after a seek', () => {
  const comments = [comment(0, 'scroll', '×'.repeat(30)), comment(0, 'top')];
  const slow = new DanmakuLayout(comments, 350, 100, 20, { speed: 0.5 });
  const fast = new DanmakuLayout(comments, 350, 100, 20, { speed: 2 });
  assert.deepEqual(slow.frame(2, widthOf).map((mark) => mark.x), [300, 145]);
  assert.deepEqual(fast.frame(2, widthOf).map((mark) => mark.x), [150, 145]);
  slow.seek(15);
  assert.equal(slow.frame(15, widthOf)[0]?.x, -25);
  fast.seek(15);
  assert.deepEqual(fast.frame(15, widthOf), []);
});

test('density caps the number of simultaneous scrolling comments within the available area', () => {
  const comments = Array.from({ length: 20 }, () => comment(1));
  const visible = (density: 'low' | 'normal' | 'high', height: number) => (
    new DanmakuLayout(comments, 350, height, 20, { density }).frame(1, widthOf).length
  );
  assert.deepEqual([visible('low', 400), visible('normal', 400), visible('high', 400)], [3, 7, 12]);
  assert.equal(visible('high', 60), 1);
});

test('scrolling, top and bottom comments can be filtered independently on seek', () => {
  const comments = [comment(1), comment(1, 'top'), comment(1, 'bottom')];
  const visible = (showScrolling: boolean, showTop: boolean, showBottom: boolean) => {
    const layout = new DanmakuLayout(comments, 350, 100, 20, { showScrolling, showTop, showBottom });
    layout.seek(2);
    return layout.frame(2, widthOf).map((mark) => mark.comment.mode);
  };
  assert.deepEqual(visible(true, false, false), ['scroll']);
  assert.deepEqual(visible(false, true, false), ['top']);
  assert.deepEqual(visible(false, false, true), ['bottom']);
  assert.deepEqual(visible(false, false, false), []);
});

test('blocked words match literal substrings without reserving display lanes', () => {
  const comments = [
    comment(1, 'top', 'ＳＰＯＩＬＥＲ alert'), comment(1, 'top', 'keep top'),
    comment(1, 'bottom', 'keep bottom'), comment(1, 'scroll', 'no a.*b please'),
    comment(1, 'scroll', 'keep ab'),
  ];
  const layout = new DanmakuLayout(comments, 350, 60, 20, { blockedKeywords: ' Spoiler \n\na.*b\nSPOILER' });
  assert.deepEqual(layout.frame(2, widthOf).map((mark) => mark.comment.text), ['keep top', 'keep bottom', 'keep ab']);
});

test('bottom fixed comments stay on the subtitle baseline even when scroll area is 30%', () => {
  const comments = [
    comment(1, 'top', 'top line'),
    comment(1, 'scroll', 'scroll line'),
    comment(1, 'bottom', 'bottom line'),
  ];
  const layout = new DanmakuLayout(comments, 1440, 810, 38, {
    scrollAreaHeight: Math.round(810 * 0.3),
    bottomBaseline: 640,
  });
  const firstFrame = layout.frame(1.5, widthOf);
  const byMode = new Map(firstFrame.map((entry) => [entry.comment.mode, entry]));
  assert.equal(byMode.get('top')?.y, 19);
  assert.ok((byMode.get('scroll')?.y ?? 0) < 810 * 0.3);
  assert.equal(byMode.get('bottom')?.y, 640 - 19);

  // Updating baseline shifts bottom fixed comment in place without clearing active scrolling comments.
  layout.setBottomBaseline(720);
  const shiftedFrame = layout.frame(1.6, widthOf);
  const shiftedByMode = new Map(shiftedFrame.map((entry) => [entry.comment.mode, entry]));
  assert.equal(shiftedByMode.get('scroll')?.comment.text, 'scroll line');
  assert.equal(shiftedByMode.get('bottom')?.y, 720 - 19);
});

test('frame reuses output array and pooled entry objects across steady-state ticks', () => {
  const layout = new DanmakuLayout([comment(1, 'scroll', 'hello')], 350, 100, 20);
  const frameA = layout.frame(1.1, widthOf);
  const slotA = frameA[0];
  assert.ok(slotA);
  const xA = slotA.x;

  const frameB = layout.frame(1.2, widthOf);
  assert.equal(frameB, frameA, 'frame() should reuse the pre-allocated output array');
  assert.equal(frameB[0], slotA, 'frame() should reuse pooled entry objects');
  assert.ok(frameB[0]!.x < xA);
});
