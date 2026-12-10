import { expect, test } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const USERNAME = process.env.GOBY_E2E_USER || 'alice';
const PASSWORD = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const EXPECTED_LIBRARY = process.env.GOBY_E2E_LIBRARY || 'Movies';
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'Cosmos Demo';

test.describe('Goby Player clean-room native SPA', () => {
  test('authenticates via /api/v1, renders scanned library & item, plays /media/v1 CMAF stream, with zero /emby/ or /admin/v1 calls', async ({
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
        if (url.pathname.startsWith('/media/v1/') && res.status() === 200) {
          mediaV1OkResponses.push({ url: url.pathname, status: res.status() });
        }
      } catch {
        // Ignore non-HTTP URLs (e.g., blob: or data:).
      }
    });

    // 1. Navigate to standalone player and sign in via POST /api/v1/auth/login.
    await page.goto(PLAYER_URL);
    await expect(page.getByRole('heading', { name: 'Goby' })).toBeVisible();

    await page.getByPlaceholder('Enter username').fill(USERNAME);
    await page.getByPlaceholder('Enter password').fill(PASSWORD);

    const loginResponsePromise = page.waitForResponse(
      (res) => res.url().includes('/api/v1/auth/login') && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: /Sign In/i }).click();
    const loginResponse = await loginResponsePromise;
    expect(loginResponse.status()).toBe(200);
    const loginBody = (await loginResponse.json()) as { access_token?: string; blob_ticket?: string };
    expect(loginBody.access_token).toBeTruthy();
    expect(loginBody.blob_ticket).toBeUndefined();

    await expect(page.locator('.user-pill')).toHaveText(USERNAME);

    // 2. Verify Home page renders Movies view and scanned item Cosmos Demo
    // (retry reload briefly in case the initial background scan job is still completing).
    await expect(async () => {
      const moviesTile = page.locator('.library-tile', { hasText: EXPECTED_LIBRARY });
      const itemCard = page.locator('.media-card__hit', { hasText: EXPECTED_ITEM }).first();
      if ((await moviesTile.count()) === 0 || (await itemCard.count()) === 0) {
        await page.reload({ waitUntil: 'networkidle' });
      }
      await expect(moviesTile).toBeVisible();
      await expect(itemCard).toBeVisible();
    }).toPass({ timeout: 30_000, intervals: [1000, 2000, 3000] });

    // 3. Navigate to item detail page.
    await page.locator('.media-card__hit', { hasText: EXPECTED_ITEM }).first().click();
    await expect(page.getByRole('heading', { name: EXPECTED_ITEM })).toBeVisible();

    // 4. Click Play and verify <video> mounts and requests /media/v1/ CMAF stream with HTTP 200.
    const playbackSessionPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/api/v1/playback/sessions') && res.request().method() === 'POST',
    );
    await page.locator('.detail-actions button.btn--primary').click();

    const playbackSessionRes = await playbackSessionPromise;
    expect(playbackSessionRes.status()).toBe(200);

    const video = page.locator('video');
    await expect(video).toBeVisible();

    await expect
      .poll(() => mediaV1OkResponses.length, {
        timeout: 20_000,
        message: 'Expected at least one HTTP 200 response from /media/v1/ CMAF stream',
      })
      .toBeGreaterThan(0);

    // 5. Assert strictly ZERO requests ever hit /emby/ or /admin/v1, and ZERO blob 401/403s.
    expect(forbiddenRequests).toEqual([]);
    expect(blobAuthFailures).toEqual([]);
  });
});
