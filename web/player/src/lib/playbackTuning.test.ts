import assert from 'node:assert/strict';
import test from 'node:test';

import {
  ScrubCommitTracker,
  watchRangePointerRelease,
  type RangeReleaseTarget,
  type RangeReleaseWindowLike,
} from './playbackTuning.ts';

class FakeWindow implements RangeReleaseWindowLike {
  readonly listeners = new Map<string, Set<(event: unknown) => void>>();

  private key(type: string, options?: boolean | AddEventListenerOptions | EventListenerOptions): string {
    const capture = typeof options === 'boolean' ? options : Boolean(options?.capture);
    return `${type}:${capture ? 'capture' : 'bubble'}`;
  }

  addEventListener(
    type: string,
    listener: (event: unknown) => void,
    options?: boolean | AddEventListenerOptions,
  ): void {
    const k = this.key(type, options);
    let set = this.listeners.get(k);
    if (!set) {
      set = new Set();
      this.listeners.set(k, set);
    }
    set.add(listener);
  }

  removeEventListener(
    type: string,
    listener: (event: unknown) => void,
    options?: boolean | EventListenerOptions,
  ): void {
    const k = this.key(type, options);
    const set = this.listeners.get(k);
    if (!set) return;
    set.delete(listener);
    if (set.size === 0) this.listeners.delete(k);
  }

  dispatch(type: string, event: unknown = {}, capture = true): void {
    const set = this.listeners.get(`${type}:${capture ? 'capture' : 'bubble'}`);
    if (!set) return;
    for (const listener of [...set]) {
      listener(event);
    }
  }

  activeListenerCount(): number {
    let total = 0;
    for (const set of this.listeners.values()) total += set.size;
    return total;
  }
}

function createFakeInput(initialDisabled = false): RangeReleaseTarget & {
  disabledHistory: boolean[];
  blurCount: number;
} {
  let disabledValue = initialDisabled;
  const input = {
    disabledHistory: [] as boolean[],
    blurCount: 0,
    get disabled() {
      return disabledValue;
    },
    set disabled(next: boolean) {
      disabledValue = next;
      input.disabledHistory.push(next);
    },
    blur() {
      input.blurCount += 1;
    },
  };
  return input;
}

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

test('watchRangePointerRelease ends mouse drag once on pointerup and cleans up all window listeners', () => {
  const win = new FakeWindow();
  const input = createFakeInput();
  let releases = 0;

  watchRangePointerRelease({
    input,
    pointerId: 1,
    pointerType: 'mouse',
    onRelease: () => {
      releases += 1;
    },
    win,
  });

  // Unrelated pointerId is ignored.
  win.dispatch('pointerup', { pointerId: 2 }, true);
  assert.equal(releases, 0);

  // Dragging with primary button still held does not terminate.
  win.dispatch('pointermove', { pointerId: 1, pointerType: 'mouse', buttons: 1 }, true);
  assert.equal(releases, 0);

  // Normal pointerup releases once without toggling disabled, blurs input, and detaches listeners.
  win.dispatch('pointerup', { pointerId: 1 }, true);
  win.dispatch('mouseup', {}, true);
  assert.equal(releases, 1);
  assert.equal(input.blurCount, 1);
  assert.deepEqual(input.disabledHistory, []);
  assert.equal(win.activeListenerCount(), 0);
});

test('watchRangePointerRelease handles WebKit mouseup without pointerup', () => {
  const win = new FakeWindow();
  const input = createFakeInput();
  let releases = 0;

  watchRangePointerRelease({
    input,
    pointerId: 1,
    pointerType: 'mouse',
    onRelease: () => {
      releases += 1;
    },
    win,
  });

  win.dispatch('mouseup', {}, true);
  assert.equal(releases, 1);
  assert.equal(input.blurCount, 1);
  assert.deepEqual(input.disabledHistory, []);
  assert.equal(win.activeListenerCount(), 0);
});

test('watchRangePointerRelease resets native slider drag on buttonless pointermove (lost release)', () => {
  const win = new FakeWindow();
  const input = createFakeInput();
  let releases = 0;

  watchRangePointerRelease({
    input,
    pointerId: 1,
    pointerType: 'mouse',
    onRelease: () => {
      releases += 1;
    },
    win,
  });

  // Moving with buttons === 0 means release happened outside the window or was dropped.
  win.dispatch('pointermove', { pointerId: 1, pointerType: 'mouse', buttons: 0 }, true);
  assert.equal(releases, 1);
  assert.equal(input.blurCount, 1);
  assert.equal(input.disabled, false);
  assert.deepEqual(input.disabledHistory, [true, false]);
  assert.equal(win.activeListenerCount(), 0);
});

test('watchRangePointerRelease resets native slider drag on window blur (non-capture) and preserves pre-disabled input', () => {
  const win = new FakeWindow();
  const input = createFakeInput(true);
  let releases = 0;

  watchRangePointerRelease({
    input,
    pointerId: 1,
    pointerType: 'mouse',
    onRelease: () => {
      releases += 1;
    },
    win,
  });

  // Window blur must not be capture-phase (otherwise child focus changes would abort drag).
  assert.equal(win.listeners.has('blur:capture'), false);
  assert.equal(win.listeners.has('blur:bubble'), true);

  win.dispatch('blur', {}, false);
  assert.equal(releases, 1);
  assert.equal(input.disabled, true);
  assert.deepEqual(input.disabledHistory, []);
  assert.equal(win.activeListenerCount(), 0);
});

test('watchRangePointerRelease ignores mouseup/pointermove for touch pointers and supports manual cleanup', () => {
  const win = new FakeWindow();
  const input = createFakeInput();
  let releases = 0;

  const stop = watchRangePointerRelease({
    input,
    pointerId: 7,
    pointerType: 'touch',
    onRelease: () => {
      releases += 1;
    },
    win,
  });

  assert.equal(win.listeners.has('mouseup:capture'), false);
  assert.equal(win.listeners.has('pointermove:capture'), false);

  win.dispatch('pointercancel', { pointerId: 8 }, true);
  assert.equal(releases, 0);

  stop();
  assert.equal(win.activeListenerCount(), 0);

  win.dispatch('pointerup', { pointerId: 7 }, true);
  assert.equal(releases, 0);
});
