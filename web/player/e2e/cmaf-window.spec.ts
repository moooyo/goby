import { expect, test as base, type Page } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { mkdirSync, readFileSync } from 'node:fs';
import { createServer, type RequestListener, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import { resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { createServer as createViteServer } from 'vite';

const playerRoot = fileURLToPath(new URL('../', import.meta.url));
const repoRoot = resolve(playerRoot, '../..');
const mseModule = '/src/lib/mediaframe/msePlayer.ts';

// Serve the actual module graph on a private loopback origin, without the
// application dev proxy. Only the HTTP media responses are fixtures.
const test = base.extend<{ serveFixture: (media: RequestListener) => Promise<string> }>({
  serveFixture: async ({}, use, testInfo) => {
    const vite = await createViteServer({
      root: playerRoot,
      configFile: false,
      appType: 'custom',
      cacheDir: testInfo.outputPath('vite-cache'),
      server: { middlewareMode: true, hmr: false, ws: false, watch: null },
    });
    let server: Server | undefined;
    try {
      await use(async (media) => {
        const http = createServer((req, res) => {
          res.setHeader('Cache-Control', 'no-store');
          if (req.url === '/') {
            res.setHeader('Content-Type', 'text/html');
            return res.end('<!doctype html><video muted playsinline></video>');
          }
          vite.middlewares(req, res, () => media(req, res));
        });
        server = http;
        await new Promise<void>((ready, reject) => {
          http.once('error', reject).listen(0, '127.0.0.1', ready);
        });
        return `http://127.0.0.1:${(http.address() as AddressInfo).port}`;
      });
    } finally {
      if (server) {
        const closed = new Promise<void>((done) => server!.close(() => done()));
        server.closeAllConnections();
        await closed;
      }
      await vite.close();
    }
  },
});

// Chromium synthesizes AVC, Go packages it, and the player consumes real fMP4
// fragments over a window-relative HTTP API.
test('non-keyframe window presents the first second and rejects an in-range missing fragment', async ({ page, serveFixture }, testInfo) => {
  const dir = testInfo.outputPath('media');
  mkdirSync(dir, { recursive: true });
  const requests: number[] = [];
  let missing = false;
  const origin = await serveFixture((req, res) => {
    const url = new URL(req.url!, 'http://127.0.0.1');
    const file = url.pathname.slice(1);
    if (file === 'init.mp4') return res.writeHead(200, { 'Content-Type': 'video/mp4' }).end(readFileSync(resolve(dir, file)));
    if (!/^(at|0|1)\.m4s$/.test(file)) return res.writeHead(404).end();
    const idx = file === 'at.m4s' ? Number(Number(url.searchParams.get('from_ms')) >= 3000) : Number(file[0]);
    requests.push(idx);
    if (missing && idx === 1) return res.writeHead(404).end();
    res.writeHead(200, {
      'Content-Type': 'video/mp4',
      'X-Goby-Seg-Index': idx, 'X-Goby-Seg-Count': 2, 'X-Goby-Seg-End-MS': idx ? 5500 : 3000,
    }).end(readFileSync(resolve(dir, `${idx + 1}.m4s`)));
  });
  await page.goto(origin);
  await packageVideo(page, dir);
  const exercise = () => page.evaluate(async (modulePath) => {
    const { NativeMediaFramePlayer, detectNativeMseEngine } = await import(modulePath);
    const video = document.querySelector('video')!;
    const manifest = { duration_ms: 5500, preroll_ms: 1000, grid_duration_ms: 4000, video: {
      codec: 'avc1.42001e', init_url: '/init.mp4', segment_url_template: '/{index}.m4s', seek_url_template: '/at.m4s?from_ms={ms}', timestamp_offset_ms: -4000,
    } };
    let first = -1;
    let green = 0;
    video.playbackRate = 2;
    const frame = video.requestVideoFrameCallback((_, meta) => {
      first = meta.mediaTime;
      const ctx = new OffscreenCanvas(1, 1).getContext('2d')!;
      ctx.drawImage(video, 0, 0);
      green = ctx.getImageData(0, 0, 1, 1).data[1];
    });
    let player: InstanceType<typeof NativeMediaFramePlayer>;
    const result = await new Promise<string>((done) => {
      video.onended = () => done('ended');
      player = new NativeMediaFramePlayer({ video, manifest, resolveUrl: (v: string) => v,
        onReady: () => void video.play().catch(() => done('play failed')), onFallback: done, onError: done,
      }, detectNativeMseEngine(manifest));
      player.attach();
    });
    const end = video.currentTime;
    video.cancelVideoFrameCallback(frame);
    player!.destroy();
    return { first, green, result, end };
  }, mseModule);
  const control = await exercise();
  expect(control.result).toBe('ended');
  expect(control.first).toBeGreaterThanOrEqual(0.99);
  expect(control.first).toBeLessThan(1.25);
  expect(control.green).toBeGreaterThan(200);
  expect(control.end).toBeCloseTo(6.5, 1);
  expect(requests).toEqual([0, 1]);
  missing = true;
  await page.reload();
  expect((await exercise()).result).toContain('404');
});

test('forward quota recovery during rapid seeks preserves the last target', async ({ page, serveFixture }, testInfo) => {
  const dir = testInfo.outputPath('quota-media');
  mkdirSync(dir, { recursive: true });
  const seeks: number[] = [];
  const origin = await serveFixture((req, res) => {
    const url = new URL(req.url!, 'http://127.0.0.1');
    const file = url.pathname.slice(1);
    if (file === 'init.mp4') return res.end(readFileSync(resolve(dir, file)));
    if (!/^(at|0|1|2)\.m4s$/.test(file)) return res.writeHead(404).end();
    const from = Number(url.searchParams.get('from_ms'));
    const idx = file === 'at.m4s' ? Math.floor(from / 4000) : Number(file[0]);
    if (![0, 1, 2].includes(idx)) return res.writeHead(404).end();
    if (file === 'at.m4s') seeks.push(from);
    res.writeHead(200, {
      'Content-Type': 'video/mp4',
      'X-Goby-Seg-Index': idx, 'X-Goby-Seg-Count': 3, 'X-Goby-Seg-End-MS': (idx + 1) * 4000,
    }).end(readFileSync(resolve(dir, `${idx}.m4s`)));
  });
  // Hold the seek debounce clock, not the browser's media events or decoder.
  const now = Date.now();
  await page.clock.install({ time: now });
  await page.clock.pauseAt(now + 60_000);
  await page.goto(origin);
  await packageVideo(page, dir);

  const eviction = await test.step('Drain queued media during the pending seek', () => page.evaluate(async ({ mseModule, queueModule }) => {
    const { NativeMediaFramePlayer }: typeof import('../src/lib/mediaframe/msePlayer.ts') = await import(mseModule);
    const { SourceBufferQueue }: typeof import('../src/lib/mediaframe/sourceBufferQueue.ts') = await import(queueModule);
    const video = document.querySelector('video')!;
    let buffer!: SourceBuffer;
    const player = new NativeMediaFramePlayer({
      video, startSec: 8, resolveUrl: (path) => path,
      manifest: { duration_ms: 12000, grid_duration_ms: 4000, video: {
        codec: 'avc1.42001e', init_url: '/init.mp4', segment_url_template: '/{index}.m4s',
        seek_url_template: '/at.m4s?from_ms={ms}',
      } },
    }, { kind: 'standard', ctor: class extends MediaSource {
      override addSourceBuffer(mime: string): SourceBuffer {
        buffer = super.addSourceBuffer(mime);
        return buffer;
      }
    } });
    const once = (target: EventTarget, name: string) => new Promise<void>((done) => {
      target.addEventListener(name, () => done(), { once: true });
    });
    const loaded = once(video, 'loadeddata');
    player.attach();
    await loaded;
    while (buffer.buffered.end(0) < 11.95 || buffer.updating) await once(buffer, 'updateend');

    const seek = (sec: number) => {
      const seeking = once(video, 'seeking');
      video.currentTime = sec;
      return seeking;
    };
    // Leave the first seek's real fragment queued while the second seek cancels
    // its pump. Do not try to deliver more network data after cancellation.
    const drain = SourceBufferQueue.prototype.drain;
    const queued = new Promise<InstanceType<typeof SourceBufferQueue>>((done) => {
      SourceBufferQueue.prototype.drain = function () {
        if (this.getPendingBytes() > 0) done(this);
      };
    });
    await seek(4.5);
    const queue = await queued;
    await seek(1.5);
    SourceBufferQueue.prototype.drain = drain;

    let quotaHits = 0;
    const append = buffer.appendBuffer;
    buffer.appendBuffer = () => {
      quotaHits++;
      buffer.appendBuffer = append;
      throw new DOMException('Injected SourceBuffer quota', 'QuotaExceededError');
    };
    const removed = new Promise<{ start: number; end: number }>((done) => {
      const remove = buffer.remove;
      buffer.remove = (start, end) => {
        buffer.remove = remove;
        remove.call(buffer, start, end);
        void once(buffer, 'updateend').then(() => done({ start, end }));
      };
    });
    queue.drain();
    const { start, end } = await removed;
    return { start, end, quotaHits, remainingRanges: buffer.buffered.length };
  }, { mseModule, queueModule: '/src/lib/mediaframe/sourceBufferQueue.ts' }), { timeout: 8000 });
  expect(eviction).toEqual({ start: 8, end: expect.closeTo(12, 1), quotaHits: 1, remainingRanges: 0 });
  expect(seeks).toEqual([8000, 4500]);

  await page.clock.runFor(1000);
  await page.clock.resume();
  await expect.poll(() => seeks, { timeout: 5000 }).toEqual([8000, 4500, 1500]);
  const shown = await test.step('Present a decoded frame at the last target', () => page.evaluate(async () => {
    const video = document.querySelector('video')!;
    const frame = new Promise<number>((done) => {
      video.requestVideoFrameCallback((_, meta) => done(meta.mediaTime));
    });
    await video.play();
    return frame;
  }), { timeout: 8000 });
  expect(shown).toBeCloseTo(1.5, 1);
});

async function packageVideo(page: Page, dir: string) {
  const input = await page.evaluate(async () => {
    const samples: string[] = [];
    let config = '';
    const canvas = new OffscreenCanvas(320, 180);
    const ctx = canvas.getContext('2d')!;
    const encode = (bytes: Uint8Array) => btoa(String.fromCharCode(...bytes));
    const encoder = new VideoEncoder({
      output(chunk, meta) {
        if (meta?.decoderConfig?.description) config = encode(new Uint8Array(meta.decoderConfig.description as ArrayBuffer));
        const data = new Uint8Array(chunk.byteLength);
        chunk.copyTo(data);
        samples.push(encode(data));
      },
      error(err) { throw err; },
    });
    encoder.configure({ codec: 'avc1.42001e', width: 320, height: 180, framerate: 24, bitrate: 500000, latencyMode: 'realtime', avc: { format: 'avc' } });
    for (let i = 0; i < 288; ++i) {
      ctx.fillStyle = i < 120 ? 'red' : 'lime';
      ctx.fillRect(0, 0, 320, 180);
      ctx.fillStyle = 'blue';
      ctx.fillRect(i, 30, 18, 36);
      const frame = new VideoFrame(canvas, { timestamp: Math.round(i * 1e6 / 24) });
      encoder.encode(frame, { keyFrame: i % 96 === 0 });
      frame.close();
      if (encoder.encodeQueueSize > 20) await encoder.flush();
    }
    await encoder.flush();
    encoder.close();
    return { config, samples };
  });
  execFileSync('go', ['run', './scripts/browser-cmaf-fixture.go', dir], {
    cwd: repoRoot,
    input: JSON.stringify(input),
  });
  expect(readFileSync(resolve(dir, '1.m4s')).toString('latin1').split('moof').length).toBeGreaterThan(2);
}

test('bounded parallel remux downloads fill the same playable range under the server cap', async ({ page, serveFixture }, testInfo) => {
  const dir = testInfo.outputPath('paced-media');
  mkdirSync(dir, { recursive: true });
  let active = 0;
  let peak = 0;
  let limit = 4;
  const requests: number[] = [];
  const origin = await serveFixture((req, res) => {
    const name = req.url!.slice(1);
    if (name === 'init.mp4') return res.end(readFileSync(resolve(dir, name)));
    const match = /^remux\/video\/seg\/([012])\.m4s$/.exec(name);
    if (!match) return res.writeHead(404).end();
    const index = Number(match[1]);
    const data = readFileSync(resolve(dir, `${index}.m4s`));
    requests.push(index);
    peak = Math.max(peak, ++active);
    res.writeHead(200, {
      'Content-Type': 'video/mp4', 'Content-Length': data.length, 'X-Goby-Parallel-Limit': limit,
      'X-Goby-Seg-Index': index, 'X-Goby-Seg-Count': 3, 'X-Goby-Seg-End-MS': 4000 * (index + 1),
    });
    res.flushHeaders();
    let offset = 0;
    const timer = setInterval(() => {
      const end = Math.min(offset + Math.ceil(data.length / 12), data.length);
      res.write(data.subarray(offset, end));
      offset = end;
      if (end === data.length) res.end();
    }, 60);
    res.once('close', () => { clearInterval(timer); active--; });
  });
  await page.goto(origin);
  await packageVideo(page, dir);
  const expected = ['init.mp4', '0.m4s', '1.m4s', '2.m4s']
    .reduce((n, file) => n + readFileSync(resolve(dir, file)).length, 0);
  for (const [width, cap] of [[1, 4], [3, 4], [4, 3], [4, 2], [4, 1]] as const) {
    limit = cap;
    peak = 0;
    requests.length = 0;
    await page.reload();
    const { elapsed, received } = await page.evaluate(async ({ modulePath, parallelDownloads }) => {
      const { NativeMediaFramePlayer, detectNativeMseEngine } = await import(modulePath);
      const video = document.querySelector('video')!;
      const manifest = { duration_ms: 12000, grid_duration_ms: 4000, video: {
        codec: 'avc1.42001e', init_url: '/init.mp4', segment_url_template: '/remux/video/seg/{index}.m4s',
      } };
      const start = performance.now();
      let received = 0;
      const player = new NativeMediaFramePlayer({ video, manifest, parallelDownloads,
        onBytes: (n: number) => { received += n; },
        resolveUrl: (url: string) => url, onReady: () => void video.play(),
      }, detectNativeMseEngine(manifest));
      player.attach();
      try {
        while (!video.buffered.length || video.buffered.end(0) < 11.95 || video.videoWidth !== 320) {
          if (video.error || performance.now() - start > 10000) throw new Error('incomplete buffer');
          await new Promise((done) => setTimeout(done, 20));
        }
        return { elapsed: performance.now() - start, received };
      } finally { player.destroy(); }
    }, { modulePath: mseModule, parallelDownloads: width });
    console.log(`width=${width} limit=${limit} peak=${peak} buffered 12s in ${Math.round(elapsed)}ms`);
    expect(peak).toBe(Math.min(width, limit));
    expect(received).toBe(expected);
    expect([...requests].sort()).toEqual([0, 1, 2]);
  }
});

test('native direct playback uses HTTP byte ranges and decodes after a seek', async ({ page, serveFixture }, testInfo) => {
  const dir = testInfo.outputPath('direct');
  mkdirSync(dir, { recursive: true });
  const url = '/media/v1/assets/7/direct?ticket=fixture';
  let file: Buffer;
  const ranges: number[] = [];
  const origin = await serveFixture((req, res) => {
    if (req.url !== url) return res.writeHead(404).end();
    const match = /^bytes=(\d+)-(\d*)$/.exec(req.headers.range ?? '');
    if (!match) return res.writeHead(416).end();
    const start = Number(match[1]);
    const end = Math.min(Number(match[2] || file.length - 1), file.length - 1);
    if (start > end) return res.writeHead(416, { 'Content-Range': `bytes */${file.length}` }).end();
    ranges.push(start);
    res.writeHead(206, {
      'Content-Type': 'video/mp4', 'Content-Range': `bytes ${start}-${end}/${file.length}`,
      'Content-Length': end - start + 1, 'Accept-Ranges': 'bytes', ETag: '"fixture"',
    }).end(file.subarray(start, end + 1));
  });
  await page.goto(origin);
  await packageVideo(page, dir);
  file = Buffer.concat(['init.mp4', '0.m4s', '1.m4s', '2.m4s']
    .map((name) => readFileSync(resolve(dir, name))));
  await page.evaluate(async ({ source, adapterModule }) => {
    const { DirectPlaybackAdapter } = await import(adapterModule);
    const video = document.querySelector('video')!;
    const adapter = new DirectPlaybackAdapter({
      video, resolvedUrl: source, startSec: 0,
      isStillCurrent: () => true,
      getPlaybackPrefs: () => ({ volume: 0, muted: true, playbackRate: 1 }),
      onLoadedMetadata: () => {},
      onPresentationConfirmed: () => { video.dataset.presented = 'yes'; },
    });
    adapter.attach();
  }, { source: url, adapterModule: '/src/pages/player/playbackAdapter.ts' });
  const video = page.locator('video');
  await expect.poll(() => video.evaluate((v) => ({
    presented: v.dataset.presented, width: v.videoWidth, error: v.error?.message,
  })), { timeout: 8000 }).toEqual({ presented: 'yes', width: 320, error: undefined });
  await expect(video).toHaveAttribute('src', url);
  expect(ranges).toContain(0);

  await video.evaluate((v) => {
    v.pause();
    v.currentTime = 8.5;
  });
  await expect.poll(() => video.evaluate((v) => {
    if (v.seeking || v.readyState < 2) return 0;
    const canvas = new OffscreenCanvas(1, 1).getContext('2d')!;
    canvas.drawImage(v, 0, 0);
    return canvas.getImageData(0, 0, 1, 1).data[1];
  }), { timeout: 8000 }).toBeGreaterThan(200);
  expect(await video.evaluate((v) => v.currentTime)).toBeCloseTo(8.5, 1);
});
