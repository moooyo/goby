import assert from 'node:assert/strict';
import test from 'node:test';
import type { FontAttachmentRef, MediaStream } from '../../../types.ts';
import {
  createAssRendererAdapter,
  isBundledAssRendererAvailable,
  UnavailableAssRendererAdapter,
} from './AssRendererAdapter.ts';
import {
  AssFontLoader,
  collectFontAttachments,
  FONT_FETCH_CONCURRENCY,
  MAX_ASS_FONT_ATTACHMENTS,
  MAX_FONT_ATTACHMENT_BYTES,
  MAX_TOTAL_FONT_BYTES,
} from './fontLoader.ts';

function makeAttachment(index: number, origin = 'https://goby.local'): FontAttachmentRef {
  return {
    index,
    url: `${origin}/emby/Videos/item-1/src-1/Attachments/${index}/Stream?api_key=tok`,
    filename: `font-${index}.ttf`,
    mimeType: 'font/ttf',
  };
}

function makeBytes(size: number, fill: number): Uint8Array<ArrayBuffer> {
  const bytes = new Uint8Array(new ArrayBuffer(size));
  bytes.fill(fill & 0xff);
  return bytes;
}

function createDeferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

test('collectFontAttachments filters same-origin Attachment streams, deduplicates, and caps at 16 fonts', () => {
  const streams: MediaStream[] = [
    { Index: 0, Type: 'Video', Codec: 'h264' },
    { Index: 1, Type: 'Subtitle', Codec: 'ass', DeliveryUrl: '/emby/Videos/a/b/Subtitles/1/0/Stream.ass' },
    // Cross-origin and scheme-relative URLs must be rejected
    { Index: 2, Type: 'Attachment', DeliveryUrl: 'https://evil.example/font.ttf', Filename: 'evil.ttf' },
    { Index: 3, Type: 'Attachment', DeliveryUrl: '//evil.example/font.ttf', Filename: 'proto-rel.ttf' },
    { Index: 4, Type: 'Attachment', DeliveryUrl: 'javascript:alert(1)', Filename: 'xss.ttf' },
    // Missing DeliveryUrl must be ignored
    { Index: 5, Type: 'Attachment', Filename: 'missing.ttf' },
  ];

  // Add 20 valid attachment streams (plus 1 duplicate index)
  for (let i = 10; i < 30; i += 1) {
    streams.push({
      Index: i,
      Type: 'Attachment',
      DeliveryUrl: `/Videos/item-1/src-1/Attachments/${i}/Stream`,
      Filename: `subfont-${i}.otf`,
      MimeType: 'font/otf',
    });
  }
  streams.push({
    Index: 10,
    Type: 'Attachment',
    DeliveryUrl: '/Videos/item-1/src-1/Attachments/10/Stream',
    Filename: 'dup.otf',
  });

  const collected = collectFontAttachments(streams, {
    baseOrigin: 'https://goby.local',
    resolveMediaUrl: (path) => `https://goby.local/emby${path}?api_key=tok`,
  });

  assert.equal(collected.length, MAX_ASS_FONT_ATTACHMENTS);
  assert.equal(collected[0].index, 10);
  assert.equal(collected[0].filename, 'subfont-10.otf');
  assert.equal(collected[0].mimeType, 'font/otf');
  assert.equal(
    collected[0].url,
    'https://goby.local/emby/Videos/item-1/src-1/Attachments/10/Stream?api_key=tok',
  );
  assert.equal(collected[15].index, 25);
});

test('AssFontLoader caps concurrent fetches at 2 and delivers fonts incrementally as each resolves', async () => {
  const attachments = [1, 2, 3, 4, 5, 6].map((i) => makeAttachment(i));
  const gates = new Map<string, ReturnType<typeof createDeferred<Response>>>();
  let inFlight = 0;
  let maxInFlight = 0;

  const fetchImpl: typeof fetch = (input) => {
    const url = String(input);
    inFlight += 1;
    maxInFlight = Math.max(maxInFlight, inFlight);
    const gate = createDeferred<Response>();
    gates.set(url, gate);
    return gate.promise.finally(() => {
      inFlight -= 1;
    });
  };

  const loader = new AssFontLoader(fetchImpl);
  const deliveredOrder: number[] = [];

  const loadPromise = loader.load('src-concurrency', attachments, {
    onFont: (_bytes, attachment) => {
      deliveredOrder.push(attachment.index);
    },
  });

  // Wait a microtask tick for workers to start
  await Promise.resolve();
  assert.equal(inFlight, FONT_FETCH_CONCURRENCY);
  assert.equal(gates.size, 2);

  // Resolve font #2 BEFORE font #1 -> incremental delivery must emit #2 immediately!
  gates.get(attachments[1].url)!.resolve(new Response(makeBytes(128, 2)));
  await new Promise((resolve) => setTimeout(resolve, 5));
  assert.deepEqual(deliveredOrder, [2]);
  assert.equal(maxInFlight, 2);

  // Resolve remaining fonts in arbitrary order
  gates.get(attachments[2].url)!.resolve(new Response(makeBytes(128, 3)));
  await new Promise((resolve) => setTimeout(resolve, 5));
  gates.get(attachments[0].url)!.resolve(new Response(makeBytes(128, 1)));
  await new Promise((resolve) => setTimeout(resolve, 5));
  gates.get(attachments[4].url)!.resolve(new Response(makeBytes(128, 5)));
  await new Promise((resolve) => setTimeout(resolve, 5));
  gates.get(attachments[3].url)!.resolve(new Response(makeBytes(128, 4)));
  await new Promise((resolve) => setTimeout(resolve, 5));
  gates.get(attachments[5].url)!.resolve(new Response(makeBytes(128, 6)));

  const result = await loadPromise;
  assert.equal(maxInFlight, 2);
  assert.equal(result.loaded.length, 6);
  assert.equal(result.fetched, 6);
  assert.equal(result.fromCache, 0);
  assert.equal(result.totalBytes, 6 * 128);
  assert.equal(result.aborted, false);
  // Font #2 arrived first without waiting for #1
  assert.equal(deliveredOrder[0], 2);
});

test('AssFontLoader enforces 16-font limit, 16 MiB per-font cap, and 48 MiB total budget', async () => {
  // 1. 16-font cap even when caller passes 20 attachments directly
  let fetchedUrls: string[] = [];
  const countLoader = new AssFontLoader(async (input) => {
    fetchedUrls.push(String(input));
    return new Response(makeBytes(64, 1));
  });
  const twenty = Array.from({ length: 20 }, (_, i) => makeAttachment(i + 1));
  const countResult = await countLoader.load('src-16', twenty);
  assert.equal(countResult.loaded.length, MAX_ASS_FONT_ATTACHMENTS);
  assert.equal(countResult.skipped.length, 4);
  assert.equal(fetchedUrls.length, MAX_ASS_FONT_ATTACHMENTS);

  // 2. Per-font 16 MiB + 48 MiB total budget (tested with proportional small limits & full constants check)
  assert.equal(MAX_FONT_ATTACHMENT_BYTES, 16 * 1024 * 1024);
  assert.equal(MAX_TOTAL_FONT_BYTES, 48 * 1024 * 1024);

  const sizesByIndex = new Map<number, number>([
    [1, 16], // ok (total 16)
    [2, 17], // exceeds per-font limit 16 -> skipped
    [3, 16], // ok (total 32)
    [4, 16], // ok (total 48)
    [5, 8],  // total already 48 -> skipped without fetching
  ]);
  const fetchedIndices: number[] = [];
  const budgetLoader = new AssFontLoader(async (input) => {
    const match = /Attachments\/(\d+)\//.exec(String(input));
    const idx = Number(match?.[1] ?? 0);
    fetchedIndices.push(idx);
    const size = sizesByIndex.get(idx) ?? 4;
    return new Response(makeBytes(size, idx), {
      headers: { 'content-length': String(size) },
    });
  });

  const delivered: number[] = [];
  const budgetResult = await budgetLoader.load(
    'src-budget',
    [1, 2, 3, 4, 5].map((i) => makeAttachment(i)),
    {
      concurrency: 1,
      maxPerFontBytes: 16,
      maxTotalBytes: 48,
      onFont: (_bytes, att) => delivered.push(att.index),
    },
  );

  assert.deepEqual(delivered, [1, 3, 4]);
  assert.equal(budgetResult.totalBytes, 48);
  assert.deepEqual(
    budgetResult.skipped.map((a) => a.index),
    [2, 5],
  );
  // Font #5 was skipped before issuing a network request once total hit budget
  assert.equal(fetchedIndices.includes(5), false);
});

test('AssFontLoader caches payloads per MediaSourceId and deduplicates concurrent loads', async () => {
  const fetchCounts = new Map<string, number>();
  const gates = new Map<string, ReturnType<typeof createDeferred<Uint8Array>>>();

  const fetchImpl: typeof fetch = async (input) => {
    const url = String(input);
    fetchCounts.set(url, (fetchCounts.get(url) ?? 0) + 1);
    const gate = gates.get(url);
    const bytes = gate ? await gate.promise : makeBytes(32, 9);
    return new Response(new Uint8Array(bytes));
  };

  const loader = new AssFontLoader(fetchImpl);
  const attachments = [makeAttachment(1), makeAttachment(2)];
  gates.set(attachments[0].url, createDeferred<Uint8Array>());
  gates.set(attachments[1].url, createDeferred<Uint8Array>());

  // Two concurrent loads for the same MediaSourceId share in-flight fetches
  const seenA: number[] = [];
  const seenB: number[] = [];
  const pA = loader.load('src-cache', attachments, {
    onFont: (_b, att) => seenA.push(att.index),
  });
  const pB = loader.load('src-cache', attachments, {
    onFont: (_b, att) => seenB.push(att.index),
  });

  gates.get(attachments[0].url)!.resolve(makeBytes(64, 1));
  gates.get(attachments[1].url)!.resolve(makeBytes(64, 2));
  const [resA, resB] = await Promise.all([pA, pB]);

  assert.equal(fetchCounts.get(attachments[0].url), 1);
  assert.equal(fetchCounts.get(attachments[1].url), 1);
  assert.equal(resA.loaded.length, 2);
  assert.equal(resB.loaded.length, 2);
  assert.equal(seenA.length, 2);
  assert.equal(seenB.length, 2);

  // Subsequent load for same MediaSourceId hits in-memory cache with zero fetches
  const seenC: Uint8Array[] = [];
  const resC = await loader.load('src-cache', attachments, {
    onFont: (bytes) => seenC.push(bytes),
  });
  assert.equal(resC.fromCache, 2);
  assert.equal(resC.fetched, 0);
  assert.equal(fetchCounts.get(attachments[0].url), 1);
  assert.equal(seenC[0].byteLength, 64);

  // Different MediaSourceId has an isolated cache bucket
  gates.clear();
  const resOther = await loader.load('src-other', [attachments[0]]);
  assert.equal(resOther.fetched, 1);
  assert.equal(fetchCounts.get(attachments[0].url), 2);
});

test('AssFontLoader honors AbortSignal before and during in-flight fetches', async () => {
  const abortedSignals: boolean[] = [];
  const startedUrls: string[] = [];

  const fetchImpl: typeof fetch = (input, init) => {
    startedUrls.push(String(input));
    const signal = init?.signal;
    return new Promise<Response>((_resolve, reject) => {
      if (signal?.aborted) {
        abortedSignals.push(true);
        reject(new DOMException('Aborted', 'AbortError'));
        return;
      }
      signal?.addEventListener(
        'abort',
        () => {
          abortedSignals.push(true);
          reject(new DOMException('Aborted', 'AbortError'));
        },
        { once: true },
      );
    });
  };

  const loader = new AssFontLoader(fetchImpl);
  const attachments = [1, 2, 3, 4].map((i) => makeAttachment(i));

  // Pre-aborted signal makes zero network requests
  const preAborted = new AbortController();
  preAborted.abort();
  const preRes = await loader.load('src-abort-pre', attachments, {
    signal: preAborted.signal,
  });
  assert.equal(preRes.aborted, true);
  assert.equal(startedUrls.length, 0);

  // Mid-flight abort cancels active fetches and skips queued fonts
  const controller = new AbortController();
  let deliveredAfterAbort = 0;
  const inflightPromise = loader.load('src-abort-mid', attachments, {
    signal: controller.signal,
    onFont: () => {
      deliveredAfterAbort += 1;
    },
  });

  await Promise.resolve();
  assert.equal(startedUrls.length, 2);
  controller.abort();

  const midRes = await inflightPromise;
  assert.equal(midRes.aborted, true);
  assert.equal(midRes.loaded.length, 0);
  assert.equal(deliveredAfterAbort, 0);
  assert.equal(abortedSignals.length, 2);
  assert.equal(startedUrls.length, 2);
});

test('AssRendererAdapter reports bundled WASM availability and degrades safely when capabilities are absent', async () => {
  assert.equal(isBundledAssRendererAvailable(), true);
  // In Node without Worker/Canvas globals, createAssRendererAdapter safely returns UnavailableAssRendererAdapter.
  const adapter = createAssRendererAdapter();
  assert.ok(adapter instanceof UnavailableAssRendererAdapter);
  assert.equal(adapter.available, false);
  assert.equal(adapter.status, 'unavailable');

  // With browser-like capabilities, createAssRendererAdapter returns the bundled adapter.
  const capableAdapter = createAssRendererAdapter(undefined, {
    hasWebAssembly: true,
    hasWorker: true,
    hasCanvas: true,
    deviceMemory: 8,
  });
  assert.equal(capableAdapter.available, true);
  capableAdapter.destroy();

  let observedStatus = '';
  await adapter.mount({
    video: {} as HTMLVideoElement,
    canvas: {} as HTMLCanvasElement,
    onStatus: (status) => {
      observedStatus = status;
    },
  });
  assert.equal(observedStatus, 'unavailable');

  await adapter.setTrackUrl('/emby/Videos/1/2/Subtitles/3/0/Stream.ass');
  await adapter.setTrackContent('[Script Info]');
  await adapter.addFont(makeBytes(16, 1), makeAttachment(1));
  adapter.resize(1920, 1080);
  adapter.destroy();
  assert.equal(adapter.status, 'disposed');
});
