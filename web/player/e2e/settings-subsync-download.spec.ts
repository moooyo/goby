import { expect, test, type Page } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const ADMIN_USER = process.env.GOBY_E2E_ADMIN_USER || 'alice';
const ADMIN_PASS = process.env.GOBY_E2E_ADMIN_PASS || 'alice-e2e-pass';
const STANDARD_USER = process.env.GOBY_E2E_STD_USER || 'bob';
const STANDARD_PASS = process.env.GOBY_E2E_STD_PASS || 'bob-e2e-pass';
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'CurateDemo';

async function signIn(page: Page, username: string, password: string): Promise<string> {
  await page.goto(PLAYER_URL);
  const loginRespPromise = page.waitForResponse(
    (res) => res.url().includes('/api/v1/auth/login') && res.request().method() === 'POST',
  );
  await page.getByLabel('用户名', { exact: true }).fill(username);
  await page.getByLabel('密码', { exact: true }).fill(password);
  await page.getByRole('button', { name: '登录', exact: true }).click();
  const resp = await loginRespPromise;
  expect(resp.status()).toBe(200);
  const body = (await resp.json()) as { access_token: string };
  await expect(page.getByRole('button', { name: '个人中心', exact: true }))
    .toHaveAttribute('data-tip', `${username} · 个人中心`);
  return body.access_token;
}

async function openItem(page: Page) {
  await page.getByRole('button', { name: '搜索', exact: true }).click();
  await page.getByRole('searchbox', { name: '搜索媒体库' }).fill(EXPECTED_ITEM);
  const card = page.getByRole('button', { name: EXPECTED_ITEM, exact: true });
  await expect(card).toBeVisible({ timeout: 15_000 });
  await card.click();
  await expect(page.getByRole('heading', { name: EXPECTED_ITEM, exact: true })).toBeVisible();
}

test.describe('Settings, Subtitle Sync, Authorized Download & Admin-Only Curation E2E', () => {
  test('verifies preferences, remote device sign-out, admin-only markers/subtitles, subtitle sync, and allow_download isolation', async ({
    browser,
  }) => {
    const adminCtx = await browser.newContext({
      viewport: { width: 1440, height: 900 },
      acceptDownloads: true,
    });
    const secondDeviceCtx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    const stdUserCtx = await browser.newContext({ viewport: { width: 1440, height: 900 } });

    const adminPage = await adminCtx.newPage();
    const secondPage = await secondDeviceCtx.newPage();
    const bobPage = await stdUserCtx.newPage();

    const pageErrors: string[] = [];
    for (const p of [adminPage, secondPage, bobPage]) {
      p.on('pageerror', (err) => pageErrors.push(err.message));
    }

    try {
      // 1. Sign in Alice (admin, allow_download=true) on two isolated browser contexts.
      await signIn(adminPage, ADMIN_USER, ADMIN_PASS);
      await signIn(secondPage, ADMIN_USER, ADMIN_PASS);

      // Wait briefly for second tab WebSocket to establish.
      await secondPage.waitForTimeout(400);

      // 2. Open Settings page on Alice Tab 1, save preferences, reload, and confirm persistence.
      await adminPage.getByRole('button', { name: '个人中心', exact: true }).click();
      await expect(adminPage.getByRole('heading', { name: ADMIN_USER, level: 1, exact: true })).toBeVisible();
      await expect(adminPage.getByRole('heading', { name: '播放', exact: true })).toBeVisible();

      const parallelBuffering = adminPage.getByRole('combobox', { name: '并行视频缓冲', exact: true });
      const defaultSubtitle = adminPage.getByRole('combobox', { name: '默认字幕', exact: true });
      const autoSkipIntro = adminPage.getByRole('switch', { name: '自动跳过片头', exact: true });
      const savePreferences = adminPage.getByRole('button', { name: '保存偏好', exact: true });
      await parallelBuffering.selectOption('3');
      await defaultSubtitle.selectOption('zho');
      if (!(await autoSkipIntro.isChecked())) await autoSkipIntro.click();
      await savePreferences.click();
      await expect(adminPage.locator('.toast')).toHaveText('已保存偏好。');

      await adminPage.reload();
      await expect(parallelBuffering).toHaveValue('3');
      await expect(defaultSubtitle).toHaveValue('zho');
      await expect(autoSkipIntro).toBeChecked();

      // 3. Kick the second device from the active devices list and verify it signs out via WebSocket.
      await expect(adminPage.getByRole('heading', { name: '已登录设备', exact: true })).toBeVisible();
      const signOutDeviceBtn = adminPage.getByRole('button', { name: '退出此设备', exact: true }).first();
      await expect(signOutDeviceBtn).toBeVisible({ timeout: 10_000 });
      await signOutDeviceBtn.click();
      await expect(adminPage.locator('.toast')).toHaveText('已让该设备退出登录。');

      await expect(secondPage.getByRole('button', { name: '登录', exact: true })).toBeVisible({
        timeout: 10_000,
      });

      // Reset auto-skip intro off before playback test so we stay in full manual control.
      await autoSkipIntro.click();
      await expect(autoSkipIntro).not.toBeChecked();
      await savePreferences.click();
      await expect(adminPage.locator('.toast')).toHaveText('已保存偏好。');

      // 4. Open CurateDemo detail page as Admin: test Admin-only manual marker + external .vtt upload + Download.
      await openItem(adminPage);
      const adminDetailPanels = adminPage.getByRole('navigation', { name: '页面分页' });
      await adminDetailPanels.getByRole('button', { name: '管理工具', exact: true }).click();
      const adminTools = adminPage.getByTestId('admin-media-tools');
      await expect(adminTools).toBeVisible();

      // Save manual intro marker (00:02 - 00:08).
      await adminTools.getByLabel('Marker kind').selectOption('intro');
      await adminTools.getByLabel('Marker start time').fill('00:02');
      await adminTools.getByLabel('Marker end time').fill('00:08');
      await adminTools.getByLabel('Marker label').fill('Manual OP');
      await adminTools.getByRole('button', { name: /Save Manual Marker/i }).click();
      await expect(adminTools.locator('.admin-marker-item')).toContainText(/INTRO/i);
      await expect(adminTools.locator('.admin-marker-item')).toContainText(/manual/i);

      // Upload external WebVTT subtitle file via UI.
      const vttContent = [
        'WEBVTT',
        '',
        '00:00:00.500 --> 00:00:09.000',
        'Uploaded Chinese Subtitle Line',
        '',
      ].join('\n');
      await adminTools.getByLabel('Subtitle file').setInputFiles({
        name: 'demo.vtt',
        mimeType: 'text/vtt',
        buffer: Buffer.from(vttContent, 'utf-8'),
      });
      await adminTools.getByLabel('Subtitle language').fill('zho');
      await adminTools.getByLabel('Subtitle title').fill('Chinese Uploaded');
      await adminTools.getByLabel('Set as default subtitle track').check();
      await adminTools.getByRole('button', { name: /Upload Subtitle/i }).click();
      await expect(adminPage.locator('.toast')).toContainText(/External subtitle uploaded/i);
      await adminDetailPanels.getByRole('button', { name: '媒体信息', exact: true }).click();
      await expect(adminPage.getByRole('heading', { name: '媒体信息', exact: true })).toBeVisible();
      await expect(adminPage.getByText('Chinese Uploaded · VTT', { exact: true })).toBeVisible();
      await adminDetailPanels.getByRole('button', { name: '概览', exact: true }).click();

      // 5. Authorized original file download (allow_download=true for admin Alice).
      const downloadBtn = adminPage.getByRole('button', { name: /^下载原文件/ });
      await expect(downloadBtn).toBeVisible();
      const [download] = await Promise.all([
        adminPage.waitForEvent('download'),
        downloadBtn.click(),
      ]);
      expect(download.suggestedFilename()).toContain(EXPECTED_ITEM);
      const dlStream = await download.createReadStream();
      let dlBytes = 0;
      if (dlStream) {
        for await (const chunk of dlStream) {
          dlBytes += (chunk as Buffer).length;
        }
      }
      expect(dlBytes).toBeGreaterThan(1024);

      // 6. Standard user Bob (role=user, allow_download=false) sees NO Admin Tools and NO Download button,
      // and direct calls to admin curation / download APIs return 403 Forbidden!
      const bobToken = await signIn(bobPage, STANDARD_USER, STANDARD_PASS);
      await openItem(bobPage);
      await expect(bobPage.getByRole('button', { name: '管理工具', exact: true })).toHaveCount(0);
      await expect(bobPage.getByTestId('admin-media-tools')).toHaveCount(0);
      await expect(bobPage.getByRole('button', { name: /^下载原文件/ })).toHaveCount(0);

      const itemIdMatch = bobPage.url().match(/#\/item\/(\d+)/);
      expect(itemIdMatch).toBeTruthy();
      const itemId = itemIdMatch![1]!;

      const forbiddenStatuses = await bobPage.evaluate(
        async ({ id, tok }) => {
          const h = { Authorization: `Bearer ${tok}`, 'Content-Type': 'application/json' };
          const r1 = await fetch(`/api/v1/items/${id}/download`, { headers: h });
          const r2 = await fetch(`/api/v1/items/${id}/markers`, {
            method: 'PUT',
            headers: h,
            body: JSON.stringify({ kind: 'intro', start_ms: 1000, end_ms: 5000 }),
          });
          const r3 = await fetch(`/api/v1/items/${id}/subtitles`, {
            method: 'POST',
            headers: h,
            body: JSON.stringify({ codec: 'vtt', content_base64: btoa('WEBVTT\n\n') }),
          });
          return [r1.status, r2.status, r3.status];
        },
        { id: itemId, tok: bobToken },
      );
      expect(forbiddenStatuses).toEqual([403, 403, 403]);

      // 7. Start playback on Alice and verify uploaded .vtt subtitle + Sync popover (+500ms & ] hotkey) with ZERO renegotiation.
      let sessionPostCount = 0;
      adminPage.on('request', (req) => {
        if (req.url().includes('/api/v1/playback/sessions') && req.method() === 'POST') {
          sessionPostCount += 1;
        }
      });

      await adminPage.getByRole('button', { name: /^(继续)?播放$/ }).click();
      await adminPage.waitForFunction(
        () => {
          const v = document.querySelector('video');
          return Boolean(v && v.readyState >= 1 && !v.error);
        },
        undefined,
        { timeout: 15_000 },
      );

      const syncTrigger = adminPage.getByRole('button', { name: 'Subtitle timing and style', exact: true });
      await expect(syncTrigger).toBeVisible({ timeout: 10_000 });
      await syncTrigger.click();

      const popover = adminPage.getByRole('dialog', { name: 'Subtitle timing and style controls', exact: true });
      await expect(popover).toBeVisible();
      await popover.getByRole('button', { name: '+500ms', exact: true }).click();
      await expect(syncTrigger).toHaveText('+500ms');

      // The ']' hotkey nudges timing by +100ms without dismissing the popover.
      await adminPage.keyboard.press(']');
      await expect(syncTrigger).toHaveText('+600ms');

      // Reset to 0ms.
      await popover.getByRole('button', { name: '0ms', exact: true }).click();
      await expect(syncTrigger).toHaveText('同步');

      expect(sessionPostCount).toBe(1);
      expect(pageErrors).toEqual([]);

      console.log(
        `SETTINGS_SUBSYNC_DOWNLOAD_E2E_METRICS sessions=${sessionPostCount} dl_bytes=${dlBytes} ` +
          `bob_403=${forbiddenStatuses.join('/')} page_errors=${pageErrors.length}`,
      );
    } finally {
      await adminCtx.close();
      await secondDeviceCtx.close();
      await stdUserCtx.close();
    }
  });
});
