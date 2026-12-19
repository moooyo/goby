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

async function install(page: Page, { openEpisodesPanel = true } = {}) {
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
  if (openEpisodesPanel) {
    await page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '剧集', exact: true }).click();
    await expect(page.getByRole('heading', { name: resume.title, exact: true })).toBeVisible();
  } else {
    await expect(page.getByRole('heading', { name: series.title, exact: true })).toBeVisible();
  }
  return { detailRequests, delayFinale: () => { delayFinale = true; }, releaseFinale: deferredFinale.resolve };
}

const deck = (page: Page) => page.locator('.detail-stage');
const background = (page: Page) => deck(page).locator('.detail-stage-art');
const playCenter = (page: Page) => deck(page).locator('.play-disc');
const playCard = (page: Page, title: string) => deck(page).getByRole('button', { name: new RegExp(`^播放第 \\d+ 集 ${title}$`) });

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
  await expect(deck(page).locator('.detail-episode-info').getByText('45 分钟', { exact: true })).toBeVisible();
  await expect(deck(page).getByText(`Synopsis for ${finale.title}.`)).toBeVisible();
  await expect(background(page)).toHaveAttribute('src', artwork('beacon-detail'));
  await expect(playCenter(page)).toHaveAccessibleName('播放 第 3 集');
  await expect(page).toHaveURL(/#\/item\/21$/);
  expect(detailRequests).toEqual([resume.id, finale.id]);

  await deck(page).getByRole('button', { name: '概览', exact: true }).click();
  await expect(background(page)).toHaveAttribute('src', artwork('series'));
  await expect(playCenter(page)).toHaveAccessibleName('继续播放 第 2 集');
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
  await expect(playCard(page, finale.title)).toHaveAttribute('aria-current', 'true');
  await expect(background(page)).toHaveAttribute('src', artwork('beacon-list'));
  await expect.poll(() => fixture.detailRequests.includes(finale.id)).toBe(true);
  await page.keyboard.press('Escape');
  await expect(playCard(page, resume.title)).toHaveAttribute('aria-current', 'true');
  fixture.releaseFinale();
  await expect(deck(page).getByText(`Synopsis for ${resume.title}.`)).toBeVisible();
  await expect(deck(page).getByText(`Synopsis for ${finale.title}.`)).toHaveCount(0);

  await deck(page).getByRole('tab', { name: spring.title, exact: true }).click();
  await expect(deck(page).getByRole('heading', { name: springEpisode.title, exact: true })).toBeVisible();
  await expect(page).toHaveURL(/season=31$/);
  await expect(playCard(page, springEpisode.title)).toHaveAttribute('aria-current', 'true');
  await deck(page).getByRole('button', { name: '概览', exact: true }).click();
  await expect(playCenter(page)).toHaveAccessibleName('继续播放 第 2 集');
  await deck(page).getByRole('button', { name: '剧集', exact: true }).click();
  await playCard(page, springEpisode.title).click();
  await expect(page).toHaveURL(/#\/play\/104$/);
});

test.describe('mobile single-page detail episodes', () => {
  test.use({ viewport: { width: 375, height: 812 }, hasTouch: true, isMobile: true });

  test('renders vertical scroll episodes without navigation chrome and plays tapped episodes directly', async ({ page }) => {
    await install(page, { openEpisodesPanel: false });
    const mobile = page.locator('.detail-mobile');
    await expect(mobile).toBeVisible();
    await expect(page.locator('.detail-stage')).toHaveCount(0);
    await expect(page.locator('.topbar')).toBeHidden();
    await expect(page.getByRole('navigation', { name: '页面分页' })).toHaveCount(0);
    await expect(page.getByRole('heading', { name: '媒体信息' })).toHaveCount(0);

    await expect(mobile.locator('.dm-play')).toContainText('继续播放 第 2 集');
    await expect(mobile.locator('.dm-play')).toContainText('20%');
    await expect(mobile.getByRole('button', { name: `播放第 1 集 ${opening.title}` })).toBeVisible();
    await expect(mobile.getByRole('button', { name: `播放第 2 集 ${resume.title}` })).toBeVisible();
    await expect(mobile.getByRole('button', { name: `播放第 3 集 ${finale.title}` })).toBeVisible();
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);

    const springTab = mobile.getByRole('tab', { name: spring.title, exact: true });
    await springTab.tap();
    await expect(page).toHaveURL(/season=31$/);
    const springRow = mobile.getByRole('button', { name: `播放第 1 集 ${springEpisode.title}` });
    await expect(springRow).toBeVisible();
    await springRow.tap();
    await expect(page).toHaveURL(/#\/play\/104$/);
  });

  test('keeps vertical episodes and season tabs cleanly accessible on a short landscape phone', async ({ page }) => {
    await page.setViewportSize({ width: 667, height: 375 });
    await install(page, { openEpisodesPanel: false });
    const mobile = page.locator('.detail-mobile');
    await expect(mobile).toBeVisible();
    await expect(page.locator('.topbar')).toBeHidden();
    await expect(page.getByRole('navigation', { name: '页面分页' })).toHaveCount(0);
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(667);

    const season = mobile.getByRole('tab', { name: spring.title, exact: true });
    await season.scrollIntoViewIfNeeded();
    await expect(season).toBeVisible();
    await season.tap();
    await expect(page).toHaveURL(/season=31$/);
    await expect(mobile.getByRole('button', { name: `播放第 1 集 ${springEpisode.title}` })).toBeVisible();
  });
});
