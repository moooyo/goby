import assert from 'node:assert/strict';
import test from 'node:test';
import {
  VideoFrameSync,
  type VideoFrameMetadataLike,
  type VideoFrameSyncEvent,
} from './frameSync.ts';

interface MockVideoHarness {
  readonly video: HTMLVideoElement;
  currentTime: number;
  paused: boolean;
  ended: boolean;
  videoWidth: number;
  videoHeight: number;
  readonly listeners: Map<string, Set<() => void>>;
  rvfcCallback: ((now: number, meta: VideoFrameMetadataLike) => void) | null;
  rvfcRegisterCount: number;
  readonly canceledRvfcHandles: number[];
  emitEvent(name: string): void;
  fireRvfc(meta: VideoFrameMetadataLike, now?: number): void;
}

function makeMockVideo(opts: {
  withRvfc?: boolean;
  paused?: boolean;
  currentTime?: number;
  videoWidth?: number;
  videoHeight?: number;
} = {}): MockVideoHarness {
  const listeners = new Map<string, Set<() => void>>();
  let nextHandle = 100;
  let rvfcCallback: ((now: number, meta: VideoFrameMetadataLike) => void) | null = null;
  let rvfcRegisterCount = 0;
  const canceledRvfcHandles: number[] = [];

  const state = {
    currentTime: opts.currentTime ?? 0,
    paused: opts.paused ?? false,
    ended: false,
    videoWidth: opts.videoWidth ?? 1920,
    videoHeight: opts.videoHeight ?? 1080,
  };

  const base: Record<string, unknown> = {
    get currentTime() {
      return state.currentTime;
    },
    set currentTime(v: number) {
      state.currentTime = v;
    },
    get paused() {
      return state.paused;
    },
    set paused(v: boolean) {
      state.paused = v;
    },
    get ended() {
      return state.ended;
    },
    set ended(v: boolean) {
      state.ended = v;
    },
    get videoWidth() {
      return state.videoWidth;
    },
    set videoWidth(v: number) {
      state.videoWidth = v;
    },
    get videoHeight() {
      return state.videoHeight;
    },
    set videoHeight(v: number) {
      state.videoHeight = v;
    },
    addEventListener(ev: string, fn: () => void) {
      if (!listeners.has(ev)) listeners.set(ev, new Set());
      listeners.get(ev)!.add(fn);
    },
    removeEventListener(ev: string, fn: () => void) {
      listeners.get(ev)?.delete(fn);
    },
  };

  if (opts.withRvfc !== false) {
    base.requestVideoFrameCallback = (
      cb: (now: number, meta: VideoFrameMetadataLike) => void,
    ) => {
      rvfcRegisterCount += 1;
      rvfcCallback = cb;
      return nextHandle++;
    };
    base.cancelVideoFrameCallback = (handle: number) => {
      canceledRvfcHandles.push(handle);
      rvfcCallback = null;
    };
  }

  return {
    video: base as unknown as HTMLVideoElement,
    get currentTime() {
      return state.currentTime;
    },
    set currentTime(v: number) {
      state.currentTime = v;
    },
    get paused() {
      return state.paused;
    },
    set paused(v: boolean) {
      state.paused = v;
    },
    get ended() {
      return state.ended;
    },
    set ended(v: boolean) {
      state.ended = v;
    },
    get videoWidth() {
      return state.videoWidth;
    },
    set videoWidth(v: number) {
      state.videoWidth = v;
    },
    get videoHeight() {
      return state.videoHeight;
    },
    set videoHeight(v: number) {
      state.videoHeight = v;
    },
    listeners,
    get rvfcCallback() {
      return rvfcCallback;
    },
    set rvfcCallback(v) {
      rvfcCallback = v;
    },
    get rvfcRegisterCount() {
      return rvfcRegisterCount;
    },
    canceledRvfcHandles,
    emitEvent(name: string) {
      for (const fn of [...(listeners.get(name) ?? [])]) {
        fn();
      }
    },
    fireRvfc(meta: VideoFrameMetadataLike, now = 16.67) {
      const cb = rvfcCallback;
      assert.ok(cb, 'expected an active requestVideoFrameCallback registration');
      rvfcCallback = null;
      cb(now, meta);
    },
  };
}

test('VideoFrameSync prefers rVFC metadata.mediaTime over video.currentTime and ignores noisy playing timeupdate', () => {
  const harness = makeMockVideo({ withRvfc: true, paused: false, currentTime: 10.12 });
  const events: VideoFrameSyncEvent[] = [];

  const sync = new VideoFrameSync({
    video: harness.video,
    listenWindowResize: false,
    onFrame: (ev) => events.push(ev),
  });

  assert.equal(sync.supportsVideoFrameCallback, true);
  assert.equal(sync.mode, 'idle');

  sync.start();
  assert.equal(sync.isRunning, true);
  assert.equal(sync.mode, 'rvfc');
  assert.equal(harness.rvfcRegisterCount, 1);

  // Present exact frame PTS 10.0417 while video.currentTime drifts ahead at 10.12.
  harness.fireRvfc({ mediaTime: 10.0417, width: 1920, height: 1080, expectedDisplayTime: 500 });
  assert.equal(events.length, 1);
  assert.equal(events[0]!.mediaTimeSec, 10.0417);
  assert.equal(events[0]!.frameAccurate, true);
  assert.equal(events[0]!.frameWidth, 1920);
  assert.equal(events[0]!.frameHeight, 1080);
  assert.equal(events[0]!.expectedDisplayTime, 500);
  assert.equal(harness.rvfcRegisterCount, 2); // re-armed for next frame

  // Coarse timeupdate while rVFC is active during playback must be suppressed.
  harness.currentTime = 10.25;
  harness.emitEvent('timeupdate');
  assert.equal(events.length, 1);

  // Duplicate rVFC frame with identical mediaTime and dimensions is deduplicated.
  harness.fireRvfc({ mediaTime: 10.0417 });
  assert.equal(events.length, 1);

  // Next frame advances mediaTime -> delivered cleanly.
  harness.fireRvfc({ mediaTime: 10.0833 });
  assert.equal(events.length, 2);
  assert.equal(events[1]!.mediaTimeSec, 10.0833);

  // Stop cancels pending handle and detaches every video listener.
  sync.stop();
  sync.stop(); // idempotent
  assert.equal(sync.isRunning, false);
  assert.equal(sync.mode, 'idle');
  assert.equal(harness.canceledRvfcHandles.length, 1);
  for (const set of harness.listeners.values()) {
    assert.equal(set.size, 0);
  }
});

test('VideoFrameSync snaps paused seeks immediately and refines with one-shot rVFC without looping', () => {
  const harness = makeMockVideo({ withRvfc: true, paused: true, currentTime: 5.0 });
  const events: VideoFrameSyncEvent[] = [];

  const sync = new VideoFrameSync({
    video: harness.video,
    listenWindowResize: false,
    onFrame: (ev) => events.push(ev),
  });

  sync.start();
  // While paused, continuous loop does not start on start().
  assert.equal(sync.mode, 'idle');
  assert.equal(harness.rvfcRegisterCount, 0);

  // Paused scrub triggers seeked -> immediate forced repaint + one-shot rVFC.
  harness.currentTime = 42.5;
  harness.emitEvent('seeked');
  assert.equal(events.length, 1);
  assert.equal(events[0]!.mediaTimeSec, 42.5);
  assert.equal(events[0]!.force, true);
  assert.equal(harness.rvfcRegisterCount, 1);

  // Decoder finishes presenting the seeked frame at exact PTS 42.458 -> snaps & does NOT re-arm!
  harness.fireRvfc({ mediaTime: 42.458 });
  assert.equal(events.length, 2);
  assert.equal(events[1]!.mediaTimeSec, 42.458);
  assert.equal(events[1]!.frameAccurate, true);
  assert.equal(sync.mode, 'idle');
  assert.equal(harness.rvfcRegisterCount, 1);

  // Paused timeupdate advances smoothly and deduplicates repeated timestamps.
  harness.currentTime = 43.0;
  harness.emitEvent('timeupdate');
  harness.emitEvent('timeupdate');
  assert.equal(events.length, 3);
  assert.equal(events[2]!.mediaTimeSec, 43.0);
  assert.equal(events[2]!.force, false);

  // Layout events emit layoutChanged=true & force=true.
  harness.emitEvent('loadedmetadata');
  harness.emitEvent('resize');
  assert.equal(events.length, 5);
  assert.equal(events[3]!.layoutChanged, true);
  assert.equal(events[3]!.force, true);
  assert.equal(events[4]!.layoutChanged, true);

  // Explicit requestImmediateRender forces repaint even at unchanged timestamp.
  sync.requestImmediateRender();
  assert.equal(events.length, 6);
  assert.equal(events[5]!.force, true);

  sync.stop();
});

test('VideoFrameSync falls back to requestAnimationFrame, deduplicates static ticks, and cleans up on stop', () => {
  const harness = makeMockVideo({ withRvfc: false, paused: true, currentTime: 1.0 });
  const events: VideoFrameSyncEvent[] = [];

  let rafCb: (() => void) | null = null;
  let nextRaf = 50;
  const canceledRafs: number[] = [];
  let roDisconnected = 0;
  let roTrigger: (() => void) | null = null;

  const prevRaf = (globalThis as Record<string, unknown>).requestAnimationFrame;
  const prevCancelRaf = (globalThis as Record<string, unknown>).cancelAnimationFrame;
  const prevRO = (globalThis as Record<string, unknown>).ResizeObserver;

  (globalThis as Record<string, unknown>).requestAnimationFrame = (cb: () => void) => {
    rafCb = cb;
    return nextRaf++;
  };
  (globalThis as Record<string, unknown>).cancelAnimationFrame = (id: number) => {
    canceledRafs.push(id);
    rafCb = null;
  };
  (globalThis as Record<string, unknown>).ResizeObserver = class MockResizeObserver {
    constructor(cb: () => void) {
      roTrigger = cb;
    }
    observe() {}
    disconnect() {
      roDisconnected += 1;
    }
  };

  try {
    const sync = new VideoFrameSync({
      video: harness.video,
      observeElements: [harness.video],
      listenWindowResize: false,
      onFrame: (ev) => events.push(ev),
    });

    assert.equal(sync.supportsVideoFrameCallback, false);
    sync.start();
    assert.equal(sync.mode, 'idle');

    // Starting playback kicks off the rAF fallback loop.
    harness.paused = false;
    harness.emitEvent('play');
    assert.equal(sync.mode, 'raf');
    assert.equal(events.length, 1);
    assert.equal(events[0]!.mediaTimeSec, 1.0);
    assert.equal(events[0]!.frameAccurate, false);

    // Static rAF tick at identical currentTime is deduplicated (zero wasted renders!).
    assert.ok(rafCb);
    (rafCb as () => void)();
    assert.equal(events.length, 1);

    // Advancing currentTime emits on the next rAF tick.
    harness.currentTime = 1.04;
    (rafCb as () => void)();
    assert.equal(events.length, 2);
    assert.equal(events[1]!.mediaTimeSec, 1.04);

    // ResizeObserver triggers layoutChanged=true.
    assert.ok(roTrigger);
    (roTrigger as () => void)();
    assert.equal(events.length, 3);
    assert.equal(events[2]!.layoutChanged, true);
    assert.equal(events[2]!.force, true);

    // Pausing stops the rAF loop cleanly.
    harness.paused = true;
    harness.emitEvent('pause');
    assert.equal(sync.mode, 'idle');
    assert.equal(canceledRafs.length, 1);

    // Resume and then stop() cancels rAF and disconnects ResizeObserver.
    harness.paused = false;
    harness.emitEvent('play');
    assert.equal(sync.mode, 'raf');

    sync.stop();
    assert.equal(sync.mode, 'idle');
    assert.equal(canceledRafs.length, 2);
    assert.equal(roDisconnected, 1);
  } finally {
    if (prevRaf === undefined) {
      delete (globalThis as Record<string, unknown>).requestAnimationFrame;
    } else {
      (globalThis as Record<string, unknown>).requestAnimationFrame = prevRaf;
    }
    if (prevCancelRaf === undefined) {
      delete (globalThis as Record<string, unknown>).cancelAnimationFrame;
    } else {
      (globalThis as Record<string, unknown>).cancelAnimationFrame = prevCancelRaf;
    }
    if (prevRO === undefined) {
      delete (globalThis as Record<string, unknown>).ResizeObserver;
    } else {
      (globalThis as Record<string, unknown>).ResizeObserver = prevRO;
    }
  }
});
