import { expect, test } from '@playwright/test';

const sample = { id: 8, library_id: 1, title: '星际归途', sort_title: '星际归途', kind: 'movie', user_state: { watched: false, favorite: false, position_ms: 0 } };

test('offers real catalog titles and keeps intentional searches in per-account browser history', async ({ page }) => {
  const requests: string[] = [];
  let userId = 11;
  await page.route('**/api/v1/**', async (route) => {
    const { pathname, searchParams } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: userId, user: { id: userId, username: `viewer-${userId}`, role: 'user' } } });
    }
    if (pathname === '/api/v1/home') {
      return route.fulfill({ json: { views: [], resume: [], next_up: [], latest: [sample] } });
    }
    if (pathname !== '/api/v1/search') return route.fulfill({ status: 404 });
    const q = searchParams.get('q') ?? '';
    requests.push(q);
    const items = q === sample.title && !searchParams.has('kinds') ? [sample] : [];
    return route.fulfill({ json: { items, total: items.length } });
  });
  await page.goto('/#/search');
  const field = page.getByLabel('搜索媒体库');
  const suggested = page.getByRole('region', { name: '来自最近入库的搜索建议' });
  const recent = page.getByRole('region', { name: '最近搜索', exact: true });
  await expect(suggested.getByRole('button', { name: sample.title })).toBeVisible();
  expect(requests).toEqual([]);

  await field.fill('未提交草稿');
  await expect(page.getByRole('heading', { name: '没有找到「未提交草稿」' })).toBeVisible();
  await expect(recent).toHaveCount(0);
  await field.fill('  Nebula  ');
  await field.press('Enter');
  await expect(page.getByRole('heading', { name: '没有找到「Nebula」' })).toBeVisible();
  await page.getByRole('button', { name: '电影', exact: true }).click();
  await expect(page).toHaveURL(/kind=movie$/);
  await field.fill('另一个没有命中的词');
  await expect(page.getByRole('heading', { name: '没有找到「另一个没有命中的词」' })).toBeVisible();
  await expect(recent.getByRole('button', { name: 'Nebula' })).toBeVisible();
  await suggested.getByRole('button', { name: sample.title }).click();
  await expect(field).toHaveValue(sample.title);
  await expect(field).toBeFocused();
  await expect(page.getByRole('button', { name: '全部', exact: true })).toHaveAttribute('aria-pressed', 'true');
  await expect(page.getByRole('button', { name: sample.title, exact: true })).toBeVisible();

  await page.getByRole('button', { name: '清除搜索', exact: true }).click();
  await page.reload();
  await expect(recent.getByRole('button', { name: sample.title })).toBeVisible();
  await expect(recent.getByRole('button', { name: 'Nebula' })).toBeVisible();
  await expect(recent.getByRole('button', { name: '未提交草稿' })).toHaveCount(0);
  await expect(suggested).toHaveCount(0);
  await recent.getByRole('button', { name: 'Nebula' }).click();
  await expect(field).toHaveValue('Nebula');

  userId = 12;
  await page.goto('/#/search');
  await page.reload();
  await expect(suggested.getByRole('button', { name: sample.title })).toBeVisible();
  await expect(recent).toHaveCount(0);

  userId = 11;
  await page.reload();
  await recent.getByRole('button', { name: '清除最近搜索' }).click();
  await expect(field).toBeFocused();
  await page.reload();
  await expect(suggested.getByRole('button', { name: sample.title })).toBeVisible();
  await expect(recent).toHaveCount(0);
});
