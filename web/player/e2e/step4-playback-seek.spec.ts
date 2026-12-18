import { expect, test } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const USERNAME = process.env.GOBY_E2E_USER || 'alice';
const PASSWORD = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'Cosmos Demo';
const ITEM_DURATION_SEC = Number(process.env.GOBY_E2E_DURATION_SEC || '60');

interface SbAppendRecord {
  kind: 'video' | 'audio';
  bytes: number;
  tsOffset: number;
}

test.describe('Step 4 progressive CMAF playback and drag-release seek acceptance', () => {
  test('renders 250ms first chunk with zero timestampOffset drift, zero 409/5xx, BIF prefetch, and 5 drag-release seeks', async ({
    page,
  }) => {
    await page.addInitScript(() => {
      const records: SbAppendRecord[] = [];
      (window as unknown as { __gobySbAppends?: SbAppendRecord[] }).__gobySbAppends = records;
      const origAdd = MediaSource.prototype.addSourceBuffer;
      MediaSource.prototype.addSourceBuffer = function (mime: string) {
        const sb = origAdd.call(this, mime);
        const origAppend = sb.appendBuffer.bind(sb);
        const kind: 'video' | 'audio' = mime.startsWith('audio') ? 'audio' : 'video';
        sb.appendBuffer = function (data: BufferSource) {
          const bytes =
            'byteLength' in data ? data.byteLength : (data as ArrayBufferView).byteLength;
          records.push({ kind, bytes, tsOffset: sb.timestampOffset });
          return origAppend(data);
        };
        return sb;
      };
    });

    let bifFetchedCount = 0;
    let conflict409Count = 0;
    let server5xxCount = 0;

    page.on('request', (req) => {
      if (req.url().includes('trickplay.bif')) {
        bifFetchedCount += 1;
      }
    });
    page.on('response', (res) => {
      if (res.url().includes('/media/v1/')) {
        if (res.status() === 409) conflict409Count += 1;
        if (res.status() >= 500) server5xxCount += 1;
      }
    });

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

    const sessionRespPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/api/v1/playback/sessions') && res.request().method() === 'POST',
    );
    const tPlayStart = Date.now();
    await page.getByRole('button', { name: /^(继续)?播放$/ }).click();
    const sessResp = await sessionRespPromise;
    expect(sessResp.status()).toBe(200);
    const sessJson = (await sessResp.json()) as { tier: string; stream_url: string };

    await page.waitForFunction(
      () => {
        const v = document.querySelector('video');
        return Boolean(v && v.readyState >= 2 && v.videoWidth > 0 && !v.error);
      },
      { timeout: 15_000 },
    );
    const ttffMS = Date.now() - tPlayStart;

    // Allow post-loadeddata idle BIF prefetch timer (250ms) to fire.
    await page.waitForTimeout(450);

    const postStartState = await page.evaluate(() => {
      const v = document.querySelector('video');
      if (v) {
        (window as unknown as { __gobySeekingDuringDrag?: number }).__gobySeekingDuringDrag = 0;
        (window as unknown as { __gobyInDrag?: boolean }).__gobyInDrag = false;
        v.addEventListener('seeking', () => {
          const w = window as unknown as {
            __gobyInDrag?: boolean;
            __gobySeekingDuringDrag?: number;
          };
          if (w.__gobyInDrag) {
            w.__gobySeekingDuringDrag = (w.__gobySeekingDuringDrag || 0) + 1;
          }
        });
      }
      return v
        ? {
            currentTime: v.currentTime,
            duration: v.duration,
            width: v.videoWidth,
            height: v.videoHeight,
            readyState: v.readyState,
          }
        : null;
    });
    expect(postStartState).not.toBeNull();
    expect(postStartState!.width).toBeGreaterThan(0);

    const effectiveDurSec =
      Number.isFinite(postStartState!.duration) && postStartState!.duration > 5
        ? postStartState!.duration
        : ITEM_DURATION_SEC;

    const slider = page.locator('input[type="range"][aria-label="Seek position"]');
    await expect(slider).toBeVisible();
    const box = await slider.boundingBox();
    expect(box).not.toBeNull();

    const targetRatios = [0.75, 0.25, 0.8, 0.4, 0.6];
    const seekLatencies: number[] = [];
    let sawScrubPreview = false;

    for (const ratio of targetRatios) {
      const startX = box!.x + box!.width * 0.15;
      const endX = box!.x + box!.width * ratio;
      const y = box!.y + box!.height / 2;

      await page.mouse.move(startX, y);
      await page.mouse.down();
      await page.evaluate(() => {
        (window as unknown as { __gobyInDrag?: boolean }).__gobyInDrag = true;
      });
      for (let step = 1; step <= 5; step++) {
        const x = startX + ((endX - startX) * step) / 5;
        await page.mouse.move(x, y);
        await page.waitForTimeout(15);
      }
      if (await page.locator('[data-testid="scrub-preview"]').isVisible()) {
        sawScrubPreview = true;
      }
      await page.evaluate(() => {
        (window as unknown as { __gobyInDrag?: boolean }).__gobyInDrag = false;
      });

      const targetSec = effectiveDurSec * ratio;
      const tRelease = Date.now();
      await page.mouse.up();

      await page.waitForFunction(
        (target) => {
          const v = document.querySelector('video');
          return Boolean(
            v &&
              !v.seeking &&
              v.readyState >= 2 &&
              Math.abs(v.currentTime - target) < 4.5 &&
              !v.error,
          );
        },
        targetSec,
        { timeout: 10_000 },
      );
      seekLatencies.push(Date.now() - tRelease);
    }

    const telemetry = await page.evaluate(() => {
      const w = window as unknown as {
        __gobySeekingDuringDrag?: number;
        __gobySbAppends?: SbAppendRecord[];
      };
      const appends = w.__gobySbAppends || [];
      const videoMediaAppends = appends.filter((a) => a.kind === 'video' && a.bytes > 2048);
      const maxAbsTsOffset = appends.reduce((acc, a) => Math.max(acc, Math.abs(a.tsOffset)), 0);
      return {
        seekingDuringDrag: w.__gobySeekingDuringDrag || 0,
        videoChunkAppends: videoMediaAppends.length,
        firstVideoChunkBytes: videoMediaAppends[0]?.bytes ?? 0,
        maxAbsTsOffset,
      };
    });

    const sorted = [...seekLatencies].sort((a, b) => a - b);
    const p50 = sorted[Math.floor((sorted.length - 1) * 0.5)];
    const max = sorted[sorted.length - 1];
    const mean = seekLatencies.reduce((a, b) => a + b, 0) / seekLatencies.length;

    console.log(
      `BROWSER_E2E_METRICS tier=${sessJson.tier} resolution=${postStartState!.width}x${postStartState!.height} ` +
        `cold_TTFF=${ttffMS}ms seek_p50=${p50}ms seek_mean=${mean.toFixed(1)}ms seek_max=${max}ms ` +
        `all_seeks=[${seekLatencies.join(',')}]ms seeking_during_drag=${telemetry.seekingDuringDrag} ` +
        `video_chunks=${telemetry.videoChunkAppends} first_chunk_bytes=${telemetry.firstVideoChunkBytes} ` +
        `max_abs_ts_offset=${telemetry.maxAbsTsOffset.toFixed(3)}s ` +
        `conflicts_409=${conflict409Count} errors_5xx=${server5xxCount} ` +
        `bif_prefetched=${bifFetchedCount} saw_scrub_preview=${sawScrubPreview}`,
    );

    expect(conflict409Count).toBe(0);
    expect(server5xxCount).toBe(0);
    expect(telemetry.seekingDuringDrag).toBe(0);
    expect(bifFetchedCount).toBeGreaterThanOrEqual(1);
    expect(sawScrubPreview).toBe(true);
    // Progressive CMAF streams multiple sub-segment moof+mdat chunks per 4s segment,
    // and SourceBuffer.timestampOffset must stay anchored (no -1s/chunk drift).
    expect(telemetry.videoChunkAppends).toBeGreaterThanOrEqual(6);
    expect(telemetry.maxAbsTsOffset).toBeLessThan(0.5);
  });
});
