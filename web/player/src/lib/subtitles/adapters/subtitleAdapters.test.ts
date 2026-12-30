import assert from 'node:assert/strict';
import test from 'node:test';
import type {
  JassubConstructorOptions,
  JassubInstanceLike,
  JassubRuntimeBundle,
} from '../ass/jassubRuntime.ts';
import type { SubtitleVideoFitMode } from '../bitmap/renderer.ts';
import type { LocalSubtitleTrack } from '../localSubtitle.ts';
import type { PgsCanvasRendererOptions } from '../pgs/renderer.ts';
import type { VobSubCanvasRendererOptions } from '../vobsub/renderer.ts';
import { AssSubtitleAdapter } from './assAdapter.ts';
import { PgsSubtitleAdapter } from './pgsAdapter.ts';
import { VobSubSubtitleAdapter } from './vobsubAdapter.ts';
import {
  VttSubtitleAdapter,
  createSubtitleAdapter,
  getSubtitleSourceIdentityKey,
  isTransientSubtitleFetchError,
  resolveSubtitleSource,
  type PgsRendererLike,
  type SubtitleAdapterMountContext,
  type SubtitleSessionLike,
  type VobSubRendererLike,
} from './index.ts';

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => setImmediate(resolve));
}

function makeFakeHost(): {
  host: HTMLDivElement;
  replaceChildrenCalls: number;
} {
  const state = { replaceChildrenCalls: 0 };
  const host = {
    replaceChildren() {
      state.replaceChildrenCalls += 1;
    },
  } as unknown as HTMLDivElement;
  return {
    host,
    get replaceChildrenCalls() {
      return state.replaceChildrenCalls;
    },
  };
}

function makeMountContext(overrides: Partial<SubtitleAdapterMountContext> = {}): {
  ctx: SubtitleAdapterMountContext;
  vttUrls: string[];
  vttLineUpdates: Array<readonly string[]>;
  notifications: string[];
  fallbacks: number;
  hostTracker: ReturnType<typeof makeFakeHost>;
} {
  const vttUrls: string[] = [];
  const vttLineUpdates: Array<readonly string[]> = [];
  const notifications: string[] = [];
  let fallbacks = 0;
  const hostTracker = makeFakeHost();

  const ctx: SubtitleAdapterMountContext = {
    video: { textTracks: [], currentTime: 0, paused: true } as unknown as HTMLVideoElement,
    assHost: hostTracker.host,
    bitmapCanvas: {} as unknown as HTMLCanvasElement,
    offsetMs: 0,
    bottomOffset: 0,
    videoFit: 'contain',
    onVttBlobUrlChange: (url) => vttUrls.push(url),
    onVttLinesChange: (lines) => vttLineUpdates.push(lines),
    onNotify: (msg) => notifications.push(msg),
    onFallbackRenegotiate: () => {
      fallbacks += 1;
    },
    ...overrides,
  };

  return {
    ctx,
    vttUrls,
    vttLineUpdates,
    notifications,
    get fallbacks() {
      return fallbacks;
    },
    hostTracker,
  };
}

const dummyJassubRuntime = async (): Promise<JassubRuntimeBundle> => ({
  createInstance: () => {
    throw new Error('not expected to instantiate');
  },
  assets: {
    workerUrl: '/worker.js',
    modernWasmUrl: '/jassub-modern.wasm',
    modernWasmWorkerUrl: '/jassub-modern-worker.js',
    defaultFontUrl: '/default.woff2',
  },
});

const identityUrl = (raw: string) => (raw.startsWith('/') ? `https://media.local${raw}` : raw);

test('isTransientSubtitleFetchError classifies network errors, 429, and 5xx as transient', () => {
  assert.equal(isTransientSubtitleFetchError(new TypeError('Failed to fetch')), true);
  assert.equal(isTransientSubtitleFetchError(new Error('HTTP 429 Too Many Requests')), true);
  assert.equal(isTransientSubtitleFetchError(new Error('HTTP 502 Bad Gateway')), true);
  assert.equal(isTransientSubtitleFetchError(new Error('HTTP 503')), true);
  assert.equal(isTransientSubtitleFetchError(new Error('HTTP 404 Not Found')), false);
  assert.equal(isTransientSubtitleFetchError(new Error('WASM OOM')), false);
  assert.equal(isTransientSubtitleFetchError('string error'), false);
});

test('resolveSubtitleSource selects local VTT, ASS (with session fonts), and PGS tracks', () => {
  const session: SubtitleSessionLike = {
    subtitle_tracks: [],
    font_urls: ['/fonts/a.woff2', '/fonts/b.ttf'],
  };

  const localVtt: LocalSubtitleTrack = {
    id: 'local:1',
    filename: 'en.srt',
    label: 'en',
    codec: 'vtt',
    content: 'WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n',
  };
  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: -1,
      localSubtitle: localVtt,
      resolveMediaUrl: identityUrl,
    }),
    { kind: 'vtt', origin: 'local', rawVtt: localVtt.content },
  );

  const localAss: LocalSubtitleTrack = {
    id: 'local:2',
    filename: 'jp.ass',
    label: 'jp',
    codec: 'ass',
    content: '[Script Info]\nTitle: Test\n',
  };
  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: -1,
      localSubtitle: localAss,
      resolveMediaUrl: identityUrl,
    }),
    {
      kind: 'ass',
      origin: 'local',
      content: localAss.content,
      fontUrls: ['https://media.local/fonts/a.woff2', 'https://media.local/fonts/b.ttf'],
    },
  );

  const localPgs: LocalSubtitleTrack = {
    id: 'local:3',
    filename: 'bd.sup',
    label: 'bd',
    codec: 'pgs',
    content: '',
    objectUrl: 'blob:local-pgs-1',
  };
  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: -1,
      localSubtitle: localPgs,
      resolveMediaUrl: identityUrl,
    }),
    { kind: 'pgs', origin: 'local', url: 'blob:local-pgs-1' },
  );

  // Missing objectUrl for local PGS resolves cleanly to null.
  assert.equal(
    resolveSubtitleSource({
      session,
      selectedSubIdx: -1,
      localSubtitle: { ...localPgs, objectUrl: undefined },
      resolveMediaUrl: identityUrl,
    }),
    null,
  );
});

test('resolveSubtitleSource selects server tracks, respects burn_in, capabilities, and font fallback', () => {
  const session: SubtitleSessionLike = {
    subtitle_delivery: 'client',
    font_urls: ['/fonts/session.woff2'],
    subtitle_tracks: [
      { index: 0, codec: 'webvtt', url: '/subs/0.vtt' },
      { index: 1, codec: 'ass', url: '/subs/1.ass', font_urls: ['/fonts/track.woff2'] },
      { index: 2, codec: 'ssa', url: '/subs/2.ssa' },
      { index: 3, codec: 'hdmv_pgs_subtitle', url: '/subs/3.sup', manifest_url: '/subs/3/manifest.json' },
      { index: 4, codec: 'dvd_subtitle', url: '/subs/4.gvob' },
      { index: 5, codec: 'unknown_codec', url: '/subs/5.bin' },
    ],
  };

  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: 0,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
    }),
    { kind: 'vtt', origin: 'server', url: 'https://media.local/subs/0.vtt' },
  );

  // Track-specific font_urls take priority over session font_urls.
  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: 1,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
    }),
    {
      kind: 'ass',
      origin: 'server',
      url: 'https://media.local/subs/1.ass',
      fontUrls: ['https://media.local/fonts/track.woff2'],
    },
  );

  // Track without font_urls falls back to session font_urls.
  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: 2,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
    }),
    {
      kind: 'ass',
      origin: 'server',
      url: 'https://media.local/subs/2.ssa',
      fontUrls: ['https://media.local/fonts/session.woff2'],
    },
  );

  // PGS requires capability check.
  assert.equal(
    resolveSubtitleSource({
      session,
      selectedSubIdx: 3,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
      canRenderPgs: () => false,
    }),
    null,
  );
  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: 3,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
      canRenderPgs: () => true,
    }),
    {
      kind: 'pgs',
      origin: 'server',
      url: 'https://media.local/subs/3.sup',
      manifestUrl: 'https://media.local/subs/3/manifest.json',
    },
  );

  // VobSub requires capability check.
  assert.equal(
    resolveSubtitleSource({
      session,
      selectedSubIdx: 4,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
      canRenderVobSub: () => false,
    }),
    null,
  );
  assert.deepEqual(
    resolveSubtitleSource({
      session,
      selectedSubIdx: 4,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
      canRenderVobSub: () => true,
    }),
    { kind: 'vobsub', origin: 'server', url: 'https://media.local/subs/4.gvob' },
  );

  // Unknown codec, burn_in, and disabled track index all return null.
  assert.equal(
    resolveSubtitleSource({ session, selectedSubIdx: 5, localSubtitle: null, resolveMediaUrl: identityUrl }),
    null,
  );
  assert.equal(
    resolveSubtitleSource({
      session: { ...session, subtitle_delivery: 'burn_in' },
      selectedSubIdx: 0,
      localSubtitle: null,
      resolveMediaUrl: identityUrl,
    }),
    null,
  );
  assert.equal(
    resolveSubtitleSource({ session, selectedSubIdx: -1, localSubtitle: null, resolveMediaUrl: identityUrl }),
    null,
  );
});

test('createSubtitleAdapter returns the matching concrete adapter class for each source kind', async () => {
  const deps = { loadAssRuntime: dummyJassubRuntime, resolveMediaUrl: identityUrl };

  const [vtt, ass, pgs, vobsub] = await Promise.all([
    createSubtitleAdapter({ kind: 'vtt', origin: 'local', rawVtt: 'WEBVTT\n' }, deps),
    createSubtitleAdapter({ kind: 'ass', origin: 'local', content: '', fontUrls: [] }, deps),
    createSubtitleAdapter({ kind: 'pgs', origin: 'local', url: 'blob:1' }, deps),
    createSubtitleAdapter({ kind: 'vobsub', origin: 'server', url: '/a.gvob' }, deps),
  ]);

  assert.ok(vtt instanceof VttSubtitleAdapter);
  assert.ok(ass instanceof AssSubtitleAdapter);
  assert.ok(pgs instanceof PgsSubtitleAdapter);
  assert.ok(vobsub instanceof VobSubSubtitleAdapter);
  assert.equal(vtt.kind, 'vtt');
  assert.equal(ass.kind, 'ass');
  assert.equal(pgs.kind, 'pgs');
  assert.equal(vobsub.kind, 'vobsub');
});

test('VttSubtitleAdapter renders DOM cues via ParsedVttCue + VideoFrameSync and mounts Blob <track> only in Safari native fullscreen/PiP', () => {
  const blobs: string[] = [];
  const revoked: string[] = [];
  const listeners = new Map<string, Set<() => void>>();

  const video = {
    currentTime: 2.5,
    paused: true,
    textTracks: [],
    addEventListener(name: string, fn: () => void) {
      if (!listeners.has(name)) listeners.set(name, new Set());
      listeners.get(name)!.add(fn);
    },
    removeEventListener(name: string, fn: () => void) {
      listeners.get(name)?.delete(fn);
    },
  } as unknown as HTMLVideoElement;

  const dispatch = (name: string) => {
    for (const fn of [...(listeners.get(name) ?? [])]) fn();
  };

  const adapter = new VttSubtitleAdapter(
    {
      kind: 'vtt',
      origin: 'local',
      rawVtt: 'WEBVTT\n\n00:00:02.000 --> 00:00:04.000\nLine 1\n',
    },
    {
      createBlobUrl: (vtt) => {
        blobs.push(vtt);
        return `blob:vtt-${blobs.length}`;
      },
      revokeBlobUrl: (url) => revoked.push(url),
    },
  );

  const harness = makeMountContext({ video, offsetMs: 0, bottomOffset: 0 });
  adapter.mount(harness.ctx);

  // DOM overlay renders immediately with zero Blob URL allocation!
  assert.deepEqual(harness.vttLineUpdates, [['Line 1']]);
  assert.equal(blobs.length, 0);
  assert.equal(harness.hostTracker.replaceChildrenCalls, 1);

  // Live timing offset re-evaluates DOM cues immediately without creating any Blob.
  adapter.setOffset(1000, 6); // cue now spans 3.0..5.0; at t=2.5 it disappears
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], []);
  assert.equal(blobs.length, 0);

  adapter.setOffset(0, 6); // cue returns to 2.0..4.0; at t=2.5 it reappears
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], ['Line 1']);
  assert.equal(blobs.length, 0);

  // Entering Safari native fullscreen lazily builds one <track> Blob and hides DOM lines.
  dispatch('webkitbeginfullscreen');
  assert.equal(blobs.length, 1);
  assert.match(blobs[0]!, /00:00:02\.000 --> 00:00:04\.000 line:90%/);
  assert.equal(harness.vttUrls[harness.vttUrls.length - 1], 'blob:vtt-1');
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], []);

  // Exiting Safari native fullscreen revokes Blob and restores DOM cues.
  dispatch('webkitendfullscreen');
  assert.deepEqual(revoked, ['blob:vtt-1']);
  assert.equal(harness.vttUrls[harness.vttUrls.length - 1], '');
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], ['Line 1']);

  // Entering Safari presentation-mode PiP activates native Blob <track> and hides DOM cues.
  (video as unknown as { webkitPresentationMode?: string }).webkitPresentationMode =
    'picture-in-picture';
  dispatch('webkitpresentationmodechanged');
  assert.equal(blobs.length, 2);
  assert.equal(harness.vttUrls[harness.vttUrls.length - 1], 'blob:vtt-2');
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], []);

  // Returning to inline presentation mode revokes Blob and restores DOM cues.
  (video as unknown as { webkitPresentationMode?: string }).webkitPresentationMode = 'inline';
  dispatch('webkitpresentationmodechanged');
  assert.deepEqual(revoked, ['blob:vtt-1', 'blob:vtt-2']);
  assert.equal(harness.vttUrls[harness.vttUrls.length - 1], '');
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], ['Line 1']);

  // Destroy detaches listeners and clears active lines cleanly.
  adapter.destroy();
  adapter.destroy();
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], []);
  for (const set of listeners.values()) {
    assert.equal(set.size, 0);
  }
});

test('VttSubtitleAdapter fetches server SRT, converts to ParsedVttCue DOM lines, and honors live offset', async () => {
  const blobs: string[] = [];
  const video = {
    currentTime: 1.5,
    paused: true,
    textTracks: [],
    addEventListener() {},
    removeEventListener() {},
  } as unknown as HTMLVideoElement;

  const adapter = new VttSubtitleAdapter(
    { kind: 'vtt', origin: 'server', url: 'https://media.local/sub.srt' },
    {
      fetchImpl: (async () =>
        new Response('1\n00:00:01,000 --> 00:00:02,500\nHello\n', { status: 200 })) as typeof fetch,
      createBlobUrl: (vtt) => {
        blobs.push(vtt);
        return `blob:srv-${blobs.length}`;
      },
      revokeBlobUrl: () => {},
    },
  );

  const harness = makeMountContext({ video, offsetMs: 250, bottomOffset: 0 });
  adapter.mount(harness.ctx);
  await flushMicrotasks();

  assert.equal(blobs.length, 0);
  assert.deepEqual(harness.vttLineUpdates, [['Hello']]);

  // Offset shifts cue out of [1.0+1.0, 2.5+1.0] -> empty at t=1.5.
  adapter.setOffset(1000, 4);
  assert.deepEqual(harness.vttLineUpdates[harness.vttLineUpdates.length - 1], []);

  adapter.destroy();
});

test('AssSubtitleAdapter mounts fresh canvas, applies live offset & resize, and tears down cleanly', async () => {
  let createdOpts: JassubConstructorOptions | null = null;
  let resizeCalls: Array<boolean | undefined> = [];
  let destroyedCount = 0;
  let canvasRemoved = 0;

  const fakeCanvas = {
    remove() {
      canvasRemoved += 1;
    },
  } as unknown as HTMLCanvasElement;

  const fakeInstance: JassubInstanceLike = {
    ready: Promise.resolve(),
    timeOffset: 0,
    async resize(force?: boolean) {
      resizeCalls.push(force);
    },
    async destroy() {
      destroyedCount += 1;
    },
  };

  const adapter = new AssSubtitleAdapter(
    {
      kind: 'ass',
      origin: 'server',
      url: 'https://media.local/subs/1.ass',
      fontUrls: ['https://media.local/fonts/anime.woff2'],
    },
    {
      fetchImpl: (async () => new Response('[Script Info]\nTitle: Ep1\n', { status: 200 })) as typeof fetch,
      loadRuntime: async () => ({
        createInstance: (opts) => {
          createdOpts = opts;
          fakeInstance.timeOffset = opts.timeOffset;
          return fakeInstance;
        },
        assets: (await dummyJassubRuntime()).assets,
      }),
      mountCanvas: () => fakeCanvas,
    },
  );

  const harness = makeMountContext({ offsetMs: 500 });
  adapter.mount(harness.ctx);
  await flushMicrotasks();

  assert.deepEqual(harness.vttUrls, ['']);
  assert.ok(createdOpts !== null);
  const opts = createdOpts as JassubConstructorOptions;
  assert.equal(opts.canvas, fakeCanvas);
  assert.equal(opts.timeOffset, -0.5);
  assert.deepEqual(opts.fonts, ['https://media.local/fonts/anime.woff2']);
  assert.equal(opts.libassMemoryLimit, 64);

  adapter.setOffset(-1250);
  await flushMicrotasks();
  assert.equal(fakeInstance.timeOffset, 1.25);
  assert.deepEqual(resizeCalls, [], 'setOffset must not trigger a redundant resize');

  adapter.resize(false);
  await flushMicrotasks();
  assert.deepEqual(resizeCalls, [false]);

  adapter.destroy();
  adapter.destroy();
  assert.equal(destroyedCount, 1);
  assert.equal(canvasRemoved, 1);
});

test('AssSubtitleAdapter separates transient network errors from permanent circuit-breaker fallback', async () => {
  let disabledCount = 0;
  const transientAdapter = new AssSubtitleAdapter(
    { kind: 'ass', origin: 'server', url: 'https://media.local/sub.ass', fontUrls: [] },
    {
      fetchImpl: (async () => new Response('Unavailable', { status: 503 })) as typeof fetch,
      loadRuntime: dummyJassubRuntime,
      disableAss: () => {
        disabledCount += 1;
      },
    },
  );
  const h1 = makeMountContext();
  transientAdapter.mount(h1.ctx);
  await flushMicrotasks();

  assert.equal(disabledCount, 0);
  assert.equal(h1.fallbacks, 0);
  assert.equal(h1.notifications.length, 1);
  assert.match(h1.notifications[0]!, /字幕网络暂时异常/);
  transientAdapter.destroy();

  const permanentAdapter = new AssSubtitleAdapter(
    { kind: 'ass', origin: 'server', url: 'https://media.local/sub.ass', fontUrls: [] },
    {
      fetchImpl: (async () => new Response('[Script Info]\n', { status: 200 })) as typeof fetch,
      loadRuntime: async () => {
        throw new Error('WASM instantiate failed');
      },
      disableAss: () => {
        disabledCount += 1;
      },
    },
  );
  const h2 = makeMountContext();
  permanentAdapter.mount(h2.ctx);
  await flushMicrotasks();

  assert.equal(disabledCount, 1);
  assert.equal(h2.fallbacks, 1);
  assert.match(h2.notifications[0]!, /客户端 ASS 字幕加载失败，已切换服务端回退：WASM instantiate failed/);
  permanentAdapter.destroy();
});

test('AssSubtitleAdapter avoids redundant playback rVFC loop, snaps paused seeks via lightweight listeners, and applies DPR videoFit resize', async () => {
  const resizeCalls: Array<{ force?: boolean; w?: number; h?: number }> = [];
  const manualCalls: Array<{ mediaTime: number; width: number; height: number; repaint?: boolean }> = [];
  const listeners = new Map<string, Set<() => void>>();
  let rvfcRegistrations = 0;
  let rvfcCb: ((now: number, meta: { mediaTime: number; width?: number; height?: number }) => void) | null =
    null;
  let canceledHandle: number | null = null;

  const fakeCanvas = {
    style: { width: '', height: '', left: '', top: '' },
    remove() {},
  } as unknown as HTMLCanvasElement;

  const fakeInstance: JassubInstanceLike = {
    ready: Promise.resolve(),
    timeOffset: 0,
    async resize(force?: boolean, w?: number, h?: number) {
      resizeCalls.push({ force, w, h });
    },
    async manualRender(data, repaint) {
      manualCalls.push({
        mediaTime: data.mediaTime,
        width: data.width,
        height: data.height,
        repaint,
      });
    },
    async destroy() {},
  };

  const videoState = { currentTime: 12.0417, paused: false, ended: false };
  const fakeVideo = {
    textTracks: [],
    videoWidth: 1920,
    videoHeight: 1080,
    clientWidth: 1000,
    clientHeight: 1000,
    offsetLeft: 0,
    offsetTop: 0,
    get currentTime() {
      return videoState.currentTime;
    },
    get paused() {
      return videoState.paused;
    },
    get ended() {
      return videoState.ended;
    },
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 1000, height: 1000 }),
    addEventListener: (ev: string, fn: () => void) => {
      if (!listeners.has(ev)) listeners.set(ev, new Set());
      listeners.get(ev)!.add(fn);
    },
    removeEventListener: (ev: string, fn: () => void) => {
      listeners.get(ev)?.delete(fn);
    },
    requestVideoFrameCallback: (
      cb: (now: number, meta: { mediaTime: number; width?: number; height?: number }) => void,
    ) => {
      rvfcRegistrations += 1;
      rvfcCb = cb;
      return 91;
    },
    cancelVideoFrameCallback: (handle: number) => {
      canceledHandle = handle;
      rvfcCb = null;
    },
  } as unknown as HTMLVideoElement;

  const adapter = new AssSubtitleAdapter(
    { kind: 'ass', origin: 'local', content: '[Script Info]\n', fontUrls: [] },
    {
      loadRuntime: async () => ({
        createInstance: (opts) => {
          fakeInstance.timeOffset = opts.timeOffset;
          return fakeInstance;
        },
        assets: (await dummyJassubRuntime()).assets,
      }),
      mountCanvas: () => fakeCanvas,
    },
  );

  const harness = makeMountContext({ video: fakeVideo, offsetMs: 0, videoFit: 'contain' });
  adapter.mount(harness.ctx);
  await flushMicrotasks();

  // During active playback, AssSubtitleAdapter MUST NOT register a continuous rVFC loop
  // alongside JASSUB's own internal rVFC loop.
  assert.equal(rvfcRegistrations, 0, 'no redundant per-frame rVFC loop during playback');
  assert.equal(manualCalls.length, 0);

  // Live offset change renders at current video time without redundant DPR resize.
  adapter.setOffset(250);
  await flushMicrotasks();
  assert.equal(fakeInstance.timeOffset, -0.25);
  assert.equal(manualCalls.length, 1);
  assert.equal(manualCalls[0]!.mediaTime, 12.0417);
  assert.equal(manualCalls[0]!.repaint, true);
  assert.equal(resizeCalls.length, 0);

  // Explicit resize computes exact DPR letterbox geometry.
  adapter.resize(true);
  await flushMicrotasks();
  assert.equal(resizeCalls.length, 1);
  assert.equal(resizeCalls[0]!.w, 1000);
  assert.equal(resizeCalls[0]!.h, 563); // 16:9 letterboxed in 1000x1000 at DPR=1

  // Paused seek snaps immediately via manualRender and arms only a one-shot rVFC.
  videoState.paused = true;
  for (const fn of listeners.get('pause') ?? []) fn();
  videoState.currentTime = 30.0;
  for (const fn of listeners.get('seeked') ?? []) fn();
  await flushMicrotasks();
  assert.ok(manualCalls.some((c) => c.mediaTime === 30.0 && c.repaint === true));
  assert.equal(rvfcRegistrations, 1);
  assert.ok(rvfcCb);

  // Switching to videoFit='cover' resizes with cover dimensions and aligns canvas CSS box.
  adapter.update({ videoFit: 'cover' });
  await flushMicrotasks();
  const lastResize = resizeCalls[resizeCalls.length - 1]!;
  assert.equal(lastResize.h, 1000);
  assert.ok((lastResize.w ?? 0) > 1770);
  assert.equal(fakeCanvas.style.height, '1000px');

  adapter.destroy();
  assert.equal(canceledHandle, 91);
  for (const set of listeners.values()) {
    assert.equal(set.size, 0, 'destroy() must detach all lightweight listeners');
  }
});

test('AssSubtitleAdapter fetches .ass script and loads JASSUB runtime in parallel via Promise.all', async () => {
  let fetchStarted = false;
  let runtimeStarted = false;
  let resolveFetch!: (resp: Response) => void;
  let resolveRuntime!: (bundle: JassubRuntimeBundle) => void;
  let createdSubContent: string | undefined;

  const baseAssets = (await dummyJassubRuntime()).assets;
  const fakeInstance: JassubInstanceLike = {
    ready: Promise.resolve(),
    timeOffset: 0,
    async resize() {},
    async destroy() {},
  };

  const adapter = new AssSubtitleAdapter(
    {
      kind: 'ass',
      origin: 'server',
      url: 'https://media.local/subs/parallel.ass',
      fontUrls: [],
    },
    {
      fetchImpl: (() => {
        fetchStarted = true;
        return new Promise<Response>((res) => {
          resolveFetch = res;
        });
      }) as typeof fetch,
      loadRuntime: () => {
        runtimeStarted = true;
        return new Promise<JassubRuntimeBundle>((res) => {
          resolveRuntime = res;
        });
      },
      mountCanvas: () => ({ remove() {} }) as unknown as HTMLCanvasElement,
    },
  );

  const harness = makeMountContext();
  adapter.mount(harness.ctx);
  await flushMicrotasks();

  // BOTH fetch and runtime load MUST have started concurrently before either resolves!
  assert.equal(fetchStarted, true, '.ass fetch must start immediately');
  assert.equal(runtimeStarted, true, 'loadRuntime() must start in parallel with .ass fetch');

  resolveRuntime({
    createInstance: (opts) => {
      createdSubContent = opts.subContent;
      return fakeInstance;
    },
    assets: baseAssets,
  });
  resolveFetch(new Response('[Script Info]\nTitle: Parallel\n', { status: 200 }));
  await flushMicrotasks();

  assert.equal(createdSubContent, '[Script Info]\nTitle: Parallel\n');
  adapter.destroy();
});

test('AssSubtitleAdapter disconnects JASSUB internal _ro and preserves cover/fill canvas box style without double resize', async () => {
  let internalRoDisconnects = 0;
  let resizeCount = 0;
  const canvasStyle: Record<string, string> = {};
  const fakeCanvas = {
    style: canvasStyle,
    remove() {},
  } as unknown as HTMLCanvasElement;

  const fakeInstance: JassubInstanceLike & { _ro: { disconnect: () => void } } = {
    ready: Promise.resolve(),
    timeOffset: 0,
    _ro: {
      disconnect() {
        internalRoDisconnects += 1;
      },
    },
    async resize() {
      resizeCount += 1;
      // Simulate JASSUB overwriting canvas box style back to 'contain' (16:9 inside 1000x1000 -> 1000x563).
      canvasStyle.width = '1000px';
      canvasStyle.height = '563px';
      canvasStyle.left = '0px';
      canvasStyle.top = '218.5px';
    },
    async destroy() {},
  };

  const fakeVideo = {
    videoWidth: 1920,
    videoHeight: 1080,
    clientWidth: 1000,
    clientHeight: 1000,
    offsetLeft: 0,
    offsetTop: 0,
    getBoundingClientRect: () => ({ width: 1000, height: 1000 }),
    addEventListener() {},
    removeEventListener() {},
    currentTime: 0,
    paused: true,
    textTracks: [],
  } as unknown as HTMLVideoElement;

  const baseAssets = (await dummyJassubRuntime()).assets;
  const adapter = new AssSubtitleAdapter(
    { kind: 'ass', origin: 'local', content: '[Script Info]\n', fontUrls: [] },
    {
      loadRuntime: async () => ({
        createInstance: () => fakeInstance,
        assets: baseAssets,
      }),
      mountCanvas: () => fakeCanvas,
    },
  );

  const harness = makeMountContext({ video: fakeVideo, videoFit: 'fill' });
  adapter.mount(harness.ctx);
  await flushMicrotasks();

  assert.equal(internalRoDisconnects, 1, 'JASSUB internal _ro must be disconnected to prevent double resize');
  assert.equal(resizeCount, 1);
  // Fill mode must stretch canvas to full 1000x1000 at (0,0), not JASSUB contain (1000x563).
  assert.equal(canvasStyle.width, '1000px');
  assert.equal(canvasStyle.height, '1000px');
  assert.equal(canvasStyle.left, '0px');
  assert.equal(canvasStyle.top, '0px');

  adapter.destroy();
});

test('getSubtitleSourceIdentityKey stays stable across audio/quality renegotiations with rotated tickets', () => {
  const sessionBefore: SubtitleSessionLike = {
    subtitle_delivery: 'client',
    font_urls: ['/media/v1/blobs/fontA?store=derived&ticket=tok-1'],
    subtitle_tracks: [
      {
        index: 1,
        codec: 'ass',
        url: '/media/v1/blobs/sub1?store=derived&ticket=tok-1',
        font_urls: ['/media/v1/blobs/fontA?store=derived&ticket=tok-1'],
      },
      {
        index: 2,
        codec: 'ass',
        url: '/media/v1/blobs/sub2?store=derived&ticket=tok-1',
      },
    ],
  };

  // New session object after audio/quality renegotiation with freshly minted tickets.
  const sessionAfterRenegotiate: SubtitleSessionLike = {
    subtitle_delivery: 'client',
    font_urls: ['/media/v1/blobs/fontA?store=derived&ticket=tok-2'],
    subtitle_tracks: [
      {
        index: 1,
        codec: 'ass',
        url: '/media/v1/blobs/sub1?store=derived&ticket=tok-2',
        font_urls: ['/media/v1/blobs/fontA?store=derived&ticket=tok-2'],
      },
      {
        index: 2,
        codec: 'ass',
        url: '/media/v1/blobs/sub2?store=derived&ticket=tok-2',
      },
    ],
  };

  const src1 = resolveSubtitleSource({
    session: sessionBefore,
    selectedSubIdx: 1,
    localSubtitle: null,
    resolveMediaUrl: identityUrl,
  });
  const src2 = resolveSubtitleSource({
    session: sessionAfterRenegotiate,
    selectedSubIdx: 1,
    localSubtitle: null,
    resolveMediaUrl: identityUrl,
  });
  const srcOtherTrack = resolveSubtitleSource({
    session: sessionAfterRenegotiate,
    selectedSubIdx: 2,
    localSubtitle: null,
    resolveMediaUrl: identityUrl,
  });
  const srcBurnIn = resolveSubtitleSource({
    session: { ...sessionAfterRenegotiate, subtitle_delivery: 'burn_in' },
    selectedSubIdx: 1,
    localSubtitle: null,
    resolveMediaUrl: identityUrl,
  });

  assert.equal(
    getSubtitleSourceIdentityKey(src1),
    getSubtitleSourceIdentityKey(src2),
    'renegotiation with rotated tickets for the same ASS track must keep identical identity key',
  );
  assert.notEqual(
    getSubtitleSourceIdentityKey(src1),
    getSubtitleSourceIdentityKey(srcOtherTrack),
    'switching subtitle track must change identity key',
  );
  assert.equal(getSubtitleSourceIdentityKey(srcBurnIn), 'none');
});

test('PgsSubtitleAdapter drives PgsCanvasRenderer lifecycle, offset, videoFit, and fallback', async () => {
  let receivedOpts: PgsCanvasRendererOptions | null = null;
  const offsets: number[] = [];
  const fits: SubtitleVideoFitMode[] = [];
  const sourceUpdates: Array<{ readonly url?: string; readonly manifestUrl?: string }> = [];
  let disposed = 0;

  const fakeRenderer: PgsRendererLike = {
    async load() {},
    setTimeOffsetMs: (ms) => offsets.push(ms),
    setVideoFit: (fit) => fits.push(fit),
    updateSource: (next) => sourceUpdates.push(next),
    dispose: () => {
      disposed += 1;
    },
  };

  const adapter = new PgsSubtitleAdapter(
    {
      kind: 'pgs',
      origin: 'server',
      url: 'https://media.local/subs/3.sup',
      manifestUrl: 'https://media.local/subs/3/manifest.json',
    },
    {
      createRenderer: (opts) => {
        receivedOpts = opts;
        return fakeRenderer;
      },
      resolveWindowUrl: identityUrl,
    },
  );

  const harness = makeMountContext({ initialTimeSec: 605, offsetMs: 100, videoFit: 'cover' });
  adapter.mount(harness.ctx);
  await flushMicrotasks();

  assert.ok(receivedOpts !== null);
  assert.equal((receivedOpts as PgsCanvasRendererOptions).manifestUrl, 'https://media.local/subs/3/manifest.json');
  assert.equal((receivedOpts as PgsCanvasRendererOptions).initialTimeSec, 605);
  assert.equal((receivedOpts as PgsCanvasRendererOptions).timeOffsetMs, 100);
  assert.equal((receivedOpts as PgsCanvasRendererOptions).videoFit, 'cover');

  adapter.update({ offsetMs: -200, videoFit: 'fill' });
  assert.deepEqual(offsets, [-200]);
  assert.deepEqual(fits, ['fill']);

  adapter.update({
    source: {
      kind: 'pgs',
      origin: 'server',
      url: 'https://media.local/subs/3.sup?ticket=tok-2',
      manifestUrl: 'https://media.local/subs/3/manifest.json?ticket=tok-2',
    },
  });
  assert.deepEqual(sourceUpdates, [
    {
      url: 'https://media.local/subs/3.sup?ticket=tok-2',
      manifestUrl: 'https://media.local/subs/3/manifest.json?ticket=tok-2',
    },
  ]);

  adapter.destroy();
  assert.equal(disposed, 1);

  // Permanent failure trips PGS circuit breaker and renegotiates.
  let pgsDisabled = 0;
  const failingAdapter = new PgsSubtitleAdapter(
    { kind: 'pgs', origin: 'server', url: 'https://media.local/subs/3.sup' },
    {
      createRenderer: () => ({
        async load() {
          throw new Error('Corrupt PGS segment');
        },
        setTimeOffsetMs() {},
        setVideoFit() {},
        dispose() {},
      }),
      disablePgs: () => {
        pgsDisabled += 1;
      },
    },
  );
  const hFail = makeMountContext();
  failingAdapter.mount(hFail.ctx);
  await flushMicrotasks();

  assert.equal(pgsDisabled, 1);
  assert.equal(hFail.fallbacks, 1);
  assert.match(hFail.notifications[0]!, /客户端 PGS 字幕加载失败，已切换服务端回退：Corrupt PGS segment/);
  failingAdapter.destroy();
});

test('VobSubSubtitleAdapter drives VobSubCanvasRenderer lifecycle, offset, videoFit, and fallback', async () => {
  let receivedOpts: VobSubCanvasRendererOptions | null = null;
  const offsets: number[] = [];
  const fits: SubtitleVideoFitMode[] = [];
  let disposed = 0;

  const fakeRenderer: VobSubRendererLike = {
    async load() {},
    setTimeOffsetMs: (ms) => offsets.push(ms),
    setVideoFit: (fit) => fits.push(fit),
    dispose: () => {
      disposed += 1;
    },
  };

  const adapter = new VobSubSubtitleAdapter(
    { kind: 'vobsub', origin: 'server', url: 'https://media.local/subs/4.gvob' },
    {
      createRenderer: (opts) => {
        receivedOpts = opts;
        return fakeRenderer;
      },
    },
  );

  const harness = makeMountContext({ offsetMs: 50, videoFit: 'contain' });
  adapter.mount(harness.ctx);
  await flushMicrotasks();

  assert.ok(receivedOpts !== null);
  assert.equal((receivedOpts as VobSubCanvasRendererOptions).url, 'https://media.local/subs/4.gvob');
  assert.equal((receivedOpts as VobSubCanvasRendererOptions).timeOffsetMs, 50);

  adapter.setOffset(300);
  adapter.update({ videoFit: 'cover' });
  assert.deepEqual(offsets, [300]);
  assert.deepEqual(fits, ['cover']);

  adapter.destroy();
  assert.equal(disposed, 1);

  // Permanent failure trips VobSub circuit breaker and renegotiates.
  let vobsubDisabled = 0;
  const failingAdapter = new VobSubSubtitleAdapter(
    { kind: 'vobsub', origin: 'server', url: 'https://media.local/subs/4.gvob' },
    {
      createRenderer: () => ({
        async load() {
          throw new Error('Invalid GVOB magic');
        },
        setTimeOffsetMs() {},
        setVideoFit() {},
        dispose() {},
      }),
      disableVobSub: () => {
        vobsubDisabled += 1;
      },
    },
  );
  const hFail = makeMountContext();
  failingAdapter.mount(hFail.ctx);
  await flushMicrotasks();

  assert.equal(vobsubDisabled, 1);
  assert.equal(hFail.fallbacks, 1);
  assert.match(hFail.notifications[0]!, /客户端 VobSub 字幕加载失败，已切换服务端回退：Invalid GVOB magic/);
  failingAdapter.destroy();
});

test('AssSubtitleAdapter.destroy terminates JASSUB _worker immediately when still initializing/fetching fonts', async () => {
  let workerTerminated = 0;
  let destroyCalled = 0;
  let resolveReady!: () => void;
  const pendingReady = new Promise<void>((res) => {
    resolveReady = res;
  });

  const fakeInstance: JassubInstanceLike = {
    ready: pendingReady,
    _worker: {
      terminate() {
        workerTerminated += 1;
      },
    } as unknown as Worker,
    timeOffset: 0,
    async resize() {},
    async destroy() {
      destroyCalled += 1;
      await pendingReady;
    },
  };

  const baseAssets = (await dummyJassubRuntime()).assets;
  const adapter = new AssSubtitleAdapter(
    {
      kind: 'ass',
      origin: 'server',
      url: 'https://media.local/subs/cjk.ass',
      fontUrls: ['https://media.local/fonts/cjk-20mb.ttf'],
    },
    {
      fetchImpl: (async () => new Response('[Script Info]\n', { status: 200 })) as typeof fetch,
      loadRuntime: async () => ({
        createInstance: () => fakeInstance,
        assets: baseAssets,
      }),
      mountCanvas: () => ({ remove() {} }) as unknown as HTMLCanvasElement,
    },
  );

  adapter.mount(makeMountContext().ctx);
  await flushMicrotasks();

  // Instance is created, but `ready` is still blocked fetching CJK fonts inside the Worker.
  adapter.destroy();
  assert.equal(destroyCalled, 1);
  assert.equal(
    workerTerminated,
    1,
    'destroy() must terminate _worker synchronously without waiting for pending instance.ready',
  );
  resolveReady();
  await flushMicrotasks();
});
