import { expect, test } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { stripTypeScriptTypes } from 'node:module';
import { resolve } from 'node:path';

// No live server or downloaded fixtures. Chromium produces AVC, Go packages it,
// and the production player consumes the result over a window-relative HTTP API.
test('non-keyframe window presents the first second and rejects an in-range missing fragment', async ({ page }, testInfo) => {
  const dir = testInfo.outputPath('media');
  const { mkdirSync } = await import('node:fs');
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
