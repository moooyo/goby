import { expect, test, type Page } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const API_URL = (process.env.GOBY_API_URL || '').replace(/\/+$/, '');
const USERNAME = process.env.GOBY_E2E_USER || 'alice';
const PASSWORD = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const ADMIN_USER = process.env.GOBY_E2E_ADMIN_USER || USERNAME;
const ADMIN_PASS = process.env.GOBY_E2E_ADMIN_PASS || PASSWORD;
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'SyncDemo';
const EXTRA_LIB_PATH = process.env.GOBY_E2E_EXTRA_LIB_PATH || '';

interface ParsedRealtimeFrame {
  type: string;
  session_id?: number;
  library_id?: number;
  library_deleted?: boolean;
  item_id?: number;
  watched?: boolean;
  favorite?: boolean;
  reason?: string;
}

function attachEventsRecorder(page: Page): {
  frames: ParsedRealtimeFrame[];
  wsUrls: string[];
  pageErrors: string[];
} {
  const frames: ParsedRealtimeFrame[] = [];
  const wsUrls: string[] = [];
  const pageErrors: string[] = [];

  page.on('pageerror', (err) => {
    pageErrors.push(err.message);
  });

  page.on('websocket', (ws) => {
    if (!ws.url().includes('/api/v1/events')) {
      return;
    }
    wsUrls.push(ws.url());
    ws.on('framereceived', (ev) => {
      if (typeof ev.payload !== 'string') return;
      try {
        const parsed = JSON.parse(ev.payload) as ParsedRealtimeFrame;
        if (parsed && typeof parsed.type === 'string') {
          frames.push(parsed);
        }
      } catch {
        // Ignore non-JSON frames.
      }
    });
  });

  return { frames, wsUrls, pageErrors };
}

async function signIn(page: Page, username: string, password: string): Promise<number> {
  await page.goto(PLAYER_URL);
  const loginRespPromise = page.waitForResponse(
    (res) => res.url().includes('/api/v1/auth/login') && res.request().method() === 'POST',
  );
  await page.getByLabel('用户名', { exact: true }).fill(username);
  await page.getByLabel('密码', { exact: true }).fill(password);
  await page.getByRole('button', { name: '登录', exact: true }).click();
  const loginResp = await loginRespPromise;
  expect(loginResp.status()).toBe(200);
  const loginJson = (await loginResp.json()) as { session_id: number };
  await expect(page.getByRole('button', { name: '个人中心', exact: true }))
    .toHaveAttribute('data-tip', `${username} · 个人中心`);
  return loginJson.session_id;
}

async function adminLogin(apiUrl: string): Promise<string> {
  const resp = await fetch(`${apiUrl}/api/v1/auth/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify({
      username: ADMIN_USER,
      password: ADMIN_PASS,
      client_name: 'playwright-ws-e2e-admin',
      device_id: 'pw-ws-admin',
    }),
  });
  expect(resp.status).toBe(200);
  const body = (await resp.json()) as { access_token: string };
  return body.access_token;
}

test.describe('Dual-tab native /api/v1/events WebSocket real-time state sync E2E', () => {
  test('synchronizes playstate, catalog changes, and remote session revocation across isolated browser tabs without reload', async ({
    browser,
  }) => {
    // Use two completely isolated browser contexts (no shared localStorage or BroadcastChannel).
    const contextA = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    const contextB = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    const tabA = await contextA.newPage();
    const tabB = await contextB.newPage();

    const recA = attachEventsRecorder(tabA);
    const recB = attachEventsRecorder(tabB);

    try {
      // 1. Sign in both isolated tabs and verify both establish /api/v1/events WebSockets.
      const sessionIdA = await signIn(tabA, USERNAME, PASSWORD);
      const sessionIdB = await signIn(tabB, USERNAME, PASSWORD);
      expect(sessionIdA).not.toBe(sessionIdB);

      await expect
        .poll(() => recA.frames.some((f) => f.type === 'connected' && f.session_id === sessionIdA), {
          timeout: 10_000,
          message: 'Expected Tab A to receive WebSocket connected handshake',
        })
        .toBe(true);
      await expect
        .poll(() => recB.frames.some((f) => f.type === 'connected' && f.session_id === sessionIdB), {
          timeout: 10_000,
          message: 'Expected Tab B to receive WebSocket connected handshake',
        })
        .toBe(true);

      // 2. Open the same item detail page on both Tab A and Tab B.
      for (const tab of [tabA, tabB]) {
        await tab.getByRole('button', { name: '搜索', exact: true }).click();
        await tab.getByRole('searchbox', { name: '搜索媒体库' }).fill(EXPECTED_ITEM);
        const card = tab.getByRole('button', { name: EXPECTED_ITEM, exact: true });
        await expect(card).toBeVisible({ timeout: 15_000 });
        await card.click();
        await expect(tab.getByRole('heading', { name: EXPECTED_ITEM, exact: true })).toBeVisible();
      }

      // The fixture starts neither favorited nor watched.
      const favoriteButton = (tab: Page) => tab.locator('.detail-actions')
        .getByRole('button', { name: '收藏', exact: true });
      const watchedButton = (tab: Page) => tab.locator('.detail-actions')
        .getByRole('button', { name: '看过', exact: true });
      const tabBFavBtn = favoriteButton(tabB);
      const tabBWatchBtn = watchedButton(tabB);
      await expect(tabBFavBtn).toHaveAttribute('aria-pressed', 'false');
      await expect(tabBWatchBtn).toHaveAttribute('aria-pressed', 'false');

      // 3. Toggle Favorite & Watched on Tab A -> Tab B updates live via WebSocket WITHOUT reload.
      const tabAFavBtn = favoriteButton(tabA);
      const tabAWatchBtn = watchedButton(tabA);
      await tabAFavBtn.click();
      await expect(tabAFavBtn).toHaveAttribute('aria-pressed', 'true');
      await expect(tabBFavBtn).toHaveAttribute('aria-pressed', 'true', { timeout: 10_000 });

      await tabAWatchBtn.click();
      await expect(tabAWatchBtn).toHaveAttribute('aria-pressed', 'true');
      await expect(tabBWatchBtn).toHaveAttribute('aria-pressed', 'true', { timeout: 10_000 });

      expect(
        recB.frames.some(
          (f) => f.type === 'playstate_changed' && f.favorite === true && f.watched === true,
        ),
      ).toBe(true);

      // Reverse direction: unmark on Tab B -> Tab A updates live without reload.
      await tabBFavBtn.click();
      await expect(tabAFavBtn).toHaveAttribute('aria-pressed', 'false', { timeout: 10_000 });
      await tabBWatchBtn.click();
      await expect(tabAWatchBtn).toHaveAttribute('aria-pressed', 'false', { timeout: 10_000 });

      let catalogSyncVerified = false;
      let revocationVerified = false;

      if (API_URL) {
        const adminToken = await adminLogin(API_URL);

        // 4. Real-time catalog_changed sync (library creation & deletion reflected live in topnav).
        if (EXTRA_LIB_PATH) {
          const liveLibName = 'LiveSyncLib';
          const createRes = await fetch(`${API_URL}/admin/v1/libraries`, {
            method: 'POST',
            headers: {
              Authorization: `Bearer ${adminToken}`,
              'Content-Type': 'application/json',
              Accept: 'application/json',
            },
            body: JSON.stringify({
              name: liveLibName,
              kind: 'movie',
              storage_uri: EXTRA_LIB_PATH,
            }),
          });
          expect(createRes.status).toBe(201);
          const createdLib = (await createRes.json()) as { id: number };

          // The tabs stay on DetailPage: catalog_changed must refresh the main navigation live.
          const liveLibrary = (tab: Page) => tab.getByRole('navigation', { name: '主导航' })
            .getByRole('button', { name: liveLibName, exact: true });
          await expect(liveLibrary(tabB)).toBeVisible({ timeout: 10_000 });
          await expect(liveLibrary(tabA)).toBeVisible({ timeout: 10_000 });

          const delRes = await fetch(`${API_URL}/admin/v1/libraries/${createdLib.id}`, {
            method: 'DELETE',
            headers: { Authorization: `Bearer ${adminToken}` },
          });
          expect(delRes.status).toBe(204);

          await expect(liveLibrary(tabB)).toBeHidden({ timeout: 10_000 });
          await expect(liveLibrary(tabA)).toBeHidden({ timeout: 10_000 });
          expect(
            recB.frames.some(
              (f) =>
                f.type === 'catalog_changed' &&
                f.library_id === createdLib.id &&
                f.library_deleted === true,
            ),
          ).toBe(true);
          catalogSyncVerified = true;
        }

        // 5. Real-time remote session revocation: revoke ONLY Tab B's session via Admin API.
        // Tab B must immediately receive session_revoked, sign out to LoginPage, and show toast;
        // Tab A must stay signed in and unaffected.
        const revRes = await fetch(`${API_URL}/admin/v1/sessions/${sessionIdB}`, {
          method: 'DELETE',
          headers: { Authorization: `Bearer ${adminToken}` },
        });
        expect(revRes.status).toBe(204);

        await expect(tabB.getByRole('button', { name: '登录', exact: true })).toBeVisible({
          timeout: 10_000,
        });
        await expect(tabB.locator('.toast')).toContainText(/signed out/i);
        expect(
          recB.frames.some((f) => f.type === 'session_revoked' && f.session_id === sessionIdB),
        ).toBe(true);

        // Verify Tab A is still signed in and responsive.
        await expect(tabA.getByRole('button', { name: '个人中心', exact: true }))
          .toHaveAttribute('data-tip', `${USERNAME} · 个人中心`);
        await tabAFavBtn.click();
        await expect(tabAFavBtn).toHaveAttribute('aria-pressed', 'true', { timeout: 10_000 });
        await tabAFavBtn.click();
        await expect(tabAFavBtn).toHaveAttribute('aria-pressed', 'false', { timeout: 10_000 });
        revocationVerified = true;
      }

      console.log(
        `WS_REALTIME_E2E_METRICS ws_a=${recA.wsUrls.length} ws_b=${recB.wsUrls.length} ` +
          `frames_a=${recA.frames.length} frames_b=${recB.frames.length} ` +
          `catalog_sync=${catalogSyncVerified} revocation_sync=${revocationVerified} ` +
          `page_errors=${recA.pageErrors.length + recB.pageErrors.length}`,
      );

      expect(recA.wsUrls.length).toBeGreaterThanOrEqual(1);
      expect(recB.wsUrls.length).toBeGreaterThanOrEqual(1);
      expect(recA.pageErrors).toEqual([]);
      expect(recB.pageErrors).toEqual([]);
    } finally {
      await contextA.close();
      await contextB.close();
    }
  });
});
