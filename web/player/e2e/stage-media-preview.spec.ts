import { expect, test, type Page } from '@playwright/test';

const videoPath = process.env.GOBY_STAGE_VIDEO_FIXTURE;
const audioPath = process.env.GOBY_STAGE_AUDIO_FIXTURE;
const first = { id: 11, title: 'Moon Harbor', kind: 'movie', library_id: 1, backdrop_url: '/media/v1/images/moon?ticket=art', user_state: {} };
const second = { ...first, id: 12, title: 'Sunrise Ridge' };
const video = (page: Page) => page.locator('.stage-preview-video');
const song = (page: Page) => page.locator('.home-backdrop audio');
const ticket = '?ticket=fixture';
const content = (id: number, slug: string) => `/media/v1/stage-previews/${id}/${slug}/content${ticket}`;
const videos = [
  { kind: 'theme', mime: 'video/mp4', sound: true, url: content(first.id, 'theme-video') },
  { kind: 'background', mime: 'video/mp4', sound: false, url: content(first.id, 'background') },
  { kind: 'trailer', mime: 'video/mp4', sound: true, url: content(first.id, 'trailer') },
];
const soundOnly = { kind: 'theme', mime: 'audio/mpeg', sound: true, url: content(second.id, 'theme-audio') };

async function install(page: Page) {
  const calls = { descriptors: [] as string[], streams: [] as string[], negotiations: [] as string[] };
  await page.addInitScript(() => window.localStorage.setItem('goby.player.hero-rotation.v1', 'false'));
  await page.route('**/media/v1/images/**', (route) => route.fulfill({ contentType: 'image/svg+xml', body:
    '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="36"><rect width="64" height="36" fill="darkcyan"/></svg>' }));
  await page.route('**/api/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (path === '/api/v1/auth/me/passkeys') {
      return route.fulfill({ json: { passkeys: [] } });
    }
    if (path === '/api/v1/home') {
      return route.fulfill({ json: { views: [{ id: 1, name: 'Movies', kind: 'movie', item_count: 2 }], latest: [first, second], resume: [], next_up: [] } });
    }
    if (/\/items\/(11|12)$/.test(path)) return route.fulfill({ json: path.endsWith('11') ? first : second });
    if (path.endsWith('/stage-previews')) {
      calls.descriptors.push(path);
      return route.fulfill({ json: { sources: path.includes('/11/') ? videos : [soundOnly] } });
    }
    if (path.startsWith('/api/v1/playback/') && route.request().method() === 'POST') calls.negotiations.push(path);
    return route.fulfill({ status: 404 });
  });
  await page.route('**/media/v1/stage-previews/**', (route) => {
    const path = new URL(route.request().url()).pathname;
    calls.streams.push(path);
    if (path.includes('/theme-video/')) return route.fulfill({ status: 404 });
    const audio = path.includes('theme-audio');
    return route.fulfill({ contentType: audio ? 'audio/mpeg' : 'video/mp4', path: audio ? audioPath : videoPath });
  });
  return calls;
}

test('honors material priority, falls back on a failed video, and only starts theme audio on click', async ({ page }) => {
  test.skip(!videoPath || !audioPath, 'requires short synthetic MP4/MP3 fixtures');
  await page.emulateMedia({ reducedMotion: 'no-preference' });
  const calls = await install(page);
  await page.goto('/#/home');
  await expect(video(page)).toHaveAttribute('src', content(first.id, 'background'));
  await expect(video(page)).toHaveClass(/is-visible/);
  const rendered = await video(page).evaluate((element: HTMLVideoElement) => ({ muted: element.muted, width: element.videoWidth }));
  expect(rendered.muted).toBe(true);
  expect(rendered.width).toBeGreaterThan(0);
  expect(calls.streams.map((path) => path.split('/').at(-2))).toEqual(['theme-video', 'background']);

  await page.goto('/#/settings');
  const priority = page.getByRole('list', { name: '背景素材优先级' });
  await priority.getByRole('button', { name: '提高本地预告片优先级' }).click();
  await priority.getByRole('button', { name: '提高本地预告片优先级' }).click();
  await expect(priority.getByRole('listitem').first()).toContainText('本地预告片');
  await page.reload();
  await expect(priority.getByRole('listitem').first()).toContainText('本地预告片');

  await page.goto('/#/item/11');
  await expect(video(page)).toHaveAttribute('src', content(first.id, 'trailer'));
  await expect(video(page)).toHaveClass(/is-visible/);
  const sound = page.getByRole('button', { name: '开启预览声音' });
  await sound.click();
  await expect.poll(() => video(page).evaluate((element: HTMLVideoElement) => element.muted)).toBe(false);

  await page.goto('/#/home');
  await page.getByRole('group', { name: '精选影片' }).getByRole('button', { name: '精选：Sunrise Ridge' }).click();
  const playSong = page.getByRole('button', { name: '播放主题音乐' });
  await expect(playSong).toBeVisible();
  expect(calls.streams.some((path) => path.includes('/theme-audio/'))).toBe(false);
  await playSong.click();
  await expect.poll(() => song(page).evaluate((element: HTMLAudioElement) => !element.paused && !element.muted && element.currentTime > 0)).toBe(true);
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await expect(song(page)).toHaveCount(0);
  await expect(playSong).toHaveCount(0);
  expect(calls.negotiations).toEqual([]);
});

test('reduced motion keeps the still backdrop without fetching preview metadata or media', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' });
  const calls = await install(page);
  await page.goto('/#/home');
  await expect(page.locator('.home-art--active')).toHaveAttribute('src', first.backdrop_url);
  await expect(video(page)).toHaveCount(0);
  expect(calls.descriptors).toEqual([]);
  expect(calls.streams).toEqual([]);
});

test('plays muted looping preview clip inside PosterPreview card hover popup and detaches on leave', async ({ page }) => {
  test.skip(!videoPath || !audioPath, 'requires short synthetic MP4/MP3 fixtures');
  await page.emulateMedia({ reducedMotion: 'no-preference' });
  await page.route('**/media/v1/images/**', (route) => route.fulfill({
    contentType: 'image/svg+xml',
    body: '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="36"><rect width="64" height="36" fill="darkcyan"/></svg>',
  }));
  await page.route('**/api/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (path === '/api/v1/home') {
      return route.fulfill({ json: { views: [{ id: 1, name: 'Movies', kind: 'movie', item_count: 1 }], latest: [first], resume: [], next_up: [] } });
    }
    if (path === '/api/v1/libraries/1/items') {
      return route.fulfill({ json: { items: [first], total: 1, limit: 48, offset: 0 } });
    }
    if (path === '/api/v1/items/11') {
      return route.fulfill({ json: { ...first, overview: '悬停浮窗预览测试' } });
    }
    if (path === '/api/v1/items/11/stage-previews') {
      return route.fulfill({
        json: {
          sources: [{ kind: 'background', mime: 'video/mp4', sound: false, url: content(first.id, 'background') }],
        },
      });
    }
    return route.fulfill({ status: 404 });
  });
  await page.route('**/media/v1/stage-previews/**', (route) =>
    route.fulfill({ contentType: 'video/mp4', path: videoPath }),
  );

  await page.goto('/#/library/1');
  const card = page.getByRole('button', { name: first.title, exact: true });
  await expect(card).toBeVisible();
  await card.hover();

  const dialog = page.getByRole('dialog', { name: first.title });
  await expect(dialog).toBeVisible();
  const cardVideo = dialog.locator('.poster-preview-stage .stage-preview-video');
  await expect(cardVideo).toHaveAttribute('src', content(first.id, 'background'));
  await expect(cardVideo).toHaveClass(/is-visible/);
  const rendered = await cardVideo.evaluate((el: HTMLVideoElement) => ({ muted: el.muted, width: el.videoWidth }));
  expect(rendered.muted).toBe(true);
  expect(rendered.width).toBeGreaterThan(0);
  // Silent background clip should not show a sound toggle button.
  await expect(dialog.locator('.poster-preview-sound')).toHaveCount(0);

  // Moving away closes PosterPreview and detaches the video immediately.
  await page.mouse.move(4, 4);
  await expect(dialog).toHaveCount(0);
});
