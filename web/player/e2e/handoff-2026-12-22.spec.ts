import { expect, test, type Page } from '@playwright/test';

const POSTER_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" width="200" height="300"><rect width="200" height="300" fill="#2a3b4c"/></svg>';
const BACKDROP_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" width="640" height="360"><rect width="640" height="360" fill="#1e2d3b"/></svg>';

function buildSilentWav(durationSec: number): Buffer {
  const sampleRate = 8000;
  const numSamples = Math.max(1, Math.round(durationSec * sampleRate));
  const buf = Buffer.alloc(44 + numSamples);
  buf.write('RIFF', 0, 'ascii');
  buf.writeUInt32LE(36 + numSamples, 4);
  buf.write('WAVE', 8, 'ascii');
  buf.write('fmt ', 12, 'ascii');
  buf.writeUInt32LE(16, 16);
  buf.writeUInt16LE(1, 20);
  buf.writeUInt16LE(1, 22);
  buf.writeUInt32LE(sampleRate, 24);
  buf.writeUInt32LE(sampleRate, 28);
  buf.writeUInt16LE(1, 32);
  buf.writeUInt16LE(8, 34);
  buf.write('data', 36, 'ascii');
  buf.writeUInt32LE(numSamples, 40);
  buf.fill(0x80, 44);
  return buf;
}

const SILENT_WAV = buildSilentWav(30);

async function setupFixtures(page: Page) {
  const danmakuRequests: string[] = [];
  const collectionMembers = new Map<number, number[]>([
    [10, [1]],
    [11, []],
  ]);

  await page.route('**/media/v1/images/*', (route) => {
    const isBackdrop = route.request().url().includes('backdrop');
    return route.fulfill({
      contentType: 'image/svg+xml',
      body: isBackdrop ? BACKDROP_SVG : POSTER_SVG,
    });
  });

  await page.route('**/media/v1/direct/*', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'audio/wav',
      headers: { 'Accept-Ranges': 'bytes' },
      body: SILENT_WAV,
    }),
  );

  await page.route('https://ddplay-api.7o7o.cc/**', (route) => {
    danmakuRequests.push(route.request().url());
    const url = route.request().url();
    if (url.includes('/search/episodes')) {
      return route.fulfill({
        json: {
          success: true,
          animes: [
            {
              animeId: 100,
              animeTitle: '潮汐之外',
              episodes: [{ episodeId: 9001, episodeTitle: '正片' }],
            },
          ],
        },
      });
    }
    return route.fulfill({
      json: {
        count: 3,
        comments: [
          { cid: 1, p: '1.0,1,16777215,0', m: '这个镜头好美' },
          { cid: 2, p: '1.0,5,16638543,0', m: '打卡 12.21' },
          { cid: 3, p: '1.0,4,9365247,0', m: '这句台词好戳' },
        ],
      },
    });
  });

  await page.route('**/api/v1/**', async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    const method = route.request().method();

    if (path === '/api/v1/auth/me') {
      return route.fulfill({
        json: {
          session_id: 1,
          user: {
            id: 1,
            username: '林夏',
            role: 'admin',
            allow_download: true,
            allow_transcode: true,
            ui_prefs: {
              preferred_audio_lang: 'chi',
              preferred_sub_lang: 'zh-tw',
              auto_play_next: true,
            },
          },
        },
      });
    }

    if (path === '/api/v1/auth/me/sessions') {
      return route.fulfill({
        json: {
          sessions: [
            {
              id: 1,
              client_name: 'Goby Web · Safari',
              protocol: 'native',
              device_id: 'dev-secret-abcdef123456',
              is_current: true,
              last_seen_at: new Date().toISOString(),
            },
            {
              id: 2,
              client_name: 'Goby iOS',
              protocol: 'native',
              device_id: 'dev-secret-999999',
              is_current: false,
              last_seen_at: new Date(Date.now() - 86_400_000).toISOString(),
            },
          ],
        },
      });
    }

    if (path === '/api/v1/auth/me/passkeys') {
      return route.fulfill({ json: { passkeys: [] } });
    }

    if (path === '/api/v1/auth/me/viewing-statistics') {
      return route.fulfill({
        json: { watched_movies: 12, watched_episodes: 38, estimated_content_ms: 144_000_000 },
      });
    }

    if (path === '/api/v1/auth/me/recent-viewing') {
      return route.fulfill({
        json: {
          items: Array.from({ length: 8 }, (_, idx) => ({
            item: {
              id: 500 + idx,
              library_id: 1,
              title: `最近影片 ${idx + 1}`,
              kind: 'movie',
              poster_url: `/media/v1/images/poster-${idx}`,
              user_state: { watched: false, favorite: false, position_ms: 1000 },
            },
          })),
        },
      });
    }

    if (path === '/api/v1/home') {
      return route.fulfill({
        json: {
          views: [{ id: 1, name: '电影库', kind: 'movie', item_count: 2 }],
          latest: [
            {
              id: 1,
              library_id: 1,
              title: '潮汐之外',
              kind: 'movie',
              release_year: 2025,
              tags: ['剧情', '悬疑'],
              duration_ms: 7_680_000,
              community_rating: 8.4,
              backdrop_url: '/media/v1/images/backdrop-1',
              poster_url: '/media/v1/images/poster-1',
              user_state: { watched: false, favorite: true, position_ms: 0 },
            },
          ],
          resume: [],
          next_up: [],
        },
      });
    }

    if (path === '/api/v1/items/1') {
      return route.fulfill({
        json: {
          id: 1,
          library_id: 1,
          title: '潮汐之外',
          kind: 'movie',
          release_year: 2025,
          genres: ['剧情', '悬疑'],
          overview: '退潮之后，海岸线露出一座不在地图上的旧码头。失踪三年的船长留下一封没有收件人的信。',
          duration_ms: 7_680_000,
          community_rating: 8.4,
          backdrop_url: '/media/v1/images/backdrop-1',
          poster_url: '/media/v1/images/poster-1',
          user_state: { watched: false, favorite: true, position_ms: 600_000 },
          markers: [
            { kind: 'intro', start_ms: 30_000, end_ms: 118_000, source: 'auto' },
          ],
          versions: [
            {
              id: 50,
              is_default: true,
              assets: [
                {
                  id: 80,
                  version_id: 50,
                  status: 'active',
                  duration_ms: 7_680_000,
                  bitrate_bps: 18_000_000,
                  streams: [
                    { stream_index: 0, kind: 'video', codec: 'hevc', width: 1920, height: 1080 },
                    { stream_index: 1, kind: 'audio', codec: 'aac', language: 'zho', title: '国语', channels: 2, is_default: true },
                    { stream_index: 2, kind: 'subtitle', codec: 'vtt', language: 'zho', title: '简体中文', is_default: true },
                  ],
                },
              ],
            },
          ],
        },
      });
    }

    if (path === '/api/v1/items/2') {
      return route.fulfill({
        json: {
          id: 2,
          library_id: 2,
          title: '雾港来信',
          kind: 'series',
          release_year: 2025,
          genres: ['悬疑'],
          overview: '港口小城的邮局每天都会收到一封写给死者的信。',
          backdrop_url: '/media/v1/images/backdrop-2',
          poster_url: '/media/v1/images/poster-2',
          user_state: { watched: false, favorite: false, position_ms: 0 },
        },
      });
    }

    if (path === '/api/v1/series/2/seasons') {
      return route.fulfill({
        json: {
          items: [
            { id: 21, library_id: 2, title: '第 1 季', kind: 'season', group_num: 1, user_state: { watched: true, favorite: false, position_ms: 0 } },
            { id: 22, library_id: 2, title: '第 2 季', kind: 'season', group_num: 2, user_state: { watched: false, favorite: false, position_ms: 0 } },
          ],
          total: 2,
        },
      });
    }

    if (path === '/api/v1/series/2/episodes') {
      return route.fulfill({
        json: {
          items: [
            { id: 201, library_id: 2, parent_id: 21, series_id: 2, title: '起雾', kind: 'episode', group_num: 1, item_num: 1, duration_ms: 2_800_000, user_state: { watched: true, favorite: false, position_ms: 0 } },
            { id: 202, library_id: 2, parent_id: 22, series_id: 2, title: '归潮', kind: 'episode', group_num: 2, item_num: 1, duration_ms: 2_800_000, user_state: { watched: true, favorite: false, position_ms: 0 } },
            { id: 203, library_id: 2, parent_id: 22, series_id: 2, title: '暗潮', kind: 'episode', group_num: 2, item_num: 3, duration_ms: 3_000_000, user_state: { watched: false, favorite: false, position_ms: 1_260_000 } },
          ],
          total: 3,
        },
      });
    }

    if (path === '/api/v1/items/203') {
      return route.fulfill({
        json: {
          id: 203,
          library_id: 2,
          parent_id: 22,
          series_id: 2,
          title: '暗潮',
          kind: 'episode',
          group_num: 2,
          item_num: 3,
          overview: '码头的值夜人说，每到退潮的夜里，旧邮筒里都会多出一封信。',
          duration_ms: 3_000_000,
          backdrop_url: '/media/v1/images/backdrop-203',
          user_state: { watched: false, favorite: false, position_ms: 1_260_000 },
          versions: [
            {
              id: 51,
              is_default: true,
              assets: [{ id: 81, version_id: 51, status: 'active', duration_ms: 3_000_000, streams: [] }],
            },
          ],
        },
      });
    }

    if (path.endsWith('/recommendations')) {
      return route.fulfill({
        json: {
          items: [
            { id: 301, library_id: 1, title: '北纬四十度', kind: 'movie', release_year: 2024, poster_url: '/media/v1/images/poster-301', user_state: { watched: false, favorite: false, position_ms: 0 } },
          ],
          total: 1,
        },
      });
    }

    if (path === '/api/v1/catalog/browse') {
      return route.fulfill({
        json: { items: [], total: 0, kind_counts: { movie: 0, series: 0 } },
      });
    }

    if (path === '/api/v1/collections' && method === 'GET') {
      return route.fulfill({
        json: {
          collections: [
            {
              id: 10,
              kind: 'playlist',
              title: '周末片单',
              visibility: 'private',
              owner_user_id: 1,
              can_edit: true,
              item_count: collectionMembers.get(10)?.length ?? 0,
              poster_url: '/media/v1/images/poster-1',
            },
            {
              id: 11,
              kind: 'boxset',
              title: '只读官方合集',
              visibility: 'public',
              owner_user_id: 99,
              can_edit: false,
              item_count: 1,
              poster_url: '/media/v1/images/poster-2',
            },
          ],
        },
      });
    }

    if (path === '/api/v1/collections/10' && method === 'GET') {
      const ids = collectionMembers.get(10) ?? [];
      return route.fulfill({
        json: {
          id: 10,
          kind: 'playlist',
          title: '周末片单',
          overview: '留给周末晚上的几部。',
          visibility: 'private',
          owner_user_id: 1,
          can_edit: true,
          item_count: ids.length,
          entries: ids.map((id, position) => ({
            item_id: id,
            position,
            item: {
              id,
              library_id: 1,
              title: '潮汐之外',
              kind: 'movie',
              release_year: 2025,
              duration_ms: 7_680_000,
              poster_url: '/media/v1/images/poster-1',
              user_state: { watched: false, favorite: true, position_ms: 0 },
            },
          })),
          items: ids.map((id) => ({
            id,
            library_id: 1,
            title: '潮汐之外',
            kind: 'movie',
            user_state: { watched: false, favorite: true, position_ms: 0 },
          })),
        },
      });
    }

    if (path === '/api/v1/collections/11' && method === 'GET') {
      return route.fulfill({
        json: {
          id: 11,
          kind: 'boxset',
          title: '只读官方合集',
          visibility: 'public',
          owner_user_id: 99,
          can_edit: false,
          item_count: 1,
          entries: [
            {
              item_id: 1,
              position: 0,
              item: {
                id: 1,
                library_id: 1,
                title: '潮汐之外',
                kind: 'movie',
                release_year: 2025,
                poster_url: '/media/v1/images/poster-1',
                user_state: { watched: false, favorite: true, position_ms: 0 },
              },
            },
          ],
          items: [],
        },
      });
    }

    if (path === '/api/v1/collections/10/items/1' && method === 'DELETE') {
      collectionMembers.set(10, []);
      return route.fulfill({ json: { id: 10, entries: [], items: [], item_count: 0 } });
    }

    if (path === '/api/v1/collections/10/items' && method === 'POST') {
      collectionMembers.set(10, [1]);
      return route.fulfill({ json: { id: 10, item_count: 1 } });
    }

    if (path === '/api/v1/playback/capabilities') {
      return route.fulfill({
        json: {
          parallel_limit: 2,
          supported_tiers: ['direct_play', 'window_transcode'],
          rendition_ladder: [
            { name: '720p-3m', width: 1280, height: 720, bitrate_bps: 3_000_000 },
          ],
        },
      });
    }

    if (path === '/api/v1/playback/sessions' && method === 'POST') {
      return route.fulfill({
        json: {
          session_id: 'sess-1',
          item_id: 1,
          asset_id: 80,
          tier: 'direct_play',
          stream_url: '/media/v1/direct/1.wav',
          duration_ms: 30_000,
          position_ms: 0,
          audio_tracks: [
            { index: 1, language: 'zho', title: '国语', codec: 'aac', channels: 2, is_default: true },
          ],
          subtitle_tracks: [
            { index: 2, language: 'zho', title: '简体中文', codec: 'vtt', is_default: true },
          ],
          selected_audio_idx: 1,
          selected_sub_idx: 2,
          markers: [],
        },
      });
    }

    if (path === '/api/v1/playback/progress' || path === '/api/v1/playback/stop') {
      return route.fulfill({ status: 204, body: '' });
    }

    return route.fulfill({ status: 404 });
  });

  return { danmakuRequests };
}

test('home overview, detail defaults, anchored list picker, admin tools, favorites lists, and settings', async ({ page }) => {
  await setupFixtures(page);

  // 1.5 Home featured lazy overview
  await page.goto('/#/home');
  await expect(page.locator('.home-feature-overview')).toContainText('退潮之后');

  // 1.3 Detail series default season & focused episode = S2E3
  await page.goto('/#/item/2');
  await page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '剧集', exact: true }).click();
  await expect(page.getByRole('tab', { name: '第 2 季' })).toHaveAttribute('aria-selected', 'true');
  await expect(page.locator('.detail-episode-heading h3')).toHaveText('暗潮');

  // 1.1, 5.3, 5.4 Detail movie: anchored list picker doesn't shift h1; admin tools rendered
  await page.goto('/#/item/1');
  const titleBefore = (await page.locator('.detail-overview-info h1').boundingBox())!;
  await page.getByRole('button', { name: '加入片单' }).click();
  const listPicker = page.getByRole('dialog', { name: '加入片单' });
  await expect(listPicker).toBeVisible();
  const titleAfter = (await page.locator('.detail-overview-info h1').boundingBox())!;
  expect(Math.abs(titleAfter.y - titleBefore.y)).toBeLessThan(1);
  await expect(listPicker.getByRole('button', { name: /周末片单/ })).toHaveAttribute('aria-pressed', 'true');
  await expect(listPicker.getByRole('link', { name: '管理片单' })).toHaveAttribute('href', '#/favorites?tab=lists');
  await page.keyboard.press('Escape');
  await expect(listPicker).toHaveCount(0);

  // 5.4 Admin tools
  await page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '管理工具', exact: true }).click();
  const admin = page.getByTestId('admin-media-tools');
  await expect(admin.getByRole('group', { name: '标记类型' })).toBeVisible();
  await expect(admin.getByRole('switch', { name: /设为默认字幕轨/ })).toBeVisible();
  await expect(admin.getByRole('button', { name: '上传字幕' })).toBeDisabled();

  // 5.1 & 5.2 Favorites lists segment visible even with 0 favorited items, read-only collection hides edit/delete
  await page.goto('/#/favorites?tab=lists');
  await expect(page.getByRole('button', { name: /片单 2/ })).toHaveAttribute('aria-pressed', 'true');
  await page.getByRole('button', { name: /只读官方合集/ }).click();
  await expect(page.getByRole('button', { name: '收藏 · 片单' })).toBeVisible();
  await expect(page.getByRole('button', { name: '编辑' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: '删除' })).toHaveCount(0);

  // 6 Settings: 6 recent cards max, chi->zho & zh-tw kept, no device id, relative time, keyword tags
  await page.goto('/#/settings');
  await expect(page.locator('.settings-recent__card')).toHaveCount(6);
  await expect(page.getByRole('group', { name: '默认音轨' }).getByRole('button', { name: '国语' })).toHaveAttribute('aria-pressed', 'true');
  await expect(page.getByRole('group', { name: '默认音轨' }).getByRole('button', { name: 'chi' })).toHaveCount(0);
  await expect(page.getByRole('group', { name: '默认字幕' }).getByRole('button', { name: '繁体' })).toHaveAttribute('aria-pressed', 'true');
  await expect(page.locator('.settings-device-list')).not.toContainText('dev-secret');
  await expect(page.locator('.settings-device-list')).toContainText('最近活跃 刚刚');
  await expect(page.locator('.settings-device-list')).toContainText(/昨天 \d\d:\d\d/);
  const tagInput = page.getByLabel('添加屏蔽词');
  await tagInput.fill('剧透');
  await tagInput.press('Enter');
  await expect(page.getByRole('button', { name: '移除屏蔽词 剧透' })).toBeVisible();
});

test('player layout 3 across desktop/landscape/portrait, danmaku opt-in, ambient toggle, and pause info', async ({ page }) => {
  const { danmakuRequests } = await setupFixtures(page);

  // Desktop 1440x900
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto('/#/play/1');
  await expect(page.locator('.player-controls .player-title h1')).toHaveText('潮汐之外');
  await expect(page.locator('.player-topbar .player-title')).toHaveCount(0);
  // Zero danmaku requests by default
  expect(danmakuRequests.length).toBe(0);

  // Open danmaku panel -> off state shows privacy notice, then toggle on triggers request
  await page.getByTestId('danmaku-trigger-btn').click();
  const dmPanel = page.getByTestId('danmaku-panel');
  await expect(dmPanel).toBeVisible();
  await expect(dmPanel).toContainText('外部弹幕源');
  await dmPanel.getByRole('switch', { name: '显示弹幕（D）' }).click();
  await expect.poll(() => danmakuRequests.length).toBeGreaterThan(0);
  await page.keyboard.press('Escape');
  await expect(dmPanel).toHaveCount(0);

  // Open More panel -> toggle AmbientLight off
  await page.getByTestId('player-more-settings-btn').click();
  const ambientSwitch = page.getByTestId('more-ambient-light-switch');
  await expect(ambientSwitch).toHaveAttribute('aria-checked', 'true');
  await ambientSwitch.click();
  await expect(ambientSwitch).toHaveAttribute('aria-checked', 'false');
  await page.keyboard.press('Escape');

  // Landscape phone 852x393: topbar minimal, panel is right drawer, quality inside More
  await page.setViewportSize({ width: 852, height: 393 });
  await expect(page.locator('.player-topbar .player-title')).toHaveCount(0);
  await page.getByTestId('player-more-settings-btn').click();
  const drawer = page.getByTestId('player-panel-more');
  await expect(drawer).toHaveClass(/player-panel--drawer/);
  await drawer.getByTestId('more-quality-btn').click();
  await expect(page.getByTestId('player-panel-quality')).toBeVisible();
  await page.keyboard.press('Escape');

  // Portrait phone 393x852: topbar shows title + more, panel is bottom sheet with grab handle
  await page.setViewportSize({ width: 393, height: 852 });
  await expect(page.locator('.player-topbar .player-title h1')).toHaveText('潮汐之外');
  await page.getByTestId('player-more-settings-btn').click();
  const sheet = page.getByTestId('player-panel-more');
  await expect(sheet).toHaveClass(/player-panel--sheet/);
  await expect(sheet.locator('.player-panel-grab')).toBeVisible();
  await expect(sheet.getByTestId('more-audio-btn')).toBeVisible();
  await expect(sheet.getByTestId('more-speed-btn')).toBeVisible();
});
