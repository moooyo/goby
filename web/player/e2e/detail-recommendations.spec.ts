import { expect, test, type Page } from '@playwright/test';

const art = '/media/v1/images/poster?w=480&ticket=fixture-poster';
const userState = { favorite: false, watched: false, position_ms: 0, played_percent: 0 };
const movie = (id: number, title: string) => ({
  id, title, sort_title: title, kind: 'movie', library_id: 1, duration_ms: 90_000, user_state: userState,
});
const source = movie(11, '起点');
const related = { ...movie(12, '第二道极光'), poster_url: art, user_state: { ...userState, position_ms: 45_000, played_percent: 50 } };
const people = [
  { entity_id: 50, kind: 'person', name: '合成演员', role: 'actor', sort_order: 0 },
  { entity_id: 51, kind: 'person', name: '合成导演', role: 'Director', sort_order: 9 },
  ...Array.from({ length: 5 }, (_, i) => ({ entity_id: 52 + i, kind: 'person', name: `演员 ${i}`, role: 'actor', sort_order: i + 1 })),
];

async function install(page: Page, { credits = false, recommendations = [related], totalCards = 1 } = {}) {
  const requests: string[] = [];
  await page.route('**/media/v1/images/*', route => route.fulfill({ contentType: 'image/svg+xml', body:
    '<svg xmlns="http://www.w3.org/2000/svg" width="20" height="30"><rect width="20" height="30" fill="#25859d"/></svg>' }));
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
  const tab = pages.getByRole('button', { name: '相似推荐', exact: true });
  await expect(tab.locator('em')).toHaveText('相似推荐');
  await tab.click();
  const shelf = page.getByRole('region', { name: '相似推荐' });
  const poster = shelf.getByRole('button', { name: related.title, exact: true });
  await expect(poster.locator('img')).toHaveAttribute('src', art);
  await expect(poster.getByLabel('已观看 50%')).toBeVisible();
  await expect.poll(() => poster.evaluate((node) => getComputedStyle(node).getPropertyValue('--card-accent'))).toMatch(/^hsl\(/);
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
  await expect(pages.getByRole('button', { name: '相似推荐', exact: true })).toHaveCount(0);
});

test('turns the detail deck with the wheel and page keys without playing', async ({ page }) => {
  const requests = await install(page, { credits: true });
  const pages = page.getByRole('navigation', { name: '页面分页' });
  const detail = page.locator('.detail-stage');
  await expect(pages.getByRole('button', { name: '演职员', exact: true })).toBeVisible();
  await detail.focus();
  await page.keyboard.press('PageDown');
  await expect(pages.getByRole('button', { name: '演职员', exact: true })).toHaveAttribute('aria-current', 'step');
  await page.keyboard.press('PageUp');
  await expect(pages.getByRole('button', { name: '概览', exact: true })).toHaveAttribute('aria-current', 'step');
  await page.mouse.move(400, 280);
  await page.mouse.wheel(0, 100);
  await expect(pages.getByRole('button', { name: '演职员', exact: true })).toHaveAttribute('aria-current', 'step');
  expect(requests.some((path) => path.includes('/playback/'))).toBe(false);
});

test('shares the credits panel and advances a horizontal rail on desktop and narrow phone', async ({ page }) => {
  await page.setViewportSize({ width: 900, height: 812 });
  await install(page, { credits: true, totalCards: 10 });
  const pages = page.getByRole('navigation', { name: '页面分页' });
  await pages.getByRole('button', { name: '演职员', exact: true }).click();
  const credits = page.getByRole('region', { name: '演职员' });
  await expect(credits.locator('.detail-person').first()).toContainText('合成导演');
  await expect(credits.locator('.detail-person').first().getByText('导演', { exact: true })).toBeVisible();
  await expect(credits.getByText('合成演员')).toBeVisible();
  const [creditsBounds, pagesBounds] = await Promise.all([credits.boundingBox(), pages.boundingBox()]);
  expect(creditsBounds && pagesBounds && creditsBounds.x + creditsBounds.width < pagesBounds.x).toBe(true);
  await credits.getByRole('button', { name: '下一组演职员' }).click();
  await expect.poll(() => credits.locator('.detail-cast-rail').evaluate((node) => node.scrollLeft)).toBeGreaterThan(0);
  const shelf = page.getByRole('region', { name: '相似推荐' });
  const rail = shelf.locator('.detail-recommendations-rail');
  await shelf.getByRole('button', { name: '下一组相似影片' }).click();
  await expect.poll(() => rail.evaluate((node) => node.scrollLeft)).toBeGreaterThan(0);
  await page.setViewportSize({ width: 375, height: 812 });
  await expect(page.locator('.detail-mobile')).toBeVisible();
  await expect(page.locator('.topbar')).toBeHidden();
  await expect(page.getByRole('navigation', { name: '页面分页' })).toHaveCount(0);
  const mobileCredits = page.getByRole('region', { name: '演职员' });
  await expect(mobileCredits.locator('.dm-person').first()).toContainText('合成导演');
  await expect(mobileCredits.locator('.dm-person').first().getByText('导演', { exact: true })).toBeVisible();
  const mobileSimilar = page.getByRole('region', { name: '相似推荐' });
  const mobilePoster = mobileSimilar.getByRole('button', { name: related.title, exact: true });
  await expect(mobilePoster.locator('img')).toHaveAttribute('src', art);
  await expect(mobilePoster.getByLabel('已观看 50%')).toBeVisible();
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  await mobilePoster.click();
  await expect(page).toHaveURL(/#\/item\/12$/);
  await expect(page.getByRole('heading', { name: related.title, exact: true })).toBeVisible();
  await expect(page.getByRole('region', { name: '演职员' })).toHaveCount(0);
  await expect(page.getByRole('region', { name: '相似推荐' })).toHaveCount(0);
});
