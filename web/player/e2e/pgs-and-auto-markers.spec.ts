import { expect, test } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const USERNAME = process.env.GOBY_E2E_USER || 'alice';
const PASSWORD = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'MarkerDemo';

test.describe('Browser-side PGS zero-transcode Canvas rendering & automatic Skip Intro/Credits E2E', () => {
  test('renders PGS .sup bitmap pixels on Canvas with zero renegotiation and skips auto-detected Intro via UI button', async ({
    page,
  }) => {
    const pageErrors: string[] = [];
    let sessionPostCount = 0;
    let supBlobFetchCount = 0;

    page.on('pageerror', (err) => {
      pageErrors.push(err.message);
    });

    page.on('request', (req) => {
      try {
        const u = new URL(req.url());
        if (u.pathname.includes('/api/v1/playback/sessions') && req.method() === 'POST') {
          sessionPostCount += 1;
        }
      } catch {
        // Ignore non-HTTP URLs.
      }
    });

    // 1. Sign in and open the scanned 4-minute episode with sidecar PGS .sup subtitle.
    await page.goto(PLAYER_URL);
    await page.getByLabel('用户名', { exact: true }).fill(USERNAME);
    await page.getByLabel('密码', { exact: true }).fill(PASSWORD);
    await page.getByRole('button', { name: '登录', exact: true }).click();
    await expect(page.getByRole('button', { name: '个人中心', exact: true }))
      .toHaveAttribute('data-tip', `${USERNAME} · 个人中心`);

    await page.getByRole('button', { name: '搜索', exact: true }).click();
    await page.getByRole('searchbox', { name: '搜索媒体库' }).fill(EXPECTED_ITEM);
    const card = page.getByRole('button', { name: EXPECTED_ITEM, exact: true });
    await expect(async () => {
      if ((await card.count()) === 0) await page.reload();
      await expect(card).toBeVisible();
    }).toPass({ timeout: 30_000, intervals: [500, 1000] });
    await card.click();
    await expect(page.getByRole('heading', { name: EXPECTED_ITEM, exact: true })).toBeVisible();

    // 2. Start playback and verify session returns auto-detected Intro/Credits + signed PGS .sup track.
    const sessionRespPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/api/v1/playback/sessions') && res.request().method() === 'POST',
    );
    await page.getByRole('button', { name: /^(继续)?播放$/ }).click();
    const sessResp = await sessionRespPromise;
    expect(sessResp.status()).toBe(200);
    const sessJson = (await sessResp.json()) as {
      subtitle_delivery: string;
      subtitle_tracks: Array<{ index: number; codec: string; url?: string; manifest_url?: string }>;
      markers?: Array<{ kind: string; start_ms: number; end_ms: number; source?: string }>;
    };

    expect(sessJson.subtitle_delivery).not.toBe('burn_in');
    const pgsTrack = sessJson.subtitle_tracks.find((t) => t.codec === 'pgs');
    expect(pgsTrack).toBeTruthy();
    expect(pgsTrack?.url || pgsTrack?.manifest_url).toBeTruthy();
    const introMarker = (sessJson.markers ?? []).find((m) => m.kind === 'intro');
    const creditsMarker = (sessJson.markers ?? []).find((m) => m.kind === 'credits');
    expect(introMarker).toBeTruthy();
    expect(creditsMarker).toBeTruthy();
    expect(introMarker?.source).toBe('auto_detect');

    page.on('response', (res) => {
      if (res.status() !== 200) return;
      if (
        (pgsTrack?.url && res.url().includes(pgsTrack.url)) ||
        (pgsTrack?.manifest_url && res.url().includes(pgsTrack.manifest_url)) ||
        res.url().includes('/pgs/0.sup')
      ) {
        supBlobFetchCount += 1;
      }
    });

    await page.waitForFunction(
      () => {
        const v = document.querySelector('video');
        return Boolean(v && v.readyState >= 2 && v.videoWidth > 0 && !v.error);
      },
      { timeout: 15_000 },
    );

    // 3. Select the PGS subtitle track via UI dropdown — must render client-side with ZERO renegotiation.
    const subSelect = page.locator('select[aria-label="Subtitle track"]');
    await expect(subSelect).toBeVisible();
    await subSelect.selectOption(String(pgsTrack!.index));

    await expect
      .poll(() => supBlobFetchCount, {
        timeout: 10_000,
        message: 'Expected browser to fetch signed PGS .sup blob directly',
      })
      .toBeGreaterThanOrEqual(1);

    // Confirm real opaque PGS bitmap pixels are drawn onto the PGS overlay canvas (2nd canvas).
    const opaquePixels = await expect
      .poll(
        async () =>
          page.evaluate(() => {
            const pgsCanvas = document.querySelector(
              'canvas.player-ass-canvas[data-subtitle-layer="bitmap"]',
            ) as HTMLCanvasElement | null;
            if (!pgsCanvas || pgsCanvas.width === 0 || pgsCanvas.height === 0) return 0;
            const ctx = pgsCanvas.getContext('2d');
            if (!ctx) return 0;
            const data = ctx.getImageData(0, 0, pgsCanvas.width, pgsCanvas.height).data;
            let count = 0;
            for (let i = 3; i < data.length; i += 4) {
              if (data[i]! > 128) count += 1;
            }
            return count;
          }),
        {
          timeout: 10_000,
          message: 'Expected PgsCanvasRenderer to draw opaque RGBA bitmap pixels onto the PGS overlay canvas',
        },
      )
      .toBeGreaterThan(200)
      .then(() =>
        page.evaluate(() => {
          const pgsCanvas = document.querySelector(
            'canvas.player-ass-canvas[data-subtitle-layer="bitmap"]',
          ) as HTMLCanvasElement;
          const ctx = pgsCanvas.getContext('2d')!;
          const data = ctx.getImageData(0, 0, pgsCanvas.width, pgsCanvas.height).data;
          let count = 0;
          for (let i = 3; i < data.length; i += 4) {
            if (data[i]! > 128) count += 1;
          }
          return count;
        }),
      );

    // Selecting PGS must NOT renegotiate a new playback session (zero server burn-in).
    expect(sessionPostCount).toBe(1);

    // 4. Seek into the auto-detected Intro interval and verify the Skip Intro button appears & works.
    const targetIntroSec = (introMarker!.start_ms + 8_000) / 1000;
    await page.evaluate((sec) => {
      const v = document.querySelector('video');
      if (v) v.currentTime = sec;
    }, targetIntroSec);

    const skipBtn = page.locator('button.skip-marker-btn');
    await expect(skipBtn).toBeVisible({ timeout: 15_000 });
    await expect(skipBtn).toContainText(/Skip Intro/i);

    await skipBtn.click();

    const expectedEndSec = introMarker!.end_ms / 1000;
    await page.waitForFunction(
      (minSec) => {
        const v = document.querySelector('video');
        return Boolean(v && !v.seeking && v.readyState >= 2 && v.currentTime >= minSec && !v.error);
      },
      expectedEndSec - 2.0,
      { timeout: 15_000 },
    );

    // After skipping past Intro, Skip Intro button hides cleanly and zero errors occurred.
    await expect(skipBtn).toBeHidden({ timeout: 5_000 });

    const finalTime = await page.evaluate(() => document.querySelector('video')?.currentTime ?? 0);
    console.log(
      `PGS_AND_MARKERS_E2E_METRICS sessions=${sessionPostCount} pgs_opaque_px=${opaquePixels} ` +
        `intro=[${introMarker!.start_ms}..${introMarker!.end_ms}]ms credits=[${creditsMarker!.start_ms}..${creditsMarker!.end_ms}]ms ` +
        `post_skip_time=${finalTime.toFixed(2)}s page_errors=${pageErrors.length}`,
    );

    expect(sessionPostCount).toBe(1);
    expect(pageErrors).toEqual([]);
  });
});
