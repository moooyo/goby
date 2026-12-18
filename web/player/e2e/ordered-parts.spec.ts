import { expect, test } from '@playwright/test';

// Run against an isolated live instance seeded with browser-release-fixtures.sh.
// The two colors serve as independent witnesses of the actual presented file.
test('ordered parts: natural handoff, backward and forward seek and one terminal event', async ({ page }) => {
  const { GOBY_PLAYER_URL: url, GOBY_E2E_USER: user, GOBY_E2E_PASS: password } = process.env;
  test.skip(!url || !user || !password || process.env.GOBY_ORDERED_FIXTURE !== '1', 'requires disposable ordered-parts library');
  const plans: Array<{ playback_id: string; asset_id: number; part_offset_ms?: number; duration_ms: number; intent_revision: number }> = [];
  const stops: Array<{ reason: string; position_ms: number }> = [];
  page.on('response', async (response) => {
    if (new URL(response.url()).pathname !== '/api/v1/playback/sessions' || !response.ok()) return;
    plans.push(await response.json());
  });
  page.on('request', (request) => {
    if (new URL(request.url()).pathname === '/api/v1/playback/stop') stops.push(request.postDataJSON());
  });
  await page.goto(url!);
  await page.getByLabel('用户名', { exact: true }).fill(user!);
  await page.getByLabel('密码', { exact: true }).fill(password!);
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await page.getByRole('button', { name: '搜索', exact: true }).click();
  await page.getByRole('searchbox', { name: '搜索媒体库' }).fill('Ordered Demo');
  await page.getByRole('button', { name: 'Ordered Demo', exact: true }).click();
  const play = page.getByRole('button', { name: /^(继续)?播放$/ });
  await play.evaluate((button) => {
    button.addEventListener('click', () => performance.mark('play-click'), { capture: true, once: true });
    window.addEventListener('keydown', (event) => {
      if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') performance.mark(event.key);
    }, { capture: true });
  });
  await play.click();
  const video = page.locator('video');
  await video.evaluate((v: HTMLVideoElement) => { v.muted = true; void v.play().catch(() => {}); });
  const waitForColor = (channel: number, mark?: string) => page.waitForFunction(({ component, mark }) => {
    const v = document.querySelector('video');
    if (!v?.videoWidth || v.readyState < 2 || v.currentTime < 0.05) return false;
    const canvas = document.createElement('canvas');
    canvas.width = canvas.height = 1;
    const ctx = canvas.getContext('2d')!;
    ctx.drawImage(v, 0, 0, 1, 1);
    if (ctx.getImageData(0, 0, 1, 1).data[component]! <= 180) return false;
    if (mark) performance.measure(`visible-${mark}`, mark);
    return true;
  }, { component: channel, mark }, { timeout: 15000 });
  await waitForColor(0, 'play-click');
  await video.evaluate((v: HTMLVideoElement) => { v.currentTime = 5.45; });
  await waitForColor(1);
  expect(stops).toHaveLength(0);
  await page.keyboard.press('ArrowLeft');
  await waitForColor(0, 'ArrowLeft');
  await page.keyboard.press('ArrowRight');
  await waitForColor(1, 'ArrowRight');
  const visible = await page.evaluate(() => performance.getEntriesByType('measure')
    .filter((entry) => entry.name.startsWith('visible-'))
    .map((entry) => [entry.name, Math.round(entry.duration)]));
  console.log('frame observations (ms)', JSON.stringify(visible));
  expect(plans.map((p) => p.part_offset_ms ?? 0)).toEqual([0, 6000, 0, 6000]);
  expect(new Set(plans.map((p) => p.asset_id)).size).toBe(2);
  expect(new Set(plans.map((p) => p.playback_id)).size).toBe(1);
  expect(plans.every((p) => p.duration_ms === 12000)).toBe(true);
  expect(plans.map((p) => p.intent_revision)).toEqual([1, 2, 3, 4]);
  const stop = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/v1/playback/stop');
  await video.evaluate((v: HTMLVideoElement) => { v.currentTime = 5.6; });
  expect((await stop).status()).toBe(200);
  expect(stops).toHaveLength(1);
  expect(stops[0]).toMatchObject({ reason: 'completed', position_ms: 12000 });
});
