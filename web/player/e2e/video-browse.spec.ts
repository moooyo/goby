import { expect, test, type Page } from '@playwright/test';

const movie = { id: 8, library_id: 1, title: '星际归途', sort_title: '星际归途', kind: 'movie', user_state: { watched: false, favorite: true, position_ms: 0 } };
const series = { ...movie, id: 9, library_id: 2, title: '极光纪事', sort_title: '极光纪事', kind: 'series' };
const extraMovie = { ...movie, id: 81, title: '星际续航', sort_title: '星际续航' };

async function install(page: Page) {
  const requests: URLSearchParams[] = [];
  let favorites = true;
  await page.route('**/api/v1/**', async (route) => {
    const { pathname, searchParams } = new URL(route.request().url());
    if (pathname === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (pathname === '/api/v1/home') return route.fulfill({ json: { views: [{ id: 1, name: '电影库', kind: 'movie', item_count: 41 }], latest: [], resume: [], next_up: [] } });
    if (pathname === '/api/v1/genres') return route.fulfill({ json: { genres: [] } });
    if (pathname === '/api/v1/search') return route.fulfill({ json: { items: [], total: 0 } });
    if (pathname === '/api/v1/search/suggestions') return route.fulfill({ json: {
      suggestions: searchParams.get('q') === '极光' ? [{ kind: 'person', name: '极光演员', person_id: 42 }, { kind: 'genre', name: '极光冒险' }] : [],
    } });
    if (pathname !== '/api/v1/browse') return route.fulfill({ status: 404 });
    requests.push(searchParams);
    const kind = searchParams.get('kind');
    const offset = Number(searchParams.get('offset'));
    if (searchParams.get('favorite') === 'true') {
      const kind_counts = favorites ? { movie: 40, series: 1 } : { movie: 0, series: 0 };
      const total = kind === 'movie' ? kind_counts.movie : kind === 'series' ? kind_counts.series : kind_counts.movie + kind_counts.series;
      const movies = [...Array.from({ length: 39 }, (_, i) => ({ ...movie, id: i + 100, title: `Fixture ${i}` })), extraMovie];
      const matches = !favorites ? [] : kind === 'series' ? [series] : kind === 'movie' ? movies : [series, ...movies];
      return route.fulfill({ json: { items: matches.slice(offset, offset + 40), total, kind_counts, offset, limit: 40 } });
    }
    const items =
      (searchParams.get('year') === '2025' && searchParams.get('min_height') === '2160') ||
      searchParams.get('video_range') === 'dv' ||
      searchParams.get('video_range') === 'hdr' ||
      searchParams.get('person_id') === '42'
        ? [series]
        : [movie, series];
    return route.fulfill({ json: { items, total: items.length, offset, limit: 40 } });
  });
  return { requests, clearFavorites: () => { favorites = false; } };
}

test('shows cross-library favorites totals, independent type pagination, and a real empty state', async ({ page }) => {
  const fixture = await install(page);
  await page.goto('/#/favorites');
  const tabs = page.getByRole('group', { name: '收藏类型' });
  await expect(tabs.getByRole('button', { name: '全部 41' })).toHaveAttribute('aria-pressed', 'true');
  await expect(page.getByText('已显示 40 / 41')).toBeVisible();
  await page.getByRole('button', { name: '加载更多' }).click();
  await expect(page.getByRole('button', { name: extraMovie.title, exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: '加载更多' })).toHaveCount(0);
  await tabs.getByRole('button', { name: '剧集 1' }).click();
  await expect(page).toHaveURL(/#\/favorites\?kind=series$/);
  await expect(page.getByRole('button', { name: series.title, exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: extraMovie.title, exact: true })).toHaveCount(0);
  await page.reload();
  await expect(tabs.getByRole('button', { name: '剧集 1' })).toHaveAttribute('aria-pressed', 'true');
  expect(fixture.requests.some((q) => q.get('favorite') === 'true' && q.get('kind') === 'series' && q.get('offset') === '0')).toBe(true);
  fixture.clearFavorites();
  await page.goto('/#/favorites');
  await page.reload();
  await expect(page.getByRole('heading', { name: '还没有收藏' })).toBeVisible();
  await expect(tabs).toHaveCount(0);
});

test('supports independent year and quality browsing and real entity suggestions', async ({ page }) => {
  const fixture = await install(page);
  await page.goto('/#/search');
  await page.getByRole('button', { name: '年份', exact: true }).click();
  await page.getByRole('textbox', { name: '上映年份', exact: true }).fill('2025');
  await page.getByRole('button', { name: '应用', exact: true }).click();
  await expect(page).toHaveURL(/#\/search\?browse=1&year=2025$/);
  await page.getByRole('button', { name: '画质', exact: true }).click();
  await page.getByRole('button', { name: '4K', exact: true }).click();
  await expect(page).toHaveURL(/browse=1&year=2025&min_height=2160$/);
  await expect(page.getByRole('button', { name: series.title, exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: movie.title, exact: true })).toHaveCount(0);
  await page.getByRole('button', { name: '画质 · 4K', exact: true }).click();
  await page.getByRole('button', { name: '杜比视界', exact: true }).click();
  await expect(page).toHaveURL(/browse=1&year=2025&range=dv$/);
  await expect(page.getByRole('button', { name: '画质 · 杜比视界', exact: true })).toBeVisible();
  expect(fixture.requests.some((q) => q.get('video_range') === 'dv' && !q.has('min_height'))).toBe(true);
  await page.getByRole('button', { name: '画质 · 杜比视界', exact: true }).click();
  await page.getByRole('button', { name: 'HDR', exact: true }).click();
  await expect(page).toHaveURL(/browse=1&year=2025&range=hdr$/);
  await expect(page.getByRole('button', { name: '画质 · HDR', exact: true })).toBeVisible();
  expect(fixture.requests.some((q) => q.get('video_range') === 'hdr')).toBe(true);
  await page.getByRole('button', { name: '清除筛选' }).click();
  await page.getByLabel('搜索媒体库').fill('极光');
  const suggestions = page.getByRole('region', { name: '演职员和类型建议' });
  await expect(suggestions.getByRole('button', { name: /极光冒险.*类型/ })).toBeVisible();
  await suggestions.getByRole('button', { name: /极光演员.*演职员/ }).click();
  await expect(page).toHaveURL(/browse=1&person_id=42&person=/);
  await expect(page.getByRole('button', { name: series.title, exact: true })).toBeVisible();
  expect(fixture.requests.some((q) => q.get('person_id') === '42' && !q.has('year'))).toBe(true);
});
