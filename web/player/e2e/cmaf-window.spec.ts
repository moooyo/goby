import { expect, test, type Page } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { createServer } from 'node:http';
import { mkdirSync, readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import { resolve } from 'node:path';

// No live server or downloaded fixtures. Chromium produces AVC, Go packages it,
// and the production player consumes the result over a window-relative HTTP API.
test('non-keyframe window presents the first second and rejects an in-range missing fragment', async ({ page }, testInfo) => {
  const dir = testInfo.outputPath('media');
  mkdirSync(dir, { recursive: true });
  const requests: number[] = [];
  let missing = false;
  await page.route('http://127.0.0.1/**', (route) => {
    const url = new URL(route.request().url());
    const file = url.pathname.slice(1);
    if (!file) return route.fulfill({ contentType: 'text/html', body: '<video muted playsinline></video>' });
    if (/^[a-zA-Z]+\.ts$/.test(file)) {
      const source = readFileSync(resolve('src/lib/mediaframe', file), 'utf8');
      return route.fulfill({ contentType: 'text/javascript', body: stripTypeScriptTypes(source) });
    }
    if (file === 'init.mp4') return route.fulfill({ path: resolve(dir, file), contentType: 'video/mp4' });
    if (!/^(at|0|1)\.m4s$/.test(file)) return route.fulfill({ status: 404 });
    const idx = file === 'at.m4s' ? Number(Number(url.searchParams.get('from_ms')) >= 3000) : Number(file[0]);
    requests.push(idx);
    if (missing && idx === 1) return route.fulfill({ status: 404 });
    return route.fulfill({ path: resolve(dir, `${idx + 1}.m4s`), contentType: 'video/mp4', headers: {
      'X-Goby-Seg-Index': String(idx), 'X-Goby-Seg-Count': '2', 'X-Goby-Seg-End-MS': idx ? '5500' : '3000',
    } });
  });
  await page.goto('http://127.0.0.1/');
  await packageVideo(page, dir);
  const exercise = () => page.evaluate(async () => {
    const modulePath = '/msePlayer.ts';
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
  });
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
  execFileSync('go', ['run', '../../scripts/browser-cmaf-fixture.go', dir], { input: JSON.stringify(input) });
  expect(readFileSync(resolve(dir, '1.m4s')).toString('latin1').split('moof').length).toBeGreaterThan(2);
}

test('bounded parallel remux downloads fill the same playable range faster under per-request pacing', async ({ page }, testInfo) => {
  const dir = testInfo.outputPath('paced-media');
  mkdirSync(dir, { recursive: true });
  let active = 0;
  let peak = 0;
  let limit = 4;
  const requests: number[] = [];
  const server = createServer((req, res) => {
    const name = req.url!.slice(1);
    res.setHeader('Cache-Control', 'no-store');
    if (!name) {
      res.setHeader('Content-Type', 'text/html');
      return res.end('<video muted playsinline></video>');
    }
    if (/^[a-zA-Z]+\.ts$/.test(name)) {
      res.setHeader('Content-Type', 'text/javascript');
      return res.end(stripTypeScriptTypes(readFileSync(resolve('src/lib/mediaframe', name), 'utf8')));
    }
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
  await new Promise<void>((ready) => server.listen(0, '127.0.0.1', ready));
  try {
    const address = server.address();
    if (!address || typeof address === 'string') throw new Error('no loopback listener');
    await page.goto(`http://127.0.0.1:${address.port}/`);
    await packageVideo(page, dir);
    const expected = ['init.mp4', '0.m4s', '1.m4s', '2.m4s']
      .reduce((n, file) => n + readFileSync(resolve(dir, file)).length, 0);
    for (const [width, cap] of [[1, 4], [3, 4], [4, 3], [4, 2], [4, 1]] as const) {
      limit = cap;
      peak = 0;
      requests.length = 0;
      await page.reload();
      const { elapsed, received } = await page.evaluate(async (parallelDownloads) => {
        const modulePath = '/msePlayer.ts';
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
      }, width);
      console.log(`width=${width} limit=${limit} peak=${peak} buffered 12s in ${Math.round(elapsed)}ms`);
      expect(peak).toBe(Math.min(width, limit));
      expect(received).toBe(expected);
      expect([...requests].sort()).toEqual([0, 1, 2]);
    }
  } finally {
    server.closeAllConnections();
    server.close();
  }
});

test('native video decodes and seeks across parallel file ranges under the server cap', async ({ page }, testInfo) => {
  const dir = testInfo.outputPath('direct');
  mkdirSync(dir, { recursive: true });
  let file: Buffer;
  let active = 0;
  let peak = 0;
  let limit = 4;
  let requested = 0;
  const server = createServer((req, res) => {
    res.setHeader('Cache-Control', 'no-store');
    if (req.url === '/') return res.writeHead(200, { 'Content-Type': 'text/html' }).end('<video muted playsinline></video>');
    if (req.url === '/goby-range-sw.js') return res.writeHead(200, { 'Content-Type': 'application/javascript' }).end(readFileSync('public/goby-range-sw.js'));
    if (req.url === '/directRange.ts') return res.writeHead(200, { 'Content-Type': 'application/javascript' }).end(stripTypeScriptTypes(readFileSync('src/lib/directRange.ts', 'utf8')));
    if (req.url !== '/media/v1/assets/7/direct?ticket=fixture') return res.writeHead(404).end();
    const match = /^bytes=(\d+)-(\d*)$/.exec(req.headers.range ?? '');
    if (!match) return res.writeHead(416).end();
    const start = Number(match[1]);
    const end = Math.min(Number(match[2] || file.length - 1), file.length - 1);
    if (start > end) return res.writeHead(416).end();
    requested++;
    peak = Math.max(peak, ++active);
    res.writeHead(206, {
      'Content-Type': 'video/mp4', 'Content-Range': `bytes ${start}-${end}/${file.length}`,
      'Content-Length': end - start + 1, 'Accept-Ranges': 'bytes', ETag: '"fixture"', 'X-Goby-Parallel-Limit': limit,
    });
    res.flushHeaders();
    let offset = start;
    const timer = setInterval(() => {
      const next = Math.min(end + 1, offset + 128 * 1024);
      res.write(file.subarray(offset, next));
      offset = next;
      if (offset > end) res.end();
    }, 12);
    res.once('close', () => { clearInterval(timer); active--; });
  });
  await new Promise<void>((ready) => server.listen(0, '127.0.0.1', ready));
  try {
    const address = server.address();
    if (!address || typeof address === 'string') throw new Error('no loopback listener');
    await page.goto(`http://127.0.0.1:${address.port}/`);
    await packageVideo(page, dir);
    // A legal MP4 free box makes the file span four ranges without a large fixture.
    const free = Buffer.alloc(7 * 1024 * 1024);
    free.writeUInt32BE(free.length);
    free.write('free', 4);
    file = Buffer.concat([readFileSync(resolve(dir, 'init.mp4')), free,
      ...[0, 1, 2].map((i) => readFileSync(resolve(dir, `${i}.m4s`)))]);
    for (limit of [4, 3, 2, 1]) {
      peak = requested = 0;
      // A browser skips free boxes, so verify exact byte accounting with an
      // explicit full read, independently of the native demuxer's seek pattern.
      const download = await page.evaluate(async () => {
        const modulePath = '/directRange.ts';
        const { prepareDirectRange } = await import(modulePath);
        const ac = new AbortController();
        let received = 0;
        try {
          const src = await prepareDirectRange('/media/v1/assets/7/direct?ticket=fixture', 4, ac.signal,
            (n: number) => { received += n; });
          const start = performance.now();
          const resp = await fetch(src, { headers: { Range: 'bytes=0-' } });
          const data = await resp.arrayBuffer();
          const elapsed = Math.round(performance.now() - start);
          while (received < data.byteLength && performance.now() - start < 4000) {
            await new Promise((done) => setTimeout(done, 10));
          }
          return { size: data.byteLength, received, elapsed };
        } finally { ac.abort(); }
      });
      await expect.poll(() => active).toBe(0);
      console.log(`direct limit=${limit} peak=${peak} requests=${requested} bytes=${download.received} elapsed=${download.elapsed}ms`);
      expect(peak).toBe(limit);
      expect(requested).toBe(4);
      expect(download.size).toBe(file.length);
      expect(download.received).toBe(file.length);
      peak = requested = 0;
      const result = await page.evaluate(async () => {
        const modulePath = '/directRange.ts';
        const { prepareDirectRange } = await import(modulePath);
        const video = document.querySelector('video')!;
        const ac = new AbortController();
        let bytes = 0;
        try {
          const url = '/media/v1/assets/7/direct?ticket=fixture';
          video.src = await prepareDirectRange(url, 4, ac.signal, (n: number) => { bytes += n; });
          if (!video.src.includes('__goby_range=')) throw new Error('range bridge inactive');
          const start = performance.now();
          await video.play();
          const elapsed = Math.round(performance.now() - start);
          video.currentTime = 8.5;
          await new Promise<void>((done) => video.addEventListener('seeked', () => done(), { once: true }));
          const time = await new Promise<number>((done) => video.requestVideoFrameCallback((_, frame) => done(frame.mediaTime)));
          const canvas = new OffscreenCanvas(1, 1).getContext('2d')!;
          canvas.drawImage(video, 0, 0);
          const green = canvas.getImageData(0, 0, 1, 1).data[1];
          return { bytes, green, time, elapsed };
        } finally {
          ac.abort();
          video.removeAttribute('src');
          video.load();
        }
      });
      await expect.poll(() => active).toBe(0);
      console.log(`direct limit=${limit} peak=${peak} requests=${requested} start=${result.elapsed}ms seek=${result.time}s`);
      expect(result.bytes).toBeGreaterThan(0);
      if (limit === 4) expect(peak).toBeGreaterThan(1);
      expect(result.time).toBeCloseTo(8.5, 0);
      expect(result.green).toBeGreaterThan(200);
    }
  } finally {
    server.closeAllConnections();
    server.close();
  }
});
