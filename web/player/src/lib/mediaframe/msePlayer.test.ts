import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamManifestDTO } from '@goby/shared/nativeSdk';
import { NativeMediaFramePlayer, type DetectedMseEngine } from './msePlayer.ts';

function makeBox(fourcc: string, body: Uint8Array): Uint8Array {
  const out = new Uint8Array(8 + body.byteLength);
  const view = new DataView(out.buffer);
  view.setUint32(0, out.byteLength, false);
  for (let i = 0; i < 4; i++) {
    out[4 + i] = fourcc.charCodeAt(i);
  }
  out.set(body, 8);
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

function makeInitSegment(tag = 1): Uint8Array {
  return concatBytes(makeBox('ftyp', new Uint8Array([tag, 0, 0, 0])), makeBox('moov', new Uint8Array([tag])));
}

function makeCmafFragment(tag: number, sub = 0): Uint8Array {
  return concatBytes(makeBox('moof', new Uint8Array([tag, sub])), makeBox('mdat', new Uint8Array([tag, sub, 0xaa])));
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
  onMutate?: () => void;

  get buffered(): TimeRanges {
    return new MockTimeRanges(this.ranges);
  }

  appendBuffer(data: BufferSource): void {
    if (this.failNextAppendWithQuotaCount > 0) {
      this.failNextAppendWithQuotaCount -= 1;
      throw new DOMException('SourceBuffer quota exceeded', 'QuotaExceededError');
    }
    this.onMutate?.();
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
    this.onMutate?.();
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
    // Per W3C MSE spec, appendBuffer()/remove() on an 'ended' MediaSource
    // transitions readyState back to 'open'.
    sb.onMutate = () => {
      if (this.readyState === 'ended') {
        this.readyState = 'open';
        this.ended = false;
      }
    };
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

function makeStreamResponse(bytes: Uint8Array, headers: Record<string, string> = {}): Response {
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(bytes);
      controller.close();
    },
  });
  return new Response(stream, { status: 200, headers });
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
      init_url: '/media/v1/assets/1/remux/video/init.mp4?ticket=t',
      segment_url_template: '/media/v1/assets/1/remux/video/seg/{index}.m4s?ticket=t',
      seek_url_template: '/media/v1/assets/1/remux/video/seg/at.m4s?from_ms={ms}&ticket=t',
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
    if (url.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(1));
    }
    return makeStreamResponse(makeCmafFragment(1), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
    });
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
    ms.triggerSourceOpen();

    const sb = ms.sourceBuffers[0]!;
    sb.ranges = [[0, 30]];
    sb.failNextAppendWithQuotaCount = 1;

    await waitFor(() => sb.appendedChunks.length >= 2);
    assert.ok(sb.removedRanges.length >= 1, 'expected forward eviction remove() call');
    assert.equal(fallbackReason, null);
    assert.equal(errorMsg, null);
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

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    if (url.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(2));
    }
    return makeStreamResponse(makeCmafFragment(2), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
    });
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
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    const sb = ms.sourceBuffers[0]!;
    sb.ranges = [];
    sb.failNextAppendWithQuotaCount = 1;

    await waitFor(() => sb.appendedChunks.length >= 2, 2000);
    assert.equal(sb.removedRanges.length, 0);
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
    const url = String(input);
    requestedUrls.push(url);
    if (url.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(3));
    }
    return makeStreamResponse(makeCmafFragment(3), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
    });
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
    await waitFor(() => requestedUrls.length >= 2);

    const sb = ms.sourceBuffers[0]!;
    sb.ranges = [[40, 60]];

    const countBefore = requestedUrls.length;
    video.currentTime = 5;
    video.dispatchEvent(new Event('seeking'));

    await waitFor(() => requestedUrls.length > countBefore);
    assert.ok(
      requestedUrls.slice(countBefore).some((u) => u.includes('at.m4s?from_ms=5000')),
      `expected seek to fetch at.m4s?from_ms=5000, got ${JSON.stringify(requestedUrls.slice(countBefore))}`,
    );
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

  for (const mode of ['sync', 'async'] as const) {
    const requestedUrls: string[] = [];
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      requestedUrls.push(url);
      if (url.includes('/init.mp4')) {
        return makeStreamResponse(makeInitSegment(4));
      }
      return makeStreamResponse(makeCmafFragment(4), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': '5',
        'X-Goby-Seg-Count': '6',
      });
    }) as typeof fetch;

    try {
      const video = new MockVideoElement();
      video.emitSeekingMode = mode;
      const { engine, getMediaSource } = makeEngine();
      const player = new NativeMediaFramePlayer(
        {
          video: video as unknown as HTMLVideoElement,
          manifest: singleVideoManifest(),
          resolveUrl: (p) => `http://localhost${p}`,
          startSec: 20,
        },
        engine,
      );

      player.attach();
      const ms = getMediaSource();
      ms.triggerSourceOpen();
      await waitFor(() => ms.ended);
      await new Promise((r) => setTimeout(r, 30));

      const seekCalls = requestedUrls.filter((u) => u.includes('at.m4s?from_ms=20000'));
      assert.equal(
        seekCalls.length,
        1,
        `mode=${mode}: expected exactly 1 initial seek request, got ${JSON.stringify(requestedUrls)}`,
      );
      player.destroy();
    } finally {
      globalThis.fetch = origFetch;
    }
  }

  URL.createObjectURL = origCreateObjectURL;
  URL.revokeObjectURL = origRevokeObjectURL;
});

test('segmented pull fetches init.mp4 once, pulls immutable {index}.m4s segments, and ends cleanly', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let previousDelivered = true;
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(5));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    assert.ok(match, `unexpected segment URL ${urlStr}`);
    const segIdx = Number(match[1]);
    assert.equal(previousDelivered, true, 'transcode requests must never overlap');
    previousDelivered = false;
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        setTimeout(() => {
          previousDelivered = true;
          controller.enqueue(makeCmafFragment(segIdx));
          controller.close();
        }, 5);
      },
    });
    return new Response(body, { headers: {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '3',
      'X-Goby-Seg-End-MS': String((segIdx + 1) * 4000),
    } });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 12_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/1/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/1/transcode/1080p/seg/{index}.m4s?ticket=t',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        parallelDownloads: 4,
        resolveUrl: (p) => `http://localhost${p}`,
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => ms.ended);

    assert.deepEqual(requestedUrls, [
      'http://localhost/media/v1/assets/1/transcode/1080p/init.mp4?ticket=t',
      'http://localhost/media/v1/assets/1/transcode/1080p/seg/0.m4s?ticket=t',
      'http://localhost/media/v1/assets/1/transcode/1080p/seg/1.m4s?ticket=t',
      'http://localhost/media/v1/assets/1/transcode/1080p/seg/2.m4s?ticket=t',
    ]);
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 4);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('transient network error on segment 1 retries and recovers without failing playback', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  let seg1Attempts = 0;
  let fallbackReason: string | null = null;
  let errorMsg: string | null = null;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(6));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const segIdx = Number(match![1]);
    if (segIdx === 1) {
      seg1Attempts += 1;
      if (seg1Attempts === 1) {
        return new Response('busy', { status: 503 });
      }
    }
    return makeStreamResponse(makeCmafFragment(segIdx), {
      'X-Goby-Cache': 'MISS',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '2',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/1/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/1/transcode/1080p/seg/{index}.m4s?ticket=t',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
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
    ms.triggerSourceOpen();
    await waitFor(() => ms.ended, 3000);

    assert.equal(seg1Attempts, 2);
    assert.equal(fallbackReason, null);
    assert.equal(errorMsg, null);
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

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(7));
    }
    return makeStreamResponse(makeCmafFragment(7), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
    });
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
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => ms.sourceBuffers[0]!.appendedChunks.length >= 2);

    ms.sourceBuffers[0]!.ranges = [[0.042, 4.0]];
    video.dispatchEvent(new Event('waiting'));

    assert.ok(video.currentTime >= 0.042 && video.currentTime < 0.1, `expected gap jump past 0.042s, got ${video.currentTime}`);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('non-retryable HTTP 403 fails immediately without retrying', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let fallbackReason: string | null = null;
  globalThis.fetch = (async (input: string | URL | Request) => {
    requestedUrls.push(String(input));
    return new Response('forbidden', { status: 403 });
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
    ms.triggerSourceOpen();
    await waitFor(() => fallbackReason !== null);

    // Parallel prefetch launches init.mp4 and seg 0 once each, with zero retries.
    assert.equal(requestedUrls.filter((u) => u.includes('/init.mp4')).length, 1);
    assert.ok(requestedUrls.length <= 2, `expected no retries, got ${JSON.stringify(requestedUrls)}`);
    assert.ok(String(fallbackReason).includes('403'));
    player.destroy();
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
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(8));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const segIdx = Number(match![1]);

    if (segIdx === 9) {
      return makeStreamResponse(makeCmafFragment(9, 0), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': '9',
        'X-Goby-Seg-Count': '12',
      });
    }

    if (segIdx === 10 && !quotaInjected) {
      quotaInjected = true;
      assert.ok(activeSb, 'expected SourceBuffer before seg 10');
      activeSb.ranges = [[9, 40]];
      activeSb.failNextAppendWithQuotaCount = 1;
      // Two progressive parts in seg 10: second part must be dropped on rewind!
      return makeStreamResponse(concatBytes(makeCmafFragment(0xaa, 0), makeCmafFragment(0xaa, 1)), {
        'X-Goby-Cache': 'MISS',
        'X-Goby-Seg-Index': '10',
        'X-Goby-Seg-Count': '12',
      });
    }

    return makeStreamResponse(makeCmafFragment(0xbb, segIdx), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '6',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 48_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/1/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/1/transcode/1080p/seg/{index}.m4s?ticket=t',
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
    ms.triggerSourceOpen();
    activeSb = ms.sourceBuffers[0]!;
    video.currentTime = 10;

    await waitFor(() => ms.ended, 3000);

    assert.equal(fallbackReason, null);
    assert.equal(errorMsg, null);
    assert.ok(requestedUrls.some((u) => u.includes('/seg/4.m4s')), `expected rewind to seg 4, got ${JSON.stringify(requestedUrls)}`);
    // Ensure init.mp4 was fetched over HTTP only ONCE (reused from initCache after rewind!).
    assert.equal(requestedUrls.filter((u) => u.includes('/init.mp4')).length, 1);
    // Ensure stale seg 10 part 1 (0xaa, 0x01) was dropped and never appended.
    const appendedMarkers = activeSb.appendedChunks.map((ab) => new Uint8Array(ab));
    assert.equal(
      appendedMarkers.some((b) => b.length >= 10 && b[8] === 0xaa && b[9] === 1),
      false,
      'stale queued part after QuotaExceededError forward eviction must not be appended',
    );
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('hybrid audio variable-GOP pull advances deterministically via X-Goby-Seg-Index and X-Goby-Seg-Count', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  const servedSegs: number[] = [];

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(9));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    assert.ok(match, `expected immutable {index}.m4s pull, got ${urlStr}`);
    const segIdx = Number(match[1]);
    servedSegs.push(segIdx);
    return makeStreamResponse(makeCmafFragment(0xc0 + segIdx), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '3',
      'X-Goby-Seg-End-MS': String((segIdx + 1) * 10_000),
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 30_000,
      grid_duration_ms: 4000,
      audio: {
        codec: 'mp4a.40.2',
        init_url: '/media/v1/assets/1/hybrid/audio-aac-2ch/audio/audio-0/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/1/hybrid/audio-aac-2ch/audio/audio-0/seg/{index}.m4s?ticket=t',
        seek_url_template: '/media/v1/assets/1/hybrid/audio-aac-2ch/audio/audio-0/seg/at.m4s?from_ms={ms}&ticket=t',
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
    assert.equal(requestedUrls.length, 4); // 1 init.mp4 + 0.m4s + 1.m4s + 2.m4s
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 4);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('HTTP 422 on remux init.mp4 fails immediately without retry and reports httpStatus 422', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let fallbackReason: string | null = null;
  let fallbackStatus: number | undefined;

  globalThis.fetch = (async (input: string | URL | Request) => {
    requestedUrls.push(String(input));
    return new Response('unindexable mkv', { status: 422 });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 16_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/1/remux/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/1/remux/video/seg/{index}.m4s?ticket=t',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        onFallback: (reason, detail) => {
          fallbackReason = reason;
          fallbackStatus = detail?.httpStatus;
        },
      },
      engine,
    );
    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    await waitFor(() => fallbackReason !== null, 2000);
    assert.equal(
      requestedUrls.filter((u) => u.includes('/init.mp4')).length,
      1,
      'HTTP 422 on init.mp4 must not be retried',
    );
    assert.ok(requestedUrls.length <= 2, `HTTP 422 must not be retried, got ${JSON.stringify(requestedUrls)}`);
    assert.equal(fallbackStatus, 422);
    // Teardown before HAVE_METADATA must NOT invoke endOfStream() (Chromium emits DEMUXER_ERROR_COULD_NOT_OPEN).
    assert.equal(ms.ended, false);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('ABR ignores cold X-Goby-Cache MISS segments and does not down-switch on encoder pacing', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock';
  URL.revokeObjectURL = () => undefined;

  const variantSwitches: number[] = [];
  const requestedUrls: string[] = [];
  const bigPayload = concatBytes(
    makeBox('moof', new Uint8Array(64)),
    makeBox('mdat', new Uint8Array(8192)),
  );

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(1));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const segIdx = Number(match![1]);
    const isHit = segIdx < 2;
    if (!isHit) {
      await new Promise((r) => setTimeout(r, 40));
    }
    return makeStreamResponse(bigPayload, {
      'X-Goby-Cache': isHit ? 'HIT' : 'MISS',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '4',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 16_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/1/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/1/transcode/1080p/seg/{index}.m4s?ticket=t',
      },
      video_variants: [
        {
          id: '1080p',
          label: '1080p',
          width: 1920,
          height: 1080,
          bitrate_bps: 8_000_000,
          codec: 'avc1.640028',
          init_url: '/media/v1/assets/1/transcode/1080p/init.mp4?ticket=t',
          segment_url_template: '/media/v1/assets/1/transcode/1080p/seg/{index}.m4s?ticket=t',
        },
        {
          id: '480p',
          label: '480p',
          width: 854,
          height: 480,
          bitrate_bps: 1_500_000,
          codec: 'avc1.640028',
          init_url: '/media/v1/assets/1/transcode/480p/init.mp4?ticket=t',
          segment_url_template: '/media/v1/assets/1/transcode/480p/seg/{index}.m4s?ticket=t',
        },
      ],
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        onVideoVariantChanged: (_v, idx) => variantSwitches.push(idx),
      },
      engine,
    );
    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    await waitFor(() => ms.ended, 3000);
    assert.equal(
      variantSwitches.some((idx) => idx !== 0),
      false,
      `MISS segments must never trigger ABR down-switches, got ${JSON.stringify(variantSwitches)}`,
    );
    assert.equal(
      requestedUrls.some((u) => u.includes('/480p/')),
      false,
      `expected no 480p down-switch fetch, got ${JSON.stringify(requestedUrls)}`,
    );
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('wasm_raw audio track fetches .gbra segments, transcodes via WasmAudioDecoder, and appends synthesized fLaC init+media to MSE', async () => {
  const { engine, getMediaSource } = makeEngine();
  const video = new MockVideoElement();
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  const requestedUrls: string[] = [];
  const transcodeCalls: Array<{ seq: number; reset: boolean; flushEof: boolean; needInit: boolean; channels: number }> = [];
  let decoderResetCalled = false;

  URL.createObjectURL = () => 'blob:mock-wasm-audio';
  URL.revokeObjectURL = () => {};

  const fakeInit = new Uint8Array([0x00, 0x00, 0x00, 0x08, 0x66, 0x74, 0x79, 0x70]);
  const fakeMedia = new Uint8Array([0x00, 0x00, 0x00, 0x08, 0x6d, 0x6f, 0x6f, 0x66]);

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    requestedUrls.push(url);
    const isSeg0 = url.includes('/seg/0.gbra');
    return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, isSeg0 ? 1 : 2]), {
      status: 200,
      headers: {
        'Content-Type': 'application/vnd.goby.raw-audio',
        'X-Goby-Seg-Index': isSeg0 ? '0' : '1',
        'X-Goby-Seg-Count': '2',
      },
    });
  }) as typeof fetch;

  try {
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 4000,
      audio: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/assets/9/remux/raw-audio-1/seg/{index}.gbra?ticket=t',
        seek_url_template: '/media/v1/assets/9/remux/raw-audio-1/seg/at.gbra?from_ms={ms}&ticket=t',
        wasm_raw: true,
        channels: 2,
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        wasmAudioDecoder: {
          async transcode(_gbra, opts) {
            transcodeCalls.push({
              seq: opts.sequenceNumber,
              reset: opts.reset,
              flushEof: opts.flushEof,
              needInit: opts.needInit,
              channels: opts.targetChannels,
            });
            return {
              initSegment: opts.needInit ? fakeInit : undefined,
              mediaSegment: fakeMedia,
            };
          },
          reset() {
            decoderResetCalled = true;
          },
          destroy() {},
        },
      },
      engine,
    );
    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    await waitFor(() => ms.ended, 3000);
    assert.deepEqual(
      requestedUrls,
      [
        'http://localhost/media/v1/assets/9/remux/raw-audio-1/seg/0.gbra?ticket=t',
        'http://localhost/media/v1/assets/9/remux/raw-audio-1/seg/1.gbra?ticket=t',
      ],
    );
    assert.deepEqual(transcodeCalls, [
      { seq: 1, reset: true, flushEof: false, needInit: true, channels: 2 },
      { seq: 2, reset: false, flushEof: true, needInit: false, channels: 2 },
    ]);
    assert.equal(ms.sourceBuffers.length, 1);
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 3);
    player.destroy();
    assert.equal(decoderResetCalled, true);
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('seeking backward to an unbuffered position after endOfStream() reopens MediaSource and appends without deadlock', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-ended-seek';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(11));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const segIdx = match ? Number(match[1]) : 0;
    return makeStreamResponse(makeCmafFragment(0xd0 + segIdx), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '2',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/2/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/2/transcode/1080p/seg/{index}.m4s?ticket=t',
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
    await waitFor(() => ms.readyState === 'ended');

    const sb = ms.sourceBuffers[0]!;
    const chunksBeforeSeek = sb.appendedChunks.length;
    // Simulate earlier buffer having been evicted before the video finished.
    sb.ranges = [[4, 8]];

    video.currentTime = 0.5;
    video.dispatchEvent(new Event('seeking'));

    // MediaSource must reopen on appendBuffer and pull seg 0 + seg 1 back to ended.
    await waitFor(() => sb.appendedChunks.length > chunksBeforeSeek + 1 && ms.readyState === 'ended', 2000);
    assert.ok(requestedUrls.filter((u) => u.includes('/seg/0.m4s')).length >= 2);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('backpressure wakes on SourceBuffer updateend while paused (without timeupdate events)', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-backpressure';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  // 8 progressive CMAF parts in seg 0 exceeds the tp.ops.length >= 6 backpressure limit.
  const multiPartSeg0 = concatBytes(
    ...Array.from({ length: 8 }, (_, idx) => makeCmafFragment(0x10, idx)),
  );

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(12));
    }
    if (urlStr.includes('/seg/0.m4s')) {
      return makeStreamResponse(multiPartSeg0, {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '2',
      });
    }
    return makeStreamResponse(makeCmafFragment(0x11, 0), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '1',
      'X-Goby-Seg-Count': '2',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/3/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/3/transcode/1080p/seg/{index}.m4s?ticket=t',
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

    // Never dispatch timeupdate (paused video): updateend must wake pumpTrack for seg 1.
    await waitFor(() => ms.ended, 2000);
    assert.ok(requestedUrls.some((u) => u.includes('/seg/1.m4s')));
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 10); // 1 init + 8 parts + 1 seg1
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('paused unbuffered seek jumps a small leading PTS gap on updateend without waiting event', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-paused-seek-gap';
  URL.revokeObjectURL = () => undefined;

  let activeSb: MockSourceBuffer | null = null;
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(13));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const segIdx = match ? Number(match[1]) : 0;
    if (segIdx === 3 && activeSb) {
      activeSb.ranges = [[12.06, 16.0]];
    }
    return makeStreamResponse(makeCmafFragment(0x30 + segIdx), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '4',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 16_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/4/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/4/transcode/1080p/seg/{index}.m4s?ticket=t',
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
    activeSb = ms.sourceBuffers[0]!;
    await waitFor(() => activeSb!.appendedChunks.length >= 2);
    activeSb.ranges = [[0, 4]];

    // Seek while paused (no waiting event) to 12.0s where returned IDR begins at 12.06s.
    video.currentTime = 12.0;
    video.dispatchEvent(new Event('seeking'));

    await waitFor(() => video.currentTime >= 12.06, 2000);
    assert.ok(video.currentTime >= 12.06 && video.currentTime < 12.15, `got ${video.currentTime}`);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('attach() prefetches init.mp4 and seg 0 in parallel before sourceopen while preserving append order', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-parallel-prefetch';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let resolveInit!: (resp: Response) => void;
  const initPromise = new Promise<Response>((r) => {
    resolveInit = r;
  });

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return initPromise;
    }
    return makeStreamResponse(makeCmafFragment(0x77), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 4000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/5/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/5/transcode/1080p/seg/{index}.m4s?ticket=t',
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
    // Both init.mp4 and seg/0.m4s must already be in flight BEFORE sourceopen fires!
    assert.deepEqual(requestedUrls, [
      'http://localhost/media/v1/assets/5/transcode/1080p/init.mp4?ticket=t',
      'http://localhost/media/v1/assets/5/transcode/1080p/seg/0.m4s?ticket=t',
    ]);

    const ms = getMediaSource();
    ms.triggerSourceOpen();
    // Even though seg/0.m4s resolved immediately, SourceBuffer must wait for init.mp4 first.
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 0);

    resolveInit(makeStreamResponse(makeInitSegment(0x55)));
    await waitFor(() => ms.ended, 2000);

    // Strictly 2 total network requests (no duplicate fetch after sourceopen) and ordered append.
    assert.equal(requestedUrls.length, 2);
    assert.equal(ms.sourceBuffers[0]!.appendedChunks.length, 2);
    const firstChunk = new Uint8Array(ms.sourceBuffers[0]!.appendedChunks[0]!);
    const secondChunk = new Uint8Array(ms.sourceBuffers[0]!.appendedChunks[1]!);
    assert.equal(String.fromCharCode(...firstChunk.subarray(4, 8)), 'ftyp');
    assert.equal(String.fromCharCode(...secondChunk.subarray(4, 8)), 'moof');
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('initialAudioTrackIdx starts directly on preferred hot-switch audio track and prewarms WASM decoder on attach', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-init-audio';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let prewarmCalls = 0;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, 1]), {
      status: 200,
      headers: {
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '1',
      },
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 4000,
      grid_duration_ms: 4000,
      audio: {
        codec: 'mp4a.40.2',
        init_url: '/media/v1/assets/6/audio-0/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/6/audio-0/seg/{index}.m4s?ticket=t',
      },
      audio_tracks: [
        {
          index: 0,
          language: 'eng',
          title: 'English',
          codec: 'mp4a.40.2',
          channels: 2,
          is_default: true,
          init_url: '/media/v1/assets/6/audio-0/init.mp4?ticket=t',
          segment_url_template: '/media/v1/assets/6/audio-0/seg/{index}.m4s?ticket=t',
        },
        {
          index: 2,
          language: 'jpn',
          title: 'Japanese TrueHD',
          codec: 'fLaC',
          channels: 6,
          is_default: false,
          wasm_raw: true,
          init_url: '',
          segment_url_template: '/media/v1/assets/6/raw-audio-2/seg/{index}.gbra?ticket=t',
        },
      ],
    };

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        initialAudioTrackIdx: 2,
        wasmAudioDecoder: {
          prewarm() {
            prewarmCalls += 1;
          },
          async transcode() {
            return {
              initSegment: makeInitSegment(9),
              mediaSegment: makeCmafFragment(9),
            };
          },
          reset() {},
          destroy() {},
        },
      },
      engine,
    );

    assert.equal(player.getActiveAudioTrackIndex(), 2);
    player.attach();
    // prewarm() must run immediately inside attach() before sourceopen or segment finish!
    assert.equal(prewarmCalls, 1);
    assert.deepEqual(requestedUrls, ['http://localhost/media/v1/assets/6/raw-audio-2/seg/0.gbra?ticket=t']);

    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => ms.ended, 2000);
    assert.equal(requestedUrls.some((u) => u.includes('audio-0')), false);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('rapid unbuffered seeks coalesce onto the final target and evict distant disjoint SourceBuffer islands', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-rapid-seek';
  URL.revokeObjectURL = () => undefined;

  const requestedSegs: number[] = [];
  let seg25Aborted = false;
  let seg25StartedResolve: (() => void) | null = null;
  const seg25Started = new Promise<void>((resolve) => {
    seg25StartedResolve = resolve;
  });
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(14));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const segIdx = match ? Number(match[1]) : 0;
    requestedSegs.push(segIdx);
    if (segIdx === 25) {
      seg25StartedResolve?.();
      return await new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener('abort', () => {
          seg25Aborted = true;
          reject(new DOMException('Aborted', 'AbortError'));
        });
      });
    }
    return makeStreamResponse(makeCmafFragment(0x40 + (segIdx & 0x3f)), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(segIdx),
      'X-Goby-Seg-Count': '200',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 800_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/7/transcode/1080p/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/7/transcode/1080p/seg/{index}.m4s?ticket=t',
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
    const sb = ms.sourceBuffers[0]!;
    await waitFor(() => sb.appendedChunks.length >= 2);
    // Simulate a distant buffered island at [400s, 420s] and full ahead buffer near 0s.
    sb.ranges = [[0, 60], [400, 420]];
    requestedSegs.length = 0;

    // Isolated first seek fires immediately (0ms, seg 25 = 100s); rapid follow-ups (120s, 140s, 160s)
    // immediately abort seg 25 in flight and coalesce onto only 160s (seg 40) after default 60ms debounce.
    video.currentTime = 100;
    video.dispatchEvent(new Event('seeking'));
    await seg25Started;
    video.currentTime = 120;
    video.dispatchEvent(new Event('seeking'));
    assert.equal(seg25Aborted, true, 'rapid burst must immediately abort superseded in-flight pull');
    video.currentTime = 140;
    video.dispatchEvent(new Event('seeking'));
    video.currentTime = 160;
    video.dispatchEvent(new Event('seeking'));

    await waitFor(() => requestedSegs.includes(40), 2000);
    assert.equal(requestedSegs.includes(30), false, `intermediate seg 30 should be coalesced, got ${JSON.stringify(requestedSegs)}`);
    assert.equal(requestedSegs.includes(35), false, `intermediate seg 35 should be coalesced, got ${JSON.stringify(requestedSegs)}`);
    // Distant [400, 420] island outside [160 - 30, 160 + 45] must be evicted!
    assert.ok(
      sb.removedRanges.some(([s, e]) => s <= 400 && e >= 420),
      `expected disjoint island [400, 420] eviction, got ${JSON.stringify(sb.removedRanges)}`,
    );
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('ManagedMediaSource destroy resets disableRemotePlayback and mid-playback fatal error destroys sibling track', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-mms-fatal';
  URL.revokeObjectURL = () => undefined;

  let audioAborted = false;
  let errorDetailStatus: number | undefined;
  let errorMsg: string | null = null;

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(15));
    }
    if (urlStr.includes('/video/seg/0.m4s')) {
      return makeStreamResponse(makeCmafFragment(0x50), {
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '3',
      });
    }
    if (urlStr.includes('/video/seg/1.m4s')) {
      return new Response('expired ticket', { status: 403 });
    }
    // Audio segment stays open until aborted by fatal video error teardown.
    return await new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => {
        audioAborted = true;
        reject(new DOMException('Aborted', 'AbortError'));
      });
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    let createdMs: MockMediaSource | null = null;
    class ManagedMock extends MockMediaSource {
      streaming = true;
      constructor() {
        super();
        createdMs = this;
      }
    }
    const engine: DetectedMseEngine = {
      kind: 'managed',
      ctor: ManagedMock as unknown as typeof MediaSource,
    };
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 12_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/8/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/8/video/seg/{index}.m4s?ticket=t',
      },
      audio: {
        codec: 'mp4a.40.2',
        init_url: '/media/v1/assets/8/audio/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/8/audio/seg/{index}.m4s?ticket=t',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        onError: (msg, detail) => {
          errorMsg = msg;
          errorDetailStatus = detail?.httpStatus;
        },
      },
      engine,
    );

    player.attach();
    assert.equal(video.disableRemotePlayback, true);
    // Simulate first frame played so 403 triggers fatal onError instead of pre-frame fallback.
    video.dispatchEvent(new Event('playing'));
    createdMs!.triggerSourceOpen();

    await waitFor(() => errorMsg !== null, 2000);
    assert.equal(errorDetailStatus, 403);
    assert.equal(audioAborted, true, 'sibling audio track fetch must be aborted on fatal error');
    assert.equal(video.disableRemotePlayback, false, 'destroy must restore disableRemotePlayback for AirPlay fallback');
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('E9: rapid seeks 8.1s -> 10.1s -> 1.1s back into buffered [0, 2) resumes orphaned lane at contiguous end 2.0s without re-fetching seg 0', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-e9-buffered-resume';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let releaseSeg1!: () => void;
  let seg1Held = false;

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(40));
    }
    if (urlStr.includes('/seg/0.m4s')) {
      return makeStreamResponse(makeCmafFragment(0x40), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '4',
        'X-Goby-Seg-End-MS': '2000',
      });
    }
    if (urlStr.includes('/seg/1.m4s') && !seg1Held) {
      seg1Held = true;
      // Hold initial seg 1 in flight while the user triggers rapid seeks.
      await new Promise<void>((resolve, reject) => {
        releaseSeg1 = resolve;
        init?.signal?.addEventListener('abort', () => {
          reject(new DOMException('Aborted', 'AbortError'));
        });
      });
    }
    if (urlStr.includes('at.m4s?from_ms=')) {
      const m = /from_ms=(\d+)/.exec(urlStr);
      const ms = Number(m![1]);
      if (ms > 6000) {
        // Hold unbuffered 8.1s seek in flight until aborted by rapid 10.1s seek.
        await new Promise<void>((_resolve, reject) => {
          init?.signal?.addEventListener('abort', () => {
            reject(new DOMException('Aborted', 'AbortError'));
          });
        });
      }
      const idx = Math.floor(ms / 2000);
      return makeStreamResponse(makeCmafFragment(0x40 + idx), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': String(idx),
        'X-Goby-Seg-Count': '4',
        'X-Goby-Seg-End-MS': String((idx + 1) * 2000),
      });
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const idx = Number(match![1]);
    return makeStreamResponse(makeCmafFragment(0x40 + idx), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(idx),
      'X-Goby-Seg-Count': '4',
      'X-Goby-Seg-End-MS': String((idx + 1) * 2000),
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 2000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/40/remux/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/40/remux/video/seg/{index}.m4s?ticket=t',
        seek_url_template: '/media/v1/assets/40/remux/video/seg/at.m4s?from_ms={ms}&ticket=t',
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
    await waitFor(() => seg1Held, 2000);

    const sb = ms.sourceBuffers[0]!;
    // Only [0, 2) is buffered (plus an unrelated distant island [10, 12] to verify we pick [0, 2)'s end, not 12!).
    sb.ranges = [[0, 2], [10, 12]];

    // Rapid sequence from E9: 8.1s (commits) -> 10.1s (rapid burst: aborts in-flight + starts default 60ms debounce) -> 1.1s (buffered!).
    video.currentTime = 8.1;
    video.dispatchEvent(new Event('seeking'));
    video.currentTime = 10.1;
    video.dispatchEvent(new Event('seeking'));
    video.currentTime = 1.1;
    video.dispatchEvent(new Event('seeking'));

    // Resumed lane must pull from contiguous end 2.0s (2000ms -> seg 1, then seg 2, seg 3 -> EOS)
    // WITHOUT re-fetching seg 0 or ever firing the cancelled 10.1s debounced seek!
    await waitFor(() => ms.ended, 2000);
    await new Promise((r) => setTimeout(r, 150));
    assert.equal(
      requestedUrls.some((u) => u.includes('from_ms=10100')),
      false,
      `cancelled 10.1s debounce timer must never fire after buffered seek, got ${JSON.stringify(requestedUrls)}`,
    );
    assert.equal(
      requestedUrls.filter((u) => u.includes('/seg/0.m4s')).length,
      1,
      `seg 0 must not be fetched again on buffered resume, got ${JSON.stringify(requestedUrls)}`,
    );
    assert.ok(
      requestedUrls.some((u) => u.includes('from_ms=2000') || u.includes('/seg/2.m4s')),
      `expected resume from contiguous buffer end 2.0s, got ${JSON.stringify(requestedUrls)}`,
    );
    releaseSeg1?.();
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('E10: in-range 404 on segment 1 of 8s dual-track stream aborts sibling, fires error, and never calls endOfStream', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-e10-404';
  URL.revokeObjectURL = () => undefined;

  let errorStatus: number | undefined;
  let audioAborted = false;

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(41));
    }
    if (urlStr.includes('/video/seg/0.m4s')) {
      return makeStreamResponse(makeCmafFragment(0x41), {
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '4',
        'X-Goby-Seg-End-MS': '2000',
      });
    }
    if (urlStr.includes('/video/seg/1.m4s')) {
      return new Response('missing seg 1', { status: 404 });
    }
    if (urlStr.includes('/audio/seg/0.m4s')) {
      return makeStreamResponse(makeCmafFragment(0x42), {
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '4',
        'X-Goby-Seg-End-MS': '2000',
      });
    }
    return await new Promise<Response>((_res, rej) => {
      init?.signal?.addEventListener('abort', () => {
        audioAborted = true;
        rej(new DOMException('Aborted', 'AbortError'));
      });
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 2000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/41/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/41/video/seg/{index}.m4s?ticket=t',
      },
      audio: {
        codec: 'mp4a.40.2',
        init_url: '/media/v1/assets/41/audio/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/41/audio/seg/{index}.m4s?ticket=t',
      },
    };
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        onError: (_msg, detail) => {
          errorStatus = detail?.httpStatus;
        },
      },
      engine,
    );

    player.attach();
    video.dispatchEvent(new Event('playing'));
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    await waitFor(() => errorStatus !== undefined, 2000);
    assert.equal(errorStatus, 404);
    assert.equal(ms.ended, false, 'in-range 404 must NEVER call mediaSource.endOfStream()');
    assert.equal(audioAborted, true, 'healthy sibling track must be aborted when required track hits in-range 404');
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('G6: ManagedMediaSource endstreaming/startstreaming restarts track from contiguous end when Safari evicts buffered tail', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-mms-restart';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(42));
    }
    if (urlStr.includes('from_ms=')) {
      const m = /from_ms=(\d+)/.exec(urlStr);
      const idx = Math.floor(Number(m![1]) / 4000);
      return makeStreamResponse(makeCmafFragment(0x60 + idx), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': String(idx),
        'X-Goby-Seg-Count': '3',
        'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
      });
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const idx = Number(match![1]);
    return makeStreamResponse(makeCmafFragment(0x60 + idx), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(idx),
      'X-Goby-Seg-Count': '3',
      'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    let createdMs: MockMediaSource | null = null;
    class ManagedMock extends MockMediaSource {
      streaming = true;
      constructor() {
        super();
        createdMs = this;
      }
    }
    const engine: DetectedMseEngine = {
      kind: 'managed',
      ctor: ManagedMock as unknown as typeof MediaSource,
    };
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 12_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/42/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/42/video/seg/{index}.m4s?ticket=t',
        seek_url_template: '/media/v1/assets/42/video/seg/at.m4s?from_ms={ms}&ticket=t',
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
    createdMs!.triggerSourceOpen();
    await waitFor(() => createdMs!.ended, 2000);

    const sb = createdMs!.sourceBuffers[0]!;
    const countBeforeEvict = requestedUrls.length;
    // Safari MMS fires endstreaming and silently evicts [4, 12) while video is at t=1s.
    createdMs!.dispatchEvent(new Event('endstreaming'));
    sb.ranges = [[0, 4]];
    video.currentTime = 1.0;

    // Later Safari MMS fires startstreaming -> player must re-pull from 4.0s (4000ms) back to EOS!
    createdMs!.dispatchEvent(new Event('startstreaming'));
    await waitFor(() => requestedUrls.length > countBeforeEvict && createdMs!.ended, 2000);
    const afterUrls = requestedUrls.slice(countBeforeEvict);
    assert.ok(
      afterUrls.some((u) => u.includes('from_ms=4000') || u.includes('/seg/1.m4s')),
      `expected MMS restart to resume from 4.0s, got ${JSON.stringify(afterUrls)}`,
    );
    assert.equal(
      afterUrls.some((u) => u.includes('/seg/0.m4s')),
      false,
      'MMS restart should not re-fetch seg 0 when [0, 4] is still buffered',
    );
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('G2 short-tail seek on 8100ms fixed-grid stream resolves via seek_url_template or learned X-Goby-Seg-Count without 404', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-short-tail';
  URL.revokeObjectURL = () => undefined;

  // Test without seek_url_template: after seg 0 teaches X-Goby-Seg-Count=2 for 8100ms,
  // seeking to 8.05s must clamp to seg 1 instead of requesting nonexistent seg 2.
  const requestedUrls: string[] = [];
  let errorMsg: string | null = null;
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(43));
    }
    const match = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const idx = Number(match![1]);
    if (idx >= 2) {
      return new Response('past short tail', { status: 404 });
    }
    return makeStreamResponse(makeCmafFragment(0x70 + idx), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': String(idx),
      'X-Goby-Seg-Count': '2',
      'X-Goby-Seg-End-MS': idx === 0 ? '4000' : '8100',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8100,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/43/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/43/video/seg/{index}.m4s?ticket=t',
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
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => ms.ended, 2000);

    // Clear buffer and seek into the merged 100ms tail (8.05s).
    ms.sourceBuffers[0]!.ranges = [];
    const beforeSeek = requestedUrls.length;
    video.currentTime = 8.05;
    video.dispatchEvent(new Event('seeking'));

    await waitFor(() => requestedUrls.length > beforeSeek && ms.ended, 2000);
    assert.equal(errorMsg, null);
    assert.equal(
      requestedUrls.some((u) => u.includes('/seg/2.m4s')),
      false,
      `short-tail 8100ms seek must not request seg/2.m4s, got ${JSON.stringify(requestedUrls)}`,
    );
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('Timeline mapping: preroll_ms and signed timestamp_offset_ms map element duration, initial seek, logical pump fromMs, and SourceBuffer constraints', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-timeline';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(44));
    }
    return makeStreamResponse(makeCmafFragment(0x80), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
      'X-Goby-Seg-End-MS': '5500',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    let createdMs: MockMediaSource | null = null;
    class TimelineMockSB extends MockSourceBuffer {
      timestampOffset = 0;
      appendWindowStart = 0;
      appendWindowEnd = Number.POSITIVE_INFINITY;
      override abort(): void {
        this.appendWindowStart = 0;
        this.appendWindowEnd = Number.POSITIVE_INFINITY;
      }
    }
    let createdSb: TimelineMockSB | null = null;
    class TimelineMockMS extends MockMediaSource {
      constructor() {
        super();
        createdMs = this;
      }
      override addSourceBuffer(): SourceBuffer {
        const sb = new TimelineMockSB();
        sb.onMutate = () => {
          if (this.readyState === 'ended') {
            this.readyState = 'open';
            this.ended = false;
          }
        };
        createdSb = sb;
        this.sourceBuffers.push(sb);
        return sb as unknown as SourceBuffer;
      }
    }

    // Window [5, 10.5) anchored at 4s -> logical duration 5500ms, preroll_ms 1000ms, timestamp_offset_ms -4000ms.
    const manifest = {
      duration_ms: 5500,
      grid_duration_ms: 4000,
      preroll_ms: 1000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/44/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/44/video/seg/{index}.m4s?ticket=t',
        seek_url_template: '/media/v1/assets/44/video/seg/at.m4s?from_ms={ms}&ticket=t',
        timestamp_offset_ms: -4000,
      },
    } as NativeStreamManifestDTO;

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        startSec: 2.0, // Logical start U = 2.0s -> element M = 3.0s, prefetch & initial pull from_ms = 2000!
      },
      {
        kind: 'standard',
        ctor: TimelineMockMS as unknown as typeof MediaSource,
      },
    );

    player.attach();
    // Prefetch must use logical time 2000ms (NOT 3000ms)!
    assert.ok(
      requestedUrls.some((u) => u.includes('at.m4s?from_ms=2000')),
      `prefetch must use logical from_ms=2000, got ${JSON.stringify(requestedUrls)}`,
    );

    createdMs!.triggerSourceOpen();
    await waitFor(() => createdMs!.ended, 2000);

    // Element duration = logical 5.5s + preroll 1.0s = 6.5s.
    assert.equal(createdMs!.duration, 6.5);
    // Initial element currentTime = startSec (2.0s) + lead (1.0s) = 3.0s.
    assert.equal(video.currentTime, 3.0);
    // SourceBuffer timestampOffset = -4.0s and appendWindowEnd = 6.5s restored after abort.
    assert.equal(createdSb!.timestampOffset, -4);
    assert.equal(createdSb!.appendWindowEnd, 6.5);

    // Unbuffered seek on element clock to M = 4.5s -> logical U = 3.5s -> from_ms=3500!
    createdSb!.ranges = [];
    const beforeSeek = requestedUrls.length;
    video.currentTime = 4.5;
    video.dispatchEvent(new Event('seeking'));
    await waitFor(() => requestedUrls.length > beforeSeek && createdMs!.ended, 2000);
    assert.ok(
      requestedUrls.slice(beforeSeek).some((u) => u.includes('at.m4s?from_ms=3500')),
      `element seek M=4.5s must query logical from_ms=3500, got ${JSON.stringify(requestedUrls.slice(beforeSeek))}`,
    );
    assert.equal(createdSb!.timestampOffset, -4);
    assert.equal(createdSb!.appendWindowEnd, 6.5);

    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('Timeline mapping with startSec=0 starts element at preroll lead and updates timestampOffset on variant switch', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-timeline-switch';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(45));
    }
    return makeStreamResponse(makeCmafFragment(0x81), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
      'X-Goby-Seg-End-MS': '5500',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    let createdMs: MockMediaSource | null = null;
    class SwitchMockSB extends MockSourceBuffer {
      timestampOffset = 0;
      appendWindowStart = 0;
      appendWindowEnd = Number.POSITIVE_INFINITY;
      changeTypeCalls: string[] = [];
      override abort(): void {
        this.appendWindowStart = 0;
        this.appendWindowEnd = Number.POSITIVE_INFINITY;
      }
      changeType(mime: string): void {
        this.changeTypeCalls.push(mime);
      }
    }
    let createdSb: SwitchMockSB | null = null;
    class SwitchMockMS extends MockMediaSource {
      constructor() {
        super();
        createdMs = this;
      }
      override addSourceBuffer(): SourceBuffer {
        const sb = new SwitchMockSB();
        sb.onMutate = () => {
          if (this.readyState === 'ended') {
            this.readyState = 'open';
            this.ended = false;
          }
        };
        createdSb = sb;
        this.sourceBuffers.push(sb);
        return sb as unknown as SourceBuffer;
      }
    }

    const manifest = {
      duration_ms: 5500,
      grid_duration_ms: 4000,
      preroll_ms: 1000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/45/remux/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/45/remux/seg/{index}.m4s?ticket=t',
        seek_url_template: '/media/v1/assets/45/remux/seg/at.m4s?from_ms={ms}&ticket=t',
        timestamp_offset_ms: -4000,
      },
      video_variants: [
        {
          id: 'remux',
          label: 'Original',
          width: 1920,
          height: 1080,
          bitrate_bps: 8_000_000,
          codec: 'avc1.640028',
          init_url: '/media/v1/assets/45/remux/init.mp4?ticket=t',
          segment_url_template: '/media/v1/assets/45/remux/seg/{index}.m4s?ticket=t',
          seek_url_template: '/media/v1/assets/45/remux/seg/at.m4s?from_ms={ms}&ticket=t',
          timestamp_offset_ms: -4000,
        },
        {
          id: '720p',
          label: '720p',
          width: 1280,
          height: 720,
          bitrate_bps: 3_000_000,
          codec: 'hvc1.1.6.L120.B0',
          init_url: '/media/v1/assets/45/720p/init.mp4?ticket=t',
          segment_url_template: '/media/v1/assets/45/720p/seg/{index}.m4s?ticket=t',
          seek_url_template: '/media/v1/assets/45/720p/seg/at.m4s?from_ms={ms}&ticket=t',
          timestamp_offset_ms: 1000,
        },
      ],
    } as NativeStreamManifestDTO;

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        startSec: 0,
      },
      {
        kind: 'standard',
        ctor: SwitchMockMS as unknown as typeof MediaSource,
      },
    );

    player.attach();
    // Prefetch at logical startSec=0 uses seg/0.m4s (not from_ms=1000).
    assert.ok(
      requestedUrls.some((u) => u.includes('/remux/seg/0.m4s')),
      `expected logical seg/0.m4s prefetch, got ${JSON.stringify(requestedUrls)}`,
    );

    createdMs!.triggerSourceOpen();
    await waitFor(() => createdMs!.ended, 2000);
    assert.equal(video.currentTime, 1.0, 'element currentTime must start at preroll leadSec (1.0s)');
    assert.equal(createdSb!.timestampOffset, -4);
    assert.equal(createdSb!.appendWindowEnd, 6.5);

    // Switch to rebased 720p variant (+1000ms offset) while at element time M = 2.5s (logical U = 1.5s).
    video.currentTime = 2.5;
    const beforeSwitch = requestedUrls.length;
    assert.equal(player.selectVideoVariant('720p'), true);
    await waitFor(() => requestedUrls.length > beforeSwitch && createdMs!.ended, 2000);

    assert.ok(
      requestedUrls.slice(beforeSwitch).some((u) => u.includes('/720p/seg/at.m4s?from_ms=1500')),
      `variant switch at M=2.5s must pull logical from_ms=1500, got ${JSON.stringify(requestedUrls.slice(beforeSwitch))}`,
    );
    assert.equal(createdSb!.timestampOffset, 1);
    assert.equal(createdSb!.appendWindowEnd, 6.5);
    assert.deepEqual(createdSb!.changeTypeCalls, ['video/mp4; codecs="hvc1.1.6.L120.B0"']);

    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('E9 sibling isolation: buffered seek resumes only orphaned video lane without restarting healthy audio lane', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-e9-sibling';
  URL.revokeObjectURL = () => undefined;

  const videoUrls: string[] = [];
  const audioUrls: string[] = [];
  let releaseAudioSeg1!: () => void;
  let audioSeg1Held = false;
  let audioAborted = false;

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(46));
    }
    if (urlStr.includes('/audio/')) {
      audioUrls.push(urlStr);
      if (urlStr.includes('/seg/0.m4s')) {
        return makeStreamResponse(makeCmafFragment(0x90), {
          'X-Goby-Cache': 'HIT',
          'X-Goby-Seg-Index': '0',
          'X-Goby-Seg-Count': '2',
          'X-Goby-Seg-End-MS': '4000',
        });
      }
      audioSeg1Held = true;
      await new Promise<void>((resolve, reject) => {
        releaseAudioSeg1 = resolve;
        init?.signal?.addEventListener('abort', () => {
          audioAborted = true;
          reject(new DOMException('Aborted', 'AbortError'));
        });
      });
      return makeStreamResponse(makeCmafFragment(0x91), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': '1',
        'X-Goby-Seg-Count': '2',
        'X-Goby-Seg-End-MS': '8000',
      });
    }

    videoUrls.push(urlStr);
    if (urlStr.includes('/seg/0.m4s')) {
      return makeStreamResponse(makeCmafFragment(0x92), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '2',
        'X-Goby-Seg-End-MS': '4000',
      });
    }
    if (urlStr.includes('from_ms=4000')) {
      return makeStreamResponse(makeCmafFragment(0x93), {
        'X-Goby-Cache': 'HIT',
        'X-Goby-Seg-Index': '1',
        'X-Goby-Seg-Count': '2',
        'X-Goby-Seg-End-MS': '8000',
      });
    }
    return makeStreamResponse(makeCmafFragment(0x93), {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '1',
      'X-Goby-Seg-Count': '2',
      'X-Goby-Seg-End-MS': '8000',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/46/video/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/46/video/seg/{index}.m4s?ticket=t',
        seek_url_template: '/media/v1/assets/46/video/seg/at.m4s?from_ms={ms}&ticket=t',
      },
      audio: {
        codec: 'mp4a.40.2',
        init_url: '/media/v1/assets/46/audio/init.mp4?ticket=t',
        segment_url_template: '/media/v1/assets/46/audio/seg/{index}.m4s?ticket=t',
        seek_url_template: '/media/v1/assets/46/audio/seg/at.m4s?from_ms={ms}&ticket=t',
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
    await waitFor(() => audioSeg1Held && videoUrls.length >= 2, 2000);

    // Video finished seg 0 + seg 1 (eosReceived=true) and then had [4, 8) evicted leaving [0, 4).
    // Audio is still actively pulling seg 1 aligned at 4.0s with [0, 4) buffered.
    const videoSb = ms.sourceBuffers[0]!;
    const audioSb = ms.sourceBuffers[1]!;
    videoSb.ranges = [[0, 4]];
    audioSb.ranges = [[0, 4]];

    const videoCountBefore = videoUrls.length;
    const audioCountBefore = audioUrls.length;
    video.currentTime = 1.5;
    video.dispatchEvent(new Event('seeking'));

    await waitFor(() => videoUrls.length > videoCountBefore, 2000);
    assert.equal(audioAborted, false, 'healthy aligned audio sibling must NOT be aborted');
    assert.equal(audioUrls.length, audioCountBefore, 'healthy audio sibling must NOT re-fetch');
    assert.ok(
      videoUrls.slice(videoCountBefore).some((u) => u.includes('from_ms=4000')),
      `orphaned video lane must resume at 4.0s, got ${JSON.stringify(videoUrls.slice(videoCountBefore))}`,
    );

    releaseAudioSeg1();
    await waitFor(() => ms.ended, 2000);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('FIFO dispatch queue prevents re-entrant VERIFY_BUFFERED_SUPPLY from corrupting pending track switch epoch', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;

  URL.createObjectURL = () => 'blob:mock-fifo-dispatch';
  URL.revokeObjectURL = () => undefined;

  const requestedUrls: string[] = [];
  let releaseUnbufferedVideo: (() => void) | null = null;
  let releaseUnbufferedAudio: (() => void) | null = null;
  const variantEvents: string[] = [];
  const audioEvents: number[] = [];

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(urlStr.includes('/720p/') ? 2 : 1));
    }
    // Hold the unbuffered seek at 100s (seg 25) so FSM remains in phase='seeking'.
    if (urlStr.includes('/seg/25.m4s') || urlStr.includes('from_ms=100000')) {
      await new Promise<void>((resolve, reject) => {
        if (urlStr.includes('/video/')) releaseUnbufferedVideo = resolve;
        else releaseUnbufferedAudio = resolve;
        init?.signal?.addEventListener('abort', () =>
          reject(new DOMException('Aborted', 'AbortError')),
        );
      });
    }
    const segMatch = /\/seg\/(\d+)\.m4s/.exec(urlStr);
    const fromMatch = /from_ms=(\d+)/.exec(urlStr);
    const idx = segMatch ? Number(segMatch[1]) : fromMatch ? Math.floor(Number(fromMatch[1]) / 4000) : 0;
    return makeStreamResponse(makeCmafFragment(idx), {
      'X-Goby-Seg-Index': String(idx),
      'X-Goby-Seg-Count': '3',
      'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 120_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/9/video/1080p/init.mp4',
        segment_url_template: '/media/v1/assets/9/video/1080p/seg/{index}.m4s',
        seek_url_template: '/media/v1/assets/9/video/1080p/seg/at.m4s?from_ms={ms}',
      },
      video_variants: [
        {
          id: '1080p',
          label: '1080p',
          width: 1920,
          height: 1080,
          bitrate_bps: 8_000_000,
          codec: 'avc1.640028',
          init_url: '/media/v1/assets/9/video/1080p/init.mp4',
          segment_url_template: '/media/v1/assets/9/video/1080p/seg/{index}.m4s',
          seek_url_template: '/media/v1/assets/9/video/1080p/seg/at.m4s?from_ms={ms}',
        },
        {
          id: '720p',
          label: '720p',
          width: 1280,
          height: 720,
          bitrate_bps: 4_000_000,
          codec: 'avc1.640028',
          init_url: '/media/v1/assets/9/video/720p/init.mp4',
          segment_url_template: '/media/v1/assets/9/video/720p/seg/{index}.m4s',
          seek_url_template: '/media/v1/assets/9/video/720p/seg/at.m4s?from_ms={ms}',
        },
      ],
      audio: {
        codec: 'mp4a.40.2',
        init_url: '/media/v1/assets/9/audio-1/init.mp4',
        segment_url_template: '/media/v1/assets/9/audio-1/seg/{index}.m4s',
        seek_url_template: '/media/v1/assets/9/audio-1/seg/at.m4s?from_ms={ms}',
      },
      audio_tracks: [
        {
          index: 1,
          codec: 'mp4a.40.2',
          channels: 2,
          is_default: true,
          init_url: '/media/v1/assets/9/audio-1/init.mp4',
          segment_url_template: '/media/v1/assets/9/audio-1/seg/{index}.m4s',
          seek_url_template: '/media/v1/assets/9/audio-1/seg/at.m4s?from_ms={ms}',
        },
        {
          index: 2,
          codec: 'mp4a.40.2',
          channels: 2,
          is_default: false,
          init_url: '/media/v1/assets/9/audio-2/init.mp4',
          segment_url_template: '/media/v1/assets/9/audio-2/seg/{index}.m4s',
          seek_url_template: '/media/v1/assets/9/audio-2/seg/at.m4s?from_ms={ms}',
        },
      ],
    };

    let player!: NativeMediaFramePlayer;
    player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        rapidSeekDebounceMs: 25,
        onVideoVariantChanged: (variant) => {
          variantEvents.push(variant.id);
          // Re-entrant dispatch from inside effect callback must queue cleanly via FIFO.
          if (variant.id === '720p') {
            player.selectAudioTrack(2);
          }
        },
        onAudioTrackChanged: (track) => {
          audioEvents.push(track.index);
        },
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();

    // Wait for initial 3 segments (0..12s) to finish pumping and mark [0, 4] buffered.
    await waitFor(() => ms.ended, 2000);
    const videoSb = ms.sourceBuffers[0]!;
    const audioSb = ms.sourceBuffers[1]!;
    videoSb.ranges = [[0, 4]];
    audioSb.ranges = [[0, 4]];

    // 1. Trigger unbuffered seek to 100s -> enters phase='seeking' and starts seg 25 pumps.
    video.currentTime = 100;
    video.dispatchEvent(new Event('seeking'));
    await waitFor(() => Boolean(releaseUnbufferedVideo && releaseUnbufferedAudio), 2000);

    // 2. While still seeking, request a video variant switch to 720p -> queued as pendingVideoVariantIdx=1.
    assert.equal(player.selectVideoVariant('720p'), true);

    // 3. Seek back into buffered range [0, 4]: emits VERIFY_BUFFERED_SUPPLY + ABORT_ACTIVE_PUMPS
    //    + START_TRACK_PUMP('video', mode='switch', variantIdx=1) + NOTIFY_VIDEO_VARIANT_CHANGED.
    //    Before FIFO dispatch queue, VERIFY_BUFFERED_SUPPLY re-entrantly bumped epoch mid-loop
    //    and caused START_TRACK_PUMP for 720p to be silently dropped!
    video.currentTime = 1.5;
    video.dispatchEvent(new Event('seeking'));

    // Both the 720p video switch AND the re-entrantly queued audio-2 track switch must execute and finish!
    await waitFor(
      () =>
        requestedUrls.some((u) => u.includes('/video/720p/init.mp4')) &&
        requestedUrls.some((u) => u.includes('/audio-2/init.mp4')),
      2000,
    );
    assert.ok(variantEvents.includes('720p'));
    assert.ok(audioEvents.includes(2));
    assert.equal(player.getActiveVideoVariantIndex(), 1);
    assert.equal(player.getActiveAudioTrackIndex(), 2);

    await waitFor(() => ms.ended, 2000);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('selectAudioTrack during opening phase rejects cross-pipeline wasm_raw<->CMAF and incompatible CMAF codec switches', () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-opening-switch';
  URL.revokeObjectURL = () => {};
  globalThis.fetch = (async () => new Response(new Uint8Array(0), { status: 200 })) as typeof fetch;

  const { engine } = makeEngine();
  const video = new MockVideoElement();

  try {
    // Case 1: Opening with a wasm_raw track rejects hot-switch to CMAF, allows compatible wasm_raw.
    const wasmManifest: NativeStreamManifestDTO = {
      duration_ms: 12000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/10/video/init.mp4',
        segment_url_template: '/media/v1/assets/10/video/seg/{index}.m4s',
      },
      audio: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/assets/10/raw-1/seg/{index}.gbra',
        wasm_raw: true,
        channels: 6,
      },
      audio_tracks: [
        {
          index: 1,
          codec: 'fLaC',
          channels: 6,
          is_default: true,
          wasm_raw: true,
          init_url: '',
          segment_url_template: '/media/v1/assets/10/raw-1/seg/{index}.gbra',
        },
        {
          index: 2,
          codec: 'mp4a.40.2',
          channels: 2,
          is_default: false,
          init_url: '/media/v1/assets/10/aac-2/init.mp4',
          segment_url_template: '/media/v1/assets/10/aac-2/seg/{index}.m4s',
        },
        {
          index: 3,
          codec: 'fLaC',
          channels: 2,
          is_default: false,
          wasm_raw: true,
          init_url: '',
          segment_url_template: '/media/v1/assets/10/raw-3/seg/{index}.gbra',
        },
      ],
    };

    const wasmPlayer = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest: wasmManifest,
        resolveUrl: (p) => `http://localhost${p}`,
        initialAudioTrackIdx: 1,
        wasmAudioDecoder: {
          prewarm() {},
          async transcode() {
            return {};
          },
          reset() {},
          destroy() {},
        },
      },
      engine,
    );
    wasmPlayer.attach(); // stays in phase === 'opening' before sourceopen
    assert.equal(
      wasmPlayer.selectAudioTrack(2),
      false,
      'wasm_raw -> CMAF hot-switch during opening must return false so caller renegotiates',
    );
    assert.equal(
      wasmPlayer.selectAudioTrack(3),
      true,
      'wasm_raw -> wasm_raw hot-switch during opening remains allowed',
    );
    wasmPlayer.destroy();

    // Case 2: Opening with CMAF AAC rejects CMAF->wasm_raw and incompatible CMAF codec when changeType is absent.
    const prevSourceBuffer = (globalThis as { SourceBuffer?: unknown }).SourceBuffer;
    (globalThis as { SourceBuffer?: unknown }).SourceBuffer = undefined;
    try {
      const cmafManifest: NativeStreamManifestDTO = {
        duration_ms: 12000,
        grid_duration_ms: 4000,
        video: {
          codec: 'avc1.640028',
          init_url: '/media/v1/assets/11/video/init.mp4',
          segment_url_template: '/media/v1/assets/11/video/seg/{index}.m4s',
        },
        audio: {
          codec: 'mp4a.40.2',
          init_url: '/media/v1/assets/11/aac-1/init.mp4',
          segment_url_template: '/media/v1/assets/11/aac-1/seg/{index}.m4s',
        },
        audio_tracks: [
          {
            index: 1,
            codec: 'mp4a.40.2',
            channels: 2,
            is_default: true,
            init_url: '/media/v1/assets/11/aac-1/init.mp4',
            segment_url_template: '/media/v1/assets/11/aac-1/seg/{index}.m4s',
          },
          {
            index: 2,
            codec: 'opus',
            channels: 2,
            is_default: false,
            init_url: '/media/v1/assets/11/opus-2/init.mp4',
            segment_url_template: '/media/v1/assets/11/opus-2/seg/{index}.m4s',
          },
          {
            index: 3,
            codec: 'fLaC',
            channels: 6,
            is_default: false,
            wasm_raw: true,
            init_url: '',
            segment_url_template: '/media/v1/assets/11/raw-3/seg/{index}.gbra',
          },
          {
            index: 4,
            codec: 'mp4a.40.2',
            channels: 2,
            is_default: false,
            init_url: '/media/v1/assets/11/aac-4/init.mp4',
            segment_url_template: '/media/v1/assets/11/aac-4/seg/{index}.m4s',
          },
        ],
      };

      const cmafPlayer = new NativeMediaFramePlayer(
        {
          video: video as unknown as HTMLVideoElement,
          manifest: cmafManifest,
          resolveUrl: (p) => `http://localhost${p}`,
          initialAudioTrackIdx: 1,
        },
        engine,
      );
      cmafPlayer.attach();
      assert.equal(
        cmafPlayer.selectAudioTrack(3),
        false,
        'CMAF -> wasm_raw hot-switch during opening must return false',
      );
      assert.equal(
        cmafPlayer.selectAudioTrack(2),
        false,
        'CMAF AAC -> Opus during opening without SourceBuffer.changeType must return false',
      );
      assert.equal(
        cmafPlayer.selectAudioTrack(4),
        true,
        'same-codec CMAF AAC -> AAC during opening remains hot-switchable',
      );
      cmafPlayer.destroy();
    } finally {
      if (prevSourceBuffer === undefined) {
        delete (globalThis as { SourceBuffer?: unknown }).SourceBuffer;
      } else {
        (globalThis as { SourceBuffer?: unknown }).SourceBuffer = prevSourceBuffer;
      }
    }
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('ensureBufferedSupply does not falsely abort healthy pump when fragments are queued in SourceBufferQueue', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-pending-supply';
  URL.revokeObjectURL = () => {};

  const requestedUrls: string[] = [];
  let seg2Aborted = false;
  let releaseSeg2!: () => void;
  let seg2Started!: () => void;
  const seg2StartedP = new Promise<void>((r) => {
    seg2Started = r;
  });

  // Custom SourceBuffer whose appendBuffer for seg 1 stays `updating = true` until released manually.
  class HoldingMockSB extends MockSourceBuffer {
    holdNextAppend = false;
    private releaseHold: (() => void) | null = null;
    override appendBuffer(data: BufferSource): void {
      this.onMutate?.();
      const ab =
        data instanceof ArrayBuffer
          ? data
          : (data.buffer.slice(data.byteOffset, data.byteOffset + data.byteLength) as ArrayBuffer);
      this.appendedChunks.push(ab);
      this.updating = true;
      if (this.holdNextAppend) {
        this.holdNextAppend = false;
        this.releaseHold = () => {
          this.updating = false;
          this.dispatchEvent(new Event('updateend'));
        };
        return;
      }
      queueMicrotask(() => {
        this.updating = false;
        this.dispatchEvent(new Event('updateend'));
      });
    }
    finishHeld(): void {
      const fn = this.releaseHold;
      this.releaseHold = null;
      fn?.();
    }
  }

  let heldSb: HoldingMockSB | null = null;
  let createdMs: MockMediaSource | null = null;
  class HoldingMS extends MockMediaSource {
    constructor() {
      super();
      createdMs = this;
    }
    override addSourceBuffer(): SourceBuffer {
      const sb = new HoldingMockSB();
      sb.onMutate = () => {
        if (this.readyState === 'ended') {
          this.readyState = 'open';
          this.ended = false;
        }
      };
      heldSb = sb;
      this.sourceBuffers.push(sb);
      return sb as unknown as SourceBuffer;
    }
  }

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(70));
    }
    if (urlStr.includes('/seg/0.m4s')) {
      return makeStreamResponse(makeCmafFragment(0x70), {
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '3',
        'X-Goby-Seg-End-MS': '4000',
      });
    }
    if (urlStr.includes('/seg/1.m4s')) {
      // Hold SourceBuffer updating on seg 1 so SourceBuffer.buffered stays [0, 4] while seg 1 [4, 8] is pending.
      if (heldSb) {
        heldSb.ranges = [[0, 4]];
        heldSb.holdNextAppend = true;
      }
      return makeStreamResponse(makeCmafFragment(0x71), {
        'X-Goby-Seg-Index': '1',
        'X-Goby-Seg-Count': '3',
        'X-Goby-Seg-End-MS': '8000',
      });
    }
    seg2Started();
    await new Promise<void>((resolve, reject) => {
      releaseSeg2 = resolve;
      init?.signal?.addEventListener('abort', () => {
        seg2Aborted = true;
        reject(new DOMException('Aborted', 'AbortError'));
      });
    });
    return makeStreamResponse(makeCmafFragment(0x72), {
      'X-Goby-Seg-Index': '2',
      'X-Goby-Seg-Count': '3',
      'X-Goby-Seg-End-MS': '12000',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest: {
          duration_ms: 12_000,
          grid_duration_ms: 4000,
          video: {
            codec: 'avc1.640028',
            init_url: '/media/v1/assets/70/video/init.mp4',
            segment_url_template: '/media/v1/assets/70/video/seg/{index}.m4s',
            seek_url_template: '/media/v1/assets/70/video/seg/at.m4s?from_ms={ms}',
          },
        },
        resolveUrl: (p) => `http://localhost${p}`,
      },
      { kind: 'standard', ctor: HoldingMS as unknown as typeof MediaSource },
    );

    player.attach();
    createdMs!.triggerSourceOpen();
    await seg2StartedP;

    // Right now: buffered=[0, 4], seg 1 [4, 8] is pending in SourceBufferQueue, supplyCursorSec=8.0, seg 2 in flight.
    // A buffered seek to 1.5s triggers ensureBufferedSupply(1.5): MUST NOT falsely abort seg 2 or refetch seg 1!
    const countBefore = requestedUrls.length;
    video.currentTime = 1.5;
    video.dispatchEvent(new Event('seeking'));
    await new Promise((r) => setTimeout(r, 20));

    assert.equal(seg2Aborted, false, 'healthy pump with queued SourceBuffer fragment must NEVER be aborted');
    assert.equal(requestedUrls.length, countBefore, 'must not issue redundant resume fetch');

    heldSb!.ranges = [[0, 8]];
    heldSb!.finishHeld();
    releaseSeg2();
    await waitFor(() => createdMs!.ended, 2000);
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('resumeTrackPipeline snaps slightly-short span.end to recorded segment boundary so earlier island does not re-download seg 0', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-resume-boundary';
  URL.revokeObjectURL = () => {};

  const requestedUrls: string[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(71));
    }
    if (urlStr.includes('from_ms=')) {
      const ms = Number(/from_ms=(\d+)/.exec(urlStr)![1]);
      const idx = Math.floor(ms / 4000);
      return makeStreamResponse(makeCmafFragment(0x80 + idx), {
        'X-Goby-Seg-Index': String(idx),
        'X-Goby-Seg-Count': '3',
        'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
      });
    }
    const idx = Number(/\/seg\/(\d+)\.m4s/.exec(urlStr)![1]);
    return makeStreamResponse(makeCmafFragment(0x80 + idx), {
      'X-Goby-Seg-Index': String(idx),
      'X-Goby-Seg-Count': '3',
      'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest: {
          duration_ms: 12_000,
          grid_duration_ms: 4000,
          video: {
            codec: 'avc1.640028',
            init_url: '/media/v1/assets/71/video/init.mp4',
            segment_url_template: '/media/v1/assets/71/video/seg/{index}.m4s',
            seek_url_template: '/media/v1/assets/71/video/seg/at.m4s?from_ms={ms}',
          },
        },
        resolveUrl: (p) => `http://localhost${p}`,
      },
      engine,
    );

    player.attach();
    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => ms.ended, 2000);

    // Simulate an earlier buffered island whose MSE buffered.end rounded 33ms short (3.967s vs 4.000s)
    // after lastCompletedSegEndMs already moved on to 12000ms.
    const sb = ms.sourceBuffers[0]!;
    sb.ranges = [[0, 3.967]];
    const countBefore = requestedUrls.length;
    video.currentTime = 1.0;
    video.dispatchEvent(new Event('seeking'));

    await waitFor(() => requestedUrls.length > countBefore && ms.ended, 2000);
    const resumeUrls = requestedUrls.slice(countBefore);
    assert.ok(
      resumeUrls.some((u) => u.includes('from_ms=4000')),
      `expected slightly-short 3.967s island to snap to recorded 4000ms boundary, got ${JSON.stringify(resumeUrls)}`,
    );
    assert.equal(
      resumeUrls.some((u) => u.includes('from_ms=3967')),
      false,
      'must not query from_ms=3967 inside already-buffered seg 0',
    );
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});

test('swapping audio track during opening phase aborts abandoned old track prefetches in MediaTransport', async () => {
  const origFetch = globalThis.fetch;
  const origCreateObjectURL = URL.createObjectURL;
  const origRevokeObjectURL = URL.revokeObjectURL;
  URL.createObjectURL = () => 'blob:mock-abort-prefetch';
  URL.revokeObjectURL = () => {};

  const abortedUrls: string[] = [];
  const requestedUrls: string[] = [];

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const urlStr = String(input);
    requestedUrls.push(urlStr);
    if (urlStr.includes('/audio-1/')) {
      return await new Promise<Response>((_res, rej) => {
        init?.signal?.addEventListener('abort', () => {
          abortedUrls.push(urlStr);
          rej(new DOMException('Aborted', 'AbortError'));
        });
      });
    }
    if (urlStr.includes('/init.mp4')) {
      return makeStreamResponse(makeInitSegment(72));
    }
    return makeStreamResponse(makeCmafFragment(0x72), {
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
      'X-Goby-Seg-End-MS': '4000',
    });
  }) as typeof fetch;

  try {
    const video = new MockVideoElement();
    const { engine, getMediaSource } = makeEngine();
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 4000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.640028',
        init_url: '/media/v1/assets/72/video/init.mp4',
        segment_url_template: '/media/v1/assets/72/video/seg/{index}.m4s',
      },
      audio: {
        codec: 'mp4a.40.2',
        init_url: '/media/v1/assets/72/audio-1/init.mp4',
        segment_url_template: '/media/v1/assets/72/audio-1/seg/{index}.m4s',
      },
      audio_tracks: [
        {
          index: 1,
          codec: 'mp4a.40.2',
          channels: 2,
          is_default: true,
          init_url: '/media/v1/assets/72/audio-1/init.mp4',
          segment_url_template: '/media/v1/assets/72/audio-1/seg/{index}.m4s',
        },
        {
          index: 2,
          codec: 'mp4a.40.2',
          channels: 2,
          is_default: false,
          init_url: '/media/v1/assets/72/audio-2/init.mp4',
          segment_url_template: '/media/v1/assets/72/audio-2/seg/{index}.m4s',
        },
      ],
    };

    const player = new NativeMediaFramePlayer(
      {
        video: video as unknown as HTMLVideoElement,
        manifest,
        resolveUrl: (p) => `http://localhost${p}`,
        initialAudioTrackIdx: 1,
      },
      engine,
    );

    player.attach(); // prefetches video + audio-1 init.mp4 and seg/0.m4s
    assert.ok(requestedUrls.some((u) => u.includes('/audio-1/init.mp4')));
    assert.ok(requestedUrls.some((u) => u.includes('/audio-1/seg/0.m4s')));

    // Swap to audio-2 BEFORE sourceopen -> audio-1 prefetches must abort immediately!
    assert.equal(player.selectAudioTrack(2), true);
    assert.ok(
      abortedUrls.some((u) => u.includes('/audio-1/init.mp4')),
      `expected abandoned audio-1 init.mp4 prefetch to abort, got ${JSON.stringify(abortedUrls)}`,
    );
    assert.ok(
      abortedUrls.some((u) => u.includes('/audio-1/seg/0.m4s')),
      `expected abandoned audio-1 seg/0.m4s prefetch to abort, got ${JSON.stringify(abortedUrls)}`,
    );

    const ms = getMediaSource();
    ms.triggerSourceOpen();
    await waitFor(() => ms.ended, 2000);
    assert.ok(requestedUrls.some((u) => u.includes('/audio-2/seg/0.m4s')));
    player.destroy();
  } finally {
    globalThis.fetch = origFetch;
    URL.createObjectURL = origCreateObjectURL;
    URL.revokeObjectURL = origRevokeObjectURL;
  }
});
