import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import test from 'node:test';
import vm from 'node:vm';

import { prepareDirectRange } from './directRange.ts';

const SW_SOURCE = readFileSync(resolve(import.meta.dirname, '../../public/goby-range-sw.js'), 'utf8');
const ORIGIN = 'https://goby.example';
const CHUNK_SIZE = 2 * 1024 * 1024;

interface SwHarness {
  dispatchMessage(data: unknown, ports: MessagePort[], clientId: string): void;
  dispatchFetch(
    url: string,
    opts?: { method?: string; headers?: Record<string, string>; clientId?: string; signal?: AbortSignal },
  ): Promise<Response> | null;
}

function createSwHarness(
  upstreamFetch: (input: string, init?: RequestInit) => Promise<Response>,
  liveClients: Set<string> = new Set(['client-a', 'client-b']),
): SwHarness {
  const listeners = new Map<string, Array<(event: any) => void>>();
  const selfObj: any = {
    location: new URL(`${ORIGIN}/goby-range-sw.js`),
    skipWaiting: () => Promise.resolve(),
    clients: {
      claim: () => Promise.resolve(),
      get: (id: string) => Promise.resolve(liveClients.has(id) ? { id } : undefined),
    },
    addEventListener(type: string, fn: (event: any) => void) {
      const list = listeners.get(type) ?? [];
      list.push(fn);
      listeners.set(type, list);
    },
  };

  const sandbox: any = {
    self: selfObj,
    fetch: upstreamFetch,
    Response,
    Request,
    Headers,
    URL,
    URLSearchParams,
    ReadableStream,
    TransformStream,
    AbortController,
    AbortSignal,
    MessageChannel,
    Uint8Array,
    TypeError,
    Error,
    Number,
    Math,
    Map,
    Set,
    Array,
    Promise,
    setTimeout,
    clearTimeout,
  };
  vm.runInNewContext(SW_SOURCE, sandbox, { filename: 'goby-range-sw.js' });

  return {
    dispatchMessage(data: unknown, ports: MessagePort[], clientId: string) {
      for (const fn of listeners.get('message') ?? []) {
        fn({ data, ports, source: { id: clientId } });
      }
    },
    dispatchFetch(url, opts = {}) {
      let responded: Promise<Response> | null = null;
      const reqHeaders = new Headers(opts.headers);
      const req = {
        method: opts.method ?? 'GET',
        url,
        headers: reqHeaders,
        credentials: 'same-origin' as RequestCredentials,
        signal: opts.signal,
      };
      const event = {
        request: req,
        clientId: opts.clientId ?? 'client-a',
        respondWith(p: Promise<Response> | Response) {
          responded = Promise.resolve(p);
        },
      };
      for (const fn of listeners.get('fetch') ?? []) {
        fn(event);
      }
      return responded;
    },
  };
}

function makePatternBuffer(size: number): Uint8Array<ArrayBuffer> {
  const buf = new Uint8Array(new ArrayBuffer(size));
  for (let i = 0; i < size; i += 4096) {
    const end = Math.min(size, i + 4096);
    const val = ((i / 4096) * 37 + 13) & 0xff;
    buf.fill(val, i, end);
    buf[i] = (i >>> 16) & 0xff;
    if (i + 1 < size) buf[i + 1] = (i >>> 8) & 0xff;
  }
  return buf;
}

async function readAllBytes(resp: Response): Promise<Uint8Array> {
  assert.ok(resp.body, 'expected readable body');
  const reader = resp.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  while (true) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    total += value.byteLength;
  }
  const out = new Uint8Array(total);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.byteLength;
  }
  return out;
}

function makeRangeServer(
  data: Uint8Array<ArrayBuffer>,
  opts: {
    etag?: string | null;
    parallelLimit?: () => string | null;
    sliceSize?: number;
    sliceDelayMs?: number;
    onChunkRequest?: (info: {
      url: string;
      start: number;
      end: number;
      ifRange: string | null;
      signal: AbortSignal | null | undefined;
      index: number;
    }) => Response | void;
  } = {},
) {
  let active = 0;
  let peak = 0;
  let abortedCount = 0;
  let reqIdx = 0;
  const requestedRanges: Array<[number, number]> = [];
  const requestedUrls: string[] = [];

  const fetchImpl = async (input: string, init?: RequestInit): Promise<Response> => {
    const index = reqIdx++;
    requestedUrls.push(input);
    const headers = new Headers(init?.headers);
    const rangeHdr = headers.get('Range');
    const ifRange = headers.get('If-Range');
    const signal = init?.signal;

    if (!rangeHdr) {
      const respHeaders = new Headers({
        'Content-Type': 'video/mp4',
        'Accept-Ranges': 'bytes',
        'Content-Length': String(data.byteLength),
      });
      if (opts.etag !== null) respHeaders.set('ETag', opts.etag ?? '"a42-r1-test"');
      const pl = opts.parallelLimit?.();
      if (pl !== null && pl !== undefined) respHeaders.set('X-Goby-Parallel-Limit', pl);
      return new Response(data, { status: 200, headers: respHeaders });
    }

    const m = /^bytes=(\d+)-(\d*)$/.exec(rangeHdr);
    assert.ok(m, `unexpected Range header: ${rangeHdr}`);
    const start = Number(m[1]);
    const end = m[2] === '' ? data.byteLength - 1 : Math.min(Number(m[2]), data.byteLength - 1);
    requestedRanges.push([start, end]);

    const override = opts.onChunkRequest?.({ url: input, start, end, ifRange, signal, index });
    if (override) return override;

    active++;
    peak = Math.max(peak, active);
    let finished = false;
    const release = (wasAborted: boolean) => {
      if (finished) return;
      finished = true;
      active--;
      if (wasAborted) abortedCount++;
    };

    const slice = data.subarray(start, end + 1);
    const sliceSize = opts.sliceSize ?? 64 * 1024;
    const delayMs = opts.sliceDelayMs ?? 1;

    const stream = new ReadableStream<Uint8Array>({
      start(ctrl) {
        let off = 0;
        let timer: ReturnType<typeof setTimeout> | null = null;
        const onAbort = () => {
          if (timer) clearTimeout(timer);
          release(true);
          try {
            ctrl.error(new DOMException('Aborted', 'AbortError'));
          } catch {}
        };
        if (signal?.aborted) {
          onAbort();
          return;
        }
        signal?.addEventListener('abort', onAbort, { once: true });

        const step = () => {
          if (finished || signal?.aborted) return;
          const next = Math.min(off + sliceSize, slice.byteLength);
          ctrl.enqueue(slice.subarray(off, next));
          off = next;
          if (off >= slice.byteLength) {
            signal?.removeEventListener('abort', onAbort);
            release(false);
            ctrl.close();
          } else {
            timer = setTimeout(step, delayMs);
          }
        };
        timer = setTimeout(step, delayMs);
      },
      cancel() {
        release(true);
      },
    });

    const respHeaders = new Headers({
      'Content-Type': 'video/mp4',
      'Accept-Ranges': 'bytes',
      'Content-Range': `bytes ${start}-${end}/${data.byteLength}`,
      'Content-Length': String(slice.byteLength),
    });
    if (opts.etag !== null) respHeaders.set('ETag', opts.etag ?? '"a42-r1-test"');
    const pl = opts.parallelLimit?.();
    if (pl !== null && pl !== undefined) respHeaders.set('X-Goby-Parallel-Limit', pl);

    return new Response(stream, { status: 206, headers: respHeaders });
  };

  return {
    fetchImpl,
    getStats: () => ({ active, peak, abortedCount, requestedRanges, requestedUrls }),
  };
}

function withMockBrowserEnv(
  overrides: {
    isSecureContext?: boolean;
    hasTransformStream?: boolean;
    serviceWorker?: any;
    href?: string;
  },
  fn: () => Promise<void>,
): Promise<void> {
  const prevWindow = Object.getOwnPropertyDescriptor(globalThis, 'window');
  const prevNavigator = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
  const prevTransform = Object.getOwnPropertyDescriptor(globalThis, 'TransformStream');

  const href = overrides.href ?? `${ORIGIN}/watch/42`;
  const loc = new URL(href);
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: {
      isSecureContext: overrides.isSecureContext ?? true,
      location: { href: loc.href, origin: loc.origin, pathname: loc.pathname },
    },
  });
  Object.defineProperty(globalThis, 'navigator', {
    configurable: true,
    value: overrides.serviceWorker === undefined ? {} : { serviceWorker: overrides.serviceWorker },
  });
  if (overrides.hasTransformStream === false) {
    Object.defineProperty(globalThis, 'TransformStream', {
      configurable: true,
      value: undefined,
    });
  }

  return fn().finally(() => {
    if (prevWindow) Object.defineProperty(globalThis, 'window', prevWindow);
    else delete (globalThis as any).window;
    if (prevNavigator) Object.defineProperty(globalThis, 'navigator', prevNavigator);
    else delete (globalThis as any).navigator;
    if (prevTransform) Object.defineProperty(globalThis, 'TransformStream', prevTransform);
  });
}

function createConnectedSwContainer(harness: SwHarness, clientId = 'client-a') {
  const listeners = new Map<string, Set<() => void>>();
  const controller = {
    scriptURL: `${ORIGIN}/goby-range-sw.js`,
    state: 'activated',
    postMessage(data: unknown, transfer?: Transferable[]) {
      harness.dispatchMessage(data, (transfer ?? []) as MessagePort[], clientId);
    },
  };
  return {
    controller,
    registerCalls: 0,
    async getRegistration() {
      return { scope: `${ORIGIN}/`, active: controller, waiting: null, installing: null };
    },
    async register() {
      this.registerCalls++;
      return { scope: `${ORIGIN}/`, active: controller, waiting: null, installing: null };
    },
    addEventListener(type: string, cb: () => void) {
      const set = listeners.get(type) ?? new Set();
      set.add(cb);
      listeners.set(type, set);
    },
    removeEventListener(type: string, cb: () => void) {
      listeners.get(type)?.delete(cb);
    },
  };
}

test('prepareDirectRange falls back cleanly to original URL when ineligible or unsupported', async () => {
  const ctrl = new AbortController();
  const url = '/media/v1/assets/42/direct?ticket=tok1';

  // Insecure context
  await withMockBrowserEnv({ isSecureContext: false, serviceWorker: {} }, async () => {
    assert.equal(await prepareDirectRange(url, 4, ctrl.signal, () => {}), url);
  });

  // Missing TransformStream
  await withMockBrowserEnv({ isSecureContext: true, hasTransformStream: false, serviceWorker: {} }, async () => {
    assert.equal(await prepareDirectRange(url, 4, ctrl.signal, () => {}), url);
  });

  // Cross-origin and non-direct paths
  const harness = createSwHarness(async () => new Response('ok'));
  const sw = createConnectedSwContainer(harness);
  await withMockBrowserEnv({ serviceWorker: sw }, async () => {
    const cross = 'https://cdn.other.example/media/v1/assets/42/direct?ticket=tok1';
    assert.equal(await prepareDirectRange(cross, 4, ctrl.signal, () => {}), cross);

    for (const badPath of [
      '/media/v1/assets/42/download?ticket=tok1',
      '/media/v1/assets/42/remux/master.m3u8?ticket=tok1',
      '/media/v1/assets/../direct?ticket=tok1',
      '/api/v1/items',
    ]) {
      assert.equal(await prepareDirectRange(badPath, 4, ctrl.signal, () => {}), badPath);
    }

    // Already aborted signal
    const aborted = new AbortController();
    aborted.abort();
    assert.equal(await prepareDirectRange(url, 4, aborted.signal, () => {}), url);
  });
});

test('prepareDirectRange never clobbers an unrelated root service worker', async () => {
  let registerCalls = 0;
  const unrelatedController = { scriptURL: `${ORIGIN}/app-pwa-sw.js`, state: 'activated' };
  const swWithController = {
    controller: unrelatedController,
    getRegistration: async () => ({
      scope: `${ORIGIN}/`,
      active: unrelatedController,
      waiting: null,
      installing: null,
    }),
    register: async () => {
      registerCalls++;
      throw new Error('must not call register');
    },
    addEventListener() {},
    removeEventListener() {},
  };

  const url = '/media/v1/assets/42/direct?ticket=tok1';
  const ctrl = new AbortController();

  await withMockBrowserEnv({ serviceWorker: swWithController }, async () => {
    assert.equal(await prepareDirectRange(url, 4, ctrl.signal, () => {}), url);
    assert.equal(registerCalls, 0);
  });

  // No controller yet, but an unrelated root registration exists at '/'
  const swWithRootReg = {
    controller: null,
    getRegistration: async () => ({
      scope: `${ORIGIN}/`,
      active: null,
      waiting: { scriptURL: `${ORIGIN}/other-sw.js`, state: 'installed' },
      installing: null,
    }),
    register: async () => {
      registerCalls++;
      throw new Error('must not call register');
    },
    addEventListener() {},
    removeEventListener() {},
  };

  await withMockBrowserEnv({ serviceWorker: swWithRootReg }, async () => {
    assert.equal(await prepareDirectRange(url, 4, ctrl.signal, () => {}), url);
    assert.equal(registerCalls, 0);
  });

  // Shift+Reload bypass: our SW is already activated, controller is null -> fail fast
  const swBypass = {
    controller: null,
    getRegistration: async () => ({
      scope: `${ORIGIN}/`,
      active: { scriptURL: `${ORIGIN}/goby-range-sw.js`, state: 'activated' },
      waiting: null,
      installing: null,
    }),
    register: async () => {
      registerCalls++;
      return {
        scope: `${ORIGIN}/`,
        active: { scriptURL: `${ORIGIN}/goby-range-sw.js`, state: 'activated' },
        waiting: null,
        installing: null,
      };
    },
    addEventListener() {},
    removeEventListener() {},
  };
  const start = Date.now();
  await withMockBrowserEnv({ serviceWorker: swBypass }, async () => {
    assert.equal(await prepareDirectRange(url, 4, ctrl.signal, () => {}), url);
  });
  assert.ok(Date.now() - start < 500, 'bypass fallback should fail fast without waiting for timeout');
});

test('width=1 bridges with distinct URL, reports real downloaded bytes, and ignores non-opted-in requests', async () => {
  const data = makePatternBuffer(512 * 1024);
  const server = makeRangeServer(data, { sliceSize: 64 * 1024, sliceDelayMs: 1 });
  const harness = createSwHarness(server.fetchImpl);
  const sw = createConnectedSwContainer(harness, 'client-a');

  // Non-opted-in requests must be completely ignored by SW (respondWith not called).
  assert.equal(harness.dispatchFetch(`${ORIGIN}/media/v1/assets/42/direct?ticket=raw`), null);
  assert.equal(harness.dispatchFetch(`${ORIGIN}/index.html?__goby_range=abc`), null);
  assert.equal(harness.dispatchFetch(`${ORIGIN}/media/v1/assets/42/download?__goby_range=abc`), null);
  assert.equal(
    harness.dispatchFetch(`${ORIGIN}/media/v1/assets/42/direct?ticket=raw&__goby_range=abc`, { method: 'HEAD' }),
    null,
  );

  const ctrl = new AbortController();
  let observedBytes = 0;
  const origUrl = '/media/v1/assets/42/direct?ticket=keep%2Bexact';

  await withMockBrowserEnv({ serviceWorker: sw }, async () => {
    const bridged = await prepareDirectRange(origUrl, 1, ctrl.signal, (n) => {
      observedBytes += n;
    });
    assert.notEqual(bridged, origUrl, 'bridged width=1 URL must differ from original URL');
    assert.ok(bridged.startsWith('/media/v1/assets/42/direct?ticket=keep%2Bexact&__goby_range='));

    const respPromise = harness.dispatchFetch(`${ORIGIN}${bridged}`, {
      headers: { Range: 'bytes=0-' },
      clientId: 'client-a',
    });
    assert.ok(respPromise);
    const resp = await respPromise;
    assert.equal(resp.status, 206);
    const received = await readAllBytes(resp);
    assert.deepEqual(received, data);
    await new Promise((r) => setTimeout(r, 40));

    assert.equal(observedBytes, data.byteLength);
    assert.equal(server.getStats().peak, 1);
    assert.equal(server.getStats().requestedUrls[0], `${ORIGIN}/media/v1/assets/42/direct?ticket=keep%2Bexact`);
    ctrl.abort();
  });
});

test('width=4 streams parallel byte ranges, bounds lookahead memory, and reports network-only bytes', async () => {
  // 12 MiB file = 6 chunks of 2 MiB
  const data = makePatternBuffer(6 * CHUNK_SIZE);
  const server = makeRangeServer(data, {
    sliceSize: 256 * 1024,
    sliceDelayMs: 2,
    parallelLimit: () => '4',
  });
  const harness = createSwHarness(server.fetchImpl);
  const sw = createConnectedSwContainer(harness, 'client-a');

  const ctrl = new AbortController();
  let observedBytes = 0;

  await withMockBrowserEnv({ serviceWorker: sw }, async () => {
    const bridged = await prepareDirectRange('/media/v1/assets/7/direct?ticket=t7', 4, ctrl.signal, (n) => {
      observedBytes += n;
    });

    const respPromise = harness.dispatchFetch(`${ORIGIN}${bridged}`, {
      headers: { Range: 'bytes=0-' },
      clientId: 'client-a',
    });
    assert.ok(respPromise);
    const resp = await respPromise;
    assert.equal(resp.status, 206);
    assert.equal(resp.headers.get('Content-Range'), `bytes 0-${data.byteLength - 1}/${data.byteLength}`);
    assert.equal(resp.headers.get('Content-Length'), String(data.byteLength));
    assert.equal(resp.headers.get('Accept-Ranges'), 'bytes');

    // Read ONLY one slice from chunk 0, then pause to prove bounded lookahead & network-only onBytes.
    const reader = resp.body!.getReader();
    const first = await reader.read();
    assert.equal(first.done, false);
    const firstLen = first.value!.byteLength;
    assert.ok(firstLen < CHUNK_SIZE);

    // Wait for lookahead chunks 1, 2, 3 to finish downloading over the network.
    await new Promise((r) => setTimeout(r, 80));

    // Must NOT buffer whole file: only chunks 0..3 (<= 4 chunks) should have been requested!
    const pausedRanges = server.getStats().requestedRanges;
    assert.equal(pausedRanges.length, 4, `expected bounded 4 chunks, got ${pausedRanges.length}`);
    assert.equal(server.getStats().peak, 4, 'expected peak concurrency of 4');

    // Network-only observation: lookahead chunks 1..3 already downloaded over the network (6 MiB)
    // even though consumer only consumed firstLen (< 2 MiB)!
    assert.ok(
      observedBytes >= 3 * CHUNK_SIZE + firstLen,
      `expected network bytes (${observedBytes}) to include downloaded lookahead chunks`,
    );
    const bytesBeforeDrainingLookahead = observedBytes;

    // Drain the rest of the 12 MiB file and verify byte-for-byte integrity and exact total onBytes.
    const pieces: Uint8Array[] = [first.value!];
    let total = firstLen;
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      pieces.push(value);
      total += value.byteLength;
    }
    await new Promise((r) => setTimeout(r, 40));

    assert.equal(total, data.byteLength);
    const assembled = new Uint8Array(total);
    let off = 0;
    for (const p of pieces) {
      assembled.set(p, off);
      off += p.byteLength;
    }
    assert.deepEqual(assembled, data);
    // Total reported bytes must equal exact file size (no double-counting when draining buffered lookahead!).
    assert.equal(observedBytes, data.byteLength);
    assert.ok(bytesBeforeDrainingLookahead < data.byteLength);
    // Upstream never received __goby_range.
    for (const u of server.getStats().requestedUrls) {
      assert.equal(u, `${ORIGIN}/media/v1/assets/7/direct?ticket=t7`);
    }
    ctrl.abort();
  });
});

test('X-Goby-Parallel-Limit: 1 keeps concurrency at 1 initially and dynamically when switched off mid-stream', async () => {
  const data = makePatternBuffer(5 * CHUNK_SIZE);

  // Case A: Server returns X-Goby-Parallel-Limit: 1 from the start
  {
    const server = makeRangeServer(data, {
      sliceSize: 512 * 1024,
      sliceDelayMs: 2,
      parallelLimit: () => '1',
    });
    const harness = createSwHarness(server.fetchImpl);
    const sw = createConnectedSwContainer(harness, 'client-a');
    const ctrl = new AbortController();

    await withMockBrowserEnv({ serviceWorker: sw }, async () => {
      const bridged = await prepareDirectRange('/media/v1/assets/9/direct?ticket=t9', 4, ctrl.signal, () => {});
      const resp = await harness.dispatchFetch(`${ORIGIN}${bridged}`, {
        headers: { Range: 'bytes=0-' },
        clientId: 'client-a',
      })!;
      const received = await readAllBytes(resp);
      assert.deepEqual(received, data);
      assert.equal(server.getStats().peak, 1, 'X-Goby-Parallel-Limit: 1 must keep peak concurrency at 1');
      ctrl.abort();
    });
  }

  // Case B: Server starts at 4, then switches to 1 mid-stream -> aborts speculative chunks and drops to 1
  {
    let limit = '4';
    let requestsAfterSwitch = 0;
    let activeAfterSwitch = 0;
    let peakAfterSwitch = 0;
    let switched = false;

    const baseServer = makeRangeServer(data, {
      sliceSize: 256 * 1024,
      sliceDelayMs: 4,
      parallelLimit: () => limit,
    });
    const wrappedFetch = async (input: string, init?: RequestInit): Promise<Response> => {
      const idx = baseServer.getStats().requestedRanges.length;
      if (idx === 1) {
        limit = '1';
      }
      const isAfter = switched;
      if (isAfter) {
        requestsAfterSwitch++;
        activeAfterSwitch++;
        peakAfterSwitch = Math.max(peakAfterSwitch, activeAfterSwitch);
      }
      const resp = await baseServer.fetchImpl(input, init);
      if (idx === 1) switched = true;
      if (!isAfter || !resp.body) return resp;
      const reader = resp.body.getReader();
      const tracked = new ReadableStream<Uint8Array>({
        async pull(ctrl) {
          const r = await reader.read();
          if (r.done) {
            activeAfterSwitch--;
            ctrl.close();
          } else {
            ctrl.enqueue(r.value);
          }
        },
        cancel() {
          activeAfterSwitch--;
          return reader.cancel();
        },
      });
      return new Response(tracked, { status: resp.status, headers: resp.headers });
    };

    const harness = createSwHarness(wrappedFetch);
    const sw = createConnectedSwContainer(harness, 'client-a');
    const ctrl = new AbortController();

    await withMockBrowserEnv({ serviceWorker: sw }, async () => {
      const bridged = await prepareDirectRange('/media/v1/assets/10/direct?ticket=t10', 4, ctrl.signal, () => {});
      const resp = await harness.dispatchFetch(`${ORIGIN}${bridged}`, {
        headers: { Range: 'bytes=0-' },
        clientId: 'client-a',
      })!;
      const received = await readAllBytes(resp);
      assert.deepEqual(received, data);
      assert.ok(requestsAfterSwitch >= 2, 'expected sequential chunks after switch-off');
      assert.equal(peakAfterSwitch, 1, 'concurrency must drop to 1 after X-Goby-Parallel-Limit switches to 1');
      ctrl.abort();
    });
  }
});

test('a live four-to-two downgrade keeps the nearest range despite stale higher headers', async () => {
  const data = makePatternBuffer(6 * CHUNK_SIZE);
  let index = 0;
  const server = makeRangeServer(data, {
    parallelLimit: () => index++ === 1 ? '2' : '4', sliceSize: 256 * 1024, sliceDelayMs: 2,
  });
  const harness = createSwHarness(server.fetchImpl);
  const sw = createConnectedSwContainer(harness);
  const ac = new AbortController();
  await withMockBrowserEnv({ serviceWorker: sw }, async () => {
    try {
      const src = await prepareDirectRange('/media/v1/assets/9/direct', 4, ac.signal, () => {});
      const response = await harness.dispatchFetch(`${ORIGIN}${src}`, { headers: { Range: 'bytes=0-' } })!;
      const reader = response.body!.getReader();
      let received = 0;
      while (received < CHUNK_SIZE) received += (await reader.read()).value!.byteLength;
      const next = await reader.read();
      received += next.value!.byteLength;
      const indices = () => server.getStats().requestedRanges.map(([start]) => start / CHUNK_SIZE);
      assert.deepEqual(indices(), [0, 1, 2, 3, 2]);
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        received += value.byteLength;
      }
      assert.equal(received, data.length);
      assert.deepEqual(indices(), [0, 1, 2, 3, 2, 3, 4, 5]);
    } finally { ac.abort(); }
  });
});

test('validates ETag, total size, Content-Range, Content-Length, and falls back when ETag is weak/missing', async () => {
  const data = makePatternBuffer(3 * CHUNK_SIZE);

  async function expectStreamFailure(
    onChunkRequest: NonNullable<Parameters<typeof makeRangeServer>[1]>['onChunkRequest'],
    label: string,
  ) {
    const server = makeRangeServer(data, { sliceSize: 512 * 1024, sliceDelayMs: 1, onChunkRequest });
    const harness = createSwHarness(server.fetchImpl);
    const sw = createConnectedSwContainer(harness, 'client-a');
    const ctrl = new AbortController();

    await withMockBrowserEnv({ serviceWorker: sw }, async () => {
      const bridged = await prepareDirectRange('/media/v1/assets/11/direct?ticket=t11', 4, ctrl.signal, () => {});
      const resp = await harness.dispatchFetch(`${ORIGIN}${bridged}`, {
        headers: { Range: 'bytes=0-' },
        clientId: 'client-a',
      })!;
      await assert.rejects(() => readAllBytes(resp), `${label} must fail stream`);
      ctrl.abort();
    });
  }

  // 1. ETag mismatch on chunk 1
  await expectStreamFailure(({ index, start, end }) => {
    if (index !== 1) return;
    return new Response(data.subarray(start, end + 1), {
      status: 206,
      headers: {
        ETag: '"a11-r2-changed"',
        'Content-Range': `bytes ${start}-${end}/${data.byteLength}`,
        'Content-Length': String(end - start + 1),
      },
    });
  }, 'ETag mismatch');

  // 2. Total size changed in Content-Range on chunk 1
  await expectStreamFailure(({ index, start, end }) => {
    if (index !== 1) return;
    return new Response(data.subarray(start, end + 1), {
      status: 206,
      headers: {
        ETag: '"a42-r1-test"',
        'Content-Range': `bytes ${start}-${end}/${data.byteLength + 1024}`,
        'Content-Length': String(end - start + 1),
      },
    });
  }, 'total size mismatch');

  // 3. Wrong Content-Range end offset on chunk 1
  await expectStreamFailure(({ index, start, end }) => {
    if (index !== 1) return;
    return new Response(data.subarray(start, end), {
      status: 206,
      headers: {
        ETag: '"a42-r1-test"',
        'Content-Range': `bytes ${start}-${end - 1}/${data.byteLength}`,
        'Content-Length': String(end - start),
      },
    });
  }, 'Content-Range end mismatch');

  // 4. Truncated body on chunk 1
  await expectStreamFailure(({ index, start, end }) => {
    if (index !== 1) return;
    return new Response(data.subarray(start, start + 1024), {
      status: 206,
      headers: {
        ETag: '"a42-r1-test"',
        'Content-Range': `bytes ${start}-${end}/${data.byteLength}`,
        'Content-Length': String(end - start + 1),
      },
    });
  }, 'truncated body');

  // 5. Missing/weak ETag on chunk 0 falls back safely to single passthrough without stitching
  {
    const server = makeRangeServer(data, { etag: 'W/"weak-tag"', sliceSize: 512 * 1024, sliceDelayMs: 1 });
    const harness = createSwHarness(server.fetchImpl);
    const sw = createConnectedSwContainer(harness, 'client-a');
    const ctrl = new AbortController();

    await withMockBrowserEnv({ serviceWorker: sw }, async () => {
      const bridged = await prepareDirectRange('/media/v1/assets/12/direct?ticket=t12', 4, ctrl.signal, () => {});
      const resp = await harness.dispatchFetch(`${ORIGIN}${bridged}`, {
        headers: { Range: 'bytes=0-' },
        clientId: 'client-a',
      })!;
      const received = await readAllBytes(resp);
      assert.deepEqual(received, data);
      // Fallback issued the original open-ended Range: bytes=0- as a single passthrough after chunk 0 check
      const ranges = server.getStats().requestedRanges;
      assert.deepEqual(ranges[ranges.length - 1], [0, data.byteLength - 1]);
      ctrl.abort();
    });
  }
});

test('cancels in-flight upstream fetches on seek (stream cancel) and session disposal, and isolates clients', async () => {
  const data = makePatternBuffer(5 * CHUNK_SIZE);
  const server = makeRangeServer(data, { sliceSize: 64 * 1024, sliceDelayMs: 10 });
  const harness = createSwHarness(server.fetchImpl);
  const sw = createConnectedSwContainer(harness, 'client-a');

  // 1. Seek cancellation via ReadableStream.cancel()
  {
    const ctrl = new AbortController();
    await withMockBrowserEnv({ serviceWorker: sw }, async () => {
      const bridged = await prepareDirectRange('/media/v1/assets/20/direct?ticket=secret-a', 4, ctrl.signal, () => {});
      const resp = await harness.dispatchFetch(`${ORIGIN}${bridged}`, {
        headers: { Range: 'bytes=0-' },
        clientId: 'client-a',
      })!;
      const reader = resp.body!.getReader();
      await reader.read(); // start chunk 0 + lookahead chunks 1..3
      await new Promise((r) => setTimeout(r, 15));
      assert.ok(server.getStats().active >= 2, 'expected parallel chunks active before seek cancel');

      await reader.cancel();
      await new Promise((r) => setTimeout(r, 20));
      assert.equal(server.getStats().active, 0, 'all upstream fetches must abort on stream cancel');
      assert.ok(server.getStats().abortedCount >= 2);
      ctrl.abort();
    });
  }

  // 2. Client isolation & disposal via AbortSignal
  {
    const server2 = makeRangeServer(data, { sliceSize: 64 * 1024, sliceDelayMs: 10 });
    const harness2 = createSwHarness(server2.fetchImpl);
    const sw2 = createConnectedSwContainer(harness2, 'client-a');
    const ctrl = new AbortController();
    let tabABytes = 0;

    await withMockBrowserEnv({ serviceWorker: sw2 }, async () => {
      const bridged = await prepareDirectRange('/media/v1/assets/21/direct?ticket=secret-a', 4, ctrl.signal, (n) => {
        tabABytes += n;
      });

      // Another tab (client-b) tries to use Tab A's sessionId -> isolated passthrough, zero stats to Tab A
      const foreignResp = await harness2.dispatchFetch(`${ORIGIN}${bridged}`, {
        headers: { Range: 'bytes=0-65535' },
        clientId: 'client-b',
      })!;
      await readAllBytes(foreignResp);
      await new Promise((r) => setTimeout(r, 40));
      assert.equal(tabABytes, 0, 'foreign client must never trigger Tab A session or onBytes');

      // Start Tab A stream, then dispose via AbortController.abort()
      const resp = await harness2.dispatchFetch(`${ORIGIN}${bridged}`, {
        headers: { Range: 'bytes=0-' },
        clientId: 'client-a',
      })!;
      const reader = resp.body!.getReader();
      await reader.read();
      await new Promise((r) => setTimeout(r, 15));
      assert.ok(server2.getStats().active >= 2);

      ctrl.abort();
      await new Promise((r) => setTimeout(r, 30));
      assert.equal(server2.getStats().active, 0, 'disposing signal must abort all active upstream fetches');
      const bytesAfterAbort = tabABytes;
      await new Promise((r) => setTimeout(r, 40));
      assert.equal(tabABytes, bytesAfterAbort, 'onBytes must not fire after signal abort');
    });
  }
});
