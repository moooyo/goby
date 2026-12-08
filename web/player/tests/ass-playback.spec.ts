import { expect, test, type Page } from '@playwright/test';
import type { MediaItem, PlaybackInfo } from '../src/types';

const SAMPLE_ASS_TRACK_1 = `[Script Info]
Title: Goby Client ASS Track 1
ScriptType: v4.00+
PlayResX: 640
PlayResY: 360
WrapStyle: 0

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Liberation Sans,52,&H0000FFFF,&H000000FF,&H00000000,&H80000000,-1,0,0,0,100,100,0,0,1,3,1,5,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:00:25.00,Default,,0,0,0,,{\\an5\\fs56}GOBY ASS WASM LIVE
`;

const SAMPLE_ASS_TRACK_2 = `[Script Info]
Title: Goby Client ASS Track 2
ScriptType: v4.00+
PlayResX: 640
PlayResY: 360
WrapStyle: 0

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Liberation Sans,52,&H00FF8000,&H000000FF,&H00000000,&H80000000,-1,0,0,0,100,100,0,0,1,3,1,5,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.00,0:00:25.00,Default,,0,0,0,,{\\an5\\fs56}SECOND ASS TRACK
`;

const SAMPLE_VTT = `WEBVTT

00:00:00.000 --> 00:00:25.000
Plain WebVTT fallback cue
`;

type RecordedPlaybackRequest = {
  SubtitleStreamIndex?: number;
  DeviceProfile?: {
    DeclaredFeatures?: string[];
    SubtitleProfiles?: Array<{ Format: string; Method: string; Container?: string; Protocol?: string }>;
  };
};

async function signIn(page: Page) {
  await page.goto('/');
  await page.getByLabel('用户名', { exact: true }).fill('reviewer');
  await page.getByLabel('密码', { exact: true }).fill('goby-player-test');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible();
}

function buildAssMediaStreams(clientSupportsAss: boolean) {
  return [
    { Index: 0, Type: 'Video', Codec: 'vp8', Width: 640, Height: 360, BitDepth: 8, VideoRangeType: 'SDR' },
    { Index: 1, Type: 'Audio', Codec: 'opus', Language: 'jpn', DisplayTitle: '日语', Channels: 2, IsDefault: true },
    {
      Index: 3,
      Type: 'Subtitle',
      Codec: 'ass',
      Language: 'chi',
      DisplayTitle: '特效中字 ASS',
      IsDefault: true,
      IsExternal: false,
      IsTextSubtitleStream: true,
      SupportsExternalStream: true,
      DeliveryMethod: 'External',
      DeliveryUrl: clientSupportsAss
        ? '/emby/Videos/guitu/guitu-source/Subtitles/3/0/Stream.ass'
        : '/emby/Videos/guitu/guitu-source/Subtitles/3/0/Stream.vtt',
    },
    {
      Index: 4,
      Type: 'Subtitle',
      Codec: 'ssa',
      Language: 'jpn',
      DisplayTitle: '日文字幕 SSA',
      IsExternal: false,
      IsTextSubtitleStream: true,
      SupportsExternalStream: true,
      DeliveryMethod: 'External',
      DeliveryUrl: clientSupportsAss
        ? '/emby/Videos/guitu/guitu-source/Subtitles/4/0/Stream.ssa'
        : '/emby/Videos/guitu/guitu-source/Subtitles/4/0/Stream.vtt',
    },
    {
      Index: 5,
      Type: 'Subtitle',
      Codec: 'webvtt',
      Language: 'eng',
      Title: 'English VTT',
      DisplayTitle: 'English VTT',
      IsExternal: true,
      IsTextSubtitleStream: true,
      SupportsExternalStream: true,
      DeliveryMethod: 'External',
      DeliveryUrl: '/emby/Videos/guitu/guitu-source/Subtitles/5/0/Stream.vtt',
    },
    {
      Index: 8,
      Type: 'Attachment',
      Filename: 'custom-anime.woff2',
      MimeType: 'font/woff2',
      DeliveryUrl: '/emby/Videos/guitu/guitu-source/Attachments/8/Stream',
    },
  ];
}

async function setupAssFixture(page: Page) {
  const negotiations: RecordedPlaybackRequest[] = [];
  const assRequests: string[] = [];
  const fontRequests: string[] = [];
  const externalOrigins: string[] = [];

  page.on('request', request => {
    const url = new URL(request.url());
    if (url.protocol.startsWith('http') && url.hostname !== '127.0.0.1' && url.hostname !== 'localhost') {
      externalOrigins.push(request.url());
    }
  });

  await page.route('**/emby/Users/*/Items/guitu?*', async route => {
    const response = await route.fetch();
    const item = await response.json() as MediaItem;
    const streams = buildAssMediaStreams(true);
    item.MediaStreams = streams;
    item.MediaSources![0].MediaStreams = streams;
    item.MediaSources![0].DefaultSubtitleStreamIndex = 3;
    await route.fulfill({ response, json: item });
  });

  await page.route('**/emby/Items/guitu/PlaybackInfo*', async route => {
    const body = route.request().postDataJSON() as RecordedPlaybackRequest;
    negotiations.push(body);
    const declared = body.DeviceProfile?.DeclaredFeatures ?? [];
    const clientSupportsAss = declared.includes('GobyClientASSV1');
    const response = await route.fetch();
    const info = await response.json() as PlaybackInfo;
    const source = info.MediaSources[0];
    source.MediaStreams = buildAssMediaStreams(clientSupportsAss);
    source.DefaultSubtitleStreamIndex = body.SubtitleStreamIndex ?? 3;
    await route.fulfill({ response, json: info });
  });

  await page.route('**/emby/Videos/guitu/guitu-source/Attachments/8/Stream*', async route => {
    fontRequests.push(route.request().url());
    // Serve a small valid response payload (libass tolerates unknown/mock font data and keeps bundled Liberation Sans active).
    await route.fulfill({
      status: 200,
      contentType: 'font/woff2',
      body: Buffer.from('wOF2mockfontbytes'),
    });
  });

  await page.route('**/emby/Videos/guitu/guitu-source/Subtitles/5/0/Stream.vtt*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'text/vtt; charset=utf-8',
      body: SAMPLE_VTT,
    });
  });

  await page.route('**/emby/Videos/guitu/guitu-source/Subtitles/3/0/Stream.vtt*', async route => {
    await route.fulfill({
      status: 200,
      contentType: 'text/vtt; charset=utf-8',
      body: SAMPLE_VTT,
    });
  });

  return { negotiations, assRequests, fontRequests, externalOrigins };
}

test.beforeEach(async ({ request }) => {
  await request.post('/__fixture/reset');
});

test('renders External ASS via bundled JASSUB WASM, loads font attachments, and switches ASS/VTT/Off in-place without renegotiation', async ({ page }) => {
  const fixture = await setupAssFixture(page);

  await page.route('**/emby/Videos/guitu/guitu-source/Subtitles/3/0/Stream.ass*', async route => {
    fixture.assRequests.push(route.request().url());
    await route.fulfill({ status: 200, contentType: 'text/x-ssa; charset=utf-8', body: SAMPLE_ASS_TRACK_1 });
  });
  await page.route('**/emby/Videos/guitu/guitu-source/Subtitles/4/0/Stream.ssa*', async route => {
    fixture.assRequests.push(route.request().url());
    await route.fulfill({ status: 200, contentType: 'text/x-ssa; charset=utf-8', body: SAMPLE_ASS_TRACK_2 });
  });

  await signIn(page);
  await page.goto('/#/player/guitu');

  // Verify GobyClientASSV1 and External ASS/SSA profile were negotiated.
  await expect.poll(() => fixture.negotiations.length).toBe(1);
  const firstProfile = fixture.negotiations[0].DeviceProfile!;
  expect(firstProfile.DeclaredFeatures).toContain('GobyClientASSV1');
  expect(firstProfile.SubtitleProfiles?.some(p => p.Format.split(',').includes('ass') && p.Method === 'External')).toBe(true);

  // Verify bundled JASSUB WASM worker initialized to ready and fetched the embedded font attachment.
  const assCanvas = page.locator('.player-ass-host canvas.player-ass-canvas');
  await expect(assCanvas).toHaveAttribute('data-ass-status', 'ready', { timeout: 20_000 });
  await expect.poll(() => fixture.fontRequests.length).toBeGreaterThanOrEqual(1);
  await expect.poll(() => fixture.assRequests.length).toBe(1);

  // Verify video plays smoothly and canvas has non-zero layout dimensions.
  await expect.poll(async () => page.locator('.player-video').evaluate((v: HTMLVideoElement) => v.currentTime)).toBeGreaterThan(0.5);
  const initialVideoSrc = await page.locator('.player-video').evaluate((v: HTMLVideoElement) => v.currentSrc);
  const canvasBox = await assCanvas.boundingBox();
  expect(canvasBox?.width ?? 0).toBeGreaterThan(100);
  expect(canvasBox?.height ?? 0).toBeGreaterThan(50);

  // Switch ASS Track 1 -> SSA Track 2 in-place (reuses live WASM worker, zero new PlaybackInfo).
  await page.getByRole('button', { name: '字幕', exact: true }).click();
  await page.getByRole('option', { name: /日文字幕 SSA/ }).click();
  await expect.poll(() => fixture.assRequests.length).toBe(2);
  await expect(assCanvas).toHaveAttribute('data-ass-status', 'ready', { timeout: 15_000 });
  expect(fixture.negotiations).toHaveLength(1);
  expect(await page.locator('.player-video').evaluate((v: HTMLVideoElement) => v.currentSrc)).toBe(initialVideoSrc);

  // Switch SSA Track 2 -> External VTT in-place (destroys ASS canvas, renders VTT cues, zero renegotiation).
  await page.getByRole('button', { name: '字幕', exact: true }).click();
  await page.getByRole('option', { name: /English VTT/ }).click();
  await expect(assCanvas).toHaveCount(0);
  await expect(page.locator('.player-subtitles')).toContainText('Plain WebVTT fallback cue');
  expect(fixture.negotiations).toHaveLength(1);

  // Turn subtitles Off in-place.
  await page.getByRole('button', { name: '字幕', exact: true }).click();
  await page.getByRole('option', { name: '关闭', exact: true }).click();
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
  await expect(assCanvas).toHaveCount(0);
  expect(fixture.negotiations).toHaveLength(1);

  // Guarantee strictly self-hosted execution: zero external CDN requests.
  expect(fixture.externalOrigins).toEqual([]);
});

test('retries 503 preparing response on Stream.ass and transitions cleanly to ready', async ({ page }) => {
  const fixture = await setupAssFixture(page);
  let attempts = 0;

  await page.route('**/emby/Videos/guitu/guitu-source/Subtitles/3/0/Stream.ass*', async route => {
    attempts += 1;
    fixture.assRequests.push(route.request().url());
    if (attempts === 1) {
      await route.fulfill({
        status: 503,
        headers: { 'Retry-After': '1', 'X-Goby-Subtitle-Status': 'preparing' },
        body: '',
      });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'text/x-ssa; charset=utf-8', body: SAMPLE_ASS_TRACK_1 });
  });

  await signIn(page);
  await page.goto('/#/player/guitu');

  const assCanvas = page.locator('.player-ass-host canvas.player-ass-canvas');
  await expect(assCanvas).toHaveAttribute('data-ass-status', 'ready', { timeout: 20_000 });
  expect(attempts).toBe(2);
  expect(fixture.negotiations).toHaveLength(1);
});

test('trips GobyClientASSV1 circuit breaker on fatal ASS failure and renegotiates cleanly to VTT fallback', async ({ page }) => {
  const fixture = await setupAssFixture(page);

  await page.route('**/emby/Videos/guitu/guitu-source/Subtitles/3/0/Stream.ass*', async route => {
    fixture.assRequests.push(route.request().url());
    await route.fulfill({ status: 500, contentType: 'text/plain', body: 'ass extraction error' });
  });

  await signIn(page);
  await page.goto('/#/player/guitu');

  // First negotiation declares GobyClientASSV1; after HTTP 500 on Stream.ass, circuit breaker
  // trips and triggers a single renegotiation without GobyClientASSV1, falling back to VTT.
  await expect.poll(() => fixture.negotiations.length).toBe(2);
  expect(fixture.negotiations[0].DeviceProfile?.DeclaredFeatures).toContain('GobyClientASSV1');
  expect(fixture.negotiations[1].DeviceProfile?.DeclaredFeatures ?? []).not.toContain('GobyClientASSV1');
  expect(
    fixture.negotiations[1].DeviceProfile?.SubtitleProfiles?.some(
      p => p.Format.split(',').includes('ass') && p.Method === 'External',
    ),
  ).toBe(false);

  await expect(page.locator('.player-subtitles')).toContainText('Plain WebVTT fallback cue');
  await expect(page.locator('.player-ass-host canvas.player-ass-canvas')).toHaveCount(0);
  await expect(page.locator('.player-error')).toHaveCount(0);
});
