import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamTrackDTO } from '../../../../shared/nativeSdk.ts';
import {
  isNonRetryableHttpStatus,
  parseNonNegativeHeaderInt,
  parseSegmentResponseHeaders,
  pumpTrackSegments,
  SegmentFetchStore,
  type SegmentPumpSample,
} from './segmentPump.ts';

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

function makeInit(tag = 1): Uint8Array {
  return concatBytes(
    makeBox('ftyp', new Uint8Array([tag, 0, 0, 0])),
    makeBox('moov', new Uint8Array([tag])),
  );
}

function makeFrag(tag: number): Uint8Array {
  return concatBytes(
    makeBox('moof', new Uint8Array([tag])),
    makeBox('mdat', new Uint8Array([tag, 0xaa])),
  );
}

function makeChunkedResponse(chunks: Uint8Array[], headers: Record<string, string> = {}): Response {
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const c of chunks) controller.enqueue(c);
      controller.close();
    },
  });
  return new Response(stream, { status: 200, headers });
}

test('HTTP status classification and X-Goby-* header parsers handle valid and malformed inputs', () => {
  for (const s of [400, 401, 403, 404, 410, 422]) {
    assert.equal(isNonRetryableHttpStatus(s), true, `expected ${s} non-retryable`);
  }
  for (const s of [408, 429, 500, 502, 503, 504]) {
    assert.equal(isNonRetryableHttpStatus(s), false, `expected ${s} retryable`);
  }

  assert.equal(parseNonNegativeHeaderInt('0'), 0);
  assert.equal(parseNonNegativeHeaderInt(' 42 '), 42);
  assert.equal(parseNonNegativeHeaderInt('-1'), null);
  assert.equal(parseNonNegativeHeaderInt('1.5'), null);
  assert.equal(parseNonNegativeHeaderInt('abc'), null);
  assert.equal(parseNonNegativeHeaderInt(null), null);

  const meta = parseSegmentResponseHeaders(
    new Headers({
      'X-Goby-Cache': 'hit',
      'X-Goby-Seg-Index': '7',
      'X-Goby-Seg-Count': '12',
    }),
  );
  assert.deepEqual(meta, { cached: true, segIdx: 7, segCount: 12 });

  const miss = parseSegmentResponseHeaders(
    new Headers({ 'X-Goby-Cache': 'MISS' }),
  );
  assert.deepEqual(miss, { cached: false, segIdx: null, segCount: null });
});

test('SegmentFetchStore deduplicates prefetches, forwards AbortSignal, and aborts unconsumed entries', async () => {
  const origFetch = globalThis.fetch;
  const abortedUrls: string[] = [];
  let fetchCount = 0;

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    fetchCount += 1;
    if (url.includes('/slow')) {
      return await new Promise<Response>((_res, rej) => {
        init?.signal?.addEventListener('abort', () => {
          abortedUrls.push(url);
          rej(new DOMException('Aborted', 'AbortError'));
        });
      });
    }
    return new Response(new Uint8Array([1, 2, 3]), { status: 200 });
  }) as typeof fetch;

  try {
    const store = new SegmentFetchStore();
    store.prefetchInit('http://localhost/init.mp4');
    store.prefetchInit('http://localhost/init.mp4'); // deduped
    assert.equal(fetchCount, 1);

    const ac = new AbortController();
    const resp = await store.fetchInit('http://localhost/init.mp4', ac.signal);
    assert.equal(resp.status, 200);
    assert.equal(fetchCount, 1);

    // Forwarding caller abort to an in-flight prefetched segment.
    store.prefetchSegment('http://localhost/slow-1.m4s');
    const ac2 = new AbortController();
    const p = store.fetchSegment('http://localhost/slow-1.m4s', ac2.signal);
    ac2.abort();
    await assert.rejects(p, /Aborted/);
    assert.deepEqual(abortedUrls, ['http://localhost/slow-1.m4s']);

    // Unconsumed prefetch is aborted by abortAllPrefetches().
    store.prefetchSegment('http://localhost/slow-2.m4s');
    store.abortAllPrefetches();
    assert.deepEqual(abortedUrls, [
      'http://localhost/slow-1.m4s',
      'http://localhost/slow-2.m4s',
    ]);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpTrackSegments frames split CMAF chunks, reports X-Goby-Cache ABR samples, and stops on ABR switch', async () => {
  const origFetch = globalThis.fetch;
  const frag0 = makeFrag(1);
  const splitA = frag0.subarray(0, 7);
  const splitB = frag0.subarray(7);
  const requested: string[] = [];

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    requested.push(url);
    if (url.includes('/init.mp4')) {
      return makeChunkedResponse([makeInit(1)]);
    }
    return makeChunkedResponse([splitA, splitB], {
      'X-Goby-Cache': 'HIT',
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '4',
    });
  }) as typeof fetch;

  try {
    const store = new SegmentFetchStore();
    const appended: Array<{ bytes: number; isInit: boolean }> = [];
    const samples: SegmentPumpSample[] = [];
    let initSent = false;
    let eosCount = 0;

    const track: NativeStreamTrackDTO = {
      codec: 'avc1.640028',
      init_url: '/media/v1/init.mp4',
      segment_url_template: '/media/v1/seg/{index}.m4s',
    };

    await pumpTrackSegments({
      manifest: { duration_ms: 16_000, grid_duration_ms: 4000 },
      track,
      fromMs: 0,
      signal: new AbortController().signal,
      store,
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => initSent,
      markInitSent: () => {
        initSent = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: (data, isInit = false) => {
        appended.push({ bytes: data.byteLength, isInit });
      },
      getWasmAudioDecoder: () => {
        throw new Error('unexpected WASM call');
      },
      onSegmentSample: (sample) => {
        samples.push(sample);
        return true; // Simulate ABR triggering a variant switch after seg 0.
      },
      onEndOfStream: () => {
        eosCount += 1;
      },
      onFatalError: (r) => {
        assert.fail(`unexpected fatal error: ${r}`);
      },
    });

    assert.equal(requested.length, 2); // init + seg 0 only (stopped on ABR switch)
    assert.equal(appended.length, 2);
    assert.equal(appended[0]!.isInit, true);
    assert.equal(appended[1]!.isInit, false);
    assert.equal(samples.length, 1);
    assert.equal(samples[0]!.cached, true);
    assert.equal(samples[0]!.bytes, frag0.byteLength);
    assert.equal(eosCount, 0);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpTrackSegments handles 422 non-retryable error, past-the-end 404 EOS, and truncated CMAF retries', async () => {
  const origFetch = globalThis.fetch;

  try {
    // 1. HTTP 422 on segment fails immediately with httpStatus=422.
    let calls422 = 0;
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      calls422 += 1;
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(2)]);
      }
      return new Response('unprocessable', { status: 422 });
    }) as typeof fetch;

    const errors422: Array<{ reason: string; status?: number }> = [];
    let initSent1 = false;
    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 4000 },
      track: {
        codec: 'avc1.640028',
        init_url: '/media/v1/init.mp4',
        segment_url_template: '/media/v1/seg/{index}.m4s',
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => initSent1,
      markInitSent: () => {
        initSent1 = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => {
        throw new Error('unused');
      },
      onEndOfStream: () => assert.fail('unexpected EOS'),
      onFatalError: (reason, detail) => errors422.push({ reason, status: detail?.httpStatus }),
    });
    assert.equal(calls422, 2);
    assert.equal(errors422.length, 1);
    assert.equal(errors422[0]!.status, 422);

    // 2. Truncated CMAF box retries once, then past-the-end 404 on seg 1 triggers clean EOS.
    let seg0Attempts = 0;
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(3)]);
      }
      if (url.includes('/seg/0.m4s')) {
        seg0Attempts += 1;
        if (seg0Attempts === 1) {
          // Truncated moof without mdat -> CmafFrameError -> retryable.
          return makeChunkedResponse([makeBox('moof', new Uint8Array([1, 2]))]);
        }
        return makeChunkedResponse([makeFrag(3)], { 'X-Goby-Seg-Index': '0' });
      }
      return new Response('not found', { status: 404 });
    }) as typeof fetch;

    let initSent2 = false;
    let eosFired = false;
    await pumpTrackSegments({
      manifest: { duration_ms: 0, grid_duration_ms: 4000 },
      track: {
        codec: 'avc1.640028',
        init_url: '/media/v1/init.mp4',
        segment_url_template: '/media/v1/seg/{index}.m4s',
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => initSent2,
      markInitSent: () => {
        initSent2 = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => {
        throw new Error('unused');
      },
      onEndOfStream: () => {
        eosFired = true;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
      retryBackoffMs: [5],
    });
    assert.equal(seg0Attempts, 2);
    assert.equal(eosFired, true);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpTrackSegments wasm_raw path transfers owned GBRA buffer directly with zero extra copy', async () => {
  const origFetch = globalThis.fetch;
  globalThis.fetch = (async () =>
    new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, 0x01]), {
      status: 200,
      headers: {
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '1',
      },
    })) as typeof fetch;

  try {
    let seenTransferInput: boolean | undefined;
    let seenFullBuffer = false;
    let initSent = false;
    let eosFired = false;
    const appended: boolean[] = [];

    await pumpTrackSegments({
      manifest: { duration_ms: 4000, grid_duration_ms: 4000 },
      track: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/raw/{index}.gbra',
        wasm_raw: true,
        channels: 6,
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => initSent,
      markInitSent: () => {
        initSent = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: (_data, isInit = false) => appended.push(isInit),
      getWasmAudioDecoder: () => ({
        async transcode(gbra, opts) {
          seenTransferInput = opts.transferInput;
          seenFullBuffer =
            gbra.byteOffset === 0 &&
            gbra.byteLength === gbra.buffer.byteLength &&
            gbra.buffer instanceof ArrayBuffer;
          assert.equal(opts.targetChannels, 6);
          assert.equal(opts.reset, true);
          assert.equal(opts.flushEof, true);
          assert.equal(opts.needInit, true);
          return {
            initSegment: makeInit(9),
            mediaSegment: makeFrag(9),
          };
        },
        reset() {},
        destroy() {},
      }),
      onEndOfStream: () => {
        eosFired = true;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    assert.equal(seenTransferInput, true);
    assert.equal(seenFullBuffer, true);
    assert.deepEqual(appended, [true, false]);
    assert.equal(eosFired, true);
  } finally {
    globalThis.fetch = origFetch;
  }
});
