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
  await page.getByRole('button', { name: '媒体信息', exact: true }).click();
  const section = page.getByRole('region', { name: '媒体信息' });
  const timeline = section.locator('.detail-media-timeline');
  await expect(section.locator('.detail-hud.top')).toContainText('TC 00:00:25');
  await expect(timeline.locator('.detail-playhead')).toContainText('上次看到 00:25');
  await expect.poll(() => section.locator('.detail-viewfinder-art').evaluate((image: HTMLImageElement) => image.naturalWidth)).toBe(16);
  await expect(timeline.locator('.detail-filmstrip-frame img').first()).toBeVisible();
  await expect(timeline.locator('.detail-chapter-mark')).toHaveCount(1);
  await expect(timeline.locator('.detail-subtitle-lane[data-stream-index="2"] path')).toHaveAttribute('d', /^M/);
  await expect(timeline.locator('.detail-subtitle-lane[data-stream-index="3"] path')).toHaveAttribute('d', /^M/);
  const slider = timeline.getByRole('slider', { name: '拖动浏览媒体时间轴' });
  await expect(slider).toHaveAttribute('aria-valuetext', '00:00:25');
  await slider.focus();
  await page.keyboard.press('Home');
  await expect(slider).toHaveAttribute('aria-valuetext', '00:00:00');
  await expect(section.locator('.detail-hud.top')).toContainText('TC 00:00:00');
  await timeline.getByRole('button', { name: /S2/ }).click();
  await expect(timeline.getByRole('button', { name: /S2/ })).toHaveAttribute('aria-pressed', 'true');
  await page.getByLabel('片段').selectOption('1');
  await expect(section.locator('.detail-hud.top')).toContainText('TC 00:00:00');
  await expect(timeline.getByText('暂无时间轴缩略图')).toBeVisible();
  await expect(timeline.locator('.detail-playhead')).not.toContainText('上次看到');
  expect(calls.some((call) => call.includes('/playback/'))).toBe(false);
  expect(page.url()).toMatch(/#\/item\/11$/);
});

test('measured waveform and embedded bitmap intervals use the selected part clock', async ({ page }) => {
  const calls = await install(page);
  await page.goto('/#/item/11');
  await expect(page.getByRole('heading', { name: media.title, exact: true })).toBeVisible();
  expect(calls).not.toContain('/media/v1/blobs/analysis');
  await page.getByRole('button', { name: '媒体信息', exact: true }).click();
  const timeline = page.locator('.detail-media-timeline');
  await expect(timeline.locator('.detail-waveform-peaks')).toHaveAttribute('d', /^M/);
  await expect(timeline.locator('.detail-waveform-gaps')).toHaveAttribute('d', /^M/);
  await expect(timeline.locator('.detail-subtitle-lane[data-stream-index="4"] path')).toHaveAttribute('d', /^M/);
  await timeline.getByRole('button', { name: /Bitmap test caption/ }).click();
  await expect(timeline.locator('.detail-subtitle-lane[data-stream-index="4"]')).toHaveClass(/is-selected/);
  await page.setViewportSize({ width: 375, height: 812 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  const screenshotPath = process.env.GOBY_TIMELINE_SCREENSHOT;
  if (screenshotPath) await timeline.screenshot({ path: screenshotPath });
  expect(calls.filter((call) => call === '/media/v1/blobs/analysis')).toHaveLength(1);
  expect(calls.some((call) => call.includes('/playback/'))).toBe(false);
});
