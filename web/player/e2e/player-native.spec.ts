import { expect, test } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const USERNAME = process.env.GOBY_E2E_USER || 'alice';
const PASSWORD = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const EXPECTED_LIBRARY = process.env.GOBY_E2E_LIBRARY || 'Movies';
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'Cosmos Demo';

test.describe('Goby Player clean-room native SPA', () => {
  test('authenticates via /api/v1, renders scanned library & item, plays native /media/v1 delivery, with zero /emby/ or /admin/v1 calls', async ({
    page,
  }) => {
    const forbiddenRequests: string[] = [];
    const blobAuthFailures: Array<{ url: string; status: number }> = [];
    const mediaV1OkResponses: Array<{ url: string; status: number }> = [];

    page.on('request', (req) => {
      const url = new URL(req.url());
      if (/^\/emby(?:\/|$)/i.test(url.pathname) || /^\/admin\/v1(?:\/|$)/i.test(url.pathname)) {
        forbiddenRequests.push(`${req.method()} ${url.pathname}`);
      }
    });

    page.on('response', (res) => {
      try {
        const url = new URL(res.url());
        if (
          (url.pathname.startsWith('/media/v1/blobs/') || url.pathname.startsWith('/media/v1/images/')) &&
          (res.status() === 401 || res.status() === 403)
        ) {
          blobAuthFailures.push({ url: `${url.pathname}${url.search}`, status: res.status() });
        }
        if (/^\/media\/v1\/assets\/\d+\/(?:direct$|[^?]*\.(?:m3u8|m4s|mp4)$)/.test(url.pathname) && res.ok()) {
          mediaV1OkResponses.push({ url: url.pathname, status: res.status() });
        }
      } catch {
        // Ignore non-HTTP URLs (e.g., blob: or data:).
      }
    });

    // 1. Navigate to standalone player and sign in via POST /api/v1/auth/login.
    await page.goto(PLAYER_URL);
    await expect(page.getByRole('heading', { name: '回到你的光影世界', exact: true })).toBeVisible();

    await page.getByLabel('用户名', { exact: true }).fill(USERNAME);
    await page.getByLabel('密码', { exact: true }).fill(PASSWORD);

    const loginResponsePromise = page.waitForResponse(
      (res) => res.url().includes('/api/v1/auth/login') && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: '登录', exact: true }).click();
    const loginResponse = await loginResponsePromise;
    expect(loginResponse.status()).toBe(200);
    const loginBody = (await loginResponse.json()) as { access_token?: string; blob_ticket?: string };
    expect(loginBody.access_token).toBeTruthy();
    expect(loginBody.blob_ticket).toBeUndefined();

    await expect(page.getByRole('button', { name: '个人中心', exact: true }))
      .toHaveAttribute('data-tip', `${USERNAME} · 个人中心`);

    // 2. Open the scanned library from the Home page's library panel.
    await page.getByRole('navigation', { name: '页面分页' })
      .getByRole('button', { name: '媒体库', exact: true }).click();
    await page.getByRole('region', { name: '媒体库', exact: true }).getByRole('button')
      .filter({ has: page.getByText(EXPECTED_LIBRARY, { exact: true }) }).click();
    await expect(page.getByRole('heading', { name: EXPECTED_LIBRARY, exact: true })).toBeVisible();

    // 3. Open the scanned item, retrying if the initial background scan is still completing.
    const itemCard = page.getByRole('button', { name: EXPECTED_ITEM, exact: true });
    await expect(async () => {
      if ((await itemCard.count()) === 0) await page.reload();
      await expect(itemCard).toBeVisible();
    }).toPass({ timeout: 30_000, intervals: [1000, 2000, 3000] });
    await itemCard.click();
    await expect(page.getByRole('heading', { name: EXPECTED_ITEM, exact: true })).toBeVisible();

    // 4. Click Play and verify <video> mounts and requests a native media stream successfully.
    const playbackSessionPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/api/v1/playback/sessions') && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: /^(继续)?播放$/ }).click();

    const playbackSessionRes = await playbackSessionPromise;
    expect(playbackSessionRes.status()).toBe(200);

    const video = page.locator('video');
    await expect(video).toBeVisible();

    await expect
      .poll(() => mediaV1OkResponses.length, {
        timeout: 20_000,
        message: 'Expected a successful native /media/v1/ stream or range response',
      })
      .toBeGreaterThan(0);

    // 5. Assert strictly ZERO requests ever hit /emby/ or /admin/v1, and ZERO blob 401/403s.
    expect(forbiddenRequests).toEqual([]);
    expect(blobAuthFailures).toEqual([]);
  });
});
