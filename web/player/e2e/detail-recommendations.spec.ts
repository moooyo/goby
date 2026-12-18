import { expect, test, type Page } from '@playwright/test';

const art = '/media/v1/images/poster?w=480&ticket=fixture-poster';
const userState = { favorite: false, watched: false, position_ms: 0, played_percent: 0 };
const movie = (id: number, title: string) => ({
  id, title, sort_title: title, kind: 'movie', library_id: 1, duration_ms: 90_000, user_state: userState,
});
const source = movie(11, '起点');
const related = { ...movie(12, '第二道极光'), poster_url: art, user_state: { ...userState, position_ms: 45_000, played_percent: 50 } };
const people = [{ entity_id: 50, kind: 'person', name: '合成演员', role: 'actor', sort_order: 0 }];

async function install(page: Page, { credits = false, recommendations = [related], totalCards = 1 } = {}) {
  const requests: string[] = [];
  await page.route('**/media/v1/images/*', route => route.fulfill({ contentType: 'image/svg+xml', body:
    '<svg xmlns="http://www.w3.org/2000/svg" width="20" height="30"><rect width="20" height="30" fill="darkslategray"/></svg>' }));
  await page.route('**/api/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname;
    requests.push(path);
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (path === '/api/v1/home') return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
    if (path === '/api/v1/items/11') return route.fulfill({ json: { ...source, ...(credits ? { entities: people } : {}) } });
    if (path === '/api/v1/items/12') return route.fulfill({ json: { ...related, overview: '一段用于验证相似影片预览的简介。' } });
    if (path === '/api/v1/items/11/recommendations') {
      const items = [...recommendations, ...Array.from({ length: totalCards - 1 }, (_, i) => movie(20 + i, `测试作品 ${i}`))];
      return route.fulfill({ json: { items, total: items.length } });
    }
    if (path === '/api/v1/items/12/recommendations') return route.fulfill({ json: { items: [], total: 0 } });
    return route.fulfill({ status: 404 });
  });
  await page.goto('/#/item/11');
  await expect(page.getByRole('heading', { name: source.title, exact: true })).toBeVisible();
  return requests;
}

test('restores a recommendations-only panel, signed art, hover, and detail navigation', async ({ page }) => {
  const requests = await install(page);
  const pages = page.getByRole('navigation', { name: '页面分页' });
  const tab = pages.getByRole('button', { name: '相似推荐' });
  await expect(tab.locator('em')).toHaveText('相似推荐');
  await tab.click();
  const shelf = page.getByRole('region', { name: '相似推荐' });
  const poster = shelf.getByRole('button', { name: related.title, exact: true });
  await expect(poster.locator('img')).toHaveAttribute('src', art);
  await expect(poster.getByLabel('已观看 50%')).toBeVisible();
  await poster.hover();
  const preview = page.getByRole('dialog', { name: related.title });
  await expect(preview.getByText('一段用于验证相似影片预览的简介。')).toBeVisible();
  await expect(page).toHaveURL(/#\/item\/11$/);
  expect(requests.some((path) => path.includes('/playback/'))).toBe(false);
  await page.keyboard.press('Escape');
  await expect(preview).toHaveCount(0);
  await poster.click();
  await expect(page).toHaveURL(/#\/item\/12$/);
  await expect(page.getByRole('heading', { name: related.title, exact: true })).toBeVisible();
  await expect(shelf).toHaveCount(0);
  await expect(pages.getByRole('button', { name: '相似推荐' })).toHaveCount(0);
});

test('shares the credits panel and advances a horizontal rail on a narrow phone', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 });
  await install(page, { credits: true, totalCards: 8 });
  const pages = page.getByRole('navigation', { name: '页面分页' });
  await pages.getByRole('button', { name: '演职员' }).click();
  await expect(page.getByRole('region', { name: '演职员' }).getByText('合成演员')).toBeVisible();
  const shelf = page.getByRole('region', { name: '相似推荐' });
  const rail = shelf.locator('.detail-recommendations-rail');
  await shelf.getByRole('button', { name: '下一组相似影片' }).click();
  await expect.poll(() => rail.evaluate((node) => node.scrollLeft)).toBeGreaterThan(0);
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
});
