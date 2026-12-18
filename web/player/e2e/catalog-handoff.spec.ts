import { expect, test } from '@playwright/test';

const session = { session_id: 1, user: { id: 1, username: 'catalog-viewer', role: 'user' } };
const library = { id: 10, name: '电影库', kind: 'movie', item_count: 49 };
const movie = (id: number, title: string) => ({
  id, title, sort_title: title.toLowerCase(), library_id: library.id, kind: 'movie',
  user_state: { watched: false, position_ms: 0, play_count: 0, favorite: false },
});
const firstPage = Array.from({ length: 48 }, (_, index) => movie(index + 1, `Alpha ${index + 1}`));
const finalItem = movie(49, 'Zeta');

// Keep these behavioral tests DOM-only and use synthetic native responses.
test.use({ screenshot: 'off' });

test('loads the native cursor on approach, retries in place, and filters by server-side prefix', async ({ page }) => {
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
    const prefix = searchParams.get('starts_with');
    if (prefix) {
      const items = prefix === 'Z' ? [finalItem] : [];
      return route.fulfill({ json: { items, total: items.length, offset: 0, limit: 48 } });
    }
    if (searchParams.get('offset') === '48') {
      return route.fulfill({ json: { items: [finalItem], total: 49, offset: 48, limit: 48 } });
    }
    return route.fulfill({ json: { items: firstPage, total: 49, offset: 0, limit: 48, next_cursor: 'mock-cursor' } });
  });
  await page.goto('/#/library/10');
  const catalog = page.locator('.catalog-handoff--library');
  await expect(catalog.getByRole('heading', { name: '电影库' })).toBeVisible();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();
  expect(requests.some((params) => params.has('cursor'))).toBe(false);

  await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
  await expect(catalog.getByRole('alert')).toContainText('媒体库加载失败');
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toHaveCount(1);
  await catalog.getByRole('button', { name: '重新加载' }).click();
  await expect(catalog.getByRole('button', { name: 'Zeta', exact: true })).toBeVisible();
  const cursorRequest = requests.find((params) => params.has('cursor'))!;
  expect(cursorRequest.get('cursor')).toBe('mock-cursor');
  expect(cursorRequest.get('skip_total')).toBe('true');
  expect(cursorRequest.has('offset')).toBe(false);

  await catalog.getByRole('button', { name: 'Z 开头', exact: true }).click();
  await expect(page).toHaveURL(/starts_with=Z$/);
  await expect(catalog.getByRole('button', { name: 'Zeta', exact: true })).toBeVisible();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toHaveCount(0);
  await catalog.getByRole('button', { name: 'Q 开头', exact: true }).click();
  await expect(catalog.getByRole('heading', { name: '没有符合条件的作品' })).toBeVisible();
  await catalog.getByRole('button', { name: '清除首字母筛选' }).click();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();

  await page.goto('/#/library/10?page=2');
  await expect(catalog.getByRole('button', { name: 'Zeta', exact: true })).toBeVisible();
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toHaveCount(0);
  expect(requests.some((params) => params.get('offset') === '48')).toBe(true);
  await catalog.getByRole('button', { name: '返回开头' }).click();
  await expect(page).toHaveURL(/#\/library\/10$/);
  await expect(catalog.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();
});

test('keeps native search filters in the hash and identifies the bounded result list', async ({ page }) => {
  const requests: URLSearchParams[] = [];
  await page.route('**/api/v1/**', async (route) => {
    const { pathname, searchParams } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') return route.fulfill({ json: session });
    if (pathname === '/api/v1/home') {
      return route.fulfill({ json: { views: [library], resume: [], next_up: [], latest: [] } });
    }
    if (pathname !== '/api/v1/search') return route.fulfill({ status: 404 });
    requests.push(searchParams);
    const items = searchParams.get('kinds') === 'album' ? [] : firstPage.slice(0, 40);
    return route.fulfill({ json: { items, total: items.length } });
  });
  await page.goto('/#/search?q=Alpha&kind=album');
  const search = page.locator('.catalog-handoff--search');
  await expect(search.getByLabel('搜索媒体库')).toHaveValue('Alpha');
  await expect(search.getByRole('button', { name: '专辑' })).toHaveAttribute('aria-pressed', 'true');
  await expect(search.getByRole('heading', { name: '没有找到「Alpha」' })).toBeVisible();
  expect(requests[0].get('kinds')).toBe('album');
  await search.getByRole('button', { name: '查看全部类型' }).click();
  await expect(page).toHaveURL(/#\/search\?q=Alpha$/);
  await expect(search.getByText('显示前 40 条结果')).toBeVisible();
  await expect(search.getByRole('button', { name: 'Alpha 1', exact: true })).toBeVisible();
  expect(requests.at(-1)?.get('limit')).toBe('40');
  await search.getByRole('button', { name: '清除搜索' }).click();
  await expect(page).toHaveURL(/#\/search$/);
  await expect(search.getByLabel('搜索媒体库')).toBeFocused();
  await expect(search.getByRole('heading', { name: '搜索媒体库' })).toBeVisible();
});
