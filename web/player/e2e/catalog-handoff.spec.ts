import { expect, test } from '@playwright/test';

const session = { session_id: 1, user: { id: 1, username: 'catalog-viewer', role: 'user' } };
const library = { id: 10, name: '电影库', kind: 'movie', item_count: 49 };
const movie = (id: number, title: string) => ({
  id, title, sort_title: title.toLowerCase(), library_id: library.id, kind: 'movie',
  user_state: { watched: false, position_ms: 0, play_count: 0, favorite: false },
});
const firstPage = Array.from({ length: 48 }, (_, index) => movie(index + 1, `Alpha ${index + 1}`));
const finalItem = movie(49, '葬送的芙莉莲');
const letters = ['A', 'Z'];

// Keep these behavioral tests DOM-only and use synthetic native responses.
test.use({ screenshot: 'off' });

test('continues the native cursor, retries in place, and jumps to a Chinese pinyin group', async ({ page }) => {
  const requests: URLSearchParams[] = [];
  let failCursor = true;
  await page.route('**/api/v1/**', async (route) => {
    const { pathname, searchParams } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') return route.fulfill({ json: session });
    if (pathname === '/api/v1/home') {
      return route.fulfill({ json: { views: [library], resume: [], next_up: [], latest: [] } });
    }
    if (pathname !== `/api/v1/libraries/${library.id}/items`) return route.fulfill({ status: 404 });
    requests.push(searchParams);
    if (searchParams.has('cursor')) {
      if (failCursor) {
        failCursor = false;
        return route.fulfill({ status: 503, json: { error: { code: 'unavailable', message: 'Temporary outage' } } });
      }
      return route.fulfill({ json: { items: [finalItem], total: -1, offset: 0, limit: 48 } });
    }
    if (searchParams.get('start_letter') === 'Z') {
      return route.fulfill({ json: { items: [finalItem], total: 1, offset: 0, limit: 48, letters } });
    }
    if (searchParams.get('offset') === '48') {
      return route.fulfill({ json: { items: [finalItem], total: 49, offset: 48, limit: 48, letters } });
    }
    return route.fulfill({ json: { items: firstPage, total: 49, offset: 0, limit: 48, letters, next_cursor: 'mock-cursor' } });
  });
  await page.goto('/#/library/10?sort=sort_title');
  const catalog = page.locator('.catalog-handoff--library');
  await expect(catalog.getByRole('heading', { name: '电影库' })).toBeVisible();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();
  await expect(catalog.getByRole('button', { name: '跳转到 A' })).toHaveAttribute('aria-pressed', 'true');
  expect(requests.some((params) => params.has('cursor'))).toBe(false);

  await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
  await expect(catalog.getByRole('alert')).toContainText('媒体库加载失败');
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toHaveCount(1);
  await catalog.getByRole('button', { name: '重新加载' }).click();
  await expect(catalog.getByRole('button', { name: finalItem.title, exact: true })).toBeVisible();
  await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
  await expect(catalog.getByRole('button', { name: '跳转到 Z' })).toHaveAttribute('aria-pressed', 'true');
  const cursorRequest = requests.find((params) => params.has('cursor'))!;
  expect(cursorRequest.get('cursor')).toBe('mock-cursor');
  expect(cursorRequest.get('skip_total')).toBe('true');
  expect(cursorRequest.has('offset')).toBe(false);

  const rail = catalog.getByRole('navigation', { name: '按首字母跳转' });
  await expect(rail.getByRole('button', { name: 'Q，没有片子' })).toHaveClass(/is-off/);
  // Reload page 1 so Z is not yet in the DOM, verifying the server-backed Chinese pinyin jump.
  await page.reload();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();
  await rail.getByRole('button', { name: '跳转到 Z' }).press('Enter');
  await expect(page).toHaveURL(/start_letter=Z$/);
  await expect(rail.getByRole('button', { name: '跳转到 Z' })).toHaveAttribute('aria-pressed', 'true');
  await expect(catalog.getByRole('button', { name: finalItem.title, exact: true })).toBeVisible();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toHaveCount(0);
  expect(requests.at(-1)?.get('pinyin')).toBe('true');
  expect(requests.at(-1)?.has('starts_with')).toBe(false);
  await catalog.getByRole('button', { name: '清除字母跳转' }).click();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();

  await page.goto('/#/library/10?page=2');
  await expect(catalog.getByRole('button', { name: finalItem.title, exact: true })).toBeVisible();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toHaveCount(0);
  expect(requests.some((params) => params.get('offset') === '48')).toBe(true);
  await catalog.getByRole('button', { name: '返回开头' }).click();
  await expect(page).toHaveURL(/#\/library\/10$/);
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();
});

test.describe('mobile pinyin rail', () => {
  test.use({ viewport: { width: 375, height: 812 }, hasTouch: true, isMobile: true });

  test('tracks a continuous drag, then jumps once and restores title sorting', async ({ page, context }) => {
    const requests: URLSearchParams[] = [];
    await page.route('**/api/v1/**', async (route) => {
      const { pathname, searchParams } = new URL(route.request().url());
      if (pathname === '/api/v1/auth/me') return route.fulfill({ json: session });
      if (pathname === '/api/v1/home') return route.fulfill({ json: { views: [library], resume: [], next_up: [], latest: [] } });
      if (!pathname.endsWith('/items')) return route.fulfill({ status: 404 });
      requests.push(searchParams);
      return route.fulfill({ json: { items: [finalItem], total: 1, offset: 0, limit: 48, letters } });
    });
    await page.goto('/#/library/10');
    const rail = page.getByRole('navigation', { name: '按首字母跳转' });
    const a = rail.getByRole('button', { name: '跳转到 A' });
    const z = rail.getByRole('button', { name: '跳转到 Z' });
    await expect(a).toBeVisible();
    const start = (await a.boundingBox())!;
    const end = (await z.boundingBox())!;
    const point = (rect: typeof start) => ({ x: Math.round(rect.x + rect.width / 2), y: Math.round(rect.y + rect.height / 2) });
    const client = await context.newCDPSession(page);
    await client.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [point(start)] });
    await client.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [point(end)] });
    await expect(rail.locator('.pinyin-rail__bubble')).toHaveText('Z');
    expect(requests).toHaveLength(1);
    await client.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
    await expect(page).toHaveURL(/#\/library\/10\?sort=sort_title&start_letter=Z$/);
    await expect(z).toHaveAttribute('aria-pressed', 'true');
    await expect(rail.locator('.pinyin-rail__bubble')).toHaveCount(0);
    expect(requests.at(-1)?.get('sort_by')).toBe('sort_title');
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  });
});

test('keeps native search query in the hash and paginates the bounded result list', async ({ page }) => {
  const requests: URLSearchParams[] = [];
  await page.route('**/api/v1/**', async (route) => {
    const { pathname, searchParams } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') return route.fulfill({ json: session });
    if (pathname === '/api/v1/home') {
      return route.fulfill({ json: { views: [library], resume: [], next_up: [], latest: [] } });
    }
    if (pathname === '/api/v1/genres') return route.fulfill({ json: { genres: [] } });
    if (pathname === '/api/v1/search/suggestions') return route.fulfill({ json: { suggestions: [] } });
    if (pathname !== '/api/v1/search') return route.fulfill({ status: 404 });
    requests.push(searchParams);
    const limit = Number(searchParams.get('limit') ?? '40');
    const items = searchParams.get('q') === 'Missing' ? [] : firstPage.slice(0, Math.min(limit, firstPage.length));
    return route.fulfill({ json: { items, total: items.length } });
  });
  await page.goto('/#/search?q=Missing');
  const search = page.locator('.catalog-handoff--search');
  await expect(search.getByLabel('搜索媒体库')).toHaveValue('Missing');
  await expect(search.getByRole('heading', { name: '没有找到“Missing”' })).toBeVisible();
  await search.getByLabel('搜索媒体库').fill('Alpha');
  await expect(page).toHaveURL(/#\/search\?q=Alpha$/);
  await expect(search.getByText('40 部影片')).toBeVisible();
  await expect(search.getByText('已显示 40')).toBeVisible();
  await expect(search.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();
  expect(requests.at(-1)?.get('limit')).toBe('40');
  await search.getByRole('button', { name: '加载更多' }).click();
  await expect(search.getByText('48 部影片')).toBeVisible();
  expect(requests.at(-1)?.get('limit')).toBe('80');
  await search.getByRole('button', { name: '清除搜索' }).click();
  await expect(page).toHaveURL(/#\/search$/);
  await expect(search.getByLabel('搜索媒体库')).toBeFocused();
});
