import { expect, test, type Page } from '@playwright/test';

const filmArt = '/media/v1/blobs/bif?ticket=fixture';
const english = '/media/v1/blobs/en?ticket=fixture';
const japanese = '/media/v1/blobs/ja?ticket=fixture';
const analysisURL = '/media/v1/blobs/analysis?ticket=fixture';
const media = { id: 11, library_id: 1, title: 'Preview Movie', sort_title: 'preview movie', kind: 'movie', user_state: { position_ms: 30_000 } };
const asset = (id: number) => ({
  id, version_id: 10, library_id: 1, part_index: id - 20, media_revision: 3, status: 'active', container: 'mp4', duration_ms: 60_000,
  streams: [{ kind: 'video', codec: 'h264', stream_index: 0 }, { kind: 'audio', codec: 'aac', stream_index: 1 },
    { kind: 'subtitle', codec: 'vtt', stream_index: 2, language: 'eng' }, { kind: 'subtitle', codec: 'ass', stream_index: 3, language: 'jpn' },
    { kind: 'subtitle', codec: 'pgs', stream_index: 4, title: 'Bitmap test caption' }],
});
function fixtureBif() {
  const timestamps = [0, 10, 20, 40];
  const jpeg = Buffer.from('/9j/4AAQSkZJRgABAgAAAQABAAD//gAQTGF2YzYxLjE5LjEwMQD/2wBDAAgEBAQEBAUFBQUFBQYGBgYGBgYGBgYGBgYHBwcICAgHBwcGBgcHCAgICAkJCQgICAgJCQoKCgwMCwsODg4RERT/xABLAAEBAAAAAAAAAAAAAAAAAAAABAEBAAAAAAAAAAAAAAAAAAAABhABAAAAAAAAAAAAAAAAAAAAABEBAAAAAAAAAAAAAAAAAAAAAP/AABEIABAAEAMBIgACEQADEQD/2gAMAwEAAhEDEQA/AJQCMdf/2Q==', 'base64');
  const payload = new Uint8Array(64 + (timestamps.length + 1) * 8 + timestamps.length * jpeg.length);
  payload.set([0x89, 0x42, 0x49, 0x46, 0x0d, 0x0a, 0x1a, 0x0a]);
  const view = new DataView(payload.buffer);
  view.setUint32(12, timestamps.length, true);
  view.setUint32(16, 1000, true);
  const start = 64 + (timestamps.length + 1) * 8;
  timestamps.forEach((value, index) => {
    view.setUint32(64 + index * 8, value, true);
    const offset = start + index * jpeg.length;
    view.setUint32(68 + index * 8, offset, true);
    payload.set(jpeg, offset);
  });
  view.setUint32(64 + timestamps.length * 8, 0xffffffff, true);
  view.setUint32(68 + timestamps.length * 8, payload.length, true);
  return Buffer.from(payload);
}

async function install(page: Page) {
  const calls: string[] = [];
  await page.route('**/media/v1/blobs/*', (route) => {
    const path = new URL(route.request().url()).pathname;
    calls.push(path);
    if (path.endsWith('/bif')) return route.fulfill({ contentType: 'application/x-bif', body: fixtureBif() });
    if (path.endsWith('/analysis')) return route.fulfill({ json: {
      duration_ms: 60_000,
      audio: [{ stream_index: 1, buckets: Array.from({ length: 1024 }, (_, index) => index < 250 ? null : index < 500 ? [32_767, 16_384] : [0, 0]) }],
      bitmap: [{ stream_index: 4, intervals: [[5_000, 7_000], [18_000, 23_000], [40_000, 44_000]] }],
    } });
    if (path.endsWith('/ja')) return route.fulfill({ body: '[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:20.00,0:00:22.00,Default,,0,0,0,,こんにちは, 世界\n' });
    return route.fulfill({ body: 'WEBVTT\n\n00:00:05.000 --> 00:00:09.000\nGenuinely outside the requested source\n\n00:00:19.000 --> 00:00:25.000\nVisible around this frame\n' });
  });
  await page.route('**/api/v1/**', (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    calls.push(path);
    if (path === '/api/v1/auth/me') return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    if (path === '/api/v1/home') return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
    if (path.endsWith('/recommendations')) return route.fulfill({ json: { items: [], total: 0 } });
    if (path === '/api/v1/items/11') return route.fulfill({ json: { ...media, versions: [{
      id: 10, label: 'Preview version', is_default: true, assets: [asset(20), asset(21)], segments: [
        { asset_id: 20, version_id: 10, part_index: 0, start_ms: 10_000, end_ms: 55_000 },
        { asset_id: 21, version_id: 10, part_index: 1, start_ms: 0, end_ms: 60_000 },
      ],
    }] } });
    if (path.endsWith('/media-timeline')) {
      expect(url.searchParams.get('version_id')).toBe('10');
      if (url.searchParams.get('asset_id') === '21') {
        expect(url.searchParams.get('part_index')).toBe('1');
        return route.fulfill({ json: { asset_id: 21, duration_ms: 60_000, source_offset_ms: 0, presentation_offset_ms: 45_000, presentation_duration_ms: 105_000, markers: [], subtitles: [] } });
      }
      expect(url.searchParams.get('asset_id')).toBe('20');
      expect(url.searchParams.get('part_index')).toBe('0');
      return route.fulfill({ json: { asset_id: 20, duration_ms: 45_000, source_offset_ms: 10_000, presentation_offset_ms: 0, presentation_duration_ms: 105_000,
        resume_ms: 25_000, trickplay_url: filmArt, analysis_url: analysisURL, markers: [{ kind: 'chapter', start_ms: 10_000, end_ms: 0, title: 'Opening chapter' }],
        subtitles: [{ stream_index: 2, codec: 'vtt', url: english }, { stream_index: 3, codec: 'ass', url: japanese }],
      } });
    }
    return route.fulfill({ status: 404 });
  });
  return calls;
}

test('loads real filmstrip, chapter, resume and text cues only on the media page', async ({ page }) => {
  const calls = await install(page);
  await page.goto('/#/item/11');
  await expect(page.getByRole('heading', { name: media.title, exact: true })).toBeVisible();
  expect(calls.some((call) => call.endsWith('/media-timeline'))).toBe(false);
  await page.getByRole('button', { name: '媒体信息' }).click();
  const timeline = page.getByRole('region', { name: '媒体时间轴' });
  await expect(timeline.getByText('预览 00:25 / 00:45', { exact: true })).toBeVisible();
  await expect(timeline.getByRole('button', { name: '上次看到 00:25' })).toBeVisible();
  await expect(timeline.getByRole('button', { name: '预览 00:00', exact: true })).toBeVisible();
  await expect(timeline.getByRole('button', { name: '预览 00:30', exact: true })).toBeVisible();
  await expect.poll(() => timeline.locator('.detail-timeline-preview img').evaluate((image: HTMLImageElement) => image.naturalWidth)).toBe(16);
  await expect(timeline.getByRole('button', { name: '预览 00:40', exact: true })).toHaveCount(0);
  await timeline.getByText('章节与标记（1）').click();
  await timeline.getByRole('button', { name: 'Opening chapter' }).click();
  await expect(timeline.getByRole('slider')).toHaveAttribute('aria-valuetext', '00:10，Opening chapter');
  await expect(timeline.getByText('00:09 – 00:15 · Visible around this frame')).toBeVisible();
  await expect(timeline.getByText('Genuinely outside the requested source')).toHaveCount(0);
  expect(calls).not.toContain('/media/v1/blobs/ja');
  await timeline.getByLabel('字幕轨道').selectOption('3');
  await expect(timeline.getByText('00:10 – 00:12 · こんにちは, 世界')).toBeVisible();
  await timeline.getByRole('button', { name: '上次看到 00:25' }).click();
  await expect(timeline.getByRole('slider')).toHaveAttribute('aria-valuetext', '00:25，Opening chapter');
  await page.getByLabel('媒体片段').selectOption('1');
  await expect(timeline.getByText('预览 00:00 / 01:00', { exact: true })).toBeVisible();
  await expect(timeline.getByText('全片 00:45', { exact: true })).toBeVisible();
  await expect(timeline.getByText('此片段没有可用的缩略图。')).toBeVisible();
  await expect(timeline.getByRole('button', { name: /上次看到/ })).toHaveCount(0);
  expect(calls.some((call) => call.includes('/playback/'))).toBe(false);
  expect(page.url()).toMatch(/#\/item\/11$/);
});

test('measured waveform and embedded bitmap intervals use the selected part clock', async ({ page }) => {
  const calls = await install(page);
  await page.goto('/#/item/11');
  await expect(page.getByRole('heading', { name: media.title, exact: true })).toBeVisible();
  expect(calls).not.toContain('/media/v1/blobs/analysis');
  await page.getByRole('button', { name: '媒体信息' }).click();
  const timeline = page.getByRole('region', { name: '媒体时间轴' });
  await expect(timeline.locator('.detail-timeline-waveform-peaks')).toHaveAttribute('d', /^M/);
  await expect(timeline.locator('.detail-timeline-waveform-gaps')).toHaveAttribute('d', /^M/);
  await expect(timeline.getByText('00:25 · 峰值 0% · 均方根 0%')).toBeVisible();
  await timeline.getByLabel('字幕轨道').selectOption('4');
  await timeline.getByRole('button', { name: '预览 00:10', exact: true }).click();
  await expect(timeline.getByText('00:08 – 00:13 · 位图字幕')).toBeVisible();
  await expect(timeline.getByText('00:10 · 峰值 50% · 均方根 25%')).toBeVisible();
  await timeline.getByRole('button', { name: '预览 00:00', exact: true }).click();
  await expect(timeline.getByText('00:00 · 此处无测量数据')).toBeVisible();
  await expect(timeline.getByText('当前位置没有字幕')).toBeVisible();
  await page.setViewportSize({ width: 375, height: 812 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  const screenshotPath = process.env.GOBY_TIMELINE_SCREENSHOT;
  if (screenshotPath) await timeline.screenshot({ path: screenshotPath });
  expect(calls.filter((call) => call === '/media/v1/blobs/analysis')).toHaveLength(1);
  expect(calls.some((call) => call.includes('/playback/'))).toBe(false);
});
