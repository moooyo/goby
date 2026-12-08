import test from 'node:test';
import assert from 'node:assert/strict';

import type { FontAttachmentRef } from '../../../types.ts';
import type { AssRendererStatus } from './AssRendererAdapter.ts';
import { JassubAssRendererAdapter } from './JassubAssRendererAdapter.ts';
import type {
  JassubConstructorOptions,
  JassubInstanceLike,
  JassubRuntimeBundle,
} from './jassubRuntime.ts';

const SAMPLE_ASS = `[Script Info]
ScriptType: v4.00+
PlayResX: 1280
PlayResY: 720

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Liberation Sans,48,&H00FFFFFF,&H000000FF,&H00000000,&H64000000,0,0,0,0,100,100,0,0,1,2,1,2,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:00:10.00,Default,,0,0,0,,Hello ASS WASM
`;

interface MockJassubState {
  createdOptions: JassubConstructorOptions[];
  tracks: string[];
  addedFonts: Uint8Array[];
  resizeCalls: number;
  destroyCalls: number;
  workerListeners: Map<string, Array<(event: unknown) => void>>;
  resolveReady?: () => void;
  rejectReady?: (error: Error) => void;
}

function makeMockRuntime(options: { deferReady?: boolean } = {}): {
  runtime: JassubRuntimeBundle;
  state: MockJassubState;
} {
  const state: MockJassubState = {
    createdOptions: [],
    tracks: [],
    addedFonts: [],
    resizeCalls: 0,
    destroyCalls: 0,
    workerListeners: new Map(),
  };

  const runtime: JassubRuntimeBundle = {
    assets: {
      workerUrl: '/assets/jassub-worker.js',
      wasmUrl: '/assets/jassub-worker.wasm',
      modernWasmUrl: '/assets/jassub-worker-modern.wasm',
      wasmWorkerUrl: '/assets/jassub-wasm-loader.js',
      modernWasmWorkerUrl: '/assets/jassub-wasm-loader-modern.js',
      defaultFontUrl: '/assets/default.woff2',
    },
    createInstance(ctorOptions: JassubConstructorOptions): JassubInstanceLike {
      state.createdOptions.push(ctorOptions);
      state.tracks.push(ctorOptions.subContent);

      const ready = options.deferReady
        ? new Promise<void>((resolve, reject) => {
            state.resolveReady = resolve;
            state.rejectReady = reject;
          })
        : Promise.resolve();

      const worker = {
        addEventListener(type: string, listener: (event: unknown) => void) {
          const list = state.workerListeners.get(type) ?? [];
          list.push(listener);
          state.workerListeners.set(type, list);
        },
      } as unknown as Worker;

      return {
        ready,
        _worker: worker,
        renderer: {
          setTrack(content: string) {
            state.tracks.push(content);
          },
          freeTrack() {
            // No-op in mock.
          },
          async addFonts(items: Array<Uint8Array | string>) {
            for (const item of items) {
              if (item instanceof Uint8Array) state.addedFonts.push(item);
            }
            return true;
          },
        },
        async resize() {
          state.resizeCalls += 1;
        },
        async destroy() {
          state.destroyCalls += 1;
        },
      };
    },
  };

  return { runtime, state };
}

function makeAttachment(index: number): FontAttachmentRef {
  return {
    index,
    url: `https://goby.local/emby/Videos/item-1/src-1/Attachments/${index}/Stream?goby_ticket=t1`,
    filename: `font-${index}.ttf`,
  };
}

test('JassubAssRendererAdapter retries 503 preparing, boots with local-only fonts, and injects queued + live fonts', async () => {
  const { runtime, state } = makeMockRuntime({ deferReady: true });
  const statuses: AssRendererStatus[] = [];
  const delays: number[] = [];
  let fetchCount = 0;

  const adapter = new JassubAssRendererAdapter({
    loadRuntime: async () => runtime,
    baseOrigin: 'https://goby.local',
    deviceMemory: 8,
    sleep: async (ms) => {
      delays.push(ms);
    },
    fetchImpl: async (input, init) => {
      fetchCount += 1;
      assert.equal(init?.credentials, 'omit');
      assert.equal(String(input), 'https://goby.local/emby/Videos/item-1/src-1/Subtitles/3/0/Stream.ass?goby_ticket=t1');
      if (fetchCount === 1) {
        return new Response('', {
          status: 503,
          headers: { 'Retry-After': '2', 'X-Goby-Subtitle-Status': 'preparing' },
        });
      }
      return new Response(SAMPLE_ASS, {
        status: 200,
        headers: { 'Content-Type': 'text/x-ssa; charset=utf-8' },
      });
    },
  });

  // Queue a font before mount finishes initializing WASM.
  const sharedFont = new Uint8Array([0x00, 0x01, 0x00, 0x00, 0x42]);
  await adapter.addFont(sharedFont, makeAttachment(8));

  const mountPromise = adapter.mount({
    video: {} as HTMLVideoElement,
    subtitleUrl: '/emby/Videos/item-1/src-1/Subtitles/3/0/Stream.ass?goby_ticket=t1',
    onStatus: (status) => statuses.push(status),
  });

  // Wait until JASSUB instance is created (before ready resolves).
  for (let i = 0; i < 10 && state.createdOptions.length === 0; i += 1) {
    await new Promise((r) => setTimeout(r, 0));
  }
  assert.equal(fetchCount, 2);
  assert.deepEqual(delays, [2000]);
  assert.equal(state.createdOptions.length, 1);

  const opts = state.createdOptions[0];
  assert.equal(opts.queryFonts, 'local');
  assert.equal(opts.defaultFont, 'liberation sans');
  assert.equal(opts.availableFonts['liberation sans'], '/assets/default.woff2');
  assert.equal(opts.libassMemoryLimit, 128);
  assert.equal(opts.libassGlyphLimit, 3000);
  assert.equal(opts.subContent, SAMPLE_ASS);

  state.resolveReady?.();
  await mountPromise;

  assert.equal(adapter.status, 'ready');
  assert.deepEqual(statuses, ['loading', 'loading', 'ready']);
  assert.equal(state.addedFonts.length, 1);
  // Ensure cloned buffer does not alias sharedFont.
  assert.notEqual(state.addedFonts[0].buffer, sharedFont.buffer);
  assert.deepEqual([...state.addedFonts[0]], [...sharedFont]);

  // Inject an additional font after ready and switch track in-place.
  await adapter.addFont(new Uint8Array([1, 2, 3, 4]), makeAttachment(9));
  assert.equal(state.addedFonts.length, 2);

  await adapter.setTrackContent('[Script Info]\nTitle: Track 2\n');
  assert.equal(state.createdOptions.length, 1, 'setTrackContent must reuse the live WASM worker');
  assert.equal(state.tracks.length, 2);
  assert.equal(adapter.status, 'ready');

  adapter.destroy();
  adapter.destroy();
  assert.equal(adapter.status, 'disposed');
  assert.equal(state.destroyCalls, 1);
});

test('JassubAssRendererAdapter reports fatal HTTP/worker errors once and enforces low-memory limits', async () => {
  const { runtime, state } = makeMockRuntime();
  const errors: Error[] = [];

  const failingAdapter = new JassubAssRendererAdapter({
    loadRuntime: async () => runtime,
    baseOrigin: 'https://goby.local',
    fetchImpl: async () => new Response('boom', { status: 500 }),
  });

  await failingAdapter.mount({
    video: {} as HTMLVideoElement,
    subtitleUrl: '/emby/Videos/item-1/src-1/Subtitles/3/0/Stream.ass',
    onError: (err) => errors.push(err),
  });

  assert.equal(failingAdapter.status, 'error');
  assert.equal(errors.length, 1);
  assert.match(errors[0].message, /HTTP 500/);
  failingAdapter.destroy();

  // Verify low-memory device profile caps libass memory/glyphs and handles worker crash.
  const workerErrors: Error[] = [];
  const lowMemAdapter = new JassubAssRendererAdapter({
    loadRuntime: async () => runtime,
    baseOrigin: 'https://goby.local',
    deviceMemory: 2,
  });

  await lowMemAdapter.mount({
    video: {} as HTMLVideoElement,
    subtitleContent: SAMPLE_ASS,
    onError: (err) => workerErrors.push(err),
  });
  assert.equal(state.createdOptions[0].libassMemoryLimit, 32);
  assert.equal(state.createdOptions[0].libassGlyphLimit, 1000);

  for (const listener of state.workerListeners.get('error') ?? []) {
    listener(new Error('wasm trap'));
    listener(new Error('duplicate trap'));
  }
  assert.equal(lowMemAdapter.status, 'error');
  assert.equal(workerErrors.length, 1);
  lowMemAdapter.destroy();
});

test('JassubAssRendererAdapter rejects cross-origin ASS URLs before fetching', async () => {
  const { runtime } = makeMockRuntime();
  let fetched = 0;
  const errors: Error[] = [];

  const adapter = new JassubAssRendererAdapter({
    loadRuntime: async () => runtime,
    baseOrigin: 'https://goby.local',
    fetchImpl: async () => {
      fetched += 1;
      return new Response(SAMPLE_ASS, { status: 200 });
    },
  });

  await adapter.mount({
    video: {} as HTMLVideoElement,
    subtitleUrl: 'https://evil.example/Stream.ass',
    onError: (err) => errors.push(err),
  });

  assert.equal(fetched, 0);
  assert.equal(adapter.status, 'error');
  assert.equal(errors.length, 1);
  adapter.destroy();
});
