import test from 'node:test';
import assert from 'node:assert/strict';
import type { NativeStreamTrackDTO } from '@goby/shared/nativeSdk';
import {
  isNonRetryableHttpStatus,
  parseNonNegativeHeaderInt,
  parseSegmentResponseHeaders,
  pumpTrackSegments,
  SegmentFetchStore,
  type SegmentPumpSample,
  type SegmentPumpContext,
} from './segmentPump.ts';
import { pumpWasmAudioTrack } from './wasmAudioSegmentPump.ts';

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
  for (const s of [400, 401, 403, 404, 409, 410, 422]) {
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
      'X-Goby-Seg-End-MS': '32000',
    }),
  );
  assert.deepEqual(meta, { cached: true, segIdx: 7, segCount: 12, segEndMs: 32000 });

  const miss = parseSegmentResponseHeaders(
    new Headers({ 'X-Goby-Cache': 'MISS' }),
  );
  assert.deepEqual(miss, { cached: false, segIdx: null, segCount: null, segEndMs: null });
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

test('E10: in-range 404 on segment 1 of 8s stream fails fatally instead of signaling EOS, while verified 8s control ends cleanly', async () => {
  const origFetch = globalThis.fetch;

  try {
    // 1. Failing witness: 8s stream with 4 segments; seg 1 returns 404.
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(10)]);
      }
      if (url.includes('/seg/0.m4s')) {
        return makeChunkedResponse([makeFrag(10)], {
          'X-Goby-Seg-Index': '0',
          'X-Goby-Seg-Count': '4',
          'X-Goby-Seg-End-MS': '2000',
        });
      }
      return new Response('missing segment', { status: 404 });
    }) as typeof fetch;

    let initSent1 = false;
    let eosCount1 = 0;
    const fatalErrors1: Array<{ reason: string; status?: number }> = [];

    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 2000 },
      track: {
        codec: 'avc1.640028',
        init_url: '/media/v1/init.mp4',
        segment_url_template: '/media/v1/seg/{index}.m4s',
        seek_url_template: '/media/v1/seg/at.m4s?from_ms={ms}',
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
      onEndOfStream: () => {
        eosCount1 += 1;
      },
      onFatalError: (reason, detail) => {
        fatalErrors1.push({ reason, status: detail?.httpStatus });
      },
    });

    assert.equal(eosCount1, 0, 'in-range 404 must NEVER infer EOS');
    assert.equal(fatalErrors1.length, 1);
    assert.equal(fatalErrors1[0]!.status, 404);

    // 2. Failing witness even without X-Goby-Seg-Count when X-Goby-Seg-End-MS (2000) < duration_ms (8000).
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(11)]);
      }
      if (url.includes('/seg/0.m4s')) {
        return makeChunkedResponse([makeFrag(11)], {
          'X-Goby-Seg-Index': '0',
          'X-Goby-Seg-End-MS': '2000',
        });
      }
      return new Response('missing segment', { status: 404 });
    }) as typeof fetch;

    let initSent2 = false;
    let eosCount2 = 0;
    const fatalErrors2: Array<{ reason: string; status?: number }> = [];

    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 2000 },
      track: {
        codec: 'avc1.640028',
        init_url: '/media/v1/init.mp4',
        segment_url_template: '/media/v1/seg/{index}.m4s',
        seek_url_template: '/media/v1/seg/at.m4s?from_ms={ms}',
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
        eosCount2 += 1;
      },
      onFatalError: (reason, detail) => {
        fatalErrors2.push({ reason, status: detail?.httpStatus });
      },
    });

    assert.equal(eosCount2, 0, 'early 404 at 2s of 8s stream must NEVER infer EOS');
    assert.equal(fatalErrors2.length, 1);
    assert.equal(fatalErrors2[0]!.status, 404);

    // 3. Positive control: all 4 segments of 8s stream succeed and trigger clean EOS.
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(12)]);
      }
      const match = /\/seg\/(\d+)\.m4s/.exec(url);
      const idx = Number(match![1]);
      return makeChunkedResponse([makeFrag(idx)], {
        'X-Goby-Seg-Index': String(idx),
        'X-Goby-Seg-Count': '4',
        'X-Goby-Seg-End-MS': String((idx + 1) * 2000),
      });
    }) as typeof fetch;

    let initSent3 = false;
    let eosCount3 = 0;
    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 2000 },
      track: {
        codec: 'avc1.640028',
        init_url: '/media/v1/init.mp4',
        segment_url_template: '/media/v1/seg/{index}.m4s',
        seek_url_template: '/media/v1/seg/at.m4s?from_ms={ms}',
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => initSent3,
      markInitSent: () => {
        initSent3 = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => {
        throw new Error('unused');
      },
      onEndOfStream: () => {
        eosCount3 += 1;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error in control: ${r}`),
    });

    assert.equal(eosCount3, 1);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('E6/G3: deterministic oversized >32 MiB box fails on first attempt without retrying and cancels stream, while 4-fragment control succeeds in 1 request', async () => {
  const origFetch = globalThis.fetch;

  try {
    // 1. Failing witness: 36,000,008-byte mdat box header fails immediately with 0 retries.
    let oversizeFetchCount = 0;
    let streamCancelled = false;
    const oversizeHeader = new Uint8Array(16);
    new DataView(oversizeHeader.buffer).setUint32(0, 36_000_008, false);
    oversizeHeader.set([0x6d, 0x64, 0x61, 0x74], 4); // 'mdat'

    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(20)]);
      }
      oversizeFetchCount += 1;
      const moof = makeBox('moof', new Uint8Array([1, 2, 3, 4]));
      let pullIdx = 0;
      const stream = new ReadableStream<Uint8Array>({
        pull(controller) {
          if (pullIdx === 0) {
            pullIdx += 1;
            controller.enqueue(concatBytes(moof, oversizeHeader));
          } else {
            controller.enqueue(new Uint8Array(64 * 1024));
          }
        },
        cancel() {
          streamCancelled = true;
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' },
      });
    }) as typeof fetch;

    let initSent1 = false;
    const errors: string[] = [];
    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 8000 },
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
      onFatalError: (reason) => errors.push(reason),
      retryBackoffMs: [5, 5, 5],
    });

    assert.equal(oversizeFetchCount, 1, 'deterministic oversized box must NOT be retried');
    assert.equal(streamCancelled, true, 'oversized response stream must be cancelled immediately');
    assert.equal(errors.length, 1);
    assert.match(errors[0]!, /exceeds/);

    // 2. Positive control: 4 valid fragments inside 1 HTTP segment play to completion in 1 request.
    let controlSegFetches = 0;
    const fourFrags = concatBytes(makeFrag(1), makeFrag(2), makeFrag(3), makeFrag(4));
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(21)]);
      }
      controlSegFetches += 1;
      return makeChunkedResponse([fourFrags.subarray(0, 20), fourFrags.subarray(20)], {
        'X-Goby-Seg-Index': '0',
        'X-Goby-Seg-Count': '1',
      });
    }) as typeof fetch;

    let initSent2 = false;
    let eosFired = false;
    const appendedFrags: number[] = [];
    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 8000 },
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
      enqueueAppend: (data, isInit) => {
        if (!isInit) appendedFrags.push(data.byteLength);
      },
      getWasmAudioDecoder: () => {
        throw new Error('unused');
      },
      onEndOfStream: () => {
        eosFired = true;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    assert.equal(controlSegFetches, 1);
    assert.equal(appendedFrags.length, 4);
    assert.equal(eosFired, true);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('E9: prefetch handoff keeps abort connected through body consumption and cancels reader after first 32 KiB', async () => {
  const origFetch = globalThis.fetch;

  try {
    let prefetchSignalAborted = false;
    let bodyCancelled = false;
    let bytesProduced = 0;
    const chunkSize = 32 * 1024;
    const totalChunks = 22; // 704 KiB total if uncancelled

    globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(30)]);
      }
      init?.signal?.addEventListener('abort', () => {
        prefetchSignalAborted = true;
      });
      let sentChunks = 0;
      const stream = new ReadableStream<Uint8Array>({
        async pull(controller) {
          if (sentChunks >= totalChunks) {
            controller.close();
            return;
          }
          if (sentChunks === 0) {
            // Emit first valid ~32 KiB fragment immediately.
            sentChunks += 1;
            const body = new Uint8Array(chunkSize - 24);
            const frag = concatBytes(makeBox('moof', new Uint8Array(8)), makeBox('mdat', body));
            bytesProduced += frag.byteLength;
            controller.enqueue(frag);
            return;
          }
          // Subsequent chunks trickle out unless cancelled.
          await new Promise((r) => setTimeout(r, 10));
          if (bodyCancelled || prefetchSignalAborted) {
            return;
          }
          sentChunks += 1;
          const next = new Uint8Array(chunkSize);
          bytesProduced += next.byteLength;
          controller.enqueue(next);
        },
        cancel() {
          bodyCancelled = true;
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '2' },
      });
    }) as typeof fetch;

    const store = new SegmentFetchStore();
    store.prefetchInit('http://localhost/media/v1/init.mp4');
    store.prefetchSegment('http://localhost/media/v1/seg/0.m4s');
    // Let prefetch headers resolve BEFORE handoff to pumpTrackSegments.
    await new Promise((r) => setTimeout(r, 10));

    const ac = new AbortController();
    let initSent = false;
    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 4000 },
      track: {
        codec: 'avc1.640028',
        init_url: '/media/v1/init.mp4',
        segment_url_template: '/media/v1/seg/{index}.m4s',
      },
      fromMs: 0,
      signal: ac.signal,
      store,
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => !ac.signal.aborted,
      isInitSent: () => initSent,
      markInitSent: () => {
        initSent = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: (_data, isInit) => {
        if (!isInit) {
          // Abort immediately after receiving the first 32 KiB fragment.
          ac.abort();
        }
      },
      getWasmAudioDecoder: () => {
        throw new Error('unused');
      },
      onEndOfStream: () => assert.fail('unexpected EOS'),
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    await new Promise((r) => setTimeout(r, 40));
    assert.equal(prefetchSignalAborted, true, 'underlying prefetch AbortController must abort after header handoff');
    assert.equal(bodyCancelled, true, 'response body reader must be cancelled on abort');
    assert.ok(bytesProduced <= chunkSize * 2, `expected body transfer to stop near 32 KiB, got ${bytesProduced} bytes`);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpTrackSegments fails deterministically without HTTP retries on WASM decode failure and retries 0-byte 200 bodies', async () => {
  const origFetch = globalThis.fetch;

  try {
    // 1. WASM decode failure (e.g. missing Worker) must NOT re-fetch .gbra 4 times.
    let gbraFetches = 0;
    globalThis.fetch = (async () => {
      gbraFetches += 1;
      return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, 1]), {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '2' },
      });
    }) as typeof fetch;

    const wasmErrors: string[] = [];
    await pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 4000 },
      track: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/raw/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => false,
      markInitSent: () => {},
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => ({
        async transcode() {
          throw new Error('Worker is not defined');
        },
        reset() {},
        destroy() {},
      }),
      onEndOfStream: () => assert.fail('unexpected EOS'),
      onFatalError: (r) => wasmErrors.push(r),
      retryBackoffMs: [5, 5, 5],
    });

    assert.equal(gbraFetches, 1, 'deterministic WASM/Worker error must not retry identical GBRA bytes');
    assert.equal(wasmErrors.length, 1);
    assert.match(wasmErrors[0]!, /Worker/);

    // 2. Empty 0-byte 200 CMAF body must retry instead of silently advancing segIdx / firing EOS.
    let emptySeg0Attempts = 0;
    globalThis.fetch = (async (input: string | URL | Request) => {
      const url = String(input);
      if (url.includes('/init.mp4')) {
        return makeChunkedResponse([makeInit(31)]);
      }
      emptySeg0Attempts += 1;
      if (emptySeg0Attempts === 1) {
        return makeChunkedResponse([], { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' });
      }
      return makeChunkedResponse([makeFrag(31)], { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' });
    }) as typeof fetch;

    let initSent = false;
    let eosFired = false;
    await pumpTrackSegments({
      manifest: { duration_ms: 4000, grid_duration_ms: 4000 },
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
      isInitSent: () => initSent,
      markInitSent: () => {
        initSent = true;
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

    assert.equal(emptySeg0Attempts, 2, '0-byte 200 segment must be retried');
    assert.equal(eosFired, true);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('E9: whole-buffer wasm_raw prefetch handoff keeps abort connected through body consumption', async () => {
  const origFetch = globalThis.fetch;

  try {
    let prefetchAborted = false;
    let bodyCancelled = false;
    let resolveSecondChunk!: () => void;

    globalThis.fetch = (async (_input: string | URL | Request, init?: RequestInit) => {
      init?.signal?.addEventListener('abort', () => {
        prefetchAborted = true;
      });
      let step = 0;
      const stream = new ReadableStream<Uint8Array>({
        async pull(controller) {
          if (step === 0) {
            step += 1;
            controller.enqueue(new Uint8Array([0x47, 0x42, 0x52, 0x41]));
            return;
          }
          await new Promise<void>((r) => {
            resolveSecondChunk = r;
          });
          if (!bodyCancelled) {
            controller.enqueue(new Uint8Array(32 * 1024));
            controller.close();
          }
        },
        cancel() {
          bodyCancelled = true;
          resolveSecondChunk?.();
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '2' },
      });
    }) as typeof fetch;

    const store = new SegmentFetchStore();
    store.prefetchSegment('http://localhost/media/v1/raw/0.gbra');
    await new Promise((r) => setTimeout(r, 10));

    const ac = new AbortController();
    const pumpPromise = pumpTrackSegments({
      manifest: { duration_ms: 8000, grid_duration_ms: 4000 },
      track: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/raw/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: ac.signal,
      store,
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => !ac.signal.aborted,
      isInitSent: () => false,
      markInitSent: () => {},
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => {
        throw new Error('transcode should not run after abort');
      },
      onEndOfStream: () => assert.fail('unexpected EOS'),
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    await new Promise((r) => setTimeout(r, 15));
    ac.abort();
    await pumpPromise;

    assert.equal(prefetchAborted, true, 'whole-buffer GBRA prefetch controller must abort mid-body');
    assert.equal(bodyCancelled, true, 'whole-buffer GBRA body reader must cancel mid-body');
  } finally {
    globalThis.fetch = origFetch;
  }
});


function parallelPump(signal: AbortSignal, appended: number[], overrides: Partial<SegmentPumpContext> = {}) {
  return pumpTrackSegments({
    manifest: { duration_ms: 24000, grid_duration_ms: 4000 },
    track: {
      codec: 'avc1.640028', init_url: '/init.mp4',
      segment_url_template: '/remux/video/seg/{index}.m4s',
      seek_url_template: '/remux/video/seg/at.m4s?from_ms={ms}',
    },
    fromMs: 0, signal, store: new SegmentFetchStore(), resolveUrl: (url) => url,
    isActive: () => !signal.aborted, isInitSent: () => true, markInitSent: () => {},
    waitForBufferBudget: async () => {}, downloadWidth: () => 3,
    enqueueAppend: (bytes) => appended.push(bytes[8]!),
    getWasmAudioDecoder: () => assert.fail('unexpected audio'),
    onEndOfStream: () => {}, onFatalError: (msg) => assert.fail(msg),
    retryBackoffMs: [0], ...overrides,
  });
}

function segmentHeaders(index: number, count: number) {
  return { 'X-Goby-Seg-Index': String(index), 'X-Goby-Seg-Count': String(count) };
}

test('parallel reads wait for first seek segment body to settle before overlapping slow bodies in order', async (t) => {
  const appended: number[] = [];
  const calls: number[] = [];
  let finishFirst!: () => void;
  let finishSecond!: () => void;
  let ended = 0;
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    const idx = url.includes('at.m4s?from_ms=5000') ? 2 : Number(url.split('/').pop()!.split('.')[0]);
    calls.push(idx);
    if (idx === 2) return new Response(new ReadableStream({ start(c) {
      c.enqueue(makeFrag(2));
      finishFirst = () => { c.enqueue(makeFrag(20)); c.close(); };
    } }), { headers: segmentHeaders(idx, 7) });
    if (idx === 3) return new Response(new ReadableStream({ start(c) {
      c.enqueue(makeFrag(3));
      finishSecond = () => { c.enqueue(makeFrag(30)); c.close(); };
    } }), { headers: segmentHeaders(idx, 7) });
    return makeChunkedResponse([makeFrag(idx)], segmentHeaders(idx, 7));
  });
  let received = 0;
  const done = parallelPump(new AbortController().signal, appended, {
    fromMs: 5000, onEndOfStream: () => ended++, onBytes: (n) => { received += n; },
  });
  await new Promise((resolve) => setImmediate(resolve));
  // First segment after seek runs with parallelCooldownSegs = 1 -> zero speculative lookahead while streaming.
  assert.deepEqual(calls, [2], 'first seek segment must settle before speculative lookahead starts');
  assert.deepEqual(appended, [2], 'first fragment should not wait for other responses');

  // Once seg 2 finishes, seg 3 opens speculative lookahead for segs 4 and 5 in parallel.
  finishFirst();
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(calls, [2, 3, 4, 5]);
  assert.equal(received, 5 * makeFrag(0).length, 'count speculative bytes before append');
  assert.deepEqual(appended, [2, 20, 3]);

  finishSecond();
  await done;
  assert.deepEqual(calls, [2, 3, 4, 5, 6]);
  assert.deepEqual(appended, [2, 20, 3, 30, 4, 5, 6]);
  assert.equal(received, 7 * makeFrag(0).length, 'draining queued bytes must not double-count');
  assert.equal(ended, 1);
});

test('seek cancels active and queued bodies including a handed-off response', async (t) => {
  const ac = new AbortController();
  const cancelled: number[] = [];
  const appended: number[] = [];
  let index = 0;
  t.mock.method(globalThis, 'fetch', async () => {
    const i = index++;
    if (!i) return makeChunkedResponse([makeFrag(i)], segmentHeaders(i, 6));
    return new Response(new ReadableStream({
      start(c) { c.enqueue(makeFrag(i)); }, cancel() { cancelled.push(i); },
    }), { headers: segmentHeaders(i, 6) });
  });
  const done = parallelPump(ac.signal, appended);
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(appended, [0, 1]);
  ac.abort();
  await done;
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(cancelled.sort(), [1, 2, 3]);
});

test('failed speculative request is retried in sequence; missing segment is fatal, never EOS', async (t) => {
  const appended: number[] = [];
  const calls: number[] = [];
  const errors: string[] = [];
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    const i = Number(url.split('/').pop()!.split('.')[0]);
    calls.push(i);
    if (i === 1 && calls.filter((n) => n === 1).length === 1) throw new TypeError('offline');
    if (i === 2) return new Response(null, { status: 404 });
    return makeChunkedResponse([makeFrag(i)], segmentHeaders(i, 4));
  });
  await parallelPump(new AbortController().signal, appended, {
    onEndOfStream: () => assert.fail('unexpected EOS'), onFatalError: (msg) => errors.push(msg),
  });
  assert.deepEqual(appended, [0, 1]);
  assert.deepEqual(errors, ['CMAF segment HTTP 404']);
  assert.equal(calls.filter((n) => n === 1).length, 2);
});

test('parallel lookahead recovers after a transient single-segment failure once cooldown segments succeed', async (t) => {
  const appended: number[] = [];
  const speculative: number[] = [];
  let seg1Failures = 0;
  t.mock.method(globalThis, 'fetch', async (url: string, init?: RequestInit) => {
    const i = Number(url.split('/').pop()!.split('.')[0]);
    if (init?.priority === 'low') speculative.push(i);
    if (i === 1 && seg1Failures === 0) {
      seg1Failures += 1;
      throw new TypeError('transient hiccup');
    }
    return makeChunkedResponse([makeFrag(i)], segmentHeaders(i, 6));
  });
  await parallelPump(new AbortController().signal, appended, {
    retryBackoffMs: [0],
  });
  assert.deepEqual(appended, [0, 1, 2, 3, 4, 5]);
  // After seg 1 transient failure -> seg 1 retry and seg 2 run sequentially (cooldown=2),
  // then parallel lookahead resumes for later segments (e.g. seg 4/5)!
  assert.ok(
    speculative.some((idx) => idx >= 4),
    `expected parallel lookahead to recover on later segments, got speculative=${JSON.stringify(speculative)}`,
  );
});

test('runtime server downgrade retires future reads without aborting ordered playback', async (t) => {
  const appended: number[] = [];
  const speculative: number[] = [];
  t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
    const i = Number(url.split('/').pop()!.split('.')[0]);
    if (init.priority === 'low') speculative.push(i);
    if (i === 3) await new Promise((done) => setImmediate(done));
    return makeChunkedResponse([makeFrag(i)], {
      ...segmentHeaders(i, 6), 'X-Goby-Parallel-Limit': i === 2 ? '1' : '4',
    });
  });
  await parallelPump(new AbortController().signal, appended);
  assert.deepEqual(speculative, [2, 3]);
  assert.deepEqual(appended, [0, 1, 2, 3, 4, 5]);
});

test('a lower parallel cap keeps the nearest queued segment and ignores late higher limits', async (t) => {
  const appended: number[] = [];
  const requests: number[] = [];
  let release!: () => void;
  t.mock.method(globalThis, 'fetch', async (url: string) => {
    const i = Number(url.split('/').pop()!.split('.')[0]);
    requests.push(i);
    const headers = { ...segmentHeaders(i, 7), 'X-Goby-Parallel-Limit': i === 2 ? '2' : '4' };
    if (i !== 1) return makeChunkedResponse([makeFrag(i)], headers);
    return new Response(new ReadableStream({ start(c) {
      c.enqueue(makeFrag(i));
      release = () => c.close();
    } }), { headers });
  });
  const done = parallelPump(new AbortController().signal, appended, {
    downloadWidth: () => 4,
    waitForBufferBudget: async () => {
      if (appended.length >= 3) assert.ok(requests.at(-1)! <= appended.length, 'only one segment ahead');
    },
  });
  await new Promise((resolve) => setImmediate(resolve));
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(requests, [0, 1, 2, 3, 4]);
  release();
  await done;
  assert.deepEqual(appended, [0, 1, 2, 3, 4, 5, 6]);
  assert.deepEqual(requests, [0, 1, 2, 3, 4, 3, 4, 5, 6]);
});

test('browser-cache replay after a seek does not register as fresh network bytes', async (t) => {
  const store = new SegmentFetchStore();
  let probes = 0;
  let bytes = 0;
  t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
    if (init.cache === 'only-if-cached') probes++;
    const i = Number(url.split('/').pop()!.split('.')[0]);
    return makeChunkedResponse([makeFrag(i)], {
      ...segmentHeaders(i, 3), 'Cache-Control': 'private, max-age=31536000, immutable', 'X-Goby-Cache': 'HIT',
    });
  });
  for (let round = 1; round <= 2; round++) {
    const appended: number[] = [];
    await parallelPump(new AbortController().signal, appended, { store, onBytes: (n) => { bytes += n; } });
    assert.deepEqual(appended, [0, 1, 2]);
    assert.equal(bytes, 3 * makeFrag(0).length);
    assert.equal(probes, round === 1 ? 0 : 3);
  }
});

test('an entire raw audio epoch without decoded frames is a deterministic failure, not EOS', async (t) => {
  t.mock.method(globalThis, 'fetch', async () => makeChunkedResponse([new Uint8Array([1])], segmentHeaders(0, 1)));
  const errors: string[] = [];
  await parallelPump(new AbortController().signal, [], {
    track: { codec: 'fLaC', init_url: '', segment_url_template: '/raw/{index}.gbra', wasm_raw: true },
    getWasmAudioDecoder: () => ({ transcode: async () => ({}), destroy() {}, reset() {} }),
    onEndOfStream: () => assert.fail('empty audio epoch completed'),
    onFatalError: (message, detail) => { assert.equal(detail?.code, 'wasm_decode_failed'); errors.push(message); },
  });
  assert.deepEqual(errors, ['WASM audio decoder produced no frames']);
});

test('SegmentFetchStore ref-counted inflight table handles pre-aborted handoff, release vs abortResponse, failed prefetch eviction, and abortAll', async () => {
  const origFetch = globalThis.fetch;
  const abortedUrls: string[] = [];
  let fetchCalls = 0;

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    fetchCalls += 1;
    init?.signal?.addEventListener('abort', () => {
      abortedUrls.push(url);
    });
    if (url.includes('/fail-once') && fetchCalls === 1) {
      throw new TypeError('transient network error');
    }
    if (url.includes('/hang')) {
      return await new Promise<Response>((_res, rej) => {
        init?.signal?.addEventListener('abort', () => {
          rej(new DOMException('Aborted', 'AbortError'));
        });
      });
    }
    return new Response(new Uint8Array([1, 2, 3, 4]), { status: 200 });
  }) as typeof fetch;

  try {
    const store = new SegmentFetchStore();

    // 1) Failed unclaimed prefetch is evicted so subsequent fetchSegment starts fresh.
    store.prefetchSegment('http://localhost/fail-once.m4s');
    await new Promise((r) => setImmediate(r));
    const freshAc = new AbortController();
    const okResp = await store.fetchSegment('http://localhost/fail-once.m4s', freshAc.signal);
    assert.equal(okResp.status, 200);
    assert.equal(fetchCalls, 2);

    // 2) releaseResponse cleans up the consumer WITHOUT aborting the underlying controller.
    store.releaseResponse(okResp);
    assert.equal(abortedUrls.length, 0);

    // 3) abortResponse detaches the consumer AND aborts the underlying controller mid-body.
    store.prefetchSegment('http://localhost/body-abort.m4s');
    const bodyAc = new AbortController();
    const bodyResp = await store.fetchSegment('http://localhost/body-abort.m4s', bodyAc.signal);
    store.abortResponse(bodyResp);
    assert.deepEqual(abortedUrls, ['http://localhost/body-abort.m4s']);

    // 4) Pre-aborted caller signal claiming an unclaimed prefetch aborts it and rejects.
    store.prefetchSegment('http://localhost/hang-preaborted.m4s');
    const preAborted = new AbortController();
    preAborted.abort();
    await assert.rejects(
      store.fetchSegment('http://localhost/hang-preaborted.m4s', preAborted.signal),
      /Aborted/,
    );
    assert.deepEqual(abortedUrls, [
      'http://localhost/body-abort.m4s',
      'http://localhost/hang-preaborted.m4s',
    ]);

    // 5) abortAll aborts unclaimed prefetches, pending handed-off pulls, and active responses together.
    store.prefetchInit('http://localhost/hang-unclaimed.mp4');
    const pendingAc = new AbortController();
    const pendingPull = store.fetchSegment('http://localhost/hang-pending.m4s', pendingAc.signal);
    const activeAc = new AbortController();
    const activeResp = await store.fetchSegment('http://localhost/active-body.m4s', activeAc.signal);
    assert.equal(activeResp.status, 200);

    store.abortAll();
    await assert.rejects(pendingPull, /Aborted/);
    assert.ok(abortedUrls.includes('http://localhost/hang-unclaimed.mp4'));
    assert.ok(abortedUrls.includes('http://localhost/hang-pending.m4s'));
    assert.ok(abortedUrls.includes('http://localhost/active-body.m4s'));
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('wasm_raw settles first segment before pipelining 1-slot lookahead fetch during WASM transcode and respects bounds', async () => {
  const origFetch = globalThis.fetch;
  const fetchedUrls: string[] = [];
  const transcodeOrder: number[] = [];
  let releaseSeg0Transcode!: () => void;
  let seg0TranscodeStarted!: () => void;
  const seg0StartedPromise = new Promise<void>((r) => {
    seg0TranscodeStarted = r;
  });
  let releaseSeg1Transcode!: () => void;
  let seg1TranscodeStarted!: () => void;
  const seg1StartedPromise = new Promise<void>((r) => {
    seg1TranscodeStarted = r;
  });

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    fetchedUrls.push(url);
    const match = /\/raw\/(\d+)\.gbra/.exec(url);
    const idx = Number(match![1]);
    return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]), {
      status: 200,
      headers: {
        'X-Goby-Seg-Index': String(idx),
        'X-Goby-Seg-Count': '4',
      },
    });
  }) as typeof fetch;

  try {
    let initSent = false;
    let eosFired = false;
    const appended: number[] = [];

    const pumpPromise = pumpTrackSegments({
      manifest: { duration_ms: 16_000, grid_duration_ms: 4000 },
      track: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/raw/{index}.gbra',
        wasm_raw: true,
        channels: 2,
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
      enqueueAppend: (data, isInit = false) => {
        if (!isInit) appended.push(data[8]!);
      },
      getWasmAudioDecoder: () => ({
        async transcode(gbra, opts) {
          const idx = gbra[4]!;
          transcodeOrder.push(idx);
          if (idx === 0) {
            seg0TranscodeStarted();
            await new Promise<void>((r) => {
              releaseSeg0Transcode = r;
            });
          } else if (idx === 1) {
            seg1TranscodeStarted();
            await new Promise<void>((r) => {
              releaseSeg1Transcode = r;
            });
          }
          return {
            initSegment: opts.needInit ? makeInit(1) : undefined,
            mediaSegment: makeFrag(idx),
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

    await seg0StartedPromise;
    await new Promise((r) => setTimeout(r, 10));
    // Seg 0 (first segment in epoch) MUST NOT speculatively fetch seg 1 before settling.
    assert.deepEqual(fetchedUrls, ['http://localhost/media/v1/raw/0.gbra']);

    releaseSeg0Transcode();
    await seg1StartedPromise;
    await new Promise((r) => setTimeout(r, 10));

    // Once seg 0 settles, seg 1 pipelines 1-slot lookahead for seg 2 (NOT seg 3).
    assert.deepEqual(fetchedUrls, [
      'http://localhost/media/v1/raw/0.gbra',
      'http://localhost/media/v1/raw/1.gbra',
      'http://localhost/media/v1/raw/2.gbra',
    ]);
    assert.deepEqual(transcodeOrder, [0, 1]);

    releaseSeg1Transcode();
    await pumpPromise;

    assert.deepEqual(fetchedUrls, [
      'http://localhost/media/v1/raw/0.gbra',
      'http://localhost/media/v1/raw/1.gbra',
      'http://localhost/media/v1/raw/2.gbra',
      'http://localhost/media/v1/raw/3.gbra',
    ]);
    assert.deepEqual(transcodeOrder, [0, 1, 2, 3]);
    assert.deepEqual(appended, [0, 1, 2, 3]);
    assert.equal(eosFired, true);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('wasm_raw 1-slot lookahead aborts cleanly on seek/epoch reset while transcode is in flight', async () => {
  const origFetch = globalThis.fetch;
  let seg2Aborted = false;
  let seg2Started!: () => void;
  const seg2StartedPromise = new Promise<void>((r) => {
    seg2Started = r;
  });
  let releaseTranscode!: () => void;

  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith('/0.gbra') || url.endsWith('/1.gbra')) {
      const idx = url.endsWith('/0.gbra') ? 0 : 1;
      return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]), {
        status: 200,
        headers: { 'X-Goby-Seg-Index': String(idx), 'X-Goby-Seg-Count': '4' },
      });
    }
    seg2Started();
    return await new Promise<Response>((_res, rej) => {
      init?.signal?.addEventListener('abort', () => {
        seg2Aborted = true;
        rej(new DOMException('Aborted', 'AbortError'));
      });
    });
  }) as typeof fetch;

  try {
    const ac = new AbortController();
    const pumpPromise = pumpTrackSegments({
      manifest: { duration_ms: 16_000, grid_duration_ms: 4000 },
      track: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/raw/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: ac.signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => !ac.signal.aborted,
      isInitSent: () => false,
      markInitSent: () => {},
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => ({
        async transcode(gbra) {
          if (gbra[4] === 1) {
            await new Promise<void>((r) => {
              releaseTranscode = r;
            });
          }
          return { initSegment: makeInit(1), mediaSegment: makeFrag(gbra[4]!) };
        },
        reset() {},
        destroy() {},
      }),
      onEndOfStream: () => assert.fail('unexpected EOS on abort'),
      onFatalError: (r) => assert.fail(`unexpected fatal error on abort: ${r}`),
    });

    await seg2StartedPromise;
    assert.equal(seg2Aborted, false);

    // Simulate seek / epoch reset aborting both pump and in-flight lookahead.
    ac.abort();
    releaseTranscode();
    await pumpPromise;

    assert.equal(seg2Aborted, true, 'in-flight lookahead fetch must abort immediately on epoch reset');
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpWasmAudioTrack streams GBRA chunks progressively via transcodeStream when supported', async () => {
  const origFetch = globalThis.fetch;
  try {
    globalThis.fetch = (async () => {
      const stream = new ReadableStream<Uint8Array>({
        start(controller) {
          controller.enqueue(new Uint8Array([1, 2, 3, 4]));
          controller.enqueue(new Uint8Array([5, 6, 7, 8]));
          controller.close();
        },
      });
      return new Response(stream, {
        status: 200,
        headers: { 'X-Goby-Seg-Index': '0', 'X-Goby-Seg-Count': '1' },
      });
    }) as typeof fetch;

    const appended: Array<{ bytes: number; isInit: boolean }> = [];
    let initSent = false;
    let eosCount = 0;
    let reportedBytes = 0;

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
      enqueueAppend: (data, isInit) => {
        appended.push({ bytes: data.byteLength, isInit: Boolean(isInit) });
      },
      onBytes: (b) => {
        reportedBytes += b;
      },
      streamWasmAudio: () => true,
      getWasmAudioDecoder: () => ({
        async transcode() {
          throw new Error('should use transcodeStream instead of whole-buffer transcode');
        },
        async transcodeStream(body, opts) {
          const reader = body.getReader();
          let totalBytes = 0;
          let emitted = 0;
          while (true) {
            const { done, value } = await reader.read();
            if (done) break;
            totalBytes += value.byteLength;
            opts.onBytes?.(value.byteLength);
            emitted += 1;
            opts.onFragment({
              initSegment: emitted === 1 ? makeInit(1) : undefined,
              mediaSegment: makeFrag(emitted),
            });
          }
          return { totalBytes, emittedFragments: emitted };
        },
        reset() {},
        destroy() {},
      }),
      onEndOfStream: () => {
        eosCount += 1;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    assert.equal(eosCount, 1);
    assert.equal(reportedBytes, 8);
    assert.equal(initSent, true);
    assert.equal(appended.length, 3); // 1 init + 2 progressive sub-fragments
    assert.equal(appended[0]!.isInit, true);
    assert.equal(appended[1]!.isInit, false);
    assert.equal(appended[2]!.isInit, false);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpTrackSegments consumes inlined init_mp4_b64 directly without issuing GET init.mp4', async () => {
  const origFetch = globalThis.fetch;
  const fetchedUrls: string[] = [];
  const initBytes = makeInit(0x5a);
  const initB64 = Buffer.from(initBytes).toString('base64');
  const frag0 = makeFrag(1);

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    fetchedUrls.push(url);
    if (url.includes('init.mp4')) {
      assert.fail(`unexpected GET init.mp4 request when init_mp4_b64 is inlined: ${url}`);
    }
    return makeChunkedResponse([frag0], {
      'X-Goby-Seg-Index': '0',
      'X-Goby-Seg-Count': '1',
    });
  }) as typeof fetch;

  try {
    const store = new SegmentFetchStore();
    const ac = new AbortController();
    const appended: Array<{ readonly bytes: Uint8Array; readonly isInit: boolean }> = [];
    let initSent = false;
    let eosCount = 0;

    const track: NativeStreamTrackDTO = {
      codec: 'avc1.640028',
      init_url: '/media/v1/assets/9/video/init.mp4',
      init_mp4_b64: initB64,
      segment_url_template: '/media/v1/assets/9/video/seg/{index}.m4s',
    };

    await pumpTrackSegments({
      manifest: { duration_ms: 4000, grid_duration_ms: 4000 },
      track,
      fromMs: 0,
      signal: ac.signal,
      store,
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => initSent,
      markInitSent: () => {
        initSent = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: (data, isInit) => {
        appended.push({ bytes: data.slice(), isInit: Boolean(isInit) });
      },
      getWasmAudioDecoder: () => {
        throw new Error('WASM decoder should not be used for video track');
      },
      onEndOfStream: () => {
        eosCount += 1;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    assert.equal(eosCount, 1);
    assert.equal(initSent, true);
    assert.equal(fetchedUrls.length, 1);
    assert.ok(!fetchedUrls.some((u) => u.includes('init.mp4')));
    assert.equal(appended.length, 2);
    assert.equal(appended[0]!.isInit, true);
    assert.deepEqual(appended[0]!.bytes, initBytes);
    assert.equal(appended[1]!.isInit, false);
    assert.deepEqual(appended[1]!.bytes, frag0);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpWasmAudioTrack enforces waitForBufferBudget even on claimed lookahead segments to prevent PcmRingBuffer overflow', async () => {
  const origFetch = globalThis.fetch;
  const decodedSegs: number[] = [];
  const pushedPtsSec: number[] = [];

  // Simulate a 7s backpressure ceiling (12s ring): after 2x4s segments (8s buffered),
  // segment 2 MUST block in waitForBufferBudget even though lookahead already fetched it!
  let bufferedAheadSec = 0;
  let resumeBudget: (() => void) | null = null;
  let budgetBlockedCount = 0;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    const match = /\/seg\/(\d+)\.gbra/.exec(url);
    const idx = Number(match![1]);
    return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]), {
      status: 200,
      headers: {
        'X-Goby-Seg-Index': String(idx),
        'X-Goby-Seg-Count': '3',
        'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
      },
    });
  }) as typeof fetch;

  try {
    let initSent = false;
    let eosCount = 0;
    const ac = new AbortController();

    const pumpPromise = pumpWasmAudioTrack({
      manifest: { duration_ms: 12_000, grid_duration_ms: 4000 },
      track: {
        codec: 'ac-3',
        init_url: '',
        segment_url_template: '/media/v1/raw-audio/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: ac.signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => !ac.signal.aborted,
      isInitSent: () => initSent,
      markInitSent: () => {
        initSent = true;
      },
      waitForBufferBudget: async (sig) => {
        if (bufferedAheadSec < 7.0) return;
        budgetBlockedCount += 1;
        await new Promise<void>((resolve) => {
          const onAbort = () => resolve();
          sig.addEventListener('abort', onAbort, { once: true });
          resumeBudget = () => {
            sig.removeEventListener('abort', onAbort);
            resolve();
          };
        });
      },
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => ({
        directPcmSupported: true,
        async transcode() {
          throw new Error('unused');
        },
        async decodePcm(gbra) {
          const idx = gbra[4]!;
          // Yield briefly so scheduleLookahead(idx + 1) prefetches the next segment while decoding.
          await new Promise((r) => setTimeout(r, 5));
          decodedSegs.push(idx);
          return {
            channels: [new Float32Array(48_000 * 4), new Float32Array(48_000 * 4)],
            frames: 48_000 * 4,
            sampleRate: 48_000,
            firstPtsMs: idx * 4000,
          };
        },
        reset() {},
        destroy() {},
      }),
      directPcmSink: {
        sampleRate: 48_000,
        maxChannels: 2,
        appendPcmSegment: (seg) => {
          pushedPtsSec.push(seg.ptsSec);
          bufferedAheadSec += seg.frames / seg.sampleRate;
        },
      },
      onEndOfStream: () => {
        eosCount += 1;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    // Wait until seg 0 and seg 1 have been pushed (8s buffered) and seg 2 blocks on budget!
    const deadline = Date.now() + 2000;
    while (Date.now() < deadline && budgetBlockedCount === 0) {
      await new Promise((r) => setTimeout(r, 5));
    }

    assert.equal(budgetBlockedCount, 1, 'claimed lookahead seg 2 must block on waitForBufferBudget');
    assert.deepEqual(decodedSegs, [0, 1], 'seg 2 must NOT decode/push while over ring budget');
    assert.deepEqual(pushedPtsSec, [0, 4]);

    // Playback drains buffer below threshold -> unblock budget -> seg 2 decodes and hits EOS.
    bufferedAheadSec = 3.0;
    resumeBudget!();
    await pumpPromise;

    assert.deepEqual(decodedSegs, [0, 1, 2]);
    assert.deepEqual(pushedPtsSec, [0, 4, 8]);
    assert.equal(eosCount, 1);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpWasmAudioTrack preserves decodePcmStream and transcodeStream across segments 1..N with 1-slot Response lookahead and flushEof on final segment', async () => {
  const origFetch = globalThis.fetch;
  try {
    const makeStreamFetch = () =>
      (async (input: string | URL | Request) => {
        const url = String(input);
        const match = /\/seg\/(\d+)\.gbra/.exec(url);
        const idx = Number(match![1]);
        const stream = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]));
            controller.close();
          },
        });
        return new Response(stream, {
          status: 200,
          headers: {
            'X-Goby-Seg-Index': String(idx),
            'X-Goby-Seg-Count': '3',
            'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
          },
        });
      }) as typeof fetch;

    // 1. Direct-PCM streaming path stays on decodePcmStream for segs 0, 1, 2 (flushEof on seg 2).
    globalThis.fetch = makeStreamFetch();
    const pcmStreamCalls: Array<{ idx: number; reset: boolean; flushEof: boolean }> = [];
    let pcmInit = false;
    let pcmEos = 0;

    await pumpWasmAudioTrack({
      manifest: { duration_ms: 12_000, grid_duration_ms: 4000 },
      track: {
        codec: 'ac-3',
        init_url: '',
        segment_url_template: '/media/v1/raw-audio/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => pcmInit,
      markInitSent: () => {
        pcmInit = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => ({
        directPcmSupported: true,
        streamingPcmSupported: true,
        async transcode() {
          throw new Error('should not call whole-segment transcode');
        },
        async decodePcm() {
          throw new Error('should not fall back to whole-segment decodePcm on lookahead segments');
        },
        async decodePcmStream(body, opts) {
          const reader = body.getReader();
          const { value } = await reader.read();
          await reader.read();
          const idx = value![4]!;
          pcmStreamCalls.push({ idx, reset: Boolean(opts.reset), flushEof: Boolean(opts.flushEof) });
          opts.onPcmChunk({
            channels: [new Float32Array(128), new Float32Array(128)],
            frames: 128,
            sampleRate: opts.targetSampleRate,
            firstPtsMs: idx * 4000,
          });
          return { totalBytes: value!.byteLength, emittedChunks: 1 };
        },
        reset() {},
        destroy() {},
      }),
      directPcmSink: {
        sampleRate: 48_000,
        maxChannels: 2,
        appendPcmSegment: () => {},
      },
      onEndOfStream: () => {
        pcmEos += 1;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    assert.equal(pcmEos, 1);
    assert.deepEqual(pcmStreamCalls, [
      { idx: 0, reset: true, flushEof: false },
      { idx: 1, reset: false, flushEof: false },
      { idx: 2, reset: false, flushEof: true },
    ]);

    // 2. FLAC-in-MSE streaming path stays on transcodeStream for segs 0, 1, 2 (flushEof on seg 2).
    globalThis.fetch = makeStreamFetch();
    const flacStreamCalls: Array<{ idx: number; reset: boolean; flushEof: boolean }> = [];
    let flacInit = false;
    let flacEos = 0;

    await pumpWasmAudioTrack({
      manifest: { duration_ms: 12_000, grid_duration_ms: 4000 },
      track: {
        codec: 'fLaC',
        init_url: '',
        segment_url_template: '/media/v1/raw-audio/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => flacInit,
      markInitSent: () => {
        flacInit = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      streamWasmAudio: () => true,
      getWasmAudioDecoder: () => ({
        async transcode() {
          throw new Error('should not fall back to whole-segment transcode on lookahead segments');
        },
        async transcodeStream(body, opts) {
          const reader = body.getReader();
          const { value } = await reader.read();
          await reader.read();
          const idx = value![4]!;
          flacStreamCalls.push({ idx, reset: opts.reset, flushEof: opts.flushEof });
          opts.onFragment({
            initSegment: opts.needInit ? makeInit(1) : undefined,
            mediaSegment: makeFrag(idx),
          });
          return { totalBytes: value!.byteLength, emittedFragments: 1 };
        },
        reset() {},
        destroy() {},
      }),
      onEndOfStream: () => {
        flacEos += 1;
      },
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    assert.equal(flacEos, 1);
    assert.deepEqual(flacStreamCalls, [
      { idx: 0, reset: true, flushEof: false },
      { idx: 1, reset: false, flushEof: false },
      { idx: 2, reset: false, flushEof: true },
    ]);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpWasmAudioTrack skips lookahead when hasLookaheadBudget is false and cancels parked lookahead streams on pause', async () => {
  const origFetch = globalThis.fetch;
  let openStreams = 0;
  let maxOpenWhileBlocked = 0;
  let bufferedAheadSec = 0;
  let resumeBudget: (() => void) | null = null;
  let blockedOnPause = false;

  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    const match = /\/seg\/(\d+)\.gbra/.exec(url);
    const idx = Number(match![1]);
    openStreams += 1;
    let closed = false;
    const markClosed = () => {
      if (!closed) {
        closed = true;
        openStreams -= 1;
      }
    };
    const body = new ReadableStream<Uint8Array>({
      pull(ctrl) {
        ctrl.enqueue(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]));
        ctrl.close();
        markClosed();
      },
      cancel() {
        markClosed();
      },
    });
    return new Response(body, {
      status: 200,
      headers: {
        'X-Goby-Seg-Index': String(idx),
        'X-Goby-Seg-Count': '3',
        'X-Goby-Seg-End-MS': String((idx + 1) * 4000),
      },
    });
  }) as typeof fetch;

  try {
    let initSent = false;
    const ac = new AbortController();
    const pumpPromise = pumpWasmAudioTrack({
      manifest: { duration_ms: 12_000, grid_duration_ms: 4000 },
      track: {
        codec: 'ac-3',
        init_url: '',
        segment_url_template: '/media/v1/raw/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: ac.signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => !ac.signal.aborted,
      isInitSent: () => initSent,
      markInitSent: () => {
        initSent = true;
      },
      hasLookaheadBudget: () => bufferedAheadSec + 4.0 < 7.0,
      waitForBufferBudget: async (sig) => {
        if (bufferedAheadSec < 7.0) return;
        blockedOnPause = true;
        maxOpenWhileBlocked = Math.max(maxOpenWhileBlocked, openStreams);
        await new Promise<void>((resolve) => {
          sig.addEventListener('abort', () => resolve(), { once: true });
          resumeBudget = () => resolve();
        });
      },
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => ({
        directPcmSupported: true,
        streamingPcmSupported: true,
        async transcode() {
          throw new Error('unused');
        },
        async decodePcmStream(body, opts) {
          const reader = body.getReader();
          const { value } = await reader.read();
          await reader.read();
          const idx = value![4]!;
          opts.onPcmChunk({
            channels: [new Float32Array(48_000 * 4), new Float32Array(48_000 * 4)],
            frames: 48_000 * 4,
            sampleRate: 48_000,
            firstPtsMs: idx * 4000,
          });
          return { totalBytes: value!.byteLength, emittedChunks: 1 };
        },
        reset() {},
        destroy() {},
      }),
      directPcmSink: {
        sampleRate: 48_000,
        maxChannels: 2,
        appendPcmSegment: (seg) => {
          bufferedAheadSec += seg.frames / seg.sampleRate;
        },
      },
      onEndOfStream: () => {},
      onFatalError: (r) => assert.fail(`unexpected fatal error: ${r}`),
    });

    const deadline = Date.now() + 2000;
    while (Date.now() < deadline && !blockedOnPause) {
      await new Promise((r) => setTimeout(r, 5));
    }
    assert.equal(blockedOnPause, true);
    assert.equal(maxOpenWhileBlocked, 0, 'must not park an open unconsumed HTTP stream during pause');
    assert.equal(openStreams, 0);

    bufferedAheadSec = 2.0;
    resumeBudget!();
    await pumpPromise;
    assert.equal(openStreams, 0);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('pumpWasmAudioTrack respects X-Goby-Parallel-Limit: 1 and drains variable-GOP overshoot lookahead without abort-refetch thrash', async () => {
  const origFetch = globalThis.fetch;
  try {
    // 1) Server header X-Goby-Parallel-Limit: 1 disables speculative lookahead on seg 1.
    const fetchedOrder: number[] = [];
    let seg1DecodeStarted!: () => void;
    const seg1StartedP = new Promise<void>((r) => {
      seg1DecodeStarted = r;
    });
    let releaseSeg1Decode!: () => void;

    globalThis.fetch = (async (input: string | URL | Request) => {
      const idx = Number(/\/seg\/(\d+)\.gbra/.exec(String(input))![1]);
      fetchedOrder.push(idx);
      return new Response(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]), {
        status: 200,
        headers: {
          'X-Goby-Seg-Index': String(idx),
          'X-Goby-Seg-Count': '3',
          'X-Goby-Parallel-Limit': '1',
        },
      });
    }) as typeof fetch;

    let init1 = false;
    const p1 = pumpWasmAudioTrack({
      manifest: { duration_ms: 12_000, grid_duration_ms: 4000 },
      track: {
        codec: 'ac-3',
        init_url: '',
        segment_url_template: '/media/v1/raw/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => init1,
      markInitSent: () => {
        init1 = true;
      },
      waitForBufferBudget: async () => {},
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => ({
        async transcode(gbra, opts) {
          if (gbra[4] === 1) {
            seg1DecodeStarted();
            await new Promise<void>((r) => {
              releaseSeg1Decode = r;
            });
          }
          return { initSegment: opts.needInit ? makeInit(1) : undefined, mediaSegment: makeFrag(gbra[4]!) };
        },
        reset() {},
        destroy() {},
      }),
      onEndOfStream: () => {},
      onFatalError: (r) => assert.fail(`unexpected error: ${r}`),
    });

    await seg1StartedP;
    await new Promise((r) => setTimeout(r, 10));
    assert.deepEqual(fetchedOrder, [0, 1], 'X-Goby-Parallel-Limit: 1 must block speculative seg 2 lookahead');
    releaseSeg1Decode();
    await p1;
    assert.deepEqual(fetchedOrder, [0, 1, 2]);

    // 2) Variable-GOP MKV overshoot: seg 1 launches seg 2 lookahead while ahead=2s, then pushes 6s
    //    (ahead=8s >= 7s budget). Seg 2 MUST be drained & reused without abort/re-fetch!
    const fetchCounts = new Map<number, number>();
    let openStreams = 0;
    let bufferedAheadSec = 0;
    let blockedOnSeg2 = false;
    let resumeBudget!: () => void;
    const decodedSegs: number[] = [];

    globalThis.fetch = (async (input: string | URL | Request) => {
      const idx = Number(/\/seg\/(\d+)\.gbra/.exec(String(input))![1]);
      fetchCounts.set(idx, (fetchCounts.get(idx) ?? 0) + 1);
      openStreams += 1;
      let closed = false;
      const close = () => {
        if (!closed) {
          closed = true;
          openStreams -= 1;
        }
      };
      const body = new ReadableStream<Uint8Array>({
        pull(ctrl) {
          ctrl.enqueue(new Uint8Array([0x47, 0x42, 0x52, 0x41, idx]));
          ctrl.close();
          close();
        },
        cancel() {
          close();
        },
      });
      return new Response(body, {
        status: 200,
        headers: {
          'X-Goby-Seg-Index': String(idx),
          'X-Goby-Seg-Count': '3',
        },
      });
    }) as typeof fetch;

    let init2 = false;
    const p2 = pumpWasmAudioTrack({
      manifest: { duration_ms: 14_000, grid_duration_ms: 4000 },
      track: {
        codec: 'ac-3',
        init_url: '',
        segment_url_template: '/media/v1/raw/seg/{index}.gbra',
        wasm_raw: true,
        channels: 2,
      },
      fromMs: 0,
      signal: new AbortController().signal,
      store: new SegmentFetchStore(),
      resolveUrl: (p) => `http://localhost${p}`,
      isActive: () => true,
      isInitSent: () => init2,
      markInitSent: () => {
        init2 = true;
      },
      hasLookaheadBudget: () => bufferedAheadSec + 4.0 < 7.0,
      waitForBufferBudget: async (sig) => {
        if (bufferedAheadSec < 7.0) return;
        blockedOnSeg2 = true;
        await new Promise<void>((resolve) => {
          sig.addEventListener('abort', () => resolve(), { once: true });
          resumeBudget = () => resolve();
        });
      },
      enqueueAppend: () => {},
      getWasmAudioDecoder: () => ({
        directPcmSupported: true,
        streamingPcmSupported: true,
        async transcode() {
          throw new Error('unused');
        },
        async decodePcmStream(body, opts) {
          const reader = body.getReader();
          const { value } = await reader.read();
          await reader.read();
          const idx = value![4]!;
          if (idx === 1) {
            // Allow lookahead seg 2 fetch to start before pushing 6s variable-GOP PCM.
            await new Promise((r) => setTimeout(r, 10));
          }
          decodedSegs.push(idx);
          const durSec = idx === 1 ? 6 : 2;
          opts.onPcmChunk({
            channels: [new Float32Array(48_000 * durSec), new Float32Array(48_000 * durSec)],
            frames: 48_000 * durSec,
            sampleRate: 48_000,
            firstPtsMs: idx * 4000,
          });
          return { totalBytes: value!.byteLength, emittedChunks: 1 };
        },
        reset() {},
        destroy() {},
      }),
      directPcmSink: {
        sampleRate: 48_000,
        maxChannels: 2,
        appendPcmSegment: (seg) => {
          bufferedAheadSec += seg.frames / seg.sampleRate;
        },
      },
      onEndOfStream: () => {},
      onFatalError: (r) => assert.fail(`unexpected error: ${r}`),
    });

    const deadline = Date.now() + 2000;
    while (Date.now() < deadline && !blockedOnSeg2) {
      await new Promise((r) => setTimeout(r, 5));
    }
    assert.equal(blockedOnSeg2, true);
    // Allow drained lookahead response to close its server stream cleanly.
    await new Promise((r) => setTimeout(r, 15));
    assert.equal(openStreams, 0, 'drained lookahead must close its server HTTP stream while paused');
    assert.equal(fetchCounts.get(2), 1, 'seg 2 lookahead started once');

    bufferedAheadSec = 2.0;
    resumeBudget();
    await p2;
    assert.deepEqual(decodedSegs, [0, 1, 2]);
    assert.equal(
      fetchCounts.get(2),
      1,
      'already-in-flight seg 2 must be reused without abort & re-fetch after variable-GOP overshoot',
    );
  } finally {
    globalThis.fetch = origFetch;
  }
});


