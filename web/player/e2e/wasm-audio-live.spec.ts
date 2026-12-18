import { expect, test } from '@playwright/test';

// Exercise the embedded UI and the compatibility router, not a static preview.
for (const codec of ['truehd', 'dts']) {
  test(`${codec} in MKV plays through the client decoder without renegotiation`, async ({ page, browserName }) => {
    const { GOBY_PLAYER_URL: url, GOBY_E2E_USER: user, GOBY_E2E_PASS: password } = process.env;
    test.skip(browserName !== 'chromium' || !url || !user || !password || process.env.GOBY_AUDIO_LIVE !== '1',
      'requires Chrome and the disposable browser release library');
    await page.goto(url!);
    await page.getByLabel('用户名', { exact: true }).fill(user!);
    await page.getByLabel('密码', { exact: true }).fill(password!);
    await page.getByRole('button', { name: '登录', exact: true }).click();
    const title = `Audio ${codec}`;
    await page.getByRole('button', { name: '搜索', exact: true }).click();
    await page.getByRole('searchbox', { name: '搜索媒体库' }).fill(title);
    await page.getByRole('button', { name: new RegExp(`^${title}$`, 'i') }).click();
    const sessionPath = '/api/v1/playback/sessions';
    let requests = 0;
    page.on('request', (r) => { if (new URL(r.url()).pathname === sessionPath) requests++; });
    const session = page.waitForResponse((r) => new URL(r.url()).pathname === sessionPath);
    const audio = page.waitForResponse((r) => new URL(r.url()).pathname.endsWith('.gbra'));
    const module = page.waitForResponse((r) => /^\/assets\/goby_audio.*\.wasm$/.test(new URL(r.url()).pathname));
    await page.getByRole('button', { name: /^(继续)?播放$/ }).click();
    const plan = await (await session).json();
    expect(plan.tier).toBe('cmaf_remux');
    expect(plan.native_stream?.audio?.wasm_raw).toBe(true);
    expect((await audio).status()).toBe(200);
    expect((await module).headers()['content-type']).toContain('application/wasm');
    await page.waitForFunction(() => {
      const video = document.querySelector('video');
      return video && video.videoWidth > 0 && video.currentTime > 3 && !video.error;
    });
    expect(requests).toBe(1);
  });
}
