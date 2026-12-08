import { expect, test, type Page, type Route } from '@playwright/test';
import { resolve } from 'node:path';
import type { MediaItem, PlaybackInfo } from '../src/types';

const ticks = 10_000_000;
const assets = resolve(import.meta.dirname, 'assets/hls');
const master = '/__fixture/growing/master.m3u8';
const playlist = '/__fixture/growing/main.m3u8';
const segment = (index: number) => `/__fixture/playback-0${index}.ts`;
const subtitlePlaylist = '/__fixture/growing/subtitles-0.m3u8';
const subtitleFragment = (index: number) => `/__fixture/growing/subtitles-0-${index}.vtt`;
const directSubtitle = '/emby/Videos/guitu/guitu-source/Subtitles/3/Stream.vtt';
const playlistContentType = 'application/vnd.apple.mpegurl';
const mseExternalFeature = 'GobyMSEHLSExternalTextV1';
const clientAssFeature = 'GobyClientASSV1';
const clientPgsFeature = 'GobyClientPGSV1';
const externalTextRoute = '**/Subtitles/*/0/Stream.vtt?*';

const captionIndex = (route: Route) => Number(new URL(route.request().url()).pathname.split('/').at(-3));

test.beforeEach(async ({ request }) => { await request.post('/__fixture/reset'); });

async function signIn(page: Page) {
  await page.goto('/');
  await page.getByLabel('用户名', { exact: true }).fill('reviewer');
  await page.getByLabel('密码', { exact: true }).fill('goby-player-test');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible();
}

function mediaPlaylist(urls: string[], growing = false) {
  const lines = ['#EXTM3U', '#EXT-X-VERSION:3', '#EXT-X-TARGETDURATION:3', '#EXT-X-MEDIA-SEQUENCE:0', `#EXT-X-PLAYLIST-TYPE:${growing ? 'EVENT' : 'VOD'}`];
  for (const url of urls) lines.push('#EXTINF:3.000,', url);
  if (urls.length === 3) lines.push('#EXT-X-ENDLIST');
  return `${lines.join('\n')}\n`;
}

type MSETextFixture = { resumeAt?: number; selected?: number; binding?: 'invalid' | 'missing' };

async function playbackFixture(page: Page, mode: 'event' | 'hls' | 'direct' | 'external', external: MSETextFixture = {}) {
  const negotiations: number[] = [];
  const selections: number[] = [];
  const segments: string[] = [];
  const prefixes: number[] = [];
  const playIDs: string[] = [];
  const declaredFeatures: string[][] = [];
  const retirements: string[] = [];
  const renditionRequests: string[] = [];
  let available = mode === 'event' ? 1 : 3;
  if (mode === 'external') {
    page.on('request', request => {
      const { pathname } = new URL(request.url());
      if (pathname === '/emby/Videos/ActiveEncodings') retirements.push(request.method());
      if (pathname === subtitlePlaylist || pathname.startsWith('/__fixture/growing/subtitles-0-')) renditionRequests.push(pathname);
    });
  }
  if (mode !== 'event') {
    await page.route(/\/emby\/Users\/[^/]+\/Items\/guitu\?/, async route => {
      const response = await route.fetch();
      const item = await response.json() as MediaItem;
      item.UserData!.PlaybackPositionTicks = (mode === 'external' ? external.resumeAt ?? 0 : 0) * ticks;
      await route.fulfill({ response, json: item });
    });
  }
  await page.route('**/emby/Items/guitu/PlaybackInfo*', async route => {
    const request = route.request().postDataJSON();
    const result = await (await route.fetch()).json() as PlaybackInfo;
    const source = result.MediaSources[0];
    negotiations.push(request.StartTimeTicks / ticks);
    selections.push(request.SubtitleStreamIndex);
    if (mode !== 'direct') Object.assign(source, { SupportsDirectPlay: false, SupportsDirectStream: false, SupportsTranscoding: true, TranscodingUrl: `${master}?SubtitleStreamIndex=${request.SubtitleStreamIndex}`, TranscodingSubProtocol: 'hls', RunTimeTicks: 9 * ticks });
    if (mode !== 'event') Object.assign(source.MediaStreams!.find(stream => stream.Index === 3)!, { Codec: 'subrip', IsExternal: false });
    if (mode === 'external') {
      const first = source.MediaStreams!.find(stream => stream.Index === 3)!;
      source.MediaStreams!.push({ ...first, Index: 13 });
      const features = request.DeviceProfile.DeclaredFeatures ?? [];
      declaredFeatures.push(features);
      playIDs.push(result.PlaySessionId);
      source.TranscodingContainer = 'ts';
      const hlsId = 'c'.repeat(32);
      source.TranscodingUrl = `${master}?GobyHlsId=${hlsId}`;
      if (features.includes(mseExternalFeature) && external.binding !== 'missing') {
        const auth = route.request().headers()['x-emby-authorization'];
        const scoped = new URLSearchParams({ GobyHlsId: hlsId, PlaySessionId: result.PlaySessionId,
          DeviceId: /DeviceId="([^"]+)"/.exec(auth)![1],
          api_key: new URL(source.DirectStreamUrl!, route.request().url()).searchParams.get('api_key')!,
        });
        source.GobyMSEHLSExternalText = { SelectedStreamIndex: external.selected ?? request.SubtitleStreamIndex,
          Tracks: [3, 13].map(StreamIndex => ({ StreamIndex,
            DeliveryUrl: `/Videos/guitu/${source.Id}/Subtitles/${StreamIndex}/0/Stream.vtt?${scoped}${external.binding === 'invalid' ? '&StartPositionTicks=1' : ''}`,
          })),
        };
      }
    }
    await route.fulfill({ json: result });
  });
  if (mode !== 'direct') {
    await page.route(`**${master}*`, route => {
      const selected = mode === 'external' || new URL(route.request().url()).searchParams.get('SubtitleStreamIndex') === '3' ? 'YES' : 'NO';
      const tracks = mode === 'hls' || mode === 'external' && external.binding === 'missing'
        ? `#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="简体中文 [3]",LANGUAGE="chi",DEFAULT=${selected},AUTOSELECT=${selected},URI="${subtitlePlaylist}"\n` : '';
      return route.fulfill({ contentType: playlistContentType, body: `#EXTM3U\n${tracks}#EXT-X-STREAM-INF:BANDWIDTH=400000,RESOLUTION=320x180${tracks ? ',SUBTITLES="subs"' : ''}\n${playlist}\n` });
    });
    await page.route(`**${playlist}*`, route => {
      prefixes.push(available);
      return route.fulfill({ contentType: playlistContentType, body: mediaPlaylist(Array.from({ length: available }, (_, index) => segment(index)), mode === 'event') });
    });
    await page.route(/\/__fixture\/playback-0[0-2]\.ts$/, async route => {
      const pathname = new URL(route.request().url()).pathname;
      segments.push(pathname);
      await route.fulfill({ contentType: 'video/mp2t', path: resolve(assets, pathname.split('/').at(-1)!) });
    });
    if (mode === 'hls' || mode === 'external' && external.binding === 'missing') {
      await page.route(`**${subtitlePlaylist}*`, route => route.fulfill({ contentType: playlistContentType, body: mediaPlaylist([0, 1, 2].map(subtitleFragment)) }));
    }
  }
  return { negotiations, selections, segments, prefixes, playIDs, declaredFeatures, retirements, renditionRequests, finish: () => { available = 3; } };
}

const videoState = (page: Page) => page.locator('.player-video').evaluate((video: HTMLVideoElement & { webkitAudioDecodedByteCount: number }) => ({
  time: video.currentTime, paused: video.paused, ready: video.readyState, frames: video.getVideoPlaybackQuality().totalVideoFrames,
  audioBytes: video.webkitAudioDecodedByteCount, src: video.currentSrc,
}));

test('waits for the saved position in a growing HLS playlist before showing or reporting playback', async ({ page, request }) => {
  const fixture = await playbackFixture(page, 'event');
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(() => fixture.prefixes.length).toBeGreaterThanOrEqual(2);
  expect(fixture.negotiations).toEqual([8]);
  expect(fixture.segments).toEqual([]);
  await expect(page.getByRole('status', { name: '正在缓冲' })).toBeVisible();
  expect((await (await request.get('/__fixture/state')).json()).events).toEqual([]);
  fixture.finish();
  await expect.poll(async () => (await videoState(page)).time).toBeGreaterThanOrEqual(7.9);
  await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
  expect(fixture.segments[0]).toBe(segment(2));
  await expect.poll(async () => (await (await request.get('/__fixture/state')).json()).events.find((event: { route: string }) => event.route === '/Sessions/Playing')?.PositionTicks).toBeGreaterThanOrEqual(79_000_000);
});

test('keeps a paused drag target beyond the current HLS prefix and opens the correct frame', async ({ page }) => {
  const fixture = await playbackFixture(page, 'event');
  await signIn(page);
  await page.goto('/#/detail/guitu');
  await page.locator('.deck-panel[data-active="true"] .play-disc').hover();
  await page.locator('.deck-panel[data-active="true"] .restart-button').click();
  await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
  await page.locator('.player-toggle').click();
  await expect.poll(async () => (await videoState(page)).paused).toBe(true);
  const bounds = (await page.getByRole('slider', { name: '播放进度' }).boundingBox())!;
  const y = bounds.y + bounds.height / 2;
  await page.mouse.move(bounds.x + bounds.width * .1, y);
  await page.mouse.down();
  await page.mouse.move(bounds.x + bounds.width * 7 / 9, y, { steps: 6 });
  await page.mouse.up();
  await expect.poll(() => fixture.negotiations.length).toBe(2);
  expect(fixture.negotiations[1]).toBeCloseTo(7, 1);
  await expect(page.getByRole('slider', { name: '播放进度' })).toHaveAttribute('aria-valuenow', '7');
  fixture.finish();
  await expect.poll(async () => (await videoState(page)).ready).toBeGreaterThanOrEqual(2);
  const player = await videoState(page);
  expect(player.time).toBeCloseTo(7, 1);
  expect(player.paused).toBe(true);
  await expect(page.getByRole('status', { name: '正在缓冲' })).toHaveCount(0);
});

const nativeExternalFeature = 'GobyNativeHLSExternalTextV1';
const nativeStartupFeature = 'GobyNativeHLSStartupRecoveryV1';
const nativeStartupRoute = '**/startup-recovery/*';

type NativeFixture = {
  resumeAt: number;
  dynamic?: boolean;
  external?: 'bound' | 'invalid';
  clockModel?: boolean;
  startup?: 'offered' | 'missing' | 'wrong-attempt' | 'other-origin';
  touch?: boolean;
};

async function nativeTrackFixture(page: Page, model?: NativeFixture) {
  const selections: number[] = [];
  const negotiations: { id: string; seconds: number; features: string[] }[] = [];
  await page.addInitScript(({ startup, touch }) => {
    // Chromium exercises real media and TextTrack events, not native HLS networking.
    for (const name of ['MediaSource', 'ManagedMediaSource', 'WebKitMediaSource']) Object.defineProperty(window, name, { value: undefined });
    if (startup) {
      Object.defineProperty(navigator, 'userAgent', { value: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/27.2 Safari/605.1.15' });
      Object.defineProperty(navigator, 'maxTouchPoints', { value: touch ? 5 : 0 });
    }
    const canPlayType = HTMLMediaElement.prototype.canPlayType;
    HTMLMediaElement.prototype.canPlayType = function (type) {
      return type === 'application/vnd.apple.mpegurl' ? 'maybe' : canPlayType.call(this, type);
    };
  }, { startup: model?.startup, touch: model?.touch });
  await page.route(/\/emby\/Users\/[^/]+\/Items\/guitu\?/, async route => {
    const response = await route.fetch();
    const item = await response.json() as MediaItem;
    item.UserData!.PlaybackPositionTicks = (model?.resumeAt ?? 0) * ticks;
    await route.fulfill({ response, json: item });
  });
  await page.route('**/emby/Items/guitu/PlaybackInfo*', async route => {
    const request = route.request().postDataJSON();
    // The base fixture can only supply the original stream; the native model
    // supplies the negotiated HLS source, including for a new quality choice.
    const result = await (await route.fetch({ postData: { ...request, EnableDirectPlay: true } })).json() as PlaybackInfo;
    const source = result.MediaSources[0];
    const first = source.MediaStreams!.find(stream => stream.Index === 3)!;
    Object.assign(first, { Codec: 'subrip', IsExternal: false });
    source.MediaStreams!.push({ ...first, Index: 13 });
    selections.push(request.SubtitleStreamIndex);
    Object.assign(source, {
      SupportsDirectPlay: false, SupportsDirectStream: false, SupportsTranscoding: true,
      TranscodingUrl: source.DirectStreamUrl,
      TranscodingSubProtocol: 'hls',
    });
    if (model?.clockModel) {
      result.PlaySessionId = `native-model-${selections.length}`;
      source.TranscodingUrl += `&nativeModel=${selections.length}`;
    }
    if (model?.dynamic) source.RequiresClosing = true;
    if (model?.startup && model.startup !== 'missing') {
      const hlsId = 'a'.repeat(32);
      const attempt = selections.length.toString(16).padStart(32, '0');
      const base = '/emby/Videos/guitu';
      const authorization = route.request().headers()['x-emby-authorization'];
      const device = /DeviceId="([^"]+)"/.exec(authorization)![1];
      const query = new URLSearchParams(new URL(source.TranscodingUrl!, route.request().url()).searchParams);
      query.set('GobyHlsId', hlsId);
      query.set('GobyHlsStartupAttempt', attempt);
      query.set('MediaSourceId', source.Id);
      query.set('StartTimeTicks', request.StartTimeTicks);
      query.set('PlaySessionId', result.PlaySessionId);
      query.set('DeviceId', device);
      source.TranscodingUrl = `${base}/master.m3u8?${query}`;
      source.TranscodingContainer = 'ts';
      const claim = `${base}/hls2/${hlsId}/startup-recovery/${model.startup === 'wrong-attempt' ? 'b'.repeat(32) : attempt}`;
      source.GobyNativeHLSStartupRecovery = { ClaimUrl: model.startup === 'other-origin' ? `https://unrelated.invalid${claim}` : claim };
      if (!model.external) source.GobyNativeHLSExternalText = { SelectedStreamIndex: request.SubtitleStreamIndex, Tracks: [] };
    }
    if (model?.external) {
      const url = new URL(source.TranscodingUrl!, route.request().url());
      const hlsId = url.searchParams.get('GobyHlsId') ?? 'native-external-fixture';
      if (!url.searchParams.has('GobyHlsId')) source.TranscodingUrl += `&GobyHlsId=${hlsId}`;
      const bindings = new URLSearchParams({ GobyHlsId: hlsId, PlaySessionId: result.PlaySessionId,
        DeviceId: request.DeviceId ?? /DeviceId="([^"]+)"/.exec(route.request().headers()['x-emby-authorization'])![1],
        api_key: url.searchParams.get('api_key')!,
      });
      source.GobyNativeHLSExternalText = { SelectedStreamIndex: request.SubtitleStreamIndex, Tracks: [3, 13].map(StreamIndex => ({
        StreamIndex, DeliveryUrl: `/Videos/guitu/${source.Id}/Subtitles/${StreamIndex}/0/Stream.vtt?${bindings}` + (model.external === 'invalid' ? '&StartPositionTicks=1' : ''),
      })) };
    }
    negotiations.push({ id: result.PlaySessionId, seconds: request.StartTimeTicks / ticks, features: request.DeviceProfile.DeclaredFeatures ?? [] });
    await route.fulfill({ json: result });
  });
  return { selections, negotiations };
}

const nativeModes = (page: Page) => page.locator('.player-video').evaluate((video: HTMLVideoElement) =>
  Array.from(video.textTracks, track => track.mode));

function addNativeTrack(page: Page, index: number, text: string, initialMode: TextTrackMode = 'disabled') {
  return page.locator('.player-video').evaluate((video: HTMLVideoElement, track) => {
    const created = video.addTextTrack('subtitles', `Same language [${track.index}]`, 'chi');
    created.addCue(new VTTCue(0, 12, track.text));
    created.addCue(new VTTCue(19, 28, `${track.text} after seek`));
    created.mode = track.initialMode;
  }, { index, text, initialMode });
}

test('native HLS reads only the selected source index and refreshes captions during a paused seek', async ({ page }) => {
  const { selections } = await nativeTrackFixture(page);
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
  expect(selections).toEqual([3]);
  await addNativeTrack(page, 13, 'Wrong track', 'showing');
  await expect.poll(() => nativeModes(page)).toEqual(['disabled']);
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
  await addNativeTrack(page, 3, 'Selected track');
  await expect.poll(() => nativeModes(page)).toEqual(['disabled', 'hidden']);
  await expect(page.locator('.player-subtitles')).toHaveText('Selected track');
  await page.locator('.player-video').evaluate((video: HTMLVideoElement) => { video.textTracks[0].mode = 'showing'; });
  await expect.poll(() => nativeModes(page)).toEqual(['disabled', 'hidden']);
  await expect(page.locator('.player-subtitles')).toHaveText('Selected track');

  await page.mouse.move(650, 810);
  await page.locator('.player-toggle').click();
  await expect.poll(async () => (await videoState(page)).paused).toBe(true);
  const progress = page.getByRole('slider', { name: '播放进度' });
  const bounds = (await progress.boundingBox())!;
  await progress.click({ position: { x: bounds.width * 21 / 30, y: 8 } });
  await expect.poll(async () => (await videoState(page)).time).toBeCloseTo(21, 0);
  await expect(page.locator('.player-subtitles')).toHaveText('Selected track after seek');
  expect((await videoState(page)).paused).toBe(true);
  expect(selections).toEqual([3]);

  await page.getByRole('button', { name: '字幕', exact: true }).click();
  await page.getByRole('option').filter({ hasText: '#13' }).click();
  await expect.poll(() => selections).toEqual([3, 13]);
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
  // Programmatic tracks survive load(), unlike the active rendition. Old events
  // must not activate a stale track even if it matches the new selection.
  await page.locator('.player-video').evaluate((video: HTMLVideoElement) => {
    video.textTracks[0].dispatchEvent(new Event('cuechange'));
    video.textTracks.dispatchEvent(new Event('change'));
  });
  await expect.poll(() => nativeModes(page)).toEqual(['disabled', 'disabled']);
  await addNativeTrack(page, 13, 'New track');
  await expect.poll(() => nativeModes(page)).toEqual(['disabled', 'disabled', 'hidden']);
  await expect(page.locator('.player-subtitles')).toHaveText('New track after seek');

  await page.mouse.move(650, 810);
  await page.getByRole('button', { name: '字幕', exact: true }).click();
  await page.getByRole('option', { name: '关闭', exact: true }).click();
  await expect.poll(() => selections).toEqual([3, 13, -1]);
  await addNativeTrack(page, 3, 'Late caption', 'showing');
  await expect.poll(() => nativeModes(page)).toEqual(['disabled', 'disabled', 'disabled', 'disabled']);
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(page).toHaveURL(/#\/detail\/guitu$/);
});

test('native HLS disables ambiguous subtitle matches instead of choosing one', async ({ page }) => {
  await nativeTrackFixture(page);
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
  await addNativeTrack(page, 3, 'First match');
  await expect(page.locator('.player-subtitles')).toHaveText('First match');
  await addNativeTrack(page, 3, 'Ambiguous match', 'showing');
  await expect.poll(() => nativeModes(page)).toEqual(['disabled', 'disabled']);
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
});

type NativeClock = {
  time: number;
  paused: boolean;
  seeking: boolean;
  ready: number;
  ranges: [number, number][];
  buffered?: [number, number][];
  error?: number;
  blocked?: boolean;
};
type NativeObservation = { clock: NativeClock; seeks: number[]; plays: number[] };
type NativeModelWindow = typeof window & {
  nativeModel: {
    current: () => NativeObservation | undefined;
    selections: () => { source: string; sameElement: boolean; at: number; volume: number; muted: boolean }[];
    amend: (clock: Partial<NativeClock>, events: string[]) => void;
  };
};

async function nativePositionFixture(page: Page, resumeAt = 0, dynamic = false, config: Pick<NativeFixture, 'startup' | 'external' | 'touch'> = {}) {
  const fixture = await nativeTrackFixture(page, { resumeAt, dynamic, clockModel: true, ...config });
  await page.addInitScript(({ startup }) => {
    // Model Safari's short initial seekable window separately from decoding and
    // seek completion. The native track tests above still use real video frames.
    const media = HTMLMediaElement.prototype;
    let nextSource: string | undefined;
    let current: (NativeObservation & { element: HTMLMediaElement; source: string }) | undefined;
    const managed = new WeakSet<HTMLMediaElement>();
    const selections: ReturnType<NativeModelWindow['nativeModel']['selections']> = [];
    let firstElement: HTMLMediaElement | undefined;
    const model = (element: HTMLMediaElement) => current?.element === element ? current : undefined;
    const fire = (element: HTMLMediaElement, events: string[]) => {
      for (const event of events) element.dispatchEvent(new Event(event));
    };
    const source = Object.getOwnPropertyDescriptor(media, 'src')!;
    Object.defineProperty(media, 'src', { ...source,
      get() { return managed.has(this) ? nextSource ?? model(this)?.source ?? '' : source.get!.call(this); },
      set(value: string) {
        const url = new URL(value, location.href);
        if (!url.searchParams.has('nativeModel')) { source.set!.call(this, value); return; }
        managed.add(this);
        nextSource = url.href;
      },
    });
    const load = media.load;
    media.load = function () {
      if (!managed.has(this)) { load.call(this); return; }
      current = nextSource ? { element: this, source: nextSource, seeks: [], plays: [], clock: {
        time: 0, paused: true, seeking: false, ready: startup ? 0 : 2, ranges: [[0, 3]],
      } } : undefined;
      nextSource = undefined;
      const opened = current;
      if (opened) {
        firstElement ??= this;
        selections.push({ source: opened.source, at: performance.now(), sameElement: firstElement === this, volume: this.volume, muted: this.muted });
      }
      if (opened && !startup) queueMicrotask(() => {
        if (opened === current) fire(this, ['durationchange', 'loadedmetadata', 'loadeddata', 'timeupdate']);
      });
    };
    const timeRanges = (ranges: [number, number][]) => ({ length: ranges.length,
      start: (index: number) => ranges[index][0], end: (index: number) => ranges[index][1] });
    const getters = {
      currentSrc: (state: NonNullable<typeof current>) => state.source,
      paused: (state: NonNullable<typeof current>) => state.clock.paused,
      readyState: (state: NonNullable<typeof current>) => state.clock.ready,
      error: (state: NonNullable<typeof current>) => state.clock.error ? { code: state.clock.error } : null,
      seeking: (state: NonNullable<typeof current>) => state.clock.seeking,
      currentTime: (state: NonNullable<typeof current>) => state.clock.time,
      seekable: (state: NonNullable<typeof current>) => timeRanges(state.clock.ranges),
      buffered: (state: NonNullable<typeof current>) => timeRanges(state.clock.buffered ?? []),
    };
    for (const [field, read] of Object.entries(getters)) {
      const descriptor = Object.getOwnPropertyDescriptor(media, field)!;
      Object.defineProperty(media, field, { ...descriptor,
        get() { const state = model(this); return state ? read(state) : descriptor.get!.call(this); },
        ...(field === 'currentTime' && { set(value: number) {
          const state = model(this);
          if (!state) { descriptor.set!.call(this, value); return; }
          state.seeks.push(value);
          // WebKit can echo an assignment while seeking; tests deliver seeked separately.
          Object.assign(state.clock, { time: value, seeking: true });
          fire(this, ['seeking']);
        } }),
      });
    }
    const play = media.play;
    media.play = function () {
      const state = model(this);
      if (!state) return play.call(this);
      state.plays.push(state.clock.time);
      if (state.clock.blocked) return Promise.reject(new DOMException('Gesture required', 'NotAllowedError'));
      state.clock.paused = false;
      queueMicrotask(() => { if (state === current && !state.clock.paused) fire(this, ['playing', 'timeupdate']); });
      return Promise.resolve();
    };
    const pause = media.pause;
    media.pause = function () {
      const state = model(this);
      if (!state) { pause.call(this); return; }
      if (!state.clock.paused) {
        state.clock.paused = true;
        queueMicrotask(() => { if (state === current) fire(this, ['pause']); });
      }
    };
    (window as NativeModelWindow).nativeModel = {
      current: () => current && { clock: current.clock, seeks: current.seeks, plays: current.plays },
      selections: () => selections,
      amend: (changes, events) => {
        if (!current) throw new Error('No active native media model');
        Object.assign(current.clock, changes);
        fire(current.element, events);
      },
    };
  }, { startup: config.startup });
  return fixture;
}

const nativeObservation = (page: Page) => page.evaluate(() => (window as NativeModelWindow).nativeModel.current());
const nativeAmend = (page: Page, clock: Partial<NativeClock>, events: string[] = []) => page.evaluate(
  ({ clock, events }) => (window as NativeModelWindow).nativeModel.amend(clock, events), { clock, events });
const nativeBuffered = (page: Page) => page.getByRole('status', { name: '正在缓冲' });
const nativeSelections = (page: Page) => page.evaluate(() => (window as NativeModelWindow).nativeModel?.selections());

async function selectNativeQuality(page: Page, name: string) {
  await page.getByRole('button', { name: /^画质/ }).click();
  await page.getByRole('option', { name: new RegExp(name) }).click();
}

async function openNativeStartup(page: Page) {
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(() => nativeSelections(page)).toHaveLength(1);
}

function nativeStartupError(page: Page, error = 4) {
  return nativeAmend(page, { error, ready: 0 }, ['error']);
}

async function selectSubtitle(page: Page, index: number) {
  await page.getByRole('button', { name: '字幕', exact: true }).click();
  await (index < 0 ? page.getByRole('option', { name: '关闭', exact: true }) : page.getByRole('option').filter({ hasText: `#${index}` })).click();
}

type PlaybackReport = { route: string; PlaySessionId: string; PositionTicks?: number; IsPaused: boolean };
async function playbackReports(request: import('@playwright/test').APIRequestContext, id: string): Promise<PlaybackReport[]> {
  const { events } = await (await request.get('/__fixture/state')).json() as { events: PlaybackReport[] };
  return events.filter(event => event.PlaySessionId === id);
}

for (const seconds of [0, 12]) {
  test(`native startup recovery reuses the original resource at ${seconds}s`, async ({ page, request }) => {
    const { negotiations } = await nativePositionFixture(page, seconds, false, { startup: 'offered' });
    const claims: { method: string; body: string | null; authorization: string }[] = [];
    await page.route(nativeStartupRoute, route => {
      claims.push({ method: route.request().method(), body: route.request().postData(), authorization: route.request().headers()['x-emby-authorization'] });
      return route.fulfill({ json: { RetryAfterMs: 1_000 } });
    });
    await openNativeStartup(page);
    expect(negotiations[0]).toMatchObject({ seconds, features: [nativeExternalFeature, nativeStartupFeature, clientAssFeature, clientPgsFeature] });
    await expect(nativeBuffered(page)).toBeVisible();
    expect(claims).toEqual([]);
    const firstErrorAt = await page.evaluate(() => performance.now());
    await nativeStartupError(page);
    await nativeStartupError(page);
    if (seconds > 0) {
      await page.locator('.player-toggle').click();
      await expect(page.locator('.player-toggle')).toHaveAttribute('aria-label', '播放');
    }
    await expect.poll(() => nativeSelections(page)).toHaveLength(2);
    const [original, reattached] = (await nativeSelections(page))!;
    expect(reattached).toMatchObject({ source: original.source, sameElement: true, volume: 0.8, muted: false });
    expect(reattached.at - firstErrorAt).toBeGreaterThanOrEqual(990);
    expect(claims).toEqual([{ method: 'POST', body: null, authorization: expect.stringContaining('Token="isolated-player-acceptance-token"') }]);
    const { id } = negotiations[0];
    expect(await playbackReports(request, id)).toEqual([]);
    await nativeAmend(page, { ready: 2 }, ['loadedmetadata', 'loadeddata']);
    if (seconds > 0) {
      expect(await nativeObservation(page)).toMatchObject({ seeks: [], plays: [] });
      await nativeAmend(page, { ranges: [[0, 20]] }, ['progress']);
      await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([seconds]);
      expect(await playbackReports(request, id)).toEqual([]);
      await nativeAmend(page, { seeking: false }, ['seeked']);
      await expect.poll(() => playbackReports(request, id)).toMatchObject([{ route: '/Sessions/Playing', PositionTicks: seconds * ticks, IsPaused: true }]);
      expect((await nativeObservation(page))?.plays).toEqual([]);
      await page.locator('.player-toggle').click();
    }
    await expect.poll(async () => (await nativeObservation(page))?.plays).toEqual([seconds]);
    await expect(nativeBuffered(page)).toHaveCount(0);
    await expect.poll(async () => (await playbackReports(request, id)).filter(event => event.route === '/Sessions/Playing')).toEqual([
      expect.objectContaining({ PositionTicks: seconds * ticks, IsPaused: seconds > 0 }),
    ]);
    expect(negotiations).toHaveLength(1);
  });
}

test('native startup recovery accepts current data after a WebKit initial seek without seeked', async ({ page, request }) => {
  const { negotiations } = await nativePositionFixture(page, 12, false, { startup: 'offered' });
  await page.route(nativeStartupRoute, route => route.fulfill({ json: { RetryAfterMs: 1_000 } }));
  await openNativeStartup(page);
  await nativeStartupError(page);
  await expect.poll(() => nativeSelections(page)).toHaveLength(2);
  await nativeAmend(page, { ready: 1, ranges: [[0, 20]] }, ['loadedmetadata']);
  await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([12]);
  await nativeAmend(page, { seeking: false }, ['progress']);
  expect(await playbackReports(request, negotiations[0].id)).toEqual([]);
  await nativeAmend(page, { ready: 2 }, ['loadeddata']);
  await expect.poll(() => playbackReports(request, negotiations[0].id)).toMatchObject([{ route: '/Sessions/Playing', PositionTicks: 12 * ticks }]);
  expect((await nativeObservation(page))?.plays).toEqual([12]);
});

for (const seekable of ['empty', 'short'] as const) test(`native startup recovery accepts a buffered resume with ${seekable} seekable`, async ({ page, request }) => {
  const { negotiations } = await nativePositionFixture(page, 12, false, { startup: 'offered' });
  await page.route(nativeStartupRoute, route => route.fulfill({ json: { RetryAfterMs: 1_000 } }));
  await openNativeStartup(page);
  await nativeStartupError(page);
  await expect.poll(() => nativeSelections(page)).toHaveLength(2);
  const { id } = negotiations[0];
  await nativeAmend(page, { ready: 1, ranges: [[0, Infinity]] }, ['loadedmetadata']);
  await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([12]);
  await nativeAmend(page, { ready: 2, ranges: seekable === 'short' ? [[0, 6]] : [], buffered: [[0, 6]] }, ['loadeddata']);
  await nativeAmend(page, { seeking: false }, ['seeked']);
  expect(await playbackReports(request, id)).toEqual([]);
  expect((await nativeObservation(page))?.plays).toEqual([]);
  await expect(nativeBuffered(page)).toBeVisible();
  await nativeAmend(page, { buffered: [[12, 17.85]] }, ['progress']);
  await expect.poll(() => playbackReports(request, id)).toMatchObject([{ route: '/Sessions/Playing', PositionTicks: 12 * ticks, IsPaused: false }]);
  expect((await nativeObservation(page))?.plays).toEqual([12]);
  expect(negotiations).toHaveLength(1);
  expect(await nativeSelections(page)).toHaveLength(2);
});

for (const control of ['normal', 'late', 'metadata only', 'decode', 'missing', 'wrong-attempt', 'other-origin', 'dynamic', 'touch'] as const) {
  test(`native startup recovery does not claim on ${control}`, async ({ page }) => {
    const startup = control === 'missing' || control === 'wrong-attempt' || control === 'other-origin' ? control : 'offered';
    const { negotiations } = await nativePositionFixture(page, control === 'metadata only' ? 12 : 0, control === 'dynamic', { startup, touch: control === 'touch' });
    let claims = 0;
    await page.route(nativeStartupRoute, route => { claims++; return route.fulfill({ json: { RetryAfterMs: 1_000 } }); });
    await openNativeStartup(page);
    if (control === 'normal' || control === 'late') {
      await nativeAmend(page, { ready: 2 }, ['loadedmetadata', 'loadeddata']);
      await expect.poll(async () => (await nativeObservation(page))?.plays).toEqual([0]);
      await expect(nativeBuffered(page)).toHaveCount(0);
    } else if (control === 'metadata only') {
      await nativeAmend(page, { ready: 1 }, ['loadedmetadata']);
      expect((await nativeObservation(page))?.plays).toEqual([]);
    }
    if (control !== 'normal') {
      await nativeStartupError(page, control === 'decode' ? 3 : 4);
      await expect(page.getByRole('alert')).toContainText('当前影片无法播放');
    }
    expect(claims).toBe(0);
    expect(await nativeSelections(page)).toHaveLength(1);
    expect(negotiations[0].features).toEqual(control === 'touch' ? [nativeExternalFeature, clientAssFeature, clientPgsFeature] : [nativeExternalFeature, nativeStartupFeature, clientAssFeature, clientPgsFeature]);
  });
}

for (const scenario of ['no receipt', 'malformed', 'redirect', 'parallel success', 'second error', 'stalled remount', 'overdue data', 'autoplay blocked', 'pause before data', 'play before data'] as const) {
  test(`native startup recovery handles ${scenario} without a second claim`, async ({ page, request }) => {
    const { negotiations } = await nativePositionFixture(page, 0, false, { startup: 'offered' });
    let claims = 0;
    let followed = 0;
    await page.route('**/unexpected-recovery-redirect', route => { followed++; return route.fulfill({ json: { RetryAfterMs: 1_000 } }); });
    await page.route(nativeStartupRoute, route => {
      claims++;
      if (scenario === 'no receipt') return route.fulfill({ status: 404 });
      if (scenario === 'malformed') return route.fulfill({ json: { RetryAfterMs: '1000' } });
      if (scenario === 'redirect') return route.fulfill({ status: 307, headers: { Location: '/unexpected-recovery-redirect' } });
      return route.fulfill({ json: { RetryAfterMs: 1_000 } });
    });
    await openNativeStartup(page);
    await nativeStartupError(page);
    if (scenario === 'play before data') {
      await page.locator('.player-toggle').click();
      await expect(page.locator('.player-toggle')).toHaveAttribute('aria-label', '播放');
    }
    const granted = !['no receipt', 'malformed', 'redirect', 'parallel success'].includes(scenario);
    if (granted) await expect.poll(() => nativeSelections(page)).toHaveLength(2);
    if (scenario === 'parallel success') {
      await expect.poll(() => claims).toBe(1);
      await nativeAmend(page, { ready: 2, error: undefined }, ['loadedmetadata', 'loadeddata']);
      await expect.poll(() => playbackReports(request, negotiations[0].id)).toMatchObject([{ route: '/Sessions/Playing' }]);
    } else if (scenario === 'autoplay blocked') {
      await nativeAmend(page, { ready: 2, blocked: true }, ['loadedmetadata', 'loadeddata']);
      await expect(page.getByText('点按播放继续')).toBeVisible();
      expect(await playbackReports(request, negotiations[0].id)).toEqual([]);
      await nativeAmend(page, { blocked: false });
      await page.locator('.player-big-play').click();
      await expect.poll(() => playbackReports(request, negotiations[0].id)).toMatchObject([{ route: '/Sessions/Playing' }]);
    } else if (scenario === 'pause before data' || scenario === 'play before data') {
      const paused = scenario === 'pause before data';
      await nativeAmend(page, { ready: 1 }, ['loadedmetadata']);
      expect((await nativeObservation(page))?.plays).toEqual([]);
      await page.locator('.player-toggle').click();
      await nativeAmend(page, { ready: 2 }, ['loadeddata']);
      await expect.poll(() => playbackReports(request, negotiations[0].id)).toMatchObject([{ route: '/Sessions/Playing', PositionTicks: 0, IsPaused: paused }]);
      expect((await nativeObservation(page))?.plays).toEqual(paused ? [] : [0]);
    } else {
      if (scenario === 'second error') await nativeStartupError(page);
      if (scenario === 'overdue data') {
        await page.evaluate(() => {
          const actualNow = performance.now.bind(performance);
          Object.defineProperty(performance, 'now', { value: () => actualNow() + 6_000 });
        });
        await nativeAmend(page, { ready: 2 }, ['loadedmetadata', 'loadeddata']);
      }
      await expect(page.getByRole('alert')).toContainText(granted ? '重新连接后仍无法开始播放' : '当前影片无法播放');
      await expect.poll(() => playbackReports(request, negotiations[0].id)).toMatchObject([{ route: '/Sessions/Playing/Stopped' }]);
      expect((await playbackReports(request, negotiations[0].id))[0]).not.toHaveProperty('PositionTicks');
      if (scenario === 'second error') {
        await page.getByRole('button', { name: '重试', exact: true }).click();
        await expect.poll(() => negotiations).toHaveLength(2);
        await expect.poll(() => nativeSelections(page)).toHaveLength(3);
      }
    }
    expect(claims).toBe(1);
    expect(followed).toBe(0);
    expect(await nativeSelections(page)).toHaveLength(scenario === 'second error' ? 3 : granted ? 2 : 1);
  });
}

for (const action of ['remote Stop', 'remote Stop after grant', 'seek', 'exit', 'quality change', 'account expiry', 'claim deadline'] as const) {
  test(`native startup recovery abandons obsolete work on ${action}`, async ({ page, request }) => {
    await page.clock.install();
    const { negotiations } = await nativePositionFixture(page, 12, false, { startup: 'offered', external: 'bound' });
    let sendStop: (() => void) | undefined;
    const stopAfterGrant = action === 'remote Stop after grant';
    if (action === 'remote Stop' || stopAfterGrant) await page.routeWebSocket('**/embywebsocket?*', socket => {
      sendStop = () => socket.send(JSON.stringify({ MessageType: 'Playstate', Data: { Id: 'fixture-session', Command: 'Stop' } }));
    });
    let releaseClaim!: () => void;
    const holdClaim = new Promise<void>(resolve => { releaseClaim = resolve; });
    let claims = 0;
    await page.route(nativeStartupRoute, async route => {
      claims++;
      if (!stopAfterGrant) await holdClaim;
      await route.fulfill({ json: { RetryAfterMs: 1_000 } }).catch(() => undefined);
    });
    await openNativeStartup(page);
    const grant = stopAfterGrant ? page.waitForResponse(nativeStartupRoute) : undefined;
    await nativeStartupError(page);
    await expect.poll(() => claims).toBe(1);
    try {
      if (action === 'seek') {
        await page.getByRole('button', { name: '后退 10 秒（←）' }).click();
      } else if (action === 'quality change') {
        await selectNativeQuality(page, '480p');
      } else if (action === 'remote Stop' || stopAfterGrant) {
        await expect.poll(() => Boolean(sendStop)).toBe(true);
        if (grant) {
          expect(await (await grant).json()).toEqual({ RetryAfterMs: 1_000 });
          await page.clock.runFor(250);
          expect(await nativeSelections(page)).toHaveLength(1);
        }
        sendStop!();
      } else if (action === 'account expiry') {
        await page.route('**/emby/DisplayPreferences/*', route => route.fulfill({ status: 401 }));
        await selectSubtitle(page, -1);
      } else if (action === 'claim deadline') {
        await page.clock.fastForward(7_000);
      } else {
        await page.keyboard.press('Escape');
      }
      if (action === 'seek' || action === 'quality change') {
        await expect.poll(() => negotiations.map(value => value.seconds)).toEqual([12, action === 'seek' ? 2 : 12]);
        await expect.poll(() => nativeSelections(page)).toHaveLength(2);
      } else if (action === 'account expiry') {
        await expect(page.getByRole('button', { name: '登录', exact: true })).toBeVisible();
      } else if (action === 'claim deadline') {
        await expect(page.getByRole('alert')).toContainText('当前影片无法播放');
      } else {
        await expect(page).toHaveURL(/#\/detail\/guitu$/);
      }
    } finally { releaseClaim(); }
    await page.clock.fastForward(7_000);
    const selections = (await nativeSelections(page))!;
    expect(selections.filter(value => value.source === selections[0].source)).toHaveLength(1);
    const reports = await playbackReports(request, negotiations[0].id);
    if (action !== 'account expiry') expect(reports).toMatchObject([{ route: '/Sessions/Playing/Stopped' }]);
    else expect(reports).toEqual([]);
    expect(claims).toBe(1);
  });
}

test('native startup recovery waits for the retiring play before negotiating a second replacement', async ({ page, request }) => {
  const { negotiations } = await nativePositionFixture(page, 12, false, { startup: 'offered' });
  let releaseClaim!: () => void;
  let releaseStop!: () => void;
  const holdClaim = new Promise<void>(resolve => { releaseClaim = resolve; });
  const holdStop = new Promise<void>(resolve => { releaseStop = resolve; });
  let claims = 0;
  let stopping = false;
  await page.route(nativeStartupRoute, async route => {
    claims++;
    await holdClaim;
    await route.fulfill({ json: { RetryAfterMs: 1_000 } }).catch(() => undefined);
  });
  await page.route('**/emby/Sessions/Playing/Stopped', async route => {
    stopping = true;
    await holdStop;
    await route.continue();
  });
  try {
    await openNativeStartup(page);
    await nativeStartupError(page);
    await expect.poll(() => claims).toBe(1);
    await page.getByRole('button', { name: '后退 10 秒（←）' }).click();
    await expect.poll(() => stopping).toBe(true);
    await selectNativeQuality(page, '480p');
    expect(negotiations).toHaveLength(1);
    releaseStop();
    await expect.poll(() => negotiations).toHaveLength(2);
    await expect.poll(() => nativeSelections(page)).toHaveLength(2);
    const [old, latest] = (await nativeSelections(page))!;
    expect(latest.source).not.toBe(old.source);
    expect(negotiations[1].seconds).toBe(2);
    await expect.poll(() => playbackReports(request, negotiations[0].id)).toMatchObject([{ route: '/Sessions/Playing/Stopped' }]);
    expect(await playbackReports(request, negotiations[1].id)).toEqual([]);
  } finally { releaseClaim(); releaseStop(); }
});

test('native startup recovery never posts an obsolete playback negotiation', async ({ page }) => {
  const { negotiations } = await nativePositionFixture(page, 0, false, { startup: 'offered' });
  let releaseDefaults!: () => void;
  let staleRouteDone!: () => void;
  const blockedDefaults = new Promise<void>(resolve => { releaseDefaults = resolve; });
  const staleRouteFinished = new Promise<void>(resolve => { staleRouteDone = resolve; });
  let reads = 0;
  await page.route(/\/emby\/Users\/[^/]+\/Items\/guitu\?/, async route => {
    const ordinal = ++reads;
    if (ordinal === 1) {
      const response = await route.fetch();
      const item = await response.json() as MediaItem;
      // Make the initial details leave an audio preference unresolved. The
      // second GET is the asynchronous defaults lookup before PlaybackInfo.
      item.MediaStreams = item.MediaStreams?.filter(stream => stream.Type !== 'Audio');
      for (const source of item.MediaSources ?? []) {
        delete source.DefaultAudioStreamIndex;
        source.MediaStreams = source.MediaStreams?.filter(stream => stream.Type !== 'Audio');
      }
      await route.fulfill({ json: item });
    } else if (ordinal === 2) {
      await blockedDefaults;
      await route.fulfill({ json: {} }).catch(() => undefined);
      staleRouteDone();
    } else {
      await route.fallback();
    }
  });
  try {
    await signIn(page);
    await page.goto('/#/player/guitu');
    await expect.poll(() => reads).toBe(2);
    const aborted = page.waitForEvent('requestfailed', { predicate: request => /\/emby\/Users\/[^/]+\/Items\/guitu\?/.test(request.url()) });
    await selectNativeQuality(page, '480p');
    expect((await aborted).failure()?.errorText).toBe('net::ERR_ABORTED');
    await expect.poll(() => nativeSelections(page)).toHaveLength(1);
    releaseDefaults();
    await staleRouteFinished;
    expect(negotiations).toHaveLength(1);
  } finally { releaseDefaults(); }
});

test('native HLS waits for the real position through a track change and Off while playing', async ({ page, request }) => {
  const { selections, negotiations } = await nativePositionFixture(page);
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(async () => (await nativeObservation(page))?.plays).toEqual([0]);
  await expect.poll(async () => (await playbackReports(request, negotiations[0].id)).length).toBe(1);
  await nativeAmend(page, { time: 7 }, ['timeupdate']);
  await selectSubtitle(page, 13);
  const progress = page.getByRole('slider', { name: '播放进度' });
  for (const [ordinal, track] of [[1, 13], [2, -1]] as const) {
    if (track < 0) await selectSubtitle(page, track);
    await expect.poll(() => selections[ordinal]).toBe(track);
    await expect(page.locator('.is-positioning-native')).toHaveCount(1);
    await expect(nativeBuffered(page)).toBeVisible();
    const { id, seconds } = negotiations[ordinal];
    expect(seconds).toBe(7);
    await nativeAmend(page, { ranges: [[0, 3], [8, 9]] }, ['progress', 'timeupdate', 'ended']);
    expect(await nativeObservation(page)).toMatchObject({ clock: { time: 0, paused: true }, seeks: [], plays: [] });
    await expect(progress).toHaveAttribute('aria-valuenow', '7');
    expect(await playbackReports(request, id)).toEqual([]);

    // A longer seekable range can arrive with no DOM event.
    await nativeAmend(page, { ranges: [[0, 9]] });
    await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([7]);
    await nativeAmend(page, { seeking: false }, ['progress']);
    expect((await nativeObservation(page))?.plays).toEqual([]);
    await nativeAmend(page, { ready: 1 }, ['seeked']);
    await expect(progress).toHaveAttribute('aria-valuenow', '7');
    expect(await playbackReports(request, id)).toEqual([]);
    await nativeAmend(page, { ready: 2 }, ['canplay']);
    await expect.poll(async () => (await nativeObservation(page))?.plays).toEqual([7]);
    await expect(nativeBuffered(page)).toHaveCount(0);
    await expect.poll(() => playbackReports(request, id)).toMatchObject([{ route: '/Sessions/Playing', PositionTicks: 7 * ticks, IsPaused: false }]);
  }
  expect(selections).toEqual([3, 13, -1]);
});

test('native HLS applies the latest paused target without reporting the superseded seek', async ({ page, request }) => {
  const { negotiations } = await nativePositionFixture(page);
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(async () => (await nativeObservation(page))?.plays).toEqual([0]);
  await nativeAmend(page, { time: 7, ranges: [[0, 30]] }, ['timeupdate']);
  await page.locator('.player-toggle').click();
  await expect.poll(async () => (await nativeObservation(page))?.clock.paused).toBe(true);
  await selectSubtitle(page, 13);
  await expect(page.locator('.is-positioning-native')).toHaveCount(1);
  expect(negotiations[1].seconds).toBe(7);
  const id = negotiations[1].id;
  await nativeAmend(page, { ranges: [[0, 9]] }, ['progress']);
  await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([7]);
  await page.getByRole('button', { name: '快进 10 秒（→）' }).evaluate((button: HTMLButtonElement) => { button.click(); button.click(); });
  await expect(page.getByRole('slider', { name: '播放进度' })).toHaveAttribute('aria-valuenow', '27');
  await nativeAmend(page, { ranges: [[0, 30]] }, ['progress']);
  expect((await nativeObservation(page))?.seeks).toEqual([7]);
  await nativeAmend(page, { seeking: false }, ['seeked']);
  await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([7, 27]);
  expect(await playbackReports(request, id)).toEqual([]);
  await nativeAmend(page, { seeking: false }, ['seeked']);
  await expect(nativeBuffered(page)).toHaveCount(0);
  expect(await nativeObservation(page)).toMatchObject({ clock: { time: 27, paused: true }, plays: [] });
  await expect.poll(() => playbackReports(request, id)).toMatchObject([{ route: '/Sessions/Playing', PositionTicks: 27 * ticks, IsPaused: true }]);
  await page.locator('.player-toggle').click();
  await expect.poll(async () => (await nativeObservation(page))?.plays).toEqual([27]);
});

test('native HLS cancels obsolete position waits on replacement and exit', async ({ page, request }) => {
  await page.clock.install();
  const { negotiations } = await nativePositionFixture(page, 7);
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect(page.locator('.is-positioning-native')).toHaveCount(1);
  await nativeAmend(page, { ranges: [[0, 9]] }, ['progress']);
  await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([7]);
  await selectSubtitle(page, -1);
  await expect.poll(() => negotiations.length).toBe(2);
  await expect(page.locator('.is-positioning-native')).toHaveCount(1);
  await nativeAmend(page, {}, ['seeked', 'canplay', 'timeupdate']);
  expect(await nativeObservation(page)).toMatchObject({ clock: { time: 0, paused: true }, seeks: [], plays: [] });
  await page.keyboard.press('Escape');
  await expect(page).toHaveURL(/#\/detail\/guitu$/);
  await page.clock.fastForward(31_000);
  for (const { id } of negotiations) {
    await expect.poll(() => playbackReports(request, id)).toMatchObject([{ route: '/Sessions/Playing/Stopped' }]);
    expect((await playbackReports(request, id))[0]).not.toHaveProperty('PositionTicks');
  }
});

test('native HLS can retry an unavailable position without losing the updated pause intent', async ({ page, request }) => {
  await page.clock.install();
  const { negotiations } = await nativePositionFixture(page, 7);
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect(page.locator('.is-positioning-native')).toHaveCount(1);
  await expect(page.locator('.player-toggle')).toHaveAttribute('aria-label', '暂停');
  await page.locator('.player-toggle').click();
  await expect(page.locator('.player-toggle')).toHaveAttribute('aria-label', '播放');
  expect(await nativeObservation(page)).toMatchObject({ clock: { time: 0, paused: true }, seeks: [], plays: [] });
  await page.clock.fastForward(31_000);
  await expect(page.getByRole('alert')).toContainText('无法跳转到所选播放位置');
  await expect.poll(() => playbackReports(request, negotiations[0].id)).toMatchObject([{ route: '/Sessions/Playing/Stopped' }]);
  expect((await playbackReports(request, negotiations[0].id))[0]).not.toHaveProperty('PositionTicks');
  await page.getByRole('button', { name: '重试', exact: true }).click();
  await expect.poll(() => negotiations.map(value => value.seconds)).toEqual([7, 7]);
  await expect(page.locator('.is-positioning-native')).toHaveCount(1);
  await nativeAmend(page, { ranges: [[0, 9]] }, ['progress']);
  await expect.poll(async () => (await nativeObservation(page))?.seeks).toEqual([7]);
  await nativeAmend(page, { seeking: false }, ['seeked']);
  await expect(nativeBuffered(page)).toHaveCount(0);
  expect((await nativeObservation(page))?.plays).toEqual([]);
  await expect.poll(() => playbackReports(request, negotiations[1].id)).toMatchObject([{ route: '/Sessions/Playing', PositionTicks: 7 * ticks, IsPaused: true }]);
});

test('native HLS leaves leased dynamic sources out of the finite position wait', async ({ page }) => {
  await nativePositionFixture(page, 7, true);
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(async () => (await nativeObservation(page))?.plays).toEqual([7]);
  await expect(page.locator('.is-positioning-native')).toHaveCount(0);
});

const vttType = 'text/vtt; charset=utf-8';
const earlyCue = 'Caption while playing';
const soughtCue = 'Caption after seek';
const subtitleRoute = (mode: 'direct' | 'hls') => mode === 'hls' ? '**/__fixture/growing/subtitles-0-*.vtt' : `**${directSubtitle}?*`;

function pendingSubtitle(route: Route, status: 429 | 503, retryAfter = '2') {
  return route.fulfill({ status, headers: { 'Retry-After': retryAfter, 'Cache-Control': 'no-store', 'X-Goby-Subtitle-Preparing': '1' },
    json: { ResponseStatus: { ErrorCode: status === 429 ? 'subtitle_extraction_busy' : 'subtitle_preparing' } } });
}

function completeExternalText(route: Route, name: string, mse = false) {
  const later = mse ? '00:00:06.100 --> 00:00:08.900' : '00:00:19.000 --> 00:00:27.900';
  const first = mse ? '00:00:00.300 --> 00:00:05.900' : '00:00:00.500 --> 00:00:12.000';
  return route.fulfill({ contentType: vttType, body: `WEBVTT\n\n${first}\n${name}\n\n${later}\n${name} after seek\n` });
}

test('native HLS external text arrives after decoded video and follows the paused source clock', async ({ page, request }) => {
  const { negotiations } = await nativeTrackFixture(page, { resumeAt: 6, external: 'bound' });
  const attempts: string[] = [];
  let ready = false;
  await page.route(externalTextRoute, route => {
    attempts.push(route.request().headers().prefer);
    if (!ready) return pendingSubtitle(route, attempts.length === 1 ? 503 : 429, '1');
    return completeExternalText(route, 'Source caption');
  });
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect(page.getByText('正在准备字幕…')).toBeVisible();
  await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(6.6);
  const first = await videoState(page);
  expect(first.frames).toBeGreaterThan(0);
  expect(first.audioBytes).toBeGreaterThan(0);
  expect(negotiations[0]).toMatchObject({ seconds: 6, features: [nativeExternalFeature, clientAssFeature, clientPgsFeature] });
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
  await expect.poll(() => attempts.length).toBeGreaterThanOrEqual(2);
  await addNativeTrack(page, 3, 'Unowned legacy caption', 'hidden');
  ready = true;
  await expect(page.locator('.player-subtitles')).toHaveText('Source caption');
  expect(attempts.every(value => value === 'respond-async')).toBe(true);
  await page.mouse.move(650, 810);
  await page.locator('.player-toggle').click();
  const progress = page.getByRole('slider', { name: '播放进度' });
  const bounds = (await progress.boundingBox())!;
  await progress.click({ position: { x: bounds.width * 21 / 30, y: 8 } });
  await expect(page.locator('.player-subtitles')).toHaveText('Source caption after seek');
  expect(await videoState(page)).toMatchObject({ paused: true, src: first.src });
  expect(negotiations).toHaveLength(1);
  const events = await playbackReports(request, negotiations[0].id);
  expect(events.filter(event => event.route === '/Sessions/Playing')).toHaveLength(1);
  expect(events[0].PositionTicks).toBeGreaterThanOrEqual(59_000_000);
});

test('native HLS external text switches A/B/Off without stopping the video session', async ({ page, request }) => {
  const { selections, negotiations } = await nativeTrackFixture(page, { resumeAt: 0, external: 'bound' });
  const attempts: number[] = [];
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  await page.route(externalTextRoute, async route => {
    const index = Number(new URL(route.request().url()).pathname.split('/').at(-3));
    attempts.push(index);
    if (index === 3 && attempts.length === 1) await held;
    await completeExternalText(route, index === 3 ? 'First caption' : 'Second caption').catch(() => undefined);
  });
  try {
    await signIn(page);
    const firstRequest = page.waitForRequest(externalTextRoute);
    await page.goto('/#/player/guitu');
    const pending = await firstRequest;
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(0.7);
    await page.mouse.move(650, 810);
    await page.locator('.player-toggle').click();
    await expect.poll(async () => (await videoState(page)).paused).toBe(true);
    const before = await videoState(page);
    const aborted = page.waitForEvent('requestfailed', value => value === pending);
    await selectSubtitle(page, 13);
    expect((await aborted).failure()?.errorText).toBe('net::ERR_ABORTED');
    await expect(page.locator('.player-subtitles')).toHaveText('Second caption');
    release();
    await selectSubtitle(page, 3);
    await expect(page.locator('.player-subtitles')).toHaveText('First caption');
    await selectSubtitle(page, -1);
    await expect(page.locator('.player-subtitles')).toHaveCount(0);
    await expect(page.locator('.player-video track')).toHaveCount(0);
    expect(await videoState(page)).toMatchObject({ time: before.time, paused: true, src: before.src });
    expect(attempts).toEqual([3, 13, 3]);
    expect(selections).toEqual([3]);
    expect(negotiations).toHaveLength(1);
    await expect.poll(async () => {
      const events = await playbackReports(request, negotiations[0].id);
      return events.filter(event => event.route === '/Sessions/Playing/Progress').at(-1);
    }).toMatchObject({ SubtitleStreamIndex: -1, IsPaused: true });
    expect((await playbackReports(request, negotiations[0].id)).some(event => event.route.endsWith('/Stopped'))).toBe(false);
  } finally { release(); }
});

for (const fail of ['invalid binding', 'unmarked limit'] as const) {
  test(`native HLS external text handles ${fail} without reattaching A/V`, async ({ page }) => {
    const { negotiations } = await nativeTrackFixture(page, { resumeAt: 0, external: fail === 'invalid binding' ? 'invalid' : 'bound' });
    let requests = 0;
    await page.route(externalTextRoute, route => {
      requests += 1;
      return route.fulfill({ status: 429, headers: { 'Retry-After': '1' }, json: { ResponseStatus: { ErrorCode: 'subtitle_limit' } } });
    });
    await signIn(page);
    await page.goto('/#/player/guitu');
    await expect(page.getByText('字幕暂不可用')).toBeVisible();
    const before = await videoState(page);
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(before.time + 1.2);
    expect((await videoState(page)).src).toBe(before.src);
    expect(requests).toBe(fail === 'invalid binding' ? 0 : 1);
    expect(negotiations).toHaveLength(1);
    await expect(page.locator('.player-error')).toHaveCount(0);
  });
}

test('MSE external text waits independently through 503 and 429, then follows the paused source clock', async ({ page, request }) => {
  const fixture = await playbackFixture(page, 'external', { resumeAt: 3.4, selected: 13 });
  const attempts: number[] = [];
  let ready = false;
  await page.route(externalTextRoute, route => {
    expect(route.request().headers().prefer).toBe('respond-async');
    attempts.push(captionIndex(route));
    if (!ready) return pendingSubtitle(route, attempts.length === 1 ? 503 : 429, '1');
    return completeExternalText(route, 'Source caption', true);
  });
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect(page.getByText('正在准备字幕…')).toBeVisible();
  await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(3.55);
  const first = await videoState(page);
  await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(first.frames + 4);
  expect(first.src).toMatch(/^blob:/);
  expect((await videoState(page)).audioBytes).toBeGreaterThan(0);
  expect(fixture.declaredFeatures).toEqual([[mseExternalFeature, clientAssFeature, clientPgsFeature]]);
  expect(fixture.renditionRequests).toEqual([]);
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
  await expect.poll(() => attempts.length).toBeGreaterThanOrEqual(2);
  await page.mouse.move(650, 810);
  await page.locator('.player-toggle').click();
  await expect.poll(async () => (await videoState(page)).paused).toBe(true);
  await addNativeTrack(page, 13, 'Unowned caption', 'hidden');
  ready = true;
  await expect(page.locator('.player-subtitles')).toHaveText('Source caption');
  const slider = page.getByRole('slider', { name: '播放进度' });
  const { width } = (await slider.boundingBox())!;
  await slider.click({ position: { x: width * 6.7 / 9, y: 8 } });
  await expect(page.locator('.player-subtitles')).toHaveText('Source caption after seek');
  await slider.click({ position: { x: width * 6 / 9, y: 8 } });
  await expect(page.locator('.player-subtitles')).toHaveCount(0);
  expect(await videoState(page)).toMatchObject({ paused: true, src: first.src });
  expect(attempts.every(index => index === 13)).toBe(true);
  expect(fixture.negotiations).toEqual([3.4]);
  expect(fixture.retirements).toEqual([]);
  const reports = await playbackReports(request, fixture.playIDs[0]);
  expect(reports.filter(event => event.route === '/Sessions/Playing')).toEqual([expect.objectContaining({ SubtitleStreamIndex: 13, PositionTicks: expect.any(Number) })]);
  expect(reports[0].PositionTicks).toBeGreaterThanOrEqual(33_500_000);
});

test('MSE external text switches A/B/Off while paused without retiring A/V or showing a stale cue', async ({ page, request }) => {
  const fixture = await playbackFixture(page, 'external');
  const attempts: number[] = [];
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  await page.route(externalTextRoute, async route => {
    const index = captionIndex(route);
    attempts.push(index);
    if (attempts.length === 1) await held;
    await completeExternalText(route, index === 3 ? 'First caption' : 'Second caption', true).catch(() => undefined);
  });
  try {
    await signIn(page);
    const firstRequest = page.waitForRequest(externalTextRoute);
    await page.goto('/#/player/guitu');
    const pending = await firstRequest;
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(0.6);
    await page.mouse.move(650, 810);
    await page.locator('.player-toggle').click();
    await expect.poll(async () => (await videoState(page)).paused).toBe(true);
    const before = await videoState(page);
    const element = await page.locator('.player-video').elementHandle();
    const aborted = page.waitForEvent('requestfailed', value => value === pending);
    await selectSubtitle(page, 13);
    expect((await aborted).failure()?.errorText).toBe('net::ERR_ABORTED');
    await expect(page.locator('.player-subtitles')).toHaveText('Second caption');
    release();
    await selectSubtitle(page, 3);
    await expect(page.locator('.player-subtitles')).toHaveText('First caption');
    await selectSubtitle(page, -1);
    await expect(page.locator('.player-subtitles')).toHaveCount(0);
    await expect(page.locator('.player-video track')).toHaveCount(0);
    expect(await element!.evaluate(node => node === document.querySelector('.player-video'))).toBe(true);
    expect(await videoState(page)).toMatchObject({ time: before.time, paused: true, src: before.src });
    expect(attempts).toEqual([3, 13, 3]);
    expect(fixture.negotiations).toEqual([0]);
    expect(fixture.retirements).toEqual([]);
    expect(fixture.renditionRequests).toEqual([]);
    await expect.poll(async () => (await playbackReports(request, fixture.playIDs[0])).filter(event => event.route === '/Sessions/Playing/Progress').at(-1))
      .toMatchObject({ SubtitleStreamIndex: -1, IsPaused: true, PositionTicks: Math.round(before.time * ticks) });
    const reports = await playbackReports(request, fixture.playIDs[0]);
    expect(reports.filter(event => event.route === '/Sessions/Playing')).toHaveLength(1);
    expect(reports.some(event => event.route.endsWith('/Stopped'))).toBe(false);
    expect(reports).toContainEqual(expect.objectContaining({ route: '/Sessions/Playing/Progress', SubtitleStreamIndex: 13, IsPaused: true }));
  } finally { release(); }
});

test('MSE external text starts Off and cancels selected text at playback exit', async ({ page, request }) => {
  const fixture = await playbackFixture(page, 'external', { selected: -1 });
  await page.route(externalTextRoute, route => pendingSubtitle(route, 503, '1'));
  const attempts: number[] = [];
  page.on('request', request => {
    const match = /\/Subtitles\/(\d+)\/0\/Stream\.vtt$/.exec(new URL(request.url()).pathname);
    if (match) attempts.push(Number(match[1]));
  });
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(0.5);
  expect(attempts).toEqual([]);
  await selectSubtitle(page, 13);
  await expect(page.getByText('正在准备字幕…')).toBeVisible();
  await expect.poll(() => attempts).toEqual([13]);
  await page.mouse.move(650, 810);
  await page.locator('.player-back').click();
  await expect(page.locator('.player-video')).toHaveCount(0);
  await expect.poll(() => fixture.retirements).toEqual(['DELETE']);
  await expect.poll(async () => (await playbackReports(request, fixture.playIDs[0])).filter(event => event.route.endsWith('/Stopped'))).toHaveLength(1);
  let late: import('@playwright/test').Request | undefined;
  try { late = await page.waitForRequest(externalTextRoute, { timeout: 1_300 }); } catch { /* No retry should survive exit. */ }
  expect(late).toBeUndefined();
  expect(attempts).toEqual([13]);
  expect(fixture.negotiations).toEqual([0]);
});

test('MSE external text aborts an in-flight caption when the login expires', async ({ page }) => {
  const fixture = await playbackFixture(page, 'external', { selected: -1 });
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  await page.route(externalTextRoute, async route => {
    await held;
    await completeExternalText(route, 'Obsolete caption', true).catch(() => undefined);
  });
  try {
    await signIn(page);
    await page.goto('/#/player/guitu');
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(0.5);
    const caption = page.waitForRequest(externalTextRoute);
    const rejected = page.waitForResponse(response => response.status() === 401 && new URL(response.url()).pathname === '/emby/Sessions/Playing/Progress');
    await page.route('**/emby/Sessions/Playing/Progress', async route => {
      await caption;
      await route.fulfill({ status: 401, json: { ResponseStatus: { ErrorCode: 'unauthorized' } } });
    });
    const aborted = page.waitForEvent('requestfailed', request => /\/Subtitles\/13\/0\/Stream\.vtt$/.test(new URL(request.url()).pathname));
    await selectSubtitle(page, 13);
    await rejected;
    expect((await aborted).failure()?.errorText).toBe('net::ERR_ABORTED');
    await expect(page.getByRole('button', { name: '登录', exact: true })).toBeVisible();
    release();
    await expect(page.locator('.player-video, .player-subtitles')).toHaveCount(0);
    expect(fixture.negotiations).toEqual([0]);
  } finally { release(); }
});

for (const terminal of ['invalid binding', 'unmarked 429', 'partial VTT'] as const) {
  test(`MSE external text rejects ${terminal} without interrupting video`, async ({ page }) => {
    const fixture = await playbackFixture(page, 'external', { binding: terminal === 'invalid binding' ? 'invalid' : undefined });
    let attempts = 0;
    await page.route(externalTextRoute, route => {
      attempts++;
      if (terminal === 'partial VTT') return route.fulfill({ status: 206, contentType: vttType, body: 'WEBVTT\n\n' });
      return route.fulfill({ status: 429, headers: { 'Retry-After': '1' } });
    });
    await signIn(page);
    await page.goto('/#/player/guitu');
    await expect(page.getByText('字幕暂不可用')).toBeVisible();
    const before = await videoState(page);
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(before.time + 1.2);
    expect(attempts).toBe(terminal === 'invalid binding' ? 0 : 1);
    expect(fixture.negotiations).toEqual([0]);
    expect(fixture.retirements).toEqual([]);
    await expect(page.locator('.player-error')).toHaveCount(0);
  });
}

test('MSE keeps HLS renditions when external text is not confirmed', async ({ page }) => {
  const fixture = await playbackFixture(page, 'external', { binding: 'missing' });
  await page.route('**/__fixture/growing/subtitles-0-*.vtt', route => route.fulfill({ contentType: vttType,
    body: 'WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:139080\n\n00:00:00.000 --> 00:00:04.000\nLegacy rendition\n' }));
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect(page.locator('.player-subtitles')).toHaveText('Legacy rendition');
  expect(fixture.declaredFeatures).toEqual([[mseExternalFeature, clientAssFeature, clientPgsFeature]]);
  expect(fixture.renditionRequests).toContain(subtitlePlaylist);
  await expect(page.locator('.player-video track[src^="blob:"]')).toHaveCount(0);
});

for (const mode of ['hls', 'direct'] as const) {
  test(`${mode} renders delayed VTT cues while A/V plays and seeks without another PlaybackInfo`, async ({ page }) => {
    const fixture = await playbackFixture(page, mode);
    const attempts: number[] = [];
    let asyncPreference: string | undefined;
    const pending = mode === 'hls' ? 503 : 429;
    const vtt = (index: number) => index < 2
      ? `WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:139080\n\n00:00:00.000 --> 00:00:05.900\n${earlyCue}\n`
      : `WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:139080\n\n00:00:06.200 --> 00:00:08.900\n${soughtCue}\n`;
    let released = false;
    let sought = false;
    await page.route(subtitleRoute(mode), route => {
      const index = Number(new URL(route.request().url()).pathname.match(/-(\d)\.vtt$/)?.[1] ?? 0);
      asyncPreference = route.request().headers().prefer;
      attempts.push(index);
      if (!released || index === 2 && !sought) return pendingSubtitle(route, pending);
      const body = mode === 'hls' ? vtt(index) : `WEBVTT\n\n00:00:00.000 --> 00:00:12.000\n${earlyCue}\n\n00:00:20.000 --> 00:00:28.000\n${soughtCue}\n`;
      return route.fulfill({ contentType: vttType, body });
    });

    await signIn(page);
    await page.goto('/#/player/guitu');
    await expect.poll(() => attempts.length).toBeGreaterThan(0);
    expect(asyncPreference).toBe(mode === 'hls' ? 'respond-async' : undefined);
    await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
    const first = await videoState(page);
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(first.time + 0.3);
    expect((await videoState(page)).audioBytes).toBeGreaterThan(0);
    await expect(page.locator('.player-subtitles')).toHaveCount(0);

    released = true;
    await expect(page.locator('.player-subtitles')).toHaveText(earlyCue);
    expect(attempts.filter(index => index === 0).length).toBeGreaterThanOrEqual(2);
    expect((await videoState(page)).frames).toBeGreaterThan(first.frames);

    const target = mode === 'hls' ? 6.7 : 21;
    await page.mouse.move(650, 810);
    const progress = page.getByRole('slider', { name: '播放进度' });
    const width = (await progress.boundingBox())!.width;
    const duration = Number(await progress.getAttribute('aria-valuemax'));
    await progress.click({ position: { x: width * target / duration, y: 8 } });
    sought = true;
    await expect(page.locator('.player-subtitles')).toHaveText(soughtCue);
    const after = await videoState(page);
    expect(after.time).toBeGreaterThan(target - 0.15);
    expect(after.paused).toBe(false);
    expect(after.src).toBe(first.src);
    expect(fixture.negotiations).toEqual([0]);
    await expect(page.locator('.player-error')).toHaveCount(0);
  });
}

for (const terminal of ['unmarked 503', 'HTML 200', 'empty 204', 'login redirect'] as const) {
  test(`${terminal} ends HLS subtitle requests without restarting video`, async ({ page }) => {
    const fixture = await playbackFixture(page, 'hls');
    const login = '/__fixture/growing/subtitle-login';
    let requests = 0;
    let loginRequests = 0;
    page.on('request', request => { if (new URL(request.url()).pathname === login) loginRequests += 1; });
    await page.route(subtitleRoute('hls'), route => {
      requests += 1;
      if (terminal === 'HTML 200') return route.fulfill({ contentType: 'text/html', body: '<form>Sign in</form>' });
      if (terminal === 'empty 204') return route.fulfill({ status: 204 });
      if (terminal === 'login redirect') return route.fulfill({ status: 302, headers: { Location: login } });
      return route.fulfill({ status: 503, headers: { 'Retry-After': '2', 'Cache-Control': 'no-store' },
        json: { ResponseStatus: { ErrorCode: 'subtitle_extraction_failed' } } });
    });
    await signIn(page);
    await page.goto('/#/player/guitu');
    await expect.poll(() => requests).toBe(1);
    await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
    const first = await videoState(page);
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(first.time + 2.2);
    expect(requests).toBe(1);
    expect(loginRequests).toBe(0);
    expect((await videoState(page)).src).toBe(first.src);
    expect(fixture.negotiations).toEqual([0]);
    await expect(page.locator('.player-error')).toHaveCount(0);
  });
}

for (const mode of ['hls', 'direct'] as const) {
  test(`${mode} cancels pending subtitle retries when the track is turned off`, async ({ page }) => {
    const fixture = await playbackFixture(page, mode);
    const pattern = mode === 'hls' ? '**/__fixture/growing/subtitles-0-*.vtt' : `**${directSubtitle}?*`;
    let requests = 0;
    await page.route(pattern, route => {
      requests += 1;
      return pendingSubtitle(route, 503);
    });
    await signIn(page);
    await page.goto('/#/player/guitu');
    await expect.poll(() => requests).toBeGreaterThan(0);
    await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
    await page.getByRole('button', { name: '字幕', exact: true }).click();
    await page.getByRole('option', { name: '关闭', exact: true }).click();
    const previousRequests = requests;
    await expect.poll(() => fixture.selections).toEqual(mode === 'hls' ? [3, -1] : [3]);
    await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(2.2);
    expect(requests).toBe(previousRequests);
    await expect(page.locator('.player-subtitles')).toHaveCount(0);
    await expect(page.locator('.player-error')).toHaveCount(0);
  });
}

test('clamps Retry-After and expires marked subtitle failures without disturbing playback', async ({ page }) => {
  const fixture = await playbackFixture(page, 'direct');
  await page.clock.install();
  let requests = 0;
  await page.route(subtitleRoute('direct'), route => {
    requests += 1;
    return pendingSubtitle(route, 503, '999');
  });
  await signIn(page);
  await page.goto('/#/player/guitu');
  await expect.poll(() => requests).toBe(1);
  await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
  await page.clock.fastForward(5_100);
  await expect.poll(() => requests).toBe(2);
  await page.clock.fastForward(185_000);
  const at = (await videoState(page)).time;
  await expect.poll(async () => (await videoState(page)).time).toBeGreaterThan(at + 0.3);
  expect(requests).toBe(2);
  expect(fixture.negotiations).toEqual([0]);
  await expect(page.locator('.player-error')).toHaveCount(0);
});

test('leaving playback aborts its in-flight standalone subtitle request', async ({ page }) => {
  await playbackFixture(page, 'direct');
  let release!: () => void;
  const response = new Promise<void>(resolve => { release = resolve; });
  await page.route(subtitleRoute('direct'), async route => {
    await response;
    await route.fulfill({ contentType: vttType, body: `WEBVTT\n\n00:00:00.000 --> 00:00:12.000\n${earlyCue}\n` });
  });
  await signIn(page);
  const started = page.waitForEvent('request', request => request.url().includes(directSubtitle));
  await page.goto('/#/player/guitu');
  const subtitleRequest = await started;
  await expect.poll(async () => (await videoState(page)).frames).toBeGreaterThan(0);
  const aborted = page.waitForEvent('requestfailed', request => request === subtitleRequest);
  try {
    await page.keyboard.press('Escape');
    await expect(page).toHaveURL(/#\/detail\/guitu$/);
    expect((await aborted).failure()?.errorText).toBe('net::ERR_ABORTED');
    await expect(page.locator('.player-video')).toHaveCount(0);
  } finally {
    release();
  }
});
