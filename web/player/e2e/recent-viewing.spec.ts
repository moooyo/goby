import { expect, test, type Page } from '@playwright/test';

const path = '**/api/v1/auth/me/recent-viewing';
const history = (page: Page) => page.getByRole('region', { name: '最近观看', exact: true });
const poster = '/media/v1/images/series?ticket=history-fixture';
const state = { watched: false, favorite: false, position_ms: 10_000 };
const series = { id: 21, library_id: 1, title: '追踪信号', kind: 'series', poster_url: poster, user_state: state };
const episode = {
  id: 23, library_id: 1, title: '遥远回声', kind: 'episode', series_id: series.id, parent_id: 22,
  group_num: 2, item_num: 3, duration_ms: 20_000, user_state: state,
};
const movie = { id: 24, library_id: 1, title: '正午列车', kind: 'movie', user_state: { ...state, watched: true } };

async function install(page: Page) {
  let viewer = 1;
  await page.route('**/media/v1/images/*', (route) => route.fulfill({ contentType: 'image/svg+xml', body:
    '<svg xmlns="http://www.w3.org/2000/svg" width="12" height="18"><rect width="12" height="18" fill="darkslategray"/></svg>' }));
  await page.route('**/api/v1/**', async (route) => {
    const { pathname } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: viewer, user: { id: viewer, username: `viewer-${viewer}`, role: 'user' } } });
    }
    if (pathname === '/api/v1/home') return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
    if (pathname === '/api/v1/auth/me/sessions') return route.fulfill({ json: { sessions: [] } });
    if (pathname === '/api/v1/auth/me/passkeys') return route.fulfill({ json: { passkeys: [] } });
    if (pathname === '/api/v1/auth/me/viewing-statistics') {
      return route.fulfill({ json: { watched_movies: 0, watched_episodes: 0, estimated_content_ms: 0 } });
    }
    if (pathname === '/api/v1/playback/capabilities') return route.fulfill({ json: { parallel_limit: 1 } });
    if (pathname === '/api/v1/items/21') return route.fulfill({ json: series });
    return route.fulfill({ status: 404 });
  });
  return { setViewer: (id: number) => { viewer = id; } };
}

test('shows the signed series poster, opens the last season, and plays the exact episode', async ({ page }) => {
  await install(page);
  await page.route(path, (route) => route.fulfill({ json: { items: [{ item: episode, series }, { item: movie }] } }));
  await page.goto('/#/settings');
  const shelf = history(page);
  const card = shelf.getByRole('button', { name: /追踪信号 S02E03 · 遥远回声/ });
  await expect(card.locator('img')).toHaveAttribute('src', poster);
  await expect(card.getByLabel('已观看 50%')).toBeVisible();
  await page.setViewportSize({ width: 375, height: 812 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  await card.click();
  await expect(page).toHaveURL(/#\/item\/21\?season=22$/);
  await page.goBack();
  await page.setViewportSize({ width: 1440, height: 900 });
  await card.hover();
  await shelf.getByRole('button', { name: '继续播放 追踪信号 S02E03', exact: true }).click();
  await expect(page).toHaveURL(/#\/play\/23$/);
});

test('hides an empty history, retries unavailable data and isolates the next account', async ({ page }) => {
  const fixture = await install(page);
  const delayed = Promise.withResolvers<void>();
  let stage: 'empty' | 'error' | 'delayed' | 'loaded' = 'empty';
  let waiting = false;
  await page.route(path, async (route) => {
    if (stage === 'delayed') {
      waiting = true;
      await delayed.promise;
      await route.fulfill({ json: { items: [{ item: episode, series }] } }).catch(() => undefined);
      return;
    }
    if (stage === 'error') return route.fulfill({ status: 503, json: { error: { code: 'unavailable', message: 'Fixture outage' } } });
    return route.fulfill({ json: { items: stage === 'loaded' ? [{ item: movie }] : [] } });
  });
  const result = () => page.waitForResponse((response) => response.url().endsWith('/recent-viewing'));
  await Promise.all([result(), page.goto('/#/settings')]);
  await expect(history(page)).toHaveCount(0);
  stage = 'error';
  await page.reload();
  await expect(history(page).getByText('暂时无法载入最近观看。')).toBeVisible();
  stage = 'delayed';
  await history(page).getByRole('button', { name: '重试最近观看' }).click();
  await expect.poll(() => waiting).toBe(true);
  fixture.setViewer(2);
  stage = 'loaded';
  await page.reload();
  await expect(page.getByRole('heading', { name: 'viewer-2' })).toBeVisible();
  await expect(history(page).getByRole('button', { name: '正午列车', exact: true })).toBeVisible();
  delayed.resolve();
  await expect(history(page)).not.toContainText('追踪信号');
});
