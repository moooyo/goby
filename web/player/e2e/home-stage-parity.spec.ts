import { expect, test, type Page } from '@playwright/test';

const origin = process.env.GOBY_PLAYER_URL ?? 'http://127.0.0.1:18080';
const art = (name: string) => `/media/v1/images/${name}?ticket=synthetic`;
const library = { id: 1, name: '电影库', kind: 'movie', item_count: 7 };
const item = (id: number, title: string, name: string) => ({
  id, kind: 'movie', library_id: library.id, title, sort_title: title, duration_ms: 60_000,
  backdrop_url: art(name), user_state: { favorite: false, watched: false, position_ms: 2000, played_percent: 5 },
});
const featured = item(11, '绿岸', 'green');
const nextFeatured = item(12, '蓝湾', 'blue');
const resumed = item(21, '归途', 'red');
const resume = [resumed, ...Array.from({ length: 8 }, (_, index) => item(index + 30, `短片 ${index}`, 'red'))];

async function install(page: Page) {
  await page.route('**/media/v1/images/**', async (route) => {
    const name = new URL(route.request().url()).pathname.split('/').pop();
    const fill = name === 'green' ? '#1fa36f' : name === 'blue' ? '#2436ad' : '#aa302a';
    await route.fulfill({ contentType: 'image/svg+xml', body: `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="36"><rect width="64" height="36" fill="${fill}"/></svg>` });
  });
  await page.route('**/api/v1/**', async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { session_id: 1, user: { id: 1, username: 'viewer', role: 'user' } } });
    }
    if (path === '/api/v1/home') {
      return route.fulfill({ json: { views: [library], latest: [featured, nextFeatured], resume, next_up: [resumed] } });
    }
    return route.fulfill({ status: 404 });
  });
  await page.goto(`${origin}/#/home`);
  await expect(page.getByRole('heading', { name: featured.title })).toBeVisible();
}

const deck = (page: Page) => page.locator('.home-stage');
const selected = (page: Page, name: string) => page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name, exact: true });
const activeArt = (page: Page) => deck(page).locator('img.home-art--active');
const accent = (page: Page) => deck(page).evaluate((element) => (element as HTMLElement).style.getPropertyValue('--home-amber'));

test('derives a signed artwork accent, retains it across shelves, and pages once per wheel gesture', async ({ page }) => {
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await install(page);
  await expect.poll(() => accent(page)).toMatch(/^hsl\(156 /);
  await expect(activeArt(page)).toHaveAttribute('src', featured.backdrop_url);
  await expect(activeArt(page)).toHaveCSS('animation-name', 'none');
  const pageRail = page.getByRole('navigation', { name: '页面分页' });
  await expect(pageRail.getByRole('button', { name: '下一页：继续观看' })).toBeVisible();
  await page.getByRole('group', { name: '精选影片' }).getByRole('button', { name: '精选：蓝湾' }).click();
  await expect.poll(() => accent(page)).toMatch(/^hsl\(232 /);
  const heroAccent = await accent(page);

  await page.mouse.move(260, 260);
  for (let index = 0; index < 3; index += 1) await page.mouse.wheel(0, 170);
  await expect(selected(page, '继续观看')).toHaveAttribute('aria-current', 'step');
  await expect(pageRail.getByRole('button', { name: '下一页：最新电影' })).toBeVisible();
  await expect(activeArt(page)).toHaveAttribute('src', resumed.backdrop_url);
  expect(await accent(page)).toBe(heroAccent);
  expect(await page.evaluate(() => window.scrollY)).toBe(0);

  const strip = page.getByRole('group', { name: '继续观看影片' });
  const card = strip.getByRole('button', { name: /归途/ });
  await expect(selected(page, '继续观看')).toBeFocused();
  await selected(page, '继续观看').blur();
  await card.hover();
  await expect(pageRail).toHaveCSS('opacity', '0');
  await page.mouse.wheel(410, 2);
  await expect.poll(() => strip.evaluate((element) => element.scrollLeft)).toBeGreaterThan(0);
  await page.mouse.wheel(0, 190);
  await expect(selected(page, '继续观看')).toHaveAttribute('aria-current', 'step');
  await selected(page, '继续观看').focus();
  await expect(pageRail).toHaveCSS('opacity', '1');
  await page.keyboard.press('PageDown');
  await expect(selected(page, '最新电影')).toBeFocused();
  await expect(selected(page, '最新电影')).toHaveAttribute('aria-current', 'step');
  await expect(pageRail.locator('.home-page-next')).toHaveCount(0);
});

test('keeps the previous picture while the new frame loads and honors disabled motion', async ({ page }) => {
  await page.addInitScript(() => window.localStorage.setItem('goby.player.background-motion.v1', 'false'));
  await install(page);
  await expect(activeArt(page)).toHaveAttribute('src', featured.backdrop_url);
  await expect(deck(page)).toHaveAttribute('data-background-motion', 'false');
  await expect(activeArt(page)).toHaveCSS('animation-name', 'none');
  // Use artwork not requested by the featured thumbnails; a real selection must wait for its image.
  let release!: () => void;
  const wait = new Promise<void>((resolve) => { release = resolve; });
  await page.route('**/media/v1/images/red?**', async (route) => {
    await wait;
    await route.fulfill({ contentType: 'image/svg+xml', body: '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="36"><rect width="64" height="36" fill="#aa302a"/></svg>' });
  });
  await selected(page, '继续观看').click();
  await expect(activeArt(page)).toHaveAttribute('src', featured.backdrop_url);
  release();
  await expect(activeArt(page)).toHaveAttribute('src', resumed.backdrop_url);
  await expect(activeArt(page)).toHaveCSS('animation-name', 'none');
});

test.describe('touch deck gestures', () => {
  test.use({ viewport: { width: 375, height: 812 }, hasTouch: true, isMobile: true });

  test('leaves horizontal swipes alone and pages on a vertical swipe', async ({ page, context }) => {
    await install(page);
    const session = await context.newCDPSession(page);
    const swipe = async (x: number, y: number, dx: number, dy: number) => {
      await session.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x, y }] });
      for (let step = 1; step <= 6; step += 1) {
        await session.send('Input.dispatchTouchEvent', { type: 'touchMove', touchPoints: [{ x: x + dx * step / 6, y: y + dy * step / 6 }] });
      }
      await session.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
    };
    await swipe(250, 234, -140, -16);
    await expect(selected(page, '精选')).toHaveAttribute('aria-current', 'step');
    await swipe(210, 242, 0, -135);
    await expect(selected(page, '继续观看')).toHaveAttribute('aria-current', 'step');
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  });
});
