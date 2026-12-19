import { expect, test, type Page } from '@playwright/test';

const library = { id: 10, name: '电影库', kind: 'movie', item_count: 2 };
const poster = '/media/v1/images/poster?w=480&ticket=fixture-poster';
const backdrop = '/media/v1/images/backdrop?w=960&ticket=fixture-backdrop';
const enrichedBackdrop = '/media/v1/images/backdrop?w=1100&ticket=fixture-detail';
const story = {
  id: 42, library_id: library.id, kind: 'movie', title: '归途', sort_title: 'guitu', release_year: 2026,
  poster_url: poster, backdrop_url: backdrop, duration_ms: 60_000, community_rating: 8.6,
  user_state: { favorite: false, watched: false, position_ms: 15_000, played_percent: 25 },
};
const other = { ...story, id: 43, title: '灯塔' };
const storyDetail = { ...story, overview: '完整条目提供的预览简介。', genres: ['科幻'], artwork_urls: { backdrop: enrichedBackdrop } };

async function install(page: Page) {
  const requests: string[] = [];
  let favorite = false;
  let failFavorite = true;
  const currentStory = () => ({ ...story, user_state: { ...story.user_state, favorite } });
  await page.route('**/media/v1/images/*', (route) => route.fulfill({ contentType: 'image/svg+xml', body:
    '<svg xmlns="http://www.w3.org/2000/svg" width="12" height="8"><rect width="12" height="8" fill="darkslategray"/></svg>' }));
  await page.route('**/api/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname;
    requests.push(path);
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (path === '/api/v1/home') {
      return route.fulfill({ json: { views: [library], latest: [], resume: [], next_up: [] } });
    }
    if (path === '/api/v1/libraries/10/items') {
      return route.fulfill({ json: { items: [currentStory(), other], total: 2, limit: 48, offset: 0 } });
    }
    if (path === '/api/v1/items/42') {
      return route.fulfill({ json: { ...storyDetail, ...currentStory() } });
    }
    if (path === '/api/v1/items/42/favorite') {
      if (failFavorite) return route.fulfill({ status: 503, json: { error: { code: 'unavailable', message: 'Fixture outage' } } });
      favorite = route.request().postDataJSON().favorite;
      return route.fulfill({ json: { ...currentStory().user_state } });
    }
    return route.fulfill({ status: 404 });
  });
  await page.goto('/#/library/10');
  await expect(page.getByRole('button', { name: story.title, exact: true })).toBeVisible();
  return { requests, allowFavorite: () => { failFavorite = false; } };
}

const trigger = (page: Page) => page.getByRole('button', { name: story.title, exact: true });
const preview = (page: Page) => page.getByRole('dialog', { name: story.title });

test.use({ screenshot: 'off' });

test('enriches a deliberate hover without starting playback, and dismisses on resize and scroll', async ({ page }) => {
  const { requests } = await install(page);
  await trigger(page).hover();
  // Movement over a poster must not start a metadata request until its dwell timer expires.
  await page.waitForTimeout(300);
  await expect(preview(page)).toHaveCount(0);
  expect(requests).not.toContain('/api/v1/items/42');
  await expect(preview(page).getByText('完整条目提供的预览简介。')).toBeVisible();
  await expect(preview(page).locator('.poster-preview-image-link img')).toHaveAttribute('src', enrichedBackdrop);
  await expect(preview(page).locator('.poster-preview-small-poster')).toHaveAttribute('src', poster);
  expect(requests.filter((path) => path === '/api/v1/items/42')).toHaveLength(1);
  expect(requests.some((path) => path.includes('/playback/'))).toBe(false);
  const bounds = await preview(page).boundingBox();
  expect(bounds!.x).toBeGreaterThanOrEqual(12);
  expect(bounds!.y).toBeGreaterThanOrEqual(12);
  expect(bounds!.x + bounds!.width).toBeLessThanOrEqual(page.viewportSize()!.width - 12);
  expect(bounds!.y + bounds!.height).toBeLessThanOrEqual(page.viewportSize()!.height - 12);

  await page.setViewportSize({ width: 1280, height: 800 });
  await expect(preview(page)).toHaveCount(0);
  await page.mouse.move(5, 5);
  await trigger(page).hover();
  await expect(preview(page)).toBeVisible();
  await page.evaluate(() => window.dispatchEvent(new Event('scroll')));
  await expect(preview(page)).toHaveCount(0);
});

test('restores keyboard focus on Escape without reopening, and keeps normal navigation', async ({ page }) => {
  await install(page);
  await page.keyboard.press('Tab');
  await trigger(page).focus();
  await expect(preview(page).getByRole('button', { name: '继续播放 归途' })).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(preview(page)).toHaveCount(0);
  await expect(trigger(page)).toBeFocused();
  await page.waitForTimeout(700);
  await expect(preview(page)).toHaveCount(0);
  await page.getByRole('button', { name: other.title, exact: true }).focus();
  await trigger(page).focus();
  await expect(preview(page)).toBeVisible();
  await preview(page).getByRole('button', { name: '详情', exact: true }).click();
  await expect(page).toHaveURL(/#\/item\/42$/);
  await expect(preview(page)).toHaveCount(0);
});

test('discards delayed enrichment after leaving the route', async ({ page }) => {
  await install(page);
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  await page.route('**/api/v1/items/42', async (route) => {
    await pending;
    await route.fulfill({ json: { ...storyDetail, overview: '不显示已失效的预览。' } }).catch(() => undefined);
  });
  const first = page.waitForRequest((request) => new URL(request.url()).pathname === '/api/v1/items/42');
  await trigger(page).hover();
  await first;
  await expect(preview(page)).toBeVisible();
  await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: '搜索', exact: true }).click();
  release();
  await expect(page).toHaveURL(/#\/search$/);
  await expect(preview(page)).toHaveCount(0);
  await expect(page.getByText('不显示已失效的预览。')).toHaveCount(0);
});

test('keeps the previous favorite state on failure and updates it only after success', async ({ page }) => {
  const { allowFavorite } = await install(page);
  await trigger(page).hover();
  const dialog = preview(page);
  const favorite = dialog.getByRole('button', { name: '收藏', exact: true });
  await favorite.click();
  await expect(dialog.getByRole('status')).toHaveText('收藏状态保存失败，请重试。');
  await expect(favorite).toHaveAttribute('aria-pressed', 'false');
  allowFavorite();
  await favorite.click();
  await expect(dialog.getByRole('button', { name: '取消收藏', exact: true })).toHaveAttribute('aria-pressed', 'true');
  await page.keyboard.press('Escape');
  await expect(dialog).toHaveCount(0);
  await page.getByRole('button', { name: other.title, exact: true }).hover();
  await trigger(page).hover();
  await expect(preview(page).getByRole('button', { name: '取消收藏', exact: true })).toHaveAttribute('aria-pressed', 'true');
});

test('does not open from touch or at a narrow viewport', async ({ page }) => {
  const { requests } = await install(page);
  await trigger(page).dispatchEvent('pointerover', { pointerType: 'touch', bubbles: true });
  await page.waitForTimeout(700);
  await expect(preview(page)).toHaveCount(0);
  await page.setViewportSize({ width: 600, height: 800 });
  await trigger(page).hover();
  await page.waitForTimeout(700);
  await expect(preview(page)).toHaveCount(0);
  expect(requests).not.toContain('/api/v1/items/42');
});
