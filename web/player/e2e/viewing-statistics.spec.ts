import { expect, test, type Page } from '@playwright/test';

const path = '**/api/v1/auth/me/viewing-statistics';
const stats = (page: Page) => page.locator('.settings-statistics[aria-label="观看统计"]');

async function install(page: Page) {
  let viewer = 1;
  await page.route('**/api/v1/**', async (route) => {
    const { pathname } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: viewer, user: { id: viewer, username: `viewer-${viewer}`, role: 'user' } } });
    }
    if (pathname === '/api/v1/home') return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
    if (pathname === '/api/v1/auth/me/sessions') return route.fulfill({ json: { sessions: [] } });
    if (pathname === '/api/v1/auth/me/passkeys') return route.fulfill({ json: { passkeys: [] } });
    if (pathname === '/api/v1/playback/capabilities') return route.fulfill({ json: { parallel_limit: 1 } });
    return route.fulfill({ status: 404 });
  });
  return { setViewer: (id: number) => { viewer = id; } };
}

const watched = { watched_movies: 2, watched_episodes: 1, estimated_content_ms: 5_400_000 };
const empty = { watched_movies: 0, watched_episodes: 0, estimated_content_ms: 0 };

test('shows all three directly labelled viewing statistics and the estimate note', async ({ page }) => {
  await install(page);
  await page.route(path, (route) => route.fulfill({ json: watched }));
  await page.goto('/#/settings');
  const summary = stats(page);
  await expect(summary.locator('strong')).toHaveText(['2', '1', '2']);
  await expect(summary.locator('span')).toHaveText(['部电影', '集剧集', '小时']);
  await expect(summary).toHaveAttribute('aria-description', /不是实际播放时间/);
  await page.setViewportSize({ width: 375, height: 812 });
  await expect(summary).toBeVisible();
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
});

test('hides an all-zero account, but distinguishes a failed request from measured zero', async ({ page }) => {
  await install(page);
  let response = 'empty';
  await page.route(path, (route) => response === 'error'
    ? route.fulfill({ status: 503, json: { error: { code: 'unavailable', message: 'Fixture outage' } } })
    : route.fulfill({ json: response === 'empty' ? empty : { ...empty, watched_movies: 1 } }));
  const first = page.waitForResponse((response) => response.url().endsWith('/viewing-statistics'));
  await page.goto('/#/settings');
  await first;
  await expect(page.getByRole('heading', { name: 'viewer-1' })).toBeVisible();
  await expect(stats(page)).toHaveCount(0);
  response = 'error';
  await page.reload();
  await expect(stats(page)).toHaveAttribute('role', 'status');
  await expect(stats(page)).toHaveAttribute('aria-description', /暂时无法载入观看统计/);
  await expect(stats(page).locator('strong')).toHaveText(['—', '—', '—']);
  response = 'watched';
  await stats(page).getByRole('button', { name: '重试观看统计' }).click();
  await expect(stats(page).locator('strong')).toHaveText(['1', '0', '0']);
});

test('ignores a late response from an earlier account', async ({ page }) => {
  const fixture = await install(page);
  const delayed = Promise.withResolvers<void>();
  let requests = 0;
  await page.route(path, async (route) => {
    if (++requests === 1) {
      await delayed.promise;
      await route.fulfill({ json: { ...watched, watched_movies: 999 } }).catch(() => undefined);
      return;
    }
    await route.fulfill({ json: { ...watched, watched_movies: 3 } });
  });
  await page.goto('/#/settings');
  await expect.poll(() => requests).toBe(1);
  fixture.setViewer(2);
  await page.reload({ waitUntil: 'domcontentloaded' });
  await expect(page.getByRole('heading', { name: 'viewer-2' })).toBeVisible();
  await expect(stats(page).locator('strong').first()).toHaveText('3');
  delayed.resolve();
  await expect(stats(page).locator('strong').first()).toHaveText('3');
});
