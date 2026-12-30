import test from 'node:test';
import assert from 'node:assert/strict';
import {
  BufferBudget,
  isQuotaExceededError,
  SourceBufferQueue,
  toAppendArrayBuffer,
  type SourceBufferQueueHost,
} from './sourceBufferQueue.ts';

class MockTimeRanges implements TimeRanges {
  private readonly ranges: Array<[number, number]>;

  constructor(ranges: Array<[number, number]>) {
    this.ranges = ranges;
  }

  get length(): number {
    return this.ranges.length;
  }

  start(index: number): number {
    return this.ranges[index]![0];
  }

  end(index: number): number {
    return this.ranges[index]![1];
  }
}

class MockSourceBuffer extends EventTarget {
  mode: AppendMode = 'segments';
  updating = false;
  ranges: Array<[number, number]> = [];
  log: string[] = [];
  appended: ArrayBuffer[] = [];
  failNextAppendWithQuotaCount = 0;

  get buffered(): TimeRanges {
    return new MockTimeRanges(this.ranges);
  }

  abort(): void {
    this.log.push('abort');
  }

  changeType(mimeType: string): void {
    this.log.push(`changeType:${mimeType}`);
  }

  remove(start: number, end: number): void {
    this.log.push(`remove:${start.toFixed(2)}-${end.toFixed(2)}`);
    const next: Array<[number, number]> = [];
    for (const [rs, re] of this.ranges) {
      if (re <= start || rs >= end) {
        next.push([rs, re]);
      } else {
        if (rs < start) next.push([rs, start]);
        if (re > end) next.push([end, re]);
      }
    }
    this.ranges = next;
    this.updating = true;
    queueMicrotask(() => {
      this.updating = false;
      this.dispatchEvent(new Event('updateend'));
    });
  }

  appendBuffer(data: BufferSource): void {
    if (this.failNextAppendWithQuotaCount > 0) {
      this.failNextAppendWithQuotaCount -= 1;
      throw new DOMException('quota exceeded', 'QuotaExceededError');
    }
    const ab =
      data instanceof ArrayBuffer
        ? data
        : (data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength) as ArrayBuffer);
    this.appended.push(ab);
    this.log.push(`append:${ab.byteLength}`);
    this.updating = true;
    queueMicrotask(() => {
      this.updating = false;
      this.dispatchEvent(new Event('updateend'));
    });
  }
}

function makeHost(overrides: Partial<SourceBufferQueueHost> = {}): {
  host: SourceBufferQueueHost;
  state: {
    destroyed: boolean;
    readyState: ReadyState | null;
    currentTime: number;
    streamingAllowed: boolean;
    fatalErrors: string[];
    forwardStarts: number;
    forwardRewinds: number[];
    afterUpdateEnds: number;
  };
} {
  const state = {
    destroyed: false,
    readyState: 'open' as ReadyState | null,
    currentTime: 0,
    streamingAllowed: true,
    fatalErrors: [] as string[],
    forwardStarts: 0,
    forwardRewinds: [] as number[],
    afterUpdateEnds: 0,
  };
  const host: SourceBufferQueueHost = {
    budget: new BufferBudget('standard'),
    isDestroyed: () => state.destroyed,
    getMediaSourceReadyState: () => state.readyState,
    getCurrentTime: () => state.currentTime,
    isStreamingAllowed: () => state.streamingAllowed,
    evictSiblingTracksBehind: () => false,
    onForwardEvictionStarted: () => {
      state.forwardStarts += 1;
    },
    onForwardEvictionRewind: (_q, cutoff) => {
      state.forwardRewinds.push(cutoff);
    },
    onAfterUpdateEnd: () => {
      state.afterUpdateEnds += 1;
    },
    onFatalError: (msg) => {
      state.fatalErrors.push(msg);
    },
    ...overrides,
  };
  return { host, state };
}

test('BufferBudget uses tighter windows on ManagedMediaSource and shrinks to floor on quota pressure', () => {
  const mms = new BufferBudget('managed');
  assert.equal(mms.evictBehindSec, 15);
  assert.equal(mms.bufferAheadSec, 24);
  assert.equal(mms.resumeBufferAheadSec, 12);

  const std = new BufferBudget('standard');
  assert.equal(std.evictBehindSec, 30);
  assert.equal(std.bufferAheadSec, 45);
  assert.equal(std.resumeBufferAheadSec, 20);

  for (let i = 0; i < 10; i += 1) {
    std.shrinkOnQuotaExceeded();
  }
  assert.equal(std.bufferAheadSec, 8);
  assert.equal(std.resumeBufferAheadSec, 4);
});

test('toAppendArrayBuffer avoids copying full-buffer Uint8Array and slices sub-views safely', () => {
  const full = new Uint8Array([1, 2, 3, 4]);
  assert.equal(toAppendArrayBuffer(full), full.buffer);

  const sub = full.subarray(1, 3);
  const sliced = toAppendArrayBuffer(sub);
  assert.notEqual(sliced, full.buffer);
  assert.deepEqual(Array.from(new Uint8Array(sliced)), [2, 3]);
});

test('isQuotaExceededError matches DOMException and duck-typed errors only', () => {
  assert.equal(isQuotaExceededError(new DOMException('full', 'QuotaExceededError')), true);
  assert.equal(isQuotaExceededError({ name: 'QuotaExceededError' }), true);
  assert.equal(isQuotaExceededError(new DOMException('abort', 'AbortError')), false);
  assert.equal(isQuotaExceededError(null), false);
});

test('SourceBufferQueue serializes queued abort, disjoint remove, forward remove, changeType, and appends', async () => {
  const sb = new MockSourceBuffer();
  sb.ranges = [
    [0, 20],
    [100, 130],
    [300, 320],
  ];
  const { host } = makeHost();
  const queue = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb as unknown as SourceBuffer,
    host,
  });

  // Simulate an active append in flight when restart runs so abort must be queued.
  sb.updating = true;
  queue.resetForRestart({
    nextMimeType: 'video/mp4; codecs="hvc1.1.6.L120.B0"',
    trackChanged: true,
    removeForwardFromSec: 112,
    removeForwardEndSec: 140,
    evictDisjointAroundSec: 110,
  });
  queue.enqueueAppend(new Uint8Array([1, 2, 3]), true);
  queue.enqueueAppend(new Uint8Array([4, 5, 6, 7]), false);

  // Complete the synthetic prior update to trigger the serialized chain.
  sb.updating = false;
  sb.dispatchEvent(new Event('updateend'));

  await new Promise((r) => setTimeout(r, 25));

  assert.equal(queue.getMimeType(), 'video/mp4; codecs="hvc1.1.6.L120.B0"');
  assert.equal(queue.hasPendingInitOrChangeType(), false);
  assert.equal(queue.isIdle(), true);
  assert.deepEqual(sb.log, [
    'abort',
    'remove:0.00-20.00',
    'remove:300.00-320.00',
    'remove:112.00-130.10',
    'changeType:video/mp4; codecs="hvc1.1.6.L120.B0"',
    'append:3',
    'append:4',
  ]);
  queue.destroy();
});

test('SourceBufferQueue QuotaExceededError shrinks budget, evicts behind/sibling/forward, and exhausts cleanly', async () => {
  // 1. Sibling behind eviction triggers short retry timer and succeeds.
  const sb1 = new MockSourceBuffer();
  let siblingEvictions = 0;
  const h1 = makeHost({
    evictSiblingTracksBehind: () => {
      siblingEvictions += 1;
      return true;
    },
  });
  const q1 = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb1 as unknown as SourceBuffer,
    host: h1.host,
    siblingEvictRetryDelayMs: 10,
  });
  sb1.failNextAppendWithQuotaCount = 1;
  q1.enqueueAppend(new Uint8Array(8), false);
  await new Promise((r) => setTimeout(r, 35));
  assert.equal(siblingEvictions, 1);
  assert.equal(sb1.appended.length, 1);
  assert.ok(h1.host.budget.bufferAheadSec < 45);
  q1.destroy();

  // 2. Forward eviction (when behind-buffer is empty) notifies start immediately,
  // drops queued appends, and rewinds on updateend.
  const sb2 = new MockSourceBuffer();
  sb2.ranges = [[12, 40]];
  sb2.failNextAppendWithQuotaCount = 1;
  const h2 = makeHost();
  h2.state.currentTime = 12;
  const q2 = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb2 as unknown as SourceBuffer,
    host: h2.host,
  });
  q2.enqueueAppend(new Uint8Array(16), false);
  assert.equal(h2.state.forwardStarts, 1);
  assert.equal(q2.getPendingOpCount(), 0);
  await new Promise((r) => setTimeout(r, 20));
  assert.deepEqual(h2.state.forwardRewinds, [18]);
  q2.destroy();

  // 3. Exceeding maxQuotaRetries surfaces fatal error.
  const sb3 = new MockSourceBuffer();
  sb3.failNextAppendWithQuotaCount = 5;
  const h3 = makeHost();
  const q3 = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb3 as unknown as SourceBuffer,
    host: h3.host,
    maxQuotaRetries: 2,
    quotaRetryDelayMs: 5,
  });
  q3.enqueueAppend(new Uint8Array(4), false);
  await new Promise((r) => setTimeout(r, 40));
  assert.deepEqual(h3.state.fatalErrors, ['SourceBuffer quota exceeded']);
  q3.destroy();
});

test('SourceBufferQueue waitForBudget honors ManagedMediaSource streaming toggle and forward hysteresis', async () => {
  const sb = new MockSourceBuffer();
  sb.ranges = [[0, 30]];
  const { host, state } = makeHost({
    budget: new BufferBudget('managed', {
      evictBehindSec: 15,
      bufferAheadSec: 24,
      resumeBufferAheadSec: 12,
    }),
  });
  state.currentTime = 0;
  const queue = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb as unknown as SourceBuffer,
    host,
  });

  const ac = new AbortController();
  let woke = false;
  const waitPromise = queue.waitForBudget(() => false, ac.signal).then(() => {
    woke = true;
  });

  await new Promise((r) => setTimeout(r, 15));
  assert.equal(woke, false, '30s ahead >= 24s bufferAheadSec must pause pulling');

  // Advancing to 15s leaves 15s ahead (>= 12s resumeBufferAheadSec): still paused by hysteresis.
  state.currentTime = 15;
  queue.onTimeUpdate(15);
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(woke, false);

  // Pause ManagedMediaSource streaming while dropping below resume threshold: must stay paused.
  state.streamingAllowed = false;
  state.currentTime = 20;
  queue.onTimeUpdate(20);
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(woke, false);

  // Re-enabling MMS streaming and waking backpressure unblocks immediately.
  state.streamingAllowed = true;
  queue.wakeBackpressure();
  await waitPromise;
  assert.equal(woke, true);

  queue.destroy();
});

test('SourceBufferQueue preserves unapplied changeType across an intervening resetForRestart', async () => {
  const sb = new MockSourceBuffer();
  const { host } = makeHost();
  const queue = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb as unknown as SourceBuffer,
    host,
  });

  // First restart requests HEVC while SourceBuffer is busy updating, so changeType stays queued.
  sb.updating = true;
  queue.resetForRestart({
    nextMimeType: 'video/mp4; codecs="hvc1.1.6.L120.B0"',
    trackChanged: true,
    removeForwardFromSec: null,
    removeForwardEndSec: 120,
    evictDisjointAroundSec: null,
  });

  // Second restart (e.g. seek) arrives before updateend drained changeType, with the SAME target MIME.
  queue.resetForRestart({
    nextMimeType: 'video/mp4; codecs="hvc1.1.6.L120.B0"',
    trackChanged: false,
    removeForwardFromSec: null,
    removeForwardEndSec: 120,
    evictDisjointAroundSec: null,
  });
  queue.enqueueAppend(new Uint8Array([1, 2, 3]), true);

  sb.updating = false;
  sb.dispatchEvent(new Event('updateend'));
  await new Promise((r) => setTimeout(r, 25));

  assert.ok(
    sb.log.includes('changeType:video/mp4; codecs="hvc1.1.6.L120.B0"'),
    `pending changeType must not be lost on intervening resetForRestart, got ${JSON.stringify(sb.log)}`,
  );
  queue.destroy();
});

test('SourceBufferQueue applies and restores timestampOffset and appendWindowEnd after abort and track switch', async () => {
  class TimelineMockSourceBuffer extends MockSourceBuffer {
    timestampOffset = 0;
    appendWindowStart = 0;
    appendWindowEnd = Number.POSITIVE_INFINITY;

    override abort(): void {
      super.abort();
      // Per W3C MSE spec, SourceBuffer.abort() resets appendWindowStart=0 and appendWindowEnd=+Infinity.
      this.appendWindowStart = 0;
      this.appendWindowEnd = Number.POSITIVE_INFINITY;
    }
  }

  const sb = new TimelineMockSourceBuffer();
  const { host } = makeHost();
  const queue = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb as unknown as SourceBuffer,
    host,
    timestampOffsetSec: -4,
    appendWindowEndSec: 6.5,
  } as ConstructorParameters<typeof SourceBufferQueue>[0]);

  assert.equal(sb.timestampOffset, -4);
  assert.equal(sb.appendWindowEnd, 6.5);

  // Restart triggers abort() (which resets appendWindowEnd to Infinity) and switches to a rebased track (+1s offset).
  queue.resetForRestart({
    nextMimeType: 'video/mp4; codecs="hvc1.1.6.L120.B0"',
    trackChanged: true,
    removeForwardFromSec: null,
    removeForwardEndSec: 16.5,
    evictDisjointAroundSec: null,
    nextTimestampOffsetSec: 1,
  } as Parameters<SourceBufferQueue['resetForRestart']>[0]);
  queue.enqueueAppend(new Uint8Array([1, 2, 3, 4]), true);
  await new Promise((r) => setTimeout(r, 25));

  assert.equal(sb.timestampOffset, 1);
  assert.equal(sb.appendWindowEnd, 6.5);
  queue.destroy();
});

test('SourceBufferQueue waitForQueueHeadroom bounds pending bytes while admitting one legal fragment and waking on updateend', async () => {
  class ManualUpdateSourceBuffer extends MockSourceBuffer {
    override appendBuffer(data: BufferSource): void {
      const ab =
        data instanceof ArrayBuffer
          ? data
          : (data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength) as ArrayBuffer);
      this.appended.push(ab);
      this.log.push(`append:${ab.byteLength}`);
      this.updating = true;
    }

    finishUpdate(): void {
      this.updating = false;
      this.dispatchEvent(new Event('updateend'));
    }
  }

  const sb = new ManualUpdateSourceBuffer();
  const { host } = makeHost();
  const queue = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb as unknown as SourceBuffer,
    host,
    maxPendingBytes: 1024,
  });

  // First append starts updating; second queued append pushes pendingBytes to 1500 (>= 1024).
  const ac = new AbortController();
  await queue.waitForQueueHeadroom(() => false, ac.signal);
  queue.enqueueAppend(new Uint8Array(600), false); // in flight on sb
  queue.enqueueAppend(new Uint8Array(1500), false); // queued -> pendingBytes = 1500
  assert.equal(queue.getPendingBytes(), 1500);

  let woke = false;
  const waitP = queue.waitForQueueHeadroom(() => false, ac.signal).then(() => {
    woke = true;
  });
  await new Promise((r) => setTimeout(r, 15));
  assert.equal(woke, false, 'pendingBytes >= maxPendingBytes must apply backpressure');

  // Finishing update drains the 1500-byte op into SourceBuffer -> pendingBytes drops to 0 -> wakes immediately!
  sb.finishUpdate();
  await waitP;
  assert.equal(woke, true);
  assert.equal(queue.getPendingBytes(), 0);

  queue.destroy();
});

test('SourceBufferQueue cleans aborted waiters from queueHeadroomWake/backpressureWake and evicts sibling forward on QuotaExceededError', async () => {
  const sb = new MockSourceBuffer();
  sb.ranges = [[0, 4]]; // Within keepAhead=6 and behind=1 -> self cannot evict behind or forward.
  let siblingForwardCalls = 0;

  const { host, state } = makeHost({
    evictSiblingTracksBehind: () => false,
    evictSiblingTracksForward: (_exclude, nowSec, keepAhead) => {
      siblingForwardCalls += 1;
      assert.equal(nowSec, 0.5);
      assert.equal(keepAhead, 6);
      return true;
    },
  });
  state.currentTime = 0.5;

  const queue = new SourceBufferQueue({
    kind: 'audio',
    mimeType: 'audio/mp4; codecs="mp4a.40.2"',
    sourceBuffer: sb as unknown as SourceBuffer,
    host,
    maxPendingBytes: 100,
    siblingEvictRetryDelayMs: 10,
  });

  // 1. QuotaExceededError with nothing to evict behind/sibling-behind/self-forward triggers evictSiblingTracksForward!
  sb.failNextAppendWithQuotaCount = 1;
  queue.enqueueAppend(new Uint8Array(64), false);
  await new Promise((r) => setTimeout(r, 35));
  assert.equal(siblingForwardCalls, 1);
  assert.equal(sb.appended.length, 1);
  assert.equal(state.fatalErrors.length, 0);

  // 2. Aborting waitForQueueHeadroom and waitForBudget removes closures cleanly (no leak).
  sb.updating = true;
  queue.enqueueAppend(new Uint8Array(200), false); // pendingBytes = 200 >= 100
  const acHeadroom = new AbortController();
  const pHeadroom = queue.waitForQueueHeadroom(() => false, acHeadroom.signal);
  await Promise.resolve();
  acHeadroom.abort();
  await pHeadroom;
  const headroomArr = (queue as unknown as { queueHeadroomWake: Array<() => void> })
    .queueHeadroomWake;
  assert.equal(headroomArr.length, 0, 'aborted queueHeadroom waiter must be removed');

  state.streamingAllowed = false;
  const acBudget = new AbortController();
  const pBudget = queue.waitForBudget(() => false, acBudget.signal);
  await Promise.resolve();
  acBudget.abort();
  await pBudget;
  const budgetArr = (queue as unknown as { backpressureWake: Array<() => void> }).backpressureWake;
  assert.equal(budgetArr.length, 0, 'aborted backpressure waiter must be removed');

  queue.destroy();
});

test('SourceBufferQueue tracks in-flight and queued pendingEndSec contiguously while ignoring disjoint islands', () => {
  class ManualSb extends MockSourceBuffer {
    override appendBuffer(data: BufferSource): void {
      const ab =
        data instanceof ArrayBuffer
          ? data
          : (data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength) as ArrayBuffer);
      this.appended.push(ab);
      this.updating = true;
    }
    finish(): void {
      this.updating = false;
      this.dispatchEvent(new Event('updateend'));
    }
  }

  const sb = new ManualSb();
  sb.ranges = [[0, 4]];
  const { host } = makeHost();
  const queue = new SourceBufferQueue({
    kind: 'video',
    mimeType: 'video/mp4; codecs="avc1.640028"',
    sourceBuffer: sb as unknown as SourceBuffer,
    host,
  });

  assert.equal(queue.hasPending(), false);
  assert.equal(queue.getPendingEndSec(), null);
  assert.equal(queue.getContiguousPendingEndSec(4), 4);

  // Enqueue seg 1 [4, 8] (in-flight on sb) and seg 2 [8, 12] (queued in ops).
  queue.enqueueAppend(new Uint8Array(16), false, { startSec: 4, endSec: 8 });
  queue.enqueueAppend(new Uint8Array(16), false, { startSec: 8, endSec: 12 });
  assert.equal(queue.hasPending(), true);
  assert.equal(queue.getPendingEndSec(), 12);
  assert.equal(queue.getContiguousPendingEndSec(4), 12);

  // A disjoint append [108, 112] must NOT extend a span ending at 4.
  queue.enqueueAppend(new Uint8Array(16), false, { startSec: 108, endSec: 112 });
  assert.equal(queue.getPendingEndSec(), 112);
  assert.equal(queue.getContiguousPendingEndSec(4), 12);

  // Drain all three ops cleanly -> pending state clears back to empty.
  sb.finish();
  assert.equal(queue.hasPending(), true);
  sb.finish();
  assert.equal(queue.hasPending(), true);
  sb.finish();
  assert.equal(queue.hasPending(), false);
  assert.equal(queue.getPendingEndSec(), null);

  queue.destroy();
});

