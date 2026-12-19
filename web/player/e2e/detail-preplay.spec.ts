import { expect, test, type Page } from '@playwright/test';

const asset = {
  id: 8, version_id: 5, status: 'active', bitrate_bps: 20_000_000, duration_ms: 5_400_000,
  streams: [
    { stream_index: 0, kind: 'video', codec: 'hevc', width: 3840, height: 2160, color_transfer: 'smpte2084' },
    { stream_index: 1, kind: 'audio', codec: 'aac', language: 'eng', title: '英文原声', channels: 2, is_default: true },
    { stream_index: 2, kind: 'audio', codec: 'aac', language: 'jpn', title: '日文配音', channels: 6 },
    { stream_index: 3, kind: 'subtitle', codec: 'srt', language: 'zho', title: '简体中文', is_external: true },
    { stream_index: 4, kind: 'subtitle', codec: 'unknown', title: '不支持的轨道' },
  ],
};

async function install(page: Page, { multiPart = false, allowTranscode = true } = {}) {
  const starts: Record<string, unknown>[] = [];
  await page.route('**/api/v1/**', async (route) => {
    const { pathname: path } = new URL(route.request().url());
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user', allow_transcode: allowTranscode } } });
    }
    if (path === '/api/v1/home') return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
    if (path === '/api/v1/items/1') return route.fulfill({ json: {
      id: 1, title: '海上微光', library_id: 1, kind: 'movie', duration_ms: 5_400_000,
      user_state: { watched: false, favorite: false, position_ms: 300_000 },
      entities: [
        { entity_id: 1, kind: 'person', role: 'director', name: '合成导演' },
        { entity_id: 2, kind: 'person', role: 'actor', name: '合成主演' },
      ],
      versions: [{ id: 5, is_default: true, assets: multiPart ? [asset, { ...asset, id: 10 }] : [asset] }],
    } });
    if (path === '/api/v1/items/1/recommendations') return route.fulfill({ json: { items: [], total: 0 } });
    if (path === '/api/v1/playback/capabilities') return route.fulfill({ json: {
      supported_tiers: ['window_transcode'], rendition_ladder: [
        { name: '720p-3m', width: 1280, height: 720, bitrate_bps: 3_000_000 },
        { name: 'fabricated-above-source', width: 7680, height: 4320, bitrate_bps: 40_000_000 },
      ],
    } });
    if (path === '/api/v1/playback/sessions') {
      starts.push(route.request().postDataJSON());
      return route.fulfill({ status: 422 });
    }
    return route.fulfill({ status: 404 });
  });
  await page.goto('/#/item/1');
  await expect(page.getByRole('heading', { name: '海上微光' })).toBeVisible();
  return starts;
}

const picker = (page: Page, label: string) => page.getByRole('button', { name: new RegExp(`^${label}：`) });
const option = (page: Page, label: RegExp) => page.getByRole('menuitemradio', { name: label });

test('enables keyboard menus and sends the selected quality and exact tracks in the first native session', async ({ page }) => {
  const requests = await install(page);
  await expect(page.getByText('导演 合成导演　·　主演 合成主演')).toBeVisible();
  await expect(page.getByText(/预计 \d\d:\d\d 结束/)).toBeVisible();
  await picker(page, '画质').click();
  await expect(option(page, /720p/)).toBeVisible();
  await expect(option(page, /4320p/)).toHaveCount(0);
  await option(page, /720p/).click();
  await picker(page, '音轨').click();
  await page.keyboard.press('End');
  await expect(option(page, /日文配音/)).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(picker(page, '音轨')).toHaveAccessibleName('音轨：日文配音 · AAC 5.1');
  await picker(page, '字幕').click();
  await expect(option(page, /不支持的轨道/)).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(picker(page, '字幕')).toBeFocused();
  await picker(page, '字幕').click();
  await option(page, /简体中文/).click();
  expect(requests).toHaveLength(0);
  await page.getByRole('button', { name: '继续播放', exact: true }).click();
  await expect.poll(() => requests.length).toBe(1);
  expect(requests[0]).toMatchObject({
    item_id: 1, version_id: 5, selection: 'version', preferred_audio_idx: 2, preferred_sub_idx: 3, require_subtitle: true,
    client: { max_width: 1280, max_height: 720, max_bitrate_bps: 3_000_000 },
  });
});

test('fits menus on a small phone and does not apply foreign part indexes to an ordered source', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 });
  const requests = await install(page, { multiPart: true, allowTranscode: false });
  await expect(page.locator('.detail-mobile')).toBeVisible();
  await expect(page.locator('.topbar')).toBeHidden();
  await picker(page, '画质').click();
  await expect(option(page, /720p/)).toHaveCount(0);
  await page.keyboard.press('Escape');
  await picker(page, '音轨').click();
  await expect(option(page, /日文配音/)).toHaveCount(0);
  await page.keyboard.press('Escape');
  await picker(page, '字幕').click();
  const menu = page.getByRole('menu', { name: '字幕' });
  await expect(menu).toBeVisible();
  const bounds = await menu.boundingBox();
  expect(bounds!.x).toBeGreaterThanOrEqual(0);
  expect(bounds!.x + bounds!.width).toBeLessThanOrEqual(375);
  await option(page, /^关闭/).click();
  expect(requests).toHaveLength(0);
  await page.getByRole('button', { name: /^继续播放/ }).click();
  await expect.poll(() => requests.length).toBe(1);
  expect(requests[0]).toMatchObject({ item_id: 1, selection: 'auto', preferred_sub_idx: -1 });
  expect(requests[0]?.preferred_audio_idx).toBeUndefined();
});
