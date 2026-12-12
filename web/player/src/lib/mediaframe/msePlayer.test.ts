import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamManifestDTO } from '../../../../shared/nativeSdk.ts';
import { NativeMediaFramePlayer, type DetectedMseEngine } from './msePlayer.ts';
import { MEDIAFRAME_HEADER_SIZE, MEDIAFRAME_NO_PART, MEDIAFRAME_NO_SEGMENT, MediaFrameType } from './parser.ts';

function encodeFrame(opts: {
  type: number;
  streamEpoch: number;
  payload?: Uint8Array;
}): Uint8Array {
  const payload = opts.payload ?? new Uint8Array(0);
  const out = new Uint8Array(MEDIAFRAME_HEADER_SIZE + payload.byteLength);
  const view = new DataView(out.buffer);
  out[0] = 0x47;
  out[1] = 0x46;
  out[2] = (1 << 4) | (opts.type & 0x0f);
  out[3] = 0;
  view.setUint32(4, opts.streamEpoch, false);
  view.setUint32(8, MEDIAFRAME_NO_SEGMENT, false);
  view.setUint16(12, MEDIAFRAME_NO_PART, false);
  view.setUint16(14, 0, false);
  view.setInt32(16, 0, false);
  view.setUint32(20, 0, false);
  view.setUint32(24, 0, false);
  view.setUint32(28, payload.byteLength, false);
  out.set(payload, MEDIAFRAME_HEADER_SIZE);
  return out;
}

function concatBytes(...chunks: Uint8Array[]): Uint8Array {
  const total = chunks.reduce((sum, c) => sum + c.byteLength, 0);
  const out = new Uint8Array(total);
  let offset = 0;
  for (const c of chunks) {
    out.set(c, offset);
    offset += c.byteLength;
  }
  return out;
}

class MockTimeRanges implements TimeRanges {
  private readonly ranges: Array<[number, number]>;

  constructor(ranges: Array<[number, number]> = []) {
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
  appendedChunks: ArrayBuffer[] = [];
  removedRanges: Array<[number, number]> = [];
  failNextAppendWithQuotaCount = 0;

  get buffered(): TimeRanges {
    return new MockTimeRanges(this.ranges);
  }

  appendBuffer(data: BufferSource): void {
    if (this.failNextAppendWithQuotaCount > 0) {
      this.failNextAppendWithQuotaCount -= 1;
      throw new DOMException('SourceBuffer quota exceeded', 'QuotaExceededError');
    }
    const ab =
      data instanceof ArrayBuffer
        ? data
        : (data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength) as ArrayBuffer);
    this.appendedChunks.push(ab);
    this.updating = true;
    queueMicrotask(() => {
      this.updating = false;
      this.dispatchEvent(new Event('updateend'));
    });
  }

  remove(start: number, end: number): void {
    this.removedRanges.push([start, end]);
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

  abort(): void {
    // No-op in mock.
  }
}

class MockMediaSource extends EventTarget {
  static isTypeSupported(): boolean {
    return true;
  }

  readyState: ReadyState = 'closed';
  duration = Number.NaN;
  ended = false;
  sourceBuffers: MockSourceBuffer[] = [];

  addSourceBuffer(_mimeType: string): SourceBuffer {
    const sb = new MockSourceBuffer();
    this.sourceBuffers.push(sb);
    return sb as unknown as SourceBuffer;
  }

  endOfStream(): void {
    this.ended = true;
    this.readyState = 'ended';
  }

  triggerSourceOpen(): void {
    this.readyState = 'open';
    this.dispatchEvent(new Event('sourceopen'));
  }
}

class MockVideoElement extends EventTarget {
  private _currentTime = 0;
  src = '';
  srcObject: MediaProvider | null = null;
  disableRemotePlayback = false;
  emitSeekingMode: 'none' | 'async' | 'sync' = 'none';

  get currentTime(): number {
    return this._currentTime;
  }

  set currentTime(val: number) {
    this._currentTime = val;
    if (this.emitSeekingMode === 'sync') {
      this.dispatchEvent(new Event('seeking'));
    } else if (this.emitSeekingMode === 'async') {
      queueMicrotask(() => {
        this.dispatchEvent(new Event('seeking'));
      });
    }
  }
}

function makeStreamResponse(bytes: Uint8Array): Response {
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(bytes);
      controller.close();
    },
  });
  return new Response(stream, { status: 200 });
}

function makeEngine(): { engine: DetectedMseEngine; getMediaSource: () => MockMediaSource } {
  let instance: MockMediaSource | null = null;
  class TrackedMockMediaSource extends MockMediaSource {
    constructor() {
      super();
      instance = this;
    }
  }
  return {
    engine: {
      kind: 'standard',
      ctor: TrackedMockMediaSource as unknown as typeof MediaSource,
    },
    getMediaSource: () => {
      assert.ok(instance, 'expected MediaSource instance to be created');
      return instance;
    },
  };
}

function singleVideoManifest(): NativeStreamManifestDTO {
  return {
    duration_ms: 120_000,
    grid_duration_ms: 4000,
    video: {
      codec: 'avc1.640028',
      stream_url_template: '/media/v1/assets/1/stream?ticket=t&tier=remux&track=video',
    },
  };
}

async function waitFor(predicate: () => boolean, timeoutMs = 2000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 10));
  }
  throw new Error(`waitFor timed out after ${timeoutMs}ms`);
}

test('QuotaExceededError with empty behind-buffer evicts forward and never deadlocks', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  let fallbackReason: string | null = null;
  let errorMsg: string | null = null;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    const epoch = Number(new URL(url, 'http://localhost').searchParams.get('epoch') ?? '1');
    const payload = concatBytes(
      encodeFrame({ type: MediaFrameType.Init, streamEpoch: epoch, payload: new Uint8Array([1, 2, 3, 4]) }),
      encodeFrame({ type: MediaFrameType.EOS, streamEpoch: epoch }),
    );
    return makeStreamResponse(payload);
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    video.currentTime = 0;
    const { engine, getMediaSource } = makeEngine();

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest: singleVideoManifest(),
        resolveUrl: (p) => `http://localhost${p}`,
        onFallback: (r) => {
          fallbackReason = r;
        },
        onError: (m) => {
          errorMsg = m;
        },
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    // Inject a forward-only buffered range [0, 20] with currentTime=0 (nothing behind to evict)
    // and force the first appendBuffer call to throw QuotaExceededError.
    const origAddSB = ms.addSourceBuffer.bind(ms);
    ms.addSourceBuffer = (mime: string) => {
      const sb = origAddSB(mime) as unknown as MockSourceBuffer;
      sb.ranges = [[0, 20]];
      sb.failNextAppendWithQuotaCount = 1;
      return sb as unknown as SourceBuffer;
    };

    ms.triggerSourceOpen();

    await waitFor(() => ms.ended);
    const sb = ms.sourceBuffers[0]!;
    assert.equal(fallbackReason, null);
    assert.equal(errorMsg, null);
    assert.equal(sb.removedRanges.length, 1);
    assert.deepEqual(sb.removedRanges[0], [6, 20]);
    assert.equal(sb.appendedChunks.length, 1);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('QuotaExceededError with no evictable buffer retries via bounded backoff and recovers', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  let fallbackReason: string | null = null;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    const epoch = Number(new URL(url, 'http://localhost').searchParams.get('epoch') ?? '1');
    const payload = concatBytes(
      encodeFrame({ type: MediaFrameType.Init, streamEpoch: epoch, payload: new Uint8Array([9, 8, 7]) }),
      encodeFrame({ type: MediaFrameType.EOS, streamEpoch: epoch }),
    );
    return makeStreamResponse(payload);
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest: singleVideoManifest(),
        resolveUrl: (p) => `http://localhost${p}`,
        onFallback: (r) => {
          fallbackReason = r;
        },
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    const origAddSB = ms.addSourceBuffer.bind(ms);
    ms.addSourceBuffer = (mime: string) => {
      const sb = origAddSB(mime) as unknown as MockSourceBuffer;
      sb.ranges = []; // Completely empty: neither evictBehind nor evictForward can remove anything.
      sb.failNextAppendWithQuotaCount = 1;
      return sb as unknown as SourceBuffer;
    };

    ms.triggerSourceOpen();

    await waitFor(() => ms.ended, 2000);
    const sb = ms.sourceBuffers[0]!;
    assert.equal(fallbackReason, null);
    assert.equal(sb.removedRanges.length, 0);
    assert.equal(sb.appendedChunks.length, 1);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('isTimeBufferedInAllTracks does not treat targetSec < br.start(0) as buffered', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];

  globalThis.fetch = (async (input: string | URL | Request) => {
    requestedUrls.push(String(input));
    // Keep stream open without EOS so seeks can be tested cleanly.
    const stream = new ReadableStream<Uint8Array>({
      start() {
        // Stay pending until aborted.
      },
    });
    return new Response(stream, { status: 200 });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest: singleVideoManifest(),
        resolveUrl: (p) => `http://localhost${p}`,
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => requestedUrls.length === 1);

    const sb = ms.sourceBuffers[0]!;
    sb.ranges = [[10.0, 20.0]];

    // Seeking within [10.0, 19.85] is buffered -> no new fetch.
    video.currentTime = 12.0;
    video.dispatchEvent(new Event('seeking'));
    assert.equal(requestedUrls.length, 1);

    // Seeking 100ms BEFORE br.start(0) (9.9 < 10.0) must NOT be considered buffered!
    video.currentTime = 9.9;
    video.dispatchEvent(new Event('seeking'));
    await waitFor(() => requestedUrls.length === 2);
    assert.match(requestedUrls[1]!, /from_ms=9900&epoch=2$/);

    // Seeking within 150ms of br.end(0) (19.95 > 19.85) must NOT be considered buffered.
    video.currentTime = 19.95;
    video.dispatchEvent(new Event('seeking'));
    await waitFor(() => requestedUrls.length === 3);
    assert.match(requestedUrls[2]!, /from_ms=19950&epoch=3$/);

    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('startup with non-zero startSec suppresses initial seeking duplicate-epoch storm', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  try {
    for (const mode of ['async', 'sync'] as const) {
      const requestedUrls: string[] = [];
      const abortedEpochs: number[] = [];

      globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
        const url = String(input);
        requestedUrls.push(url);
        const epoch = Number(new URL(url, 'http://localhost').searchParams.get('epoch') ?? '0');
        init?.signal?.addEventListener('abort', () => {
          abortedEpochs.push(epoch);
        });
        const stream = new ReadableStream<Uint8Array>({
          start() {
            // Stay pending.
          },
        });
        return new Response(stream, { status: 200 });
      }) as typeof fetch;

      const video = new MockVideoElement();
      video.emitSeekingMode = mode;
      const { engine, getMediaSource } = makeEngine();

      const player = new NativeMediaFramePlayer(
        {
          video: video as unknown as HTMLVideoElement,
          manifest: singleVideoManifest(),
          resolveUrl: (p) => `http://localhost${p}`,
          startSec: 45,
        },
        engine,
      );

      player.attach();
      const ms = getMediaSource();
      ms.triggerSourceOpen();

      // Allow queued microtasks / timers to settle so any async seeking event has fired.
      await new Promise((r) => setTimeout(r, 30));

      assert.equal(requestedUrls.length, 1, `mode=${mode}: expected single initial fetch, got ${requestedUrls.join(', ')}`);
      assert.match(requestedUrls[0]!, /from_ms=45000&epoch=1$/);
      assert.deepEqual(abortedEpochs, [], `mode=${mode}: epoch=1 must not be aborted by initial seeking event`);

      // A subsequent real user seek to 120s must still work and advance to epoch=2.
      video.currentTime = 120;
      await waitFor(() => requestedUrls.length === 2);
      assert.match(requestedUrls[1]!, /from_ms=120000&epoch=2$/);
      assert.deepEqual(abortedEpochs, [1]);

      player.destroy();
    }
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});
