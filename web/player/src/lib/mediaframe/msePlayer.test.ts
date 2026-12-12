import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamManifestDTO } from '../../../../shared/nativeSdk.ts';
import { NativeMediaFramePlayer, type DetectedMseEngine } from './msePlayer.ts';
import {
  MEDIAFRAME_HEADER_SIZE,
  MEDIAFRAME_NO_PART,
  MEDIAFRAME_NO_SEGMENT,
  MediaFrameFlag,
  MediaFrameType,
} from './parser.ts';

function encodeFrame(opts: {
  type: number;
  flags?: number;
  streamEpoch: number;
  segIndex?: number;
  partIndex?: number;
  startUs?: number;
  durationUs?: number;
  payload?: Uint8Array;
}): Uint8Array {
  const payload = opts.payload ?? new Uint8Array(0);
  const out = new Uint8Array(MEDIAFRAME_HEADER_SIZE + payload.byteLength);
  const view = new DataView(out.buffer);
  out[0] = 0x47;
  out[1] = 0x46;
  out[2] = (1 << 4) | (opts.type & 0x0f);
  out[3] = opts.flags ?? 0;
  view.setUint32(4, opts.streamEpoch, false);
  view.setUint32(8, opts.segIndex ?? MEDIAFRAME_NO_SEGMENT, false);
  view.setUint16(12, opts.partIndex ?? MEDIAFRAME_NO_PART, false);
  view.setUint16(14, 0, false);
  const startUs = opts.startUs ?? 0;
  view.setInt32(16, Math.floor(startUs / 0x100000000), false);
  view.setUint32(20, startUs >>> 0, false);
  view.setUint32(24, opts.durationUs ?? 0, false);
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
      encodeFrame({ type: MediaFrameType.EOS, flags: MediaFrameFlag.FinalPart, streamEpoch: epoch }),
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
      encodeFrame({ type: MediaFrameType.EOS, flags: MediaFrameFlag.FinalPart, streamEpoch: epoch }),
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
    assert.match(requestedUrls[1]!, /from_ms=9900&epoch=2&max_segs=1$/);

    // Seeking within 150ms of br.end(0) (19.95 > 19.85) must NOT be considered buffered.
    video.currentTime = 19.95;
    video.dispatchEvent(new Event('seeking'));
    await waitFor(() => requestedUrls.length === 3);
    assert.match(requestedUrls[2]!, /from_ms=19950&epoch=3&max_segs=1$/);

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
      assert.match(requestedUrls[0]!, /from_ms=45000&epoch=1&max_segs=1$/);
      assert.deepEqual(abortedEpochs, [], `mode=${mode}: epoch=1 must not be aborted by initial seeking event`);

      // A subsequent real user seek to 120s must still work and advance to epoch=2.
      video.currentTime = 120;
      await waitFor(() => requestedUrls.length === 2);
      assert.match(requestedUrls[1]!, /from_ms=120000&epoch=2&max_segs=1$/);
      assert.deepEqual(abortedEpochs, [1]);

      player.destroy();
    }
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('segmented pull issues max_segs=1 requests, sends skip_init=1 from segment 2, and ends cleanly', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    const parsed = new URL(urlStr, 'http://localhost');
    const epoch = Number(parsed.searchParams.get('epoch') ?? '1');
    const fromMs = Number(parsed.searchParams.get('from_ms') ?? '0');
    const skipInit = parsed.searchParams.get('skip_init') === '1';
    const segIdx = Math.floor(fromMs / 4000);
    const isLast = segIdx >= 2;

    const frames: Uint8Array[] = [];
    if (!skipInit) {
      frames.push(
        encodeFrame({
          type: MediaFrameType.Init,
          flags: MediaFrameFlag.Video,
          streamEpoch: epoch,
          payload: new Uint8Array([0x66, 0x74, 0x79, 0x70]),
        }),
      );
    }
    frames.push(
      encodeFrame({
        type: MediaFrameType.Part,
        flags: MediaFrameFlag.Video | MediaFrameFlag.IDR | MediaFrameFlag.FinalPart,
        streamEpoch: epoch,
        segIndex: segIdx,
        partIndex: 0,
        startUs: segIdx * 4_000_000,
        durationUs: 4_000_000,
        payload: new Uint8Array([0x10 + segIdx, 0x20, 0x30]),
      }),
      encodeFrame({
        type: MediaFrameType.EOS,
        flags: MediaFrameFlag.Video | (isLast ? MediaFrameFlag.FinalPart : 0),
        streamEpoch: epoch,
      }),
    );
    return makeStreamResponse(concatBytes(...frames));
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 12_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        stream_url_template: '/media/v1/assets/1/stream?ticket=t&tier=transcode&track=video&profile=1080p',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    await waitFor(() => ms.ended, 2000);

    assert.equal(requestedUrls.length, 3);
    assert.match(requestedUrls[0]!, /from_ms=0&epoch=1&max_segs=1$/);
    assert.doesNotMatch(requestedUrls[0]!, /skip_init=/);
    assert.match(requestedUrls[1]!, /from_ms=4000&epoch=1&max_segs=1&skip_init=1$/);
    assert.match(requestedUrls[2]!, /from_ms=8000&epoch=1&max_segs=1&skip_init=1$/);

    const sb = ms.sourceBuffers[0]!;
    // 1 init + 3 part frames = 4 appended chunks
    assert.equal(sb.appendedChunks.length, 4);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('transient network error on segment 2 retries and recovers without failing playback', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let seg1Failures = 0;
  let errorMsg: string | null = null;
  let fallbackReason: string | null = null;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    const parsed = new URL(urlStr, 'http://localhost');
    const epoch = Number(parsed.searchParams.get('epoch') ?? '1');
    const fromMs = Number(parsed.searchParams.get('from_ms') ?? '0');
    const segIdx = Math.floor(fromMs / 4000);

    if (segIdx === 1 && seg1Failures === 0) {
      seg1Failures += 1;
      throw new TypeError('Failed to fetch');
    }

    const frames: Uint8Array[] = [];
    if (segIdx === 0) {
      frames.push(
        encodeFrame({
          type: MediaFrameType.Init,
          flags: MediaFrameFlag.Video,
          streamEpoch: epoch,
          payload: new Uint8Array([1, 2, 3]),
        }),
      );
    }
    frames.push(
      encodeFrame({
        type: MediaFrameType.Part,
        flags: MediaFrameFlag.Video | MediaFrameFlag.IDR | MediaFrameFlag.FinalPart,
        streamEpoch: epoch,
        segIndex: segIdx,
        partIndex: 0,
        startUs: segIdx * 4_000_000,
        durationUs: 4_000_000,
        payload: new Uint8Array([segIdx + 1, 9]),
      }),
      encodeFrame({
        type: MediaFrameType.EOS,
        flags: MediaFrameFlag.Video | (segIdx >= 1 ? MediaFrameFlag.FinalPart : 0),
        streamEpoch: epoch,
      }),
    );
    return makeStreamResponse(concatBytes(...frames));
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        stream_url_template: '/media/v1/assets/1/stream?ticket=t&tier=transcode&track=video&profile=1080p',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        onError: (m) => {
          errorMsg = m;
        },
        onFallback: (r) => {
          fallbackReason = r;
        },
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    await waitFor(() => ms.ended, 3000);

    assert.equal(errorMsg, null);
    assert.equal(fallbackReason, null);
    // seg0 (ok) + seg1 (fail) + seg1 (retry ok) = 3 fetch calls
    assert.equal(requestedUrls.length, 3);
    assert.equal(requestedUrls[1], requestedUrls[2]);
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 3);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('video waiting event at t=0 with [0.042, 4.0] buffered automatically jumps the 42ms PTS gap', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];

  globalThis.fetch = (async (input: string | URL | Request) => {
    requestedUrls.push(String(input));
    const stream = new ReadableStream<Uint8Array>({
      start() {
        // Stay pending until aborted.
      },
    });
    return new Response(stream, { status: 200 });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    video.emitSeekingMode = 'sync';
    video.currentTime = 0;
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
    sb.ranges = [[0.042, 4.0]];

    // Firing 'waiting' at t=0 should nudge currentTime across the 42ms non-zero MKV initial PTS gap.
    video.dispatchEvent(new Event('waiting'));
    assert.ok(
      Math.abs(video.currentTime - 0.052) < 0.002,
      `expected currentTime ~0.052, got ${video.currentTime}`,
    );
    // Gap jump must NOT trigger a redundant seek/re-fetch!
    assert.equal(requestedUrls.length, 1);

    // Firing 'waiting' again immediately must respect cooldown / loop guard and not loop.
    const jumpedTime = video.currentTime;
    video.dispatchEvent(new Event('waiting'));
    assert.equal(video.currentTime, jumpedTime);

    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('non-retryable HTTP 403 fails immediately without retrying and Discontinuity resets initSent cleanly', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  try {
    // 1. Non-retryable HTTP 403 fails immediately on first attempt.
    let fetchCount403 = 0;
    let fallbackReason: string | null = null;
    globalThis.fetch = (async () => {
      fetchCount403 += 1;
      return new Response('forbidden', { status: 403 });
    }) as typeof fetch;

    {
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
      getMediaSource().triggerSourceOpen();
      await waitFor(() => fallbackReason !== null, 1000);
      assert.equal(fetchCount403, 1);
      assert.match(fallbackReason!, /403/);
      player.destroy();
    }

    // 2. Discontinuity flag handles cleanly and forces fresh init (omits skip_init=1) on next segment.
    const discUrls: string[] = [];
    globalThis.fetch = (async (input: string | URL | Request) => {
      const urlStr = String(input);
      discUrls.push(urlStr);
      const parsed = new URL(urlStr, 'http://localhost');
      const epoch = Number(parsed.searchParams.get('epoch') ?? '1');
      const fromMs = Number(parsed.searchParams.get('from_ms') ?? '0');
      const segIdx = Math.floor(fromMs / 4000);
      const isLast = segIdx >= 1;
      const frames: Uint8Array[] = [
        encodeFrame({
          type: MediaFrameType.Init,
          flags: MediaFrameFlag.Video,
          streamEpoch: epoch,
          payload: new Uint8Array([1, 2]),
        }),
        encodeFrame({
          type: MediaFrameType.Part,
          flags:
            MediaFrameFlag.Video |
            MediaFrameFlag.IDR |
            (segIdx === 0 ? MediaFrameFlag.Discontinuity : 0),
          streamEpoch: epoch,
          segIndex: segIdx,
          partIndex: 0,
          startUs: segIdx * 4_000_000,
          durationUs: 4_000_000,
          payload: new Uint8Array([3, 4]),
        }),
        encodeFrame({
          type: MediaFrameType.EOS,
          flags: MediaFrameFlag.Video | (isLast ? MediaFrameFlag.FinalPart : 0),
          streamEpoch: epoch,
        }),
      ];
      return makeStreamResponse(concatBytes(...frames));
    }) as typeof fetch;

    {
      const video = new MockVideoElement();
      const { engine, getMediaSource } = makeEngine();
      const manifest: NativeStreamManifestDTO = {
        duration_ms: 8_000,
        grid_duration_ms: 4000,
        video: {
          codec: 'avc1.640028',
          stream_url_template: '/media/v1/assets/1/stream?ticket=t&tier=transcode&track=video&profile=1080p',
        },
      };
      const player = new NativeMediaFramePlayer(
        {
          video: video as unknown as HTMLVideoElement,
          manifest,
          resolveUrl: (p) => `http://localhost${p}`,
        },
        engine,
      );
      player.attach();
      const ms = getMediaSource();
      ms.triggerSourceOpen();
      await waitFor(() => ms.ended, 2000);
      assert.equal(discUrls.length, 2);
      assert.doesNotMatch(discUrls[1]!, /skip_init=/);
      player.destroy();
    }
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('QuotaExceededError forward eviction drops stale queued appends and rewinds pumpTrack to eviction cutoff', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let fallbackReason: string | null = null;
  let errorMsg: string | null = null;
  let activeSb: MockSourceBuffer | null = null;
  let quotaInjected = false;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    const parsed = new URL(urlStr, 'http://localhost');
    const epoch = Number(parsed.searchParams.get('epoch') ?? '1');
    const skipInit = parsed.searchParams.get('skip_init') === '1';
    const segIdxParam = parsed.searchParams.get('seg_idx');
    const fromMs = Number(parsed.searchParams.get('from_ms') ?? '0');
    const segIdx = segIdxParam !== null ? Number(segIdxParam) : Math.floor(fromMs / 4000);

    // Pull 1 (initial from_ms=36000 -> seg 9): emit Init + seg 9 so initAppended=true,
    // then simulate currentTime=10s with buffered [9s, 40s] right before seg 10 arrives.
    if (segIdx === 9) {
      const frames: Uint8Array[] = [];
      if (!skipInit) {
        frames.push(
          encodeFrame({
            type: MediaFrameType.Init,
            flags: MediaFrameFlag.Video,
            streamEpoch: epoch,
            payload: new Uint8Array([0x01, 0x02, 0x03, 0x04]),
          }),
        );
      }
      frames.push(
        encodeFrame({
          type: MediaFrameType.Part,
          flags: MediaFrameFlag.Video | MediaFrameFlag.IDR | MediaFrameFlag.FinalPart,
          streamEpoch: epoch,
          segIndex: 9,
          partIndex: 0,
          startUs: 36_000_000,
          durationUs: 4_000_000,
          payload: new Uint8Array([0x09, 0x00]),
        }),
        encodeFrame({
          type: MediaFrameType.EOS,
          flags: MediaFrameFlag.Video,
          streamEpoch: epoch,
        }),
      );
      return makeStreamResponse(concatBytes(...frames));
    }

    // Pull 2 (seg 10, [40s, 44s]): arm QuotaExceededError on appendBuffer with
    // buffered=[9s, 40s] and currentTime=10s so evictBehind removes nothing and
    // evictForward deletes [16s, 40s]. Send two queued parts so we also verify
    // stale queued parts are dropped and never appended across the [16s, 40s] gap.
    if (segIdx === 10 && !quotaInjected) {
      quotaInjected = true;
      assert.ok(activeSb, 'expected SourceBuffer before seg 10');
      activeSb.ranges = [[9, 40]];
      activeSb.failNextAppendWithQuotaCount = 1;
      const frames = [
        encodeFrame({
          type: MediaFrameType.Part,
          flags: MediaFrameFlag.Video | MediaFrameFlag.IDR,
          streamEpoch: epoch,
          segIndex: 10,
          partIndex: 0,
          startUs: 40_000_000,
          durationUs: 2_000_000,
          payload: new Uint8Array([0xaa, 10, 0]),
        }),
        encodeFrame({
          type: MediaFrameType.Part,
          flags: MediaFrameFlag.Video | MediaFrameFlag.FinalPart,
          streamEpoch: epoch,
          segIndex: 10,
          partIndex: 1,
          startUs: 42_000_000,
          durationUs: 2_000_000,
          payload: new Uint8Array([0xaa, 10, 1]),
        }),
        encodeFrame({
          type: MediaFrameType.EOS,
          flags: MediaFrameFlag.Video,
          streamEpoch: epoch,
        }),
      ];
      return makeStreamResponse(concatBytes(...frames));
    }

    // Post-rewind pulls: seg 4 ([16s, 20s]) -> seg 5 ([20s, 24s], final).
    const isFinal = segIdx >= 5;
    const frames: Uint8Array[] = [];
    if (!skipInit) {
      frames.push(
        encodeFrame({
          type: MediaFrameType.Init,
          flags: MediaFrameFlag.Video,
          streamEpoch: epoch,
          payload: new Uint8Array([0x01, 0x02, 0x03, 0x04]),
        }),
      );
    }
    frames.push(
      encodeFrame({
        type: MediaFrameType.Part,
        flags: MediaFrameFlag.Video | MediaFrameFlag.IDR | MediaFrameFlag.FinalPart,
        streamEpoch: epoch,
        segIndex: segIdx,
        partIndex: 0,
        startUs: segIdx * 4_000_000,
        durationUs: 4_000_000,
        payload: new Uint8Array([0xbb, segIdx, 0]),
      }),
      encodeFrame({
        type: MediaFrameType.EOS,
        flags: MediaFrameFlag.Video | (isFinal ? MediaFrameFlag.FinalPart : 0),
        streamEpoch: epoch,
      }),
    );
    return makeStreamResponse(concatBytes(...frames));
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 48_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        stream_url_template: '/media/v1/assets/1/stream?ticket=t&tier=transcode&track=video&profile=1080p',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        startSec: 36,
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
    const origAddSB = ms.addSourceBuffer.bind(ms);
    ms.addSourceBuffer = (mime: string) => {
      const sb = origAddSB(mime) as unknown as MockSourceBuffer;
      activeSb = sb;
      // Once seg 9 finishes appending, position playback at t=10s with buffered [9, 40].
      const origAppend = sb.appendBuffer.bind(sb);
      sb.appendBuffer = (data: BufferSource) => {
        origAppend(data);
        if (sb.appendedChunks.length === 2) {
          video.currentTime = 10;
          sb.ranges = [[9, 40]];
        }
      };
      return sb as unknown as SourceBuffer;
    };

    ms.triggerSourceOpen();
    await waitFor(() => ms.ended, 3000);

    const sb = ms.sourceBuffers[0]!;
    assert.equal(fallbackReason, null);
    assert.equal(errorMsg, null);

    // Forward eviction removed [16, 40] (nowSec=10 + keepAhead=6 .. rangeEnd=40).
    assert.equal(sb.removedRanges.length, 1);
    assert.deepEqual(sb.removedRanges[0], [16, 40]);

    // Stale seg 10 ([40s, 44s]) payloads (0xAA marker) must NEVER be appended across the evicted gap.
    const appendedMarkers = sb.appendedChunks.map((ab) => Array.from(new Uint8Array(ab)));
    assert.equal(
      appendedMarkers.some((bytes) => bytes[0] === 0xaa),
      false,
      `stale seg 10 payload was appended across gap: ${JSON.stringify(appendedMarkers)}`,
    );

    // Pull sequence:
    //   0: initial seg 9 (from_ms=36000)
    //   1: seg 10 (seg_idx=10, triggers QuotaExceededError -> evictForward [16, 40])
    //   2: rewound pull from 16s (from_ms=16000, skip_init=1, NO seg_idx, NOT 44s!)
    //   3: seg 5 (seg_idx=5, skip_init=1 -> FinalPart EOS)
    assert.equal(requestedUrls.length, 4, `unexpected fetch sequence: ${requestedUrls.join('\n')}`);
    const rewindUrl = new URL(requestedUrls[2]!, 'http://localhost');
    assert.equal(rewindUrl.searchParams.get('from_ms'), '16000');
    assert.equal(rewindUrl.searchParams.get('seg_idx'), null);
    assert.equal(rewindUrl.searchParams.get('skip_init'), '1');
    assert.ok(
      Number(rewindUrl.searchParams.get('epoch')) > 1,
      `expected bumped epoch on rewind, got ${rewindUrl.toString()}`,
    );

    const postRewindNextUrl = new URL(requestedUrls[3]!, 'http://localhost');
    assert.equal(postRewindNextUrl.searchParams.get('seg_idx'), '5');
    assert.equal(postRewindNextUrl.searchParams.get('skip_init'), '1');

    // Appended chunks: Init + seg 9 + seg 4 (rewound 16s) + seg 5 (20s).
    assert.deepEqual(appendedMarkers, [
      [0x01, 0x02, 0x03, 0x04],
      [0x09, 0x00],
      [0xbb, 4, 0],
      [0xbb, 5, 0],
    ]);

    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('hybrid audio segmented pull advances via explicit seg_idx when AAC frame boundary ends before GOP EndMS', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  const servedSegs: number[] = [];

  // Variable GOP schedule mirroring MKV hybrid audio where AAC frames end 16ms before video GOP EndMS:
  //   seg 0: [0, 10000ms) -> AAC frames end at 9984ms (still < seg[0].endMs!)
  //   seg 1: [10000ms, 20000ms) -> AAC frames end at 19968ms
  //   seg 2: [20000ms, 30000ms) -> final segment
  const schedule = [
    { startMs: 0, endMs: 10_000, aacDurUs: 9_984_000 },
    { startMs: 10_000, endMs: 20_000, aacDurUs: 9_968_000 },
    { startMs: 20_000, endMs: 30_000, aacDurUs: 10_000_000 },
  ];

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    const parsed = new URL(urlStr, 'http://localhost');
    const epoch = Number(parsed.searchParams.get('epoch') ?? '1');
    const skipInit = parsed.searchParams.get('skip_init') === '1';
    const segIdxParam = parsed.searchParams.get('seg_idx');
    const fromMs = Number(parsed.searchParams.get('from_ms') ?? '0');

    // Mirror Go server resolution: explicit seg_idx is authoritative; otherwise findRemuxStartSegment (seg.endMs > fromMs).
    let segIdx: number;
    if (segIdxParam !== null) {
      segIdx = Number(segIdxParam);
    } else {
      segIdx = schedule.findIndex((s) => s.endMs > fromMs);
      if (segIdx < 0) segIdx = schedule.length - 1;
    }
    servedSegs.push(segIdx);

    const slot = schedule[segIdx]!;
    const isLast = segIdx >= schedule.length - 1;
    const frames: Uint8Array[] = [];
    if (!skipInit) {
      frames.push(
        encodeFrame({
          type: MediaFrameType.Init,
          flags: MediaFrameFlag.Audio,
          streamEpoch: epoch,
          payload: new Uint8Array([0x66, 0x74, 0x79, 0x70]),
        }),
      );
    }
    frames.push(
      encodeFrame({
        type: MediaFrameType.Part,
        flags: MediaFrameFlag.Audio | MediaFrameFlag.IDR | MediaFrameFlag.FinalPart,
        streamEpoch: epoch,
        segIndex: segIdx,
        partIndex: 0,
        startUs: slot.startMs * 1000,
        durationUs: slot.aacDurUs,
        payload: new Uint8Array([0xc0 + segIdx, 0x01]),
      }),
      encodeFrame({
        type: MediaFrameType.EOS,
        flags: MediaFrameFlag.Audio | (isLast ? MediaFrameFlag.FinalPart : 0),
        streamEpoch: epoch,
      }),
    );
    return makeStreamResponse(concatBytes(...frames));
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 30_000,
      grid_duration_ms: 4000,
      audio: {
        codec: 'mp4a.40.2',
        stream_url_template:
          '/media/v1/assets/1/stream?ticket=t&tier=hybrid&track=audio0&profile=audio-aac-2ch',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => ms.ended, 2000);

    assert.deepEqual(servedSegs, [0, 1, 2]);
    assert.equal(requestedUrls.length, 3);

    const url0 = new URL(requestedUrls[0]!, 'http://localhost');
    assert.equal(url0.searchParams.get('from_ms'), '0');
    assert.equal(url0.searchParams.get('seg_idx'), null);
    assert.equal(url0.searchParams.get('skip_init'), null);

    // Pull 2 MUST explicitly request seg_idx=1 instead of relying on from_ms=9984 (which would re-fetch seg 0!).
    const url1 = new URL(requestedUrls[1]!, 'http://localhost');
    assert.equal(url1.searchParams.get('seg_idx'), '1');
    assert.equal(url1.searchParams.get('skip_init'), '1');

    const url2 = new URL(requestedUrls[2]!, 'http://localhost');
    assert.equal(url2.searchParams.get('seg_idx'), '2');
    assert.equal(url2.searchParams.get('skip_init'), '1');

    // 1 init + 3 audio segments = 4 appended chunks.
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 4);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});
