import { expect, test } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const USERNAME = process.env.GOBY_E2E_USER || 'alice';
const PASSWORD = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'Cosmos Demo';

interface CmafReq {
  pathname: string;
  isVideo: boolean;
  isAudio: boolean;
}

function classifyCmafPath(pathname: string): CmafReq | null {
  if (!pathname.startsWith('/media/v1/assets/')) return null;
  if (!pathname.endsWith('/init.mp4') && !pathname.endsWith('.m4s')) return null;
  const isAudio = pathname.includes('/audio/') || pathname.includes('/remux/audio-');
  const isVideo = !isAudio && (pathname.includes('/transcode/') || pathname.includes('/remux/video/'));
  if (!isVideo && !isAudio) return null;
  return { pathname, isVideo, isAudio };
}

test.describe('Unified Standard Chunked CMAF MSE player E2E (zero hls.js, ABR & multi-audio hot-switch)', () => {
  test('plays standard CMAF /init.mp4 + /seg/{index}.m4s with zero .m3u8 requests, scrubs cleanly, and hot-switches ABR video & audio without renegotiation', async ({
    page,
  }) => {
    const pageErrors: string[] = [];
    const hlsPlaylistRequests: string[] = [];
    const legacyStreamRequests: string[] = [];
    const cmafRequests: CmafReq[] = [];
    let sessionPostCount = 0;
    let cmafErrorStatuses = 0;

    page.on('pageerror', (err) => {
      pageErrors.push(err.message);
    });

    page.on('request', (req) => {
      try {
        const u = new URL(req.url());
        if (u.pathname.endsWith('.m3u8')) {
          hlsPlaylistRequests.push(u.pathname);
        }
        if (/^\/media\/v1\/assets\/\d+\/stream$/.test(u.pathname)) {
          legacyStreamRequests.push(u.pathname);
        }
        if (u.pathname.includes('/api/v1/playback/sessions') && req.method() === 'POST') {
          sessionPostCount += 1;
        }
        const classified = classifyCmafPath(u.pathname);
        if (classified) {
          cmafRequests.push(classified);
        }
      } catch {
        // Ignore non-HTTP URLs.
      }
    });

    page.on('response', (res) => {
      try {
        const u = new URL(res.url());
        if (classifyCmafPath(u.pathname) && res.status() >= 400) {
          cmafErrorStatuses += 1;
        }
      } catch {
        // Ignore non-HTTP URLs.
      }
    });

    // 1. Sign in and open scanned dual-audio item.
    await page.goto(PLAYER_URL);
    await page.getByPlaceholder('Enter username').fill(USERNAME);
    await page.getByPlaceholder('Enter password').fill(PASSWORD);
    await page.getByRole('button', { name: /Sign In/i }).click();
    await expect(page.locator('.user-pill')).toHaveText(USERNAME);

    await expect(async () => {
      const card = page.locator('.media-card__hit', { hasText: EXPECTED_ITEM }).first();
      if ((await card.count()) === 0) {
        await page.reload({ waitUntil: 'networkidle' });
      }
      await expect(card).toBeVisible();
    }).toPass({ timeout: 30_000, intervals: [500, 1000] });

    await page.locator('.media-card__hit', { hasText: EXPECTED_ITEM }).first().click();
    await expect(page.getByRole('heading', { name: EXPECTED_ITEM })).toBeVisible();

    // 2. Start playback and confirm standard CMAF MSE decode (zero .m3u8, zero legacy /stream).
    await page.locator('.detail-actions button.btn--primary').click();

    await page.waitForFunction(
      () => {
        const v = document.querySelector('video');
        return Boolean(v && v.readyState >= 2 && v.videoWidth > 0 && !v.error);
      },
      { timeout: 15_000 },
    );

    expect(sessionPostCount).toBe(1);
    expect(hlsPlaylistRequests).toEqual([]);
    expect(legacyStreamRequests).toEqual([]);
    const initialVideoReqs = cmafRequests.filter((r) => r.isVideo);
    expect(initialVideoReqs.length).toBeGreaterThanOrEqual(2); // init.mp4 + >=1 segment

    // Confirm real playback advances currentTime smoothly.
    const t0 = await page.evaluate(() => document.querySelector('video')?.currentTime ?? 0);
    await page.waitForTimeout(700);
    const t1 = await page.evaluate(() => document.querySelector('video')?.currentTime ?? 0);
    expect(t1).toBeGreaterThan(t0);

    // 3. Zero-renegotiation ABR video quality hot-switch via UI dropdown.
    const qualitySelect = page.locator('select[aria-label="Video quality"]');
    await expect(qualitySelect).toBeVisible();
    const qualityValues = await qualitySelect
      .locator('option')
      .evaluateAll((opts) => opts.map((o) => (o as HTMLOptionElement).value));
    const lowerVariant = qualityValues.find((v) => v !== 'auto' && v.includes('480'));
    expect(lowerVariant).toBeTruthy();

    const videoCountBeforeAbr = cmafRequests.filter((r) => r.isVideo).length;
    await qualitySelect.selectOption(lowerVariant!);

    await expect
      .poll(() => cmafRequests.filter((r) => r.isVideo).length, {
        timeout: 10_000,
        message: 'Expected native MSE player to fetch new CMAF video variant init+segments on manual ABR switch',
      })
      .toBeGreaterThan(videoCountBeforeAbr);

    await page.waitForFunction(
      () => {
        const v = document.querySelector('video');
        return Boolean(v && v.readyState >= 2 && v.videoHeight > 0 && !v.error);
      },
      { timeout: 10_000 },
    );
    expect(sessionPostCount).toBe(1);

    // 4. Zero-renegotiation multi-audio track hot-switch via UI dropdown.
    const audioSelect = page.locator('select[aria-label="Audio track"]');
    await expect(audioSelect).toBeVisible();
    const audioOptionValues = await audioSelect
      .locator('option')
      .evaluateAll((opts) => opts.map((o) => (o as HTMLOptionElement).value));
    expect(audioOptionValues.length).toBeGreaterThanOrEqual(2);
    const curAudioVal = await audioSelect.inputValue();
    const nextAudioVal = audioOptionValues.find((v) => v !== curAudioVal)!;

    const audioCountBeforeSwitch = cmafRequests.filter((r) => r.isAudio).length;
    await audioSelect.selectOption(nextAudioVal);

    await expect
      .poll(() => cmafRequests.filter((r) => r.isAudio).length, {
        timeout: 10_000,
        message: 'Expected native MSE player to hot-switch audio track via standard CMAF audio URLs',
      })
      .toBeGreaterThan(audioCountBeforeSwitch);

    await page.waitForFunction(
      () => {
        const v = document.querySelector('video');
        return Boolean(v && v.readyState >= 2 && !v.error);
      },
      { timeout: 10_000 },
    );
    expect(sessionPostCount).toBe(1);

    // 5. Seek forward via +10s button and verify zero errors.
    const reqsBeforeSeek = cmafRequests.length;
    await page.getByRole('button', { name: '+10s' }).click();
    await expect
      .poll(() => cmafRequests.length, { timeout: 10_000 })
      .toBeGreaterThan(reqsBeforeSeek);

    await page.waitForFunction(
      () => {
        const v = document.querySelector('video');
        return Boolean(v && !v.seeking && v.readyState >= 2 && v.currentTime >= 8 && !v.error);
      },
      { timeout: 10_000 },
    );

    const finalState = await page.evaluate(() => {
      const v = document.querySelector('video');
      return {
        currentTime: v?.currentTime ?? 0,
        width: v?.videoWidth ?? 0,
        height: v?.videoHeight ?? 0,
        error: v?.error?.message ?? null,
      };
    });

    console.log(
      `NATIVE_MSE_E2E_METRICS sessions=${sessionPostCount} cmaf_reqs=${cmafRequests.length} ` +
        `hls_m3u8=${hlsPlaylistRequests.length} final_res=${finalState.width}x${finalState.height} ` +
        `final_time=${finalState.currentTime.toFixed(2)}s page_errors=${pageErrors.length}`,
    );

    expect(finalState.error).toBeNull();
    expect(hlsPlaylistRequests).toEqual([]);
    expect(legacyStreamRequests).toEqual([]);
    expect(cmafErrorStatuses).toBe(0);
    expect(pageErrors).toEqual([]);
    expect(sessionPostCount).toBe(1);
  });
});
