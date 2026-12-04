import { expect, test, type Page } from '@playwright/test';

async function signIn(page: Page) {
  await page.goto('/');
  await expect(page.getByText('登录 Goby，继续你的故事。')).toHaveCount(0);
  await page.getByLabel('用户名', { exact: true }).fill('reviewer');
  await page.getByLabel('密码', { exact: true }).fill('goby-player-test');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible();
}

test.beforeEach(async ({ request }) => {
  await request.post('/__fixture/reset');
});

test('navigation keeps fixed amber avatar, tooltips, white active states and clipped ink layer', async ({ page }) => {
  await signIn(page);
  const nav = page.getByRole('navigation', { name: '主导航' });
  await expect(nav.locator('.nav-ink')).toBeVisible();
  const searchBtn = nav.getByRole('button', { name: '搜索', exact: true });
  const settingsBtn = nav.getByRole('button', { name: '个人中心', exact: true });
  await expect(searchBtn).toHaveAttribute('data-tip', '搜索  /');
  await expect(settingsBtn).toHaveAttribute('data-tip', /· 个人中心$/);
  await expect(searchBtn).not.toHaveAttribute('title');
  await expect(settingsBtn).not.toHaveAttribute('title');

  const avatarBgHome = await settingsBtn.locator('.avatar').evaluate(el => getComputedStyle(el).backgroundImage);
  await searchBtn.click();
  await expect(searchBtn).toHaveClass(/is-active/);
  await expect(searchBtn).toHaveAttribute('aria-current', 'page');
  await expect(searchBtn).toHaveCSS('background-color', 'rgb(243, 242, 240)');

  await settingsBtn.click();
  await expect(settingsBtn).toHaveClass(/is-active/);
  await expect(settingsBtn).toHaveAttribute('aria-current', 'page');
  const avatarBgSettings = await settingsBtn.locator('.avatar').evaluate(el => getComputedStyle(el).backgroundImage);
  expect(avatarBgSettings).toBe(avatarBgHome);
});

test('home hides empty strip pages, single-item thumbnails, and shows unified empty state', async ({ page, request }) => {
  await page.route('**/emby/Users/fixture-viewer/Items/Resume?*', route => route.fulfill({ json: { Items: [], TotalRecordCount: 0 } }));
  await signIn(page);
  const railButtons = page.getByRole('navigation', { name: '页面分页' }).locator('button:not(.page-rail-next)');
  await expect(railButtons).toHaveCount(3);
  await expect(page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '继续观看', exact: true })).toHaveCount(0);
  await expect(page.locator('.page-rail-next')).toBeVisible();
  await expect(page.locator('.next-page')).toHaveCount(0);

  // Empty library shows unified .es state with admin link only for admin
  await request.post('/__fixture/config', { data: { empty: true } });
  await page.reload();
  await expect(page.locator('.es h1')).toHaveText('片库还空着');
  await expect(page.getByRole('link', { name: '去管理后台添加媒体库' })).toHaveAttribute('href', '/admin/');
});

test('detail requires clicking play button, hides empty seasons, and handles unavailable series', async ({ page }) => {
  await signIn(page);
  await page.goto('/#/detail/guitu');
  const activePanel = page.locator('.deck-panel[data-active="true"]');
  await expect(activePanel.getByRole('heading', { name: '归途', exact: true })).toBeVisible();

  // Clicking blank area on detail overview must NOT start playback
  await page.mouse.click(200, 200);
  await expect(page).toHaveURL(/#\/detail\/guitu$/);

  // Clicking the play disc opens playback
  await page.mouse.move(720, 450);
  await activePanel.locator('.play-disc').click();
  await expect(page).toHaveURL(/#\/player\/guitu/);

  // Unavailable series omits episodes and media pages and shows unavailable pill
  await page.route('**/emby/Shows/deep/Episodes?*', route => route.fulfill({ json: { Items: [], TotalRecordCount: 0 } }));
  await page.route('**/emby/Items/deep/Similar?*', route => route.fulfill({ json: { Items: [], TotalRecordCount: 0 } }));
  await page.goto('/#/detail/deep');
  await expect(activePanel.locator('.detail-unavailable strong')).toHaveText('暂无可播放剧集');
  await expect(activePanel.locator('.play-disc')).toHaveCount(0);
  await expect(page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '剧集', exact: true })).toHaveCount(0);
  await expect(page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '媒体信息', exact: true })).toHaveCount(0);
});

test('movies catalog supports immersive backdrop, auto-load, pinyin A-Z jump and empty states', async ({ page }) => {
  await signIn(page);
  await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: '电影', exact: true }).click();
  await expect(page.locator('.background-stage')).toHaveClass(/mode-catalog/);
  await expect(page.locator('.catalog-title')).toHaveClass(/is-sr/);
  await expect(page.locator('.catalog-more')).toHaveCount(0);
  await expect(page.locator('.poster-card')).toHaveCount(19);
  await expect(page.locator('.catalog-toolbar')).toHaveCSS('position', 'relative');
  await page.evaluate(() => window.scrollTo(0, 320));
  await expect(page.locator('.top-scrim')).toHaveCSS('opacity', '0');
  await page.evaluate(() => window.scrollTo(0, 0));

  // A-Z rail is visible; clicking an empty or enabled letter auto-switches to 名称 sort and shows bubble briefly
  const azRail = page.getByRole('navigation', { name: '按首字母跳转' });
  await expect(azRail).toBeVisible();
  const emptyLetterBtn = azRail.locator('button.is-off').first();
  if (await emptyLetterBtn.count()) {
    const emptyBox = (await emptyLetterBtn.boundingBox())!;
    await emptyLetterBtn.dispatchEvent('pointerdown', { pointerId: 1, pointerType: 'mouse', clientY: emptyBox.y + emptyBox.height / 2 });
    await expect(azRail.locator('.az-bubble')).toBeVisible();
    await emptyLetterBtn.dispatchEvent('pointerup', { pointerId: 1, pointerType: 'mouse' });
  } else {
    const firstLetterBtn = azRail.locator('button:not(.is-off)').last();
    const box = (await firstLetterBtn.boundingBox())!;
    await firstLetterBtn.dispatchEvent('pointerdown', { pointerId: 1, pointerType: 'mouse', clientY: box.y + box.height / 2 });
  }
  await expect(page.getByRole('button', { name: '排序', exact: true })).toContainText('名称');
  await expect(azRail.locator('button.is-cur')).toHaveCount(1);

  // Filter no results shows removable filter chips
  await page.route('**/emby/Users/fixture-viewer/Items?*', async route => {
    const query = new URL(route.request().url()).searchParams;
    if (query.get('Is4K') === 'true') await route.fulfill({ json: { Items: [], TotalRecordCount: 0 } });
    else await route.continue();
  });
  await page.getByRole('button', { name: '筛选', exact: true }).click();
  await page.getByRole('dialog', { name: '筛选', exact: true }).getByRole('button', { name: '4K', exact: true }).click();
  await expect(page.locator('.es h2')).toHaveText('没有符合条件的电影');
  await expect(page.locator('.es-chip')).toContainText('4K');
  await page.locator('.es-chip').click();
  await expect(page.locator('.poster-card').first()).toBeVisible();
});

test('mobile landscape (852x393) fits A-Z rail and catalog without overflow', async ({ page }) => {
  await page.setViewportSize({ width: 852, height: 393 });
  await signIn(page);
  await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: '电影', exact: true }).click();
  const azRail = page.getByRole('navigation', { name: '按首字母跳转' });
  await expect(azRail).toBeVisible();
  const box = (await azRail.boundingBox())!;
  expect(box.y).toBeGreaterThanOrEqual(0);
  expect(box.y + box.height).toBeLessThanOrEqual(393);
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(852);
});

test('favorites, search, settings and player follow handoff empty-state and copy rules', async ({ page, request }) => {
  const state = await (await request.get('/__fixture/state')).json();
  const cleared = state.items.map((item: { UserData?: Record<string, unknown> }) => ({
    ...item,
    UserData: { ...(item.UserData ?? {}), IsFavorite: false, Played: false, PlaybackPositionTicks: 0 },
  }));
  await request.post('/__fixture/config', { data: { items: cleared } });

  await signIn(page);

  // Empty favorites: no segment pills, pure empty state without button
  await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: '收藏', exact: true }).click();
  await expect(page.locator('.catalog-favorites-heading h1')).toHaveText('收藏');
  await expect(page.locator('.catalog-segments')).toHaveCount(0);
  await expect(page.locator('.es h2')).toHaveText('还没有收藏');
  await expect(page.locator('.es-actions')).toHaveCount(0);

  // Search: no scope label, no-results shows suggestions
  await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: '搜索', exact: true }).click();
  await expect(page.locator('.catalog-search-scope')).toHaveCount(0);
  await page.getByLabel('搜索片名、演员、导演、类型或年份', { exact: true }).fill('完全不存在的片名');
  await expect(page.locator('.es-search h2')).toHaveText('没有找到“完全不存在的片名”');
  await expect(page.locator('.es-suggest')).toBeVisible();

  // Settings: no descriptions, zero stats hidden
  await page.route('**/emby/Users/fixture-viewer/ViewingStatistics', route => route.fulfill({ json: { EstimatedContentHours: 0, EstimatedContentTicks: '0', IsEstimate: true } }));
  await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: '个人中心', exact: true }).click();
  await expect(page.locator('.settings-row-description')).toHaveCount(0);
  await expect(page.locator('.settings-row-label p')).toHaveCount(0);
  await expect(page.locator('.settings-statistics')).toHaveCount(0);

  // Player: no subtitles disables button as 无字幕; no audio hides audio button; resume shows only 从头播放
  await page.route('**/emby/Items/guitu/PlaybackInfo*', async route => {
    const response = await route.fetch();
    const data = await response.json();
    data.MediaSources[0].MediaStreams = data.MediaSources[0].MediaStreams.filter((stream: { Type: string }) => stream.Type === 'Video');
    data.MediaSources[0].DefaultAudioStreamIndex = undefined;
    data.MediaSources[0].DefaultSubtitleStreamIndex = undefined;
    await route.fulfill({ response, json: data });
  });
  await page.goto('/#/player/guitu');
  await expect(page.locator('.player-pill.is-unavailable')).toBeDisabled();
  await expect(page.locator('.player-pill.is-unavailable')).toContainText('无字幕');
  await expect(page.getByRole('button', { name: '音轨', exact: true })).toHaveCount(0);
  await page.keyboard.press('c');
  await expect(page.getByRole('dialog', { name: '字幕', exact: true })).toHaveCount(0);
});
