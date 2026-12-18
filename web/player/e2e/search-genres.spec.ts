import { expect, test } from '@playwright/test';

const poster = '/media/v1/images/poster?ticket=genre-fixture';
const item = (id: number, title: string) => ({
  id, library_id: 1, title, sort_title: title, kind: 'movie', poster_url: poster,
  user_state: { watched: false, favorite: false, position_ms: 0 },
});

test('browses server-counted genre cards with artwork, exact filtering and deep-link pages', async ({ page }) => {
  const requests: string[] = [];
  let failCards = true;
  await page.route('**/media/v1/images/*', (route) => route.fulfill({ contentType: 'image/svg+xml', body:
    '<svg xmlns="http://www.w3.org/2000/svg" width="16" height="9"><rect width="16" height="9" fill="darkslategray"/></svg>' }));
  await page.route('**/api/v1/**', async (route) => {
    const { pathname, searchParams } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (pathname === '/api/v1/home') return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
    if (pathname === '/api/v1/genres') {
      if (failCards) {
        failCards = false;
        return route.fulfill({ status: 503, json: { error: { code: 'unavailable', message: 'Fixture outage' } } });
      }
      return route.fulfill({ json: { genres: [{ name: 'science fiction', count: 41, backdrop_url: poster }, { name: '冒险奇幻', count: 1 }] } });
    }
    if (pathname === '/api/v1/genres/items') {
      const genre = searchParams.get('genre');
      const offset = Number(searchParams.get('offset'));
      expect(searchParams.get('limit')).toBe('40');
      requests.push(`${genre}:${offset}`);
      const items = genre === 'science fiction' ? (offset ? [item(41, '远航 41')] : Array.from({ length: 40 }, (_, i) => item(i + 1, `远航 ${i + 1}`))) : [];
      return route.fulfill({ json: { items, total: genre === 'science fiction' ? 41 : 0, offset, limit: 40 } });
    }
    if (pathname === '/api/v1/search') {
      requests.push(`text:${searchParams.get('q')}`);
      return route.fulfill({ json: { items: [], total: 0 } });
    }
    if (pathname === '/api/v1/items/41') return route.fulfill({ json: item(41, '远航 41') });
    return route.fulfill({ status: 404 });
  });
  await page.goto('/#/search');
  const cards = page.getByRole('region', { name: '按类型浏览' });
  await expect(cards.getByText('暂时无法载入类型。')).toBeVisible();
  await cards.getByRole('button', { name: '重试' }).click();
  const sf = cards.getByRole('button', { name: '科幻 41 部作品' });
  await expect(sf.locator('img')).toHaveAttribute('src', poster);
  await expect(cards.getByRole('button', { name: '冒险奇幻 1 部作品' }).locator('img')).toHaveCount(0);
  await page.setViewportSize({ width: 667, height: 375 });
  const nav = page.getByRole('navigation', { name: '主导航' });
  await expect.poll(async () => {
    const [tile, navigation] = await Promise.all([sf.boundingBox(), nav.boundingBox()]);
    return tile !== null && navigation !== null && tile.y + tile.height <= navigation.y;
  }).toBe(true);
  await sf.click({ trial: true });
  const filters = page.getByRole('button', { name: '年份与画质' });
  await expect(page.getByLabel('上映年份')).toBeHidden();
  await filters.click();
  await expect(page.getByLabel('上映年份')).toBeVisible();
  await filters.click();
  await expect(page.getByLabel('上映年份')).toBeHidden();
  await page.setViewportSize({ width: 1440, height: 900 });
  await page.getByLabel('搜索媒体库').fill('没有命中');
  await expect(page.getByRole('heading', { name: '没有找到「没有命中」' })).toBeVisible();
  await sf.click();
  await expect(page).toHaveURL(/#\/search\?genre=science\+fiction$/);
  await expect(page.getByRole('heading', { name: '科幻', exact: true })).toBeVisible();
  await expect(page.getByText('共 41 部作品')).toBeVisible();
  await expect(page.getByRole('button', { name: '远航 1', exact: true })).toBeVisible();
  const pages = page.getByRole('navigation', { name: '类型结果分页' });
  await expect(pages.getByRole('button', { name: '上一页' })).toBeDisabled();
  await pages.getByRole('button', { name: '下一页' }).click();
  await expect(page).toHaveURL(/genre=science\+fiction&page=2$/);
  await expect(page.getByRole('button', { name: '远航 41', exact: true })).toBeVisible();
  await page.reload();
  await expect(page.getByRole('button', { name: '远航 41', exact: true })).toBeVisible();
  await expect(pages.getByRole('button', { name: '下一页' })).toBeDisabled();
  await page.getByRole('button', { name: '远航 41', exact: true }).click();
  await expect(page).toHaveURL(/#\/item\/41$/);
  await page.goBack();
  await expect(page.getByRole('button', { name: '远航 41', exact: true })).toBeVisible();
  await page.getByRole('button', { name: '返回搜索' }).click();
  await expect(page.getByLabel('搜索媒体库')).toBeVisible();
  await expect(sf).toBeVisible();
  expect(requests).toContain('science fiction:0');
  expect(requests).toContain('science fiction:40');
  expect(requests.filter((request) => request.startsWith('text:'))).toEqual(['text:没有命中']);
});
