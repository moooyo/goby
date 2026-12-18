import { expect, test, type Page } from '@playwright/test';

const state = { watched: false, position_ms: 0, play_count: 0, favorite: false, played_percent: 0 };
const summary = { library_id: 1, title: 'The Signal', sort_title: 'the signal', user_state: state };
const artwork = (name: string) => `/media/v1/images/${name}`;
const series = { ...summary, id: 21, kind: 'series', backdrop_url: artwork('series') };
const winter = { ...summary, id: 30, kind: 'season', title: '第一季', group_num: 1 };
const spring = { ...summary, id: 31, kind: 'season', title: '第二季', group_num: 2 };
const episode = (id: number, title: string, parent_id: number, group_num: number, item_num: number) => ({
  ...summary, id, kind: 'episode', title, sort_title: title, series_id: series.id, parent_id, group_num, item_num, duration_ms: 2_700_000,
});
const opening = { ...episode(101, 'Opening Signal', winter.id, 1, 1), user_state: { ...state, watched: true } };
const resume = { ...episode(102, 'Quiet Current', winter.id, 1, 2), user_state: { ...state, position_ms: 540_000 } };
const finale = { ...episode(103, 'The Distant Beacon', winter.id, 1, 3), backdrop_url: artwork('beacon-list') };
const springEpisode = { ...episode(104, 'New Transmission', spring.id, 2, 1), backdrop_url: artwork('spring') };
const episodes = [opening, resume, finale, springEpisode];

async function install(page: Page) {
  const detailRequests: number[] = [];
  const deferredFinale = Promise.withResolvers<void>();
  let delayFinale = false;
  await page.route('**/media/v1/images/*', (route) => route.fulfill({ contentType: 'image/svg+xml', body:
    '<svg xmlns="http://www.w3.org/2000/svg" width="32" height="18"><rect width="32" height="18" fill="#34353a"/></svg>' }));
  await page.route('**/api/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (path === '/api/v1/home') return route.fulfill({ json: { views: [], latest: [], resume: [], next_up: [] } });
    if (path === '/api/v1/items/21') return route.fulfill({ json: series });
    if (path === '/api/v1/series/21/seasons') return route.fulfill({ json: { items: [winter, spring], total: 2 } });
    if (path === '/api/v1/series/21/episodes') return route.fulfill({ json: { items: episodes, total: episodes.length } });
    const item = episodes.find((entry) => path === `/api/v1/items/${entry.id}`);
    if (item) {
      detailRequests.push(item.id);
      if (item.id === finale.id && delayFinale) await deferredFinale.promise;
      return route.fulfill({ json: { ...item, overview: `Synopsis for ${item.title}.`,
        ...(item.id === finale.id ? { artwork_urls: { backdrop: artwork('beacon-detail') } } : {}) } });
    }
    return route.fulfill({ status: 404 });
  });
  await page.goto('/#/item/21');
  await page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '剧集', exact: true }).click();
  await expect(page.getByRole('heading', { name: resume.title, exact: true })).toBeVisible();
  return { detailRequests, delayFinale: () => { delayFinale = true; }, releaseFinale: deferredFinale.resolve };
}

const deck = (page: Page) => page.locator('.detail-stage');
const background = (page: Page) => deck(page).locator('.detail-stage-art');
const playCenter = (page: Page) => deck(page).locator('.play-disc');
const preview = (page: Page, title: string) => deck(page).getByRole('button', { name: `预览 ${title}`, exact: true });
const playCard = (page: Page, title: string) => deck(page).getByRole('button', { name: `播放 ${title}`, exact: true });

// Synthetic native data; no screenshot artifacts or external media.
test.use({ screenshot: 'off' });

test('dwell links episode information and artwork without changing the overview resume target', async ({ page }) => {
  const { detailRequests } = await install(page);
  await expect(background(page)).toHaveAttribute('src', artwork('series'));
  await expect(deck(page).getByText(`Synopsis for ${resume.title}.`)).toBeVisible();
  await playCard(page, opening.title).hover();
  await playCard(page, finale.title).hover();
  await expect(playCard(page, finale.title)).toHaveAttribute('aria-current', 'true');
  await expect(deck(page).getByRole('heading', { name: finale.title, exact: true })).toBeVisible();
  await expect(deck(page).getByText('S01E03 · 45m', { exact: true })).toBeVisible();
  await expect(deck(page).getByText(`Synopsis for ${finale.title}.`)).toBeVisible();
  await expect(background(page)).toHaveAttribute('src', artwork('beacon-detail'));
  await expect(playCenter(page)).toHaveAccessibleName('播放 S01E03');
  await expect(page).toHaveURL(/#\/item\/21$/);
  expect(detailRequests).toEqual([resume.id, finale.id]);

  await deck(page).getByRole('button', { name: '概览', exact: true }).click();
  await expect(background(page)).toHaveAttribute('src', artwork('series'));
  await expect(playCenter(page)).toHaveAccessibleName('继续播放 S01E02');
  await deck(page).getByRole('button', { name: '剧集', exact: true }).click();
  await expect(playCard(page, finale.title)).toHaveAttribute('aria-current', 'true');
  await expect(deck(page).getByText(`Synopsis for ${finale.title}.`)).toBeVisible();
  expect(detailRequests.filter((id) => id === finale.id)).toHaveLength(1);
});

test('supports keyboard preview, cancels stale enrichment, and keeps explicit play and season selection', async ({ page }) => {
  const fixture = await install(page);
  fixture.delayFinale();
  await page.keyboard.press('Tab');
  await playCard(page, resume.title).focus();
  await page.keyboard.press('ArrowRight');
  await expect(playCard(page, finale.title)).toBeFocused();
  await expect(preview(page, finale.title)).toHaveAttribute('aria-pressed', 'true');
  await expect(background(page)).toHaveAttribute('src', artwork('beacon-list'));
  await expect.poll(() => fixture.detailRequests.includes(finale.id)).toBe(true);
  await page.keyboard.press('Escape');
  await expect(playCard(page, resume.title)).toHaveAttribute('aria-current', 'true');
  fixture.releaseFinale();
  await expect(deck(page).getByText(`Synopsis for ${resume.title}.`)).toBeVisible();
  await expect(deck(page).getByText(`Synopsis for ${finale.title}.`)).toHaveCount(0);

  await deck(page).getByRole('button', { name: spring.title, exact: true }).click();
  await expect(deck(page).getByRole('heading', { name: springEpisode.title, exact: true })).toBeVisible();
  await expect(page).toHaveURL(/season=31$/);
  await expect(playCard(page, springEpisode.title)).toHaveAttribute('aria-current', 'true');
  await deck(page).getByRole('button', { name: '概览', exact: true }).click();
  await expect(playCenter(page)).toHaveAccessibleName('继续播放 S01E02');
  await deck(page).getByRole('button', { name: '剧集', exact: true }).click();
  await playCard(page, springEpisode.title).click();
  await expect(page).toHaveURL(/#\/play\/104$/);
});

test.describe('touch episode previews', () => {
  test.use({ viewport: { width: 375, height: 812 }, hasTouch: true, isMobile: true });

  test('taps an explicit preview without playing or overflowing the viewport', async ({ page }) => {
    await install(page);
    await playCard(page, finale.title).dispatchEvent('pointermove', { bubbles: true, pointerType: 'touch' });
    await expect(playCard(page, resume.title)).toHaveAttribute('aria-current', 'true');
    await preview(page, finale.title).tap();
    await expect(deck(page).getByRole('heading', { name: finale.title, exact: true })).toBeVisible();
    await expect(playCenter(page)).toHaveAccessibleName('播放 S01E03');
    await expect(page).toHaveURL(/#\/item\/21$/);
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  });

  test('keeps information and episode controls above the navigation on a short landscape screen', async ({ page }) => {
    await page.setViewportSize({ width: 667, height: 375 });
    await install(page);
    const mainNavigation = page.getByRole('navigation', { name: '主导航' });
    const info = deck(page).locator('.detail-episode-info');
    const synopsis = info.getByText(`Synopsis for ${resume.title}.`, { exact: true });
    const episodes = deck(page).getByRole('group', { name: '剧集列表' });
    const season = deck(page).getByRole('button', { name: spring.title, exact: true });
    await expect(synopsis).toBeVisible();
    const [navigationBounds, infoBounds, listBounds] = await Promise.all([
      mainNavigation.boundingBox(), info.boundingBox(), episodes.boundingBox(),
    ]);
    expect(infoBounds!.x + infoBounds!.width).toBeLessThan(listBounds!.x);
    expect(infoBounds!.y + infoBounds!.height).toBeLessThan(navigationBounds!.y);
    expect(listBounds!.y + listBounds!.height).toBeLessThan(navigationBounds!.y);
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(667);

    for (const control of [playCenter(page), season, preview(page, resume.title), playCard(page, resume.title)]) {
      const hit = await control.evaluate((element) => {
        const rect = element.getBoundingClientRect();
        return element.contains(document.elementFromPoint(rect.x + rect.width / 2, rect.y + rect.height / 2));
      });
      expect(hit).toBe(true);
    }
    await season.tap();
    await expect(playCenter(page)).toHaveAccessibleName('播放 S02E01');
    await expect(page).toHaveURL(/season=31$/);
  });
});
