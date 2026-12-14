import { expect, test, type Page } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18080').replace(/\/+$/, '');
const USERNAME = process.env.GOBY_E2E_USER || 'alice';
const PASSWORD = process.env.GOBY_E2E_PASS || 'alice-e2e-pass';
const EXPECTED_LIBRARY = process.env.GOBY_E2E_LIBRARY || 'Movies';
const EXPECTED_ITEM = process.env.GOBY_E2E_ITEM || 'Cosmos Demo';
const TRANSCODE_VCODEC = (process.env.GOBY_E2E_TRANSCODE_VCODEC || 'av1').trim().toLowerCase();
const TRANSCODE_ACODEC = (process.env.GOBY_E2E_TRANSCODE_ACODEC || 'opus').trim().toLowerCase();

const FIVE_HOURS_MS = 5 * 60 * 60 * 1000;

interface LoginResponse {
  access_token: string;
  token_type: string;
  session_id: number;
}

interface UserItemSummary {
  watched: boolean;
  position_ms: number;
  play_count: number;
  favorite: boolean;
  last_played_unix: number;
}

interface ItemSummary {
  id: number;
  library_id: number;
  kind: string;
  title: string;
  duration_ms?: number;
  user_state: UserItemSummary;
}

interface HomeResponse {
  views: Array<{ id: number; name: string; kind: string; item_count: number }>;
  resume: ItemSummary[];
  next_up: ItemSummary[];
  latest: ItemSummary[];
}

interface PlaybackSessionResponse {
  playback_id: string;
  intent_revision: number;
  plan_revision: number;
  session_id: number;
  item_id: number;
  asset_id: number;
  media_revision: number;
  tier: string;
  profile_hash: string;
  stream_url: string;
  ticket: string;
  expires_at_unix_ms: number;
  duration_ms: number;
  position_ms: number;
  grid_duration_ms: number;
}

interface VideoState {
  readyState: number;
  currentTime: number;
  duration: number;
  paused: boolean;
  muted: boolean;
  videoWidth: number;
  videoHeight: number;
  errorCode: number | null;
  errorMessage: string | null;
}

interface Mp4Box {
  type: string;
  dataStart: number;
  end: number;
}

interface InitTrackMeta {
  trackId: number;
  timescale: number;
  handler: string;
}

interface ParsedTraf {
  trackId: number;
  baseMediaDecodeTime: bigint;
}

interface ParsedMoof {
  sequenceNumber: number;
  tracks: ParsedTraf[];
}

function readAscii(bytes: Uint8Array, offset: number, length: number): string {
  let out = '';
  for (let i = 0; i < length; i += 1) {
    out += String.fromCharCode(bytes[offset + i]);
  }
  return out;
}

function iterBoxes(bytes: Uint8Array, start: number, end: number): Mp4Box[] {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const boxes: Mp4Box[] = [];
  let pos = start;
  while (pos + 8 <= end) {
    const size32 = view.getUint32(pos, false);
    const type = readAscii(bytes, pos + 4, 4);
    let headerLen = 8;
    let boxEnd: number;
    if (size32 === 1) {
      if (pos + 16 > end) {
        throw new Error(`Truncated 64-bit MP4 box header for "${type}" at offset ${pos}`);
      }
      const extSize = Number(view.getBigUint64(pos + 8, false));
      if (!Number.isSafeInteger(extSize) || extSize < 16) {
        throw new Error(`Invalid 64-bit MP4 box size ${extSize} for "${type}"`);
      }
      headerLen = 16;
      boxEnd = pos + extSize;
    } else if (size32 === 0) {
      boxEnd = end;
    } else if (size32 < 8) {
      throw new Error(`Invalid MP4 box size ${size32} for "${type}" at offset ${pos}`);
    } else {
      boxEnd = pos + size32;
    }
    if (boxEnd > end) {
      throw new Error(`MP4 box "${type}" overflows parent bounds (${boxEnd} > ${end})`);
    }
    boxes.push({ type, dataStart: pos + headerLen, end: boxEnd });
    pos = boxEnd;
  }
  return boxes;
}

function parseInitTrackTimescales(initBytes: Uint8Array): Map<number, InitTrackMeta> {
  const view = new DataView(initBytes.buffer, initBytes.byteOffset, initBytes.byteLength);
  const topBoxes = iterBoxes(initBytes, 0, initBytes.byteLength);
  const moov = topBoxes.find((b) => b.type === 'moov');
  if (!moov) {
    throw new Error('init.mp4 is missing moov box');
  }

  const tracks = new Map<number, InitTrackMeta>();
  for (const child of iterBoxes(initBytes, moov.dataStart, moov.end)) {
    if (child.type !== 'trak') continue;

    let trackId = 0;
    let timescale = 0;
    let handler = '';

    for (const trakChild of iterBoxes(initBytes, child.dataStart, child.end)) {
      if (trakChild.type === 'tkhd') {
        const version = initBytes[trakChild.dataStart];
        const idOffset = trakChild.dataStart + (version === 1 ? 20 : 12);
        if (idOffset + 4 <= trakChild.end) {
          trackId = view.getUint32(idOffset, false);
        }
      } else if (trakChild.type === 'mdia') {
        for (const mdiaChild of iterBoxes(initBytes, trakChild.dataStart, trakChild.end)) {
          if (mdiaChild.type === 'mdhd') {
            const version = initBytes[mdiaChild.dataStart];
            const tsOffset = mdiaChild.dataStart + (version === 1 ? 20 : 12);
            if (tsOffset + 4 <= mdiaChild.end) {
              timescale = view.getUint32(tsOffset, false);
            }
          } else if (mdiaChild.type === 'hdlr') {
            const hdlrOffset = mdiaChild.dataStart + 8;
            if (hdlrOffset + 4 <= mdiaChild.end) {
              handler = readAscii(initBytes, hdlrOffset, 4);
            }
          }
        }
      }
    }

    if (trackId > 0 && timescale > 0) {
      tracks.set(trackId, { trackId, timescale, handler });
    }
  }

  if (tracks.size === 0) {
    throw new Error('init.mp4 contained zero tracks with valid tkhd/mdhd timescales');
  }
  return tracks;
}

function parseSegmentMoof(segBytes: Uint8Array): ParsedMoof {
  const view = new DataView(segBytes.buffer, segBytes.byteOffset, segBytes.byteLength);
  const topBoxes = iterBoxes(segBytes, 0, segBytes.byteLength);
  const moof = topBoxes.find((b) => b.type === 'moof');
  if (!moof) {
    throw new Error('media segment is missing moof box');
  }

  let sequenceNumber: number | null = null;
  const tracks: ParsedTraf[] = [];

  for (const child of iterBoxes(segBytes, moof.dataStart, moof.end)) {
    if (child.type === 'mfhd') {
      if (child.dataStart + 8 > child.end) {
        throw new Error('truncated mfhd box');
      }
      sequenceNumber = view.getUint32(child.dataStart + 4, false);
    } else if (child.type === 'traf') {
      let trackId: number | null = null;
      let baseMediaDecodeTime: bigint | null = null;

      for (const trafChild of iterBoxes(segBytes, child.dataStart, child.end)) {
        if (trafChild.type === 'tfhd') {
          if (trafChild.dataStart + 8 > trafChild.end) {
            throw new Error('truncated tfhd box');
          }
          trackId = view.getUint32(trafChild.dataStart + 4, false);
        } else if (trafChild.type === 'tfdt') {
          const version = segBytes[trafChild.dataStart];
          if (version === 1) {
            if (trafChild.dataStart + 12 > trafChild.end) {
              throw new Error('truncated tfdt v1 box');
            }
            baseMediaDecodeTime = view.getBigUint64(trafChild.dataStart + 4, false);
          } else {
            if (trafChild.dataStart + 8 > trafChild.end) {
              throw new Error('truncated tfdt v0 box');
            }
            baseMediaDecodeTime = BigInt(view.getUint32(trafChild.dataStart + 4, false));
          }
        }
      }

      if (trackId !== null && baseMediaDecodeTime !== null) {
        tracks.push({ trackId, baseMediaDecodeTime });
      }
    }
  }

  if (sequenceNumber === null) {
    throw new Error('moof is missing mfhd sequence_number');
  }
  if (tracks.length === 0) {
    throw new Error('moof contained zero traf boxes with tfhd/tfdt');
  }
  return { sequenceNumber, tracks };
}

function primaryTrackTfdtMs(
  moof: ParsedMoof,
  initTracks: Map<number, InitTrackMeta>,
): { trackId: number; timescale: number; tfdtMs: number } {
  const videoTraf = moof.tracks.find((tr) => initTracks.get(tr.trackId)?.handler === 'vide');
  const chosen = videoTraf ?? moof.tracks[0];
  const meta = initTracks.get(chosen.trackId);
  if (!meta || meta.timescale <= 0) {
    throw new Error(`Track ${chosen.trackId} missing valid mdhd timescale in init.mp4`);
  }
  const tfdtMs = Number((chosen.baseMediaDecodeTime * 1000n) / BigInt(meta.timescale));
  return { trackId: chosen.trackId, timescale: meta.timescale, tfdtMs };
}

function parseMediaPlaylist(
  playlistText: string,
  playlistUrl: string,
): { initUrl: string; segmentUrls: string[]; segmentDurationsSec: number[] } {
  let initUri = '';
  const segmentUris: string[] = [];
  const segmentDurationsSec: number[] = [];
  let pendingExtinfSec: number | null = null;

  for (const rawLine of playlistText.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line) continue;
    if (line.startsWith('#EXT-X-MAP:')) {
      const match = line.match(/URI="([^"]+)"/);
      if (match) {
        initUri = match[1];
      }
      continue;
    }
    if (line.startsWith('#EXTINF:')) {
      const match = line.match(/^#EXTINF:([0-9]+(?:\.[0-9]+)?)/);
      if (!match) {
        throw new Error(`Malformed #EXTINF line in HLS playlist: "${line}"`);
      }
      const dur = Number.parseFloat(match[1]);
      if (!Number.isFinite(dur) || dur <= 0) {
        throw new Error(`Invalid #EXTINF duration "${match[1]}" in HLS playlist`);
      }
      pendingExtinfSec = dur;
      continue;
    }
    if (line.startsWith('#')) continue;
    if (pendingExtinfSec === null) {
      throw new Error(`HLS playlist segment "${line}" missing preceding #EXTINF duration`);
    }
    segmentUris.push(line);
    segmentDurationsSec.push(pendingExtinfSec);
    pendingExtinfSec = null;
  }

  if (!initUri) {
    throw new Error(`HLS playlist missing #EXT-X-MAP URI:\n${playlistText}`);
  }
  if (segmentUris.length !== segmentDurationsSec.length) {
    throw new Error(
      `HLS playlist segment/EXTINF count mismatch (${segmentUris.length} vs ${segmentDurationsSec.length})`,
    );
  }

  return {
    initUrl: new URL(initUri, playlistUrl).toString(),
    segmentUrls: segmentUris.map((u) => new URL(u, playlistUrl).toString()),
    segmentDurationsSec,
  };
}

function attachForbiddenRequestGuard(page: Page): string[] {
  const forbidden: string[] = [];
  page.on('request', (req) => {
    try {
      const url = new URL(req.url());
      if (/^\/emby(?:\/|$)/i.test(url.pathname) || /^\/admin\/v1(?:\/|$)/i.test(url.pathname)) {
        forbidden.push(`${req.method()} ${url.pathname}`);
      }
    } catch {
      // Ignore non-HTTP URLs (blob:, data:).
    }
  });
  return forbidden;
}

async function signInAndOpenItem(page: Page): Promise<LoginResponse> {
  await page.goto(PLAYER_URL);
  await expect(page.getByRole('heading', { name: 'Goby' })).toBeVisible();

  await page.getByPlaceholder('Enter username').fill(USERNAME);
  await page.getByPlaceholder('Enter password').fill(PASSWORD);

  const loginResponsePromise = page.waitForResponse(
    (res) => res.url().includes('/api/v1/auth/login') && res.request().method() === 'POST',
  );
  await page.getByRole('button', { name: /Sign In/i }).click();
  const loginRes = await loginResponsePromise;
  expect(loginRes.status()).toBe(200);
  const loginJson = (await loginRes.json()) as LoginResponse;
  expect(loginJson.access_token).toBeTruthy();

  await expect(page.locator('.user-pill')).toHaveText(USERNAME);

  await expect(async () => {
    const moviesTile = page.locator('.library-tile', { hasText: EXPECTED_LIBRARY });
    const itemCard = page.locator('.media-card__hit', { hasText: EXPECTED_ITEM }).first();
    if ((await moviesTile.count()) === 0 || (await itemCard.count()) === 0) {
      await page.reload({ waitUntil: 'networkidle' });
    }
    await expect(moviesTile).toBeVisible();
    await expect(itemCard).toBeVisible();
  }).toPass({ timeout: 30_000, intervals: [1000, 2000, 3000] });

  await page.locator('.media-card__hit', { hasText: EXPECTED_ITEM }).first().click();
  await expect(page.getByRole('heading', { name: EXPECTED_ITEM })).toBeVisible();

  return loginJson;
}

async function startPlaybackFromDetail(page: Page): Promise<PlaybackSessionResponse> {
  const playbackSessionPromise = page.waitForResponse(
    (res) => res.url().includes('/api/v1/playback/sessions') && res.request().method() === 'POST',
  );

  const startOverBtn = page.locator('.detail-actions button', { hasText: 'Start Over' });
  if ((await startOverBtn.count()) > 0 && (await startOverBtn.first().isVisible())) {
    await startOverBtn.first().click();
  } else {
    await page.locator('.detail-actions button.btn--primary').click();
  }

  const playbackSessionRes = await playbackSessionPromise;
  expect(playbackSessionRes.status()).toBe(200);
  return (await playbackSessionRes.json()) as PlaybackSessionResponse;
}

async function readVideoState(page: Page): Promise<VideoState> {
  return page.evaluate(() => {
    const video = document.querySelector('video');
    if (!video) {
      throw new Error('<video> element not found');
    }
    return {
      readyState: video.readyState,
      currentTime: video.currentTime,
      duration: video.duration,
      paused: video.paused,
      muted: video.muted,
      videoWidth: video.videoWidth,
      videoHeight: video.videoHeight,
      errorCode: video.error ? video.error.code : null,
      errorMessage: video.error ? video.error.message || null : null,
    };
  });
}

async function ensureMutedPlayingAndReady(page: Page, minDurationSec: number): Promise<VideoState> {
  await expect(page.locator('video')).toBeVisible();

  await page.evaluate(() => {
    const video = document.querySelector('video');
    if (!video) return;
    video.muted = true;
  });

  let lastState: VideoState | null = null;
  let lastOverlayErr = '';
  try {
    await expect
      .poll(
        async () => {
          const st = await readVideoState(page);
          lastState = st;
          const errEl = page.locator('.player-overlay .alert--error');
          if ((await errEl.count()) > 0) {
            lastOverlayErr = (await errEl.first().textContent()) ?? '';
          }
          if (st.errorCode !== null) {
            throw new Error(`HTMLVideoElement media error code=${st.errorCode} (${st.errorMessage ?? ''})`);
          }
          return (
            st.readyState >= 2 &&
            Number.isFinite(st.duration) &&
            st.duration > minDurationSec &&
            st.videoWidth > 0 &&
            st.videoHeight > 0
          );
        },
        {
          timeout: 25_000,
          intervals: [250, 500],
          message: 'Expected <video> to reach readyState >= 2 with valid duration and decoded video dimensions',
        },
      )
      .toBe(true);
  } catch (err) {
    throw new Error(
      `${err instanceof Error ? err.message : String(err)}\nlastVideoState=${JSON.stringify(lastState)} overlayError=${JSON.stringify(lastOverlayErr)}`,
    );
  }

  await page.evaluate(async () => {
    const video = document.querySelector('video');
    if (!video) throw new Error('<video> element not found');
    video.muted = true;
    if (video.paused) {
      await video.play();
    }
  });

  return readVideoState(page);
}

async function verifyPlaybackAdvances(
  page: Page,
  minAdvanceSec: number,
  initialWaitMs: number,
): Promise<VideoState> {
  const before = await readVideoState(page);
  expect(before.errorCode).toBeNull();
  expect(before.paused).toBe(false);

  await page.waitForTimeout(initialWaitMs);

  let latest = await readVideoState(page);
  await expect
    .poll(
      async () => {
        latest = await readVideoState(page);
        if (latest.errorCode !== null) {
          throw new Error(`HTMLVideoElement error during playback code=${latest.errorCode}`);
        }
        if (latest.paused) {
          throw new Error('Expected <video> to remain unpaused during continuous playback');
        }
        return latest.currentTime - before.currentTime;
      },
      {
        timeout: 6_000,
        intervals: [250],
        message: `Expected <video>.currentTime to advance by at least ${minAdvanceSec}s from ${before.currentTime.toFixed(2)}s`,
      },
    )
    .toBeGreaterThanOrEqual(minAdvanceSec);

  expect(latest.errorCode).toBeNull();
  expect(latest.paused).toBe(false);
  return latest;
}

async function seekAndVerifyContinuity(
  page: Page,
  targetSec: number,
  minLandSec: number,
  maxLandSec: number,
  minAdvanceSec: number,
): Promise<void> {
  await page.evaluate(async (seekTarget) => {
    const video = document.querySelector('video');
    if (!video) throw new Error('<video> element not found');
    video.muted = true;

    await new Promise<void>((resolve, reject) => {
      const timer = window.setTimeout(() => {
        video.removeEventListener('seeked', onSeeked);
        video.removeEventListener('error', onError);
        reject(new Error(`Timed out waiting for seeked event at target=${seekTarget}s`));
      }, 15_000);

      const onSeeked = () => {
        window.clearTimeout(timer);
        video.removeEventListener('error', onError);
        resolve();
      };
      const onError = () => {
        window.clearTimeout(timer);
        video.removeEventListener('seeked', onSeeked);
        reject(new Error(`Video error while seeking to ${seekTarget}s: code=${video.error?.code}`));
      };

      video.addEventListener('seeked', onSeeked, { once: true });
      video.addEventListener('error', onError, { once: true });
      video.currentTime = seekTarget;
    });

    if (video.paused) {
      await video.play();
    }
  }, targetSec);

  await expect
    .poll(
      async () => {
        const st = await readVideoState(page);
        if (st.errorCode !== null) {
          throw new Error(`Video error after seeking to ${targetSec}s: code=${st.errorCode}`);
        }
        return st.readyState >= 2 && !st.paused;
      },
      {
        timeout: 15_000,
        intervals: [200],
        message: `Expected readyState >= 2 and active playback after seeking to ${targetSec}s`,
      },
    )
    .toBe(true);

  const landed = await readVideoState(page);
  expect(landed.currentTime).toBeGreaterThanOrEqual(minLandSec);
  expect(landed.currentTime).toBeLessThanOrEqual(maxLandSec);

  await verifyPlaybackAdvances(page, minAdvanceSec, 1500);
}

test.describe('Real Browser Playback & Timeline Continuity E2E Gate', () => {
  test('real browser playback, forward/backward seek continuity, long-TTL ticket, and read-your-writes playstate', async ({
    page,
  }) => {
    const forbiddenRequests = attachForbiddenRequestGuard(page);

    // 1. Sign in via standalone web/player UI, open EXPECTED_ITEM, and start playback.
    const login = await signInAndOpenItem(page);
    const session = await startPlaybackFromDetail(page);

    // 2. Assert playback grant TTL is long-lived (>= 5 hours, guarding against 10-minute expiry regression).
    const ttlRemainingMs = session.expires_at_unix_ms - Date.now();
    expect(
      ttlRemainingMs,
      `Expected playback ticket TTL >= 5h, got ${Math.round(ttlRemainingMs / 1000)}s`,
    ).toBeGreaterThanOrEqual(FIVE_HOURS_MS);

    // 3. Verify real Chromium <video> decode & continuous playback advance.
    await ensureMutedPlayingAndReady(page, 10);
    await verifyPlaybackAdvances(page, 1.0, 2000);

    // 4. Verify forward seek continuity (8.5s -> lands on canonical timeline and advances cleanly).
    await seekAndVerifyContinuity(page, 8.5, 7.0, 10.5, 0.7);

    // 5. Verify backward seek continuity (2.0s -> lands on canonical timeline and advances cleanly).
    await seekAndVerifyContinuity(page, 2.0, 1.0, 3.5, 0.7);

    await expect(page.locator('.player-overlay .alert--error')).toHaveCount(0);

    // 6. Pause <video> (waiting for PlayerPage's onPause progress request so it does not race),
    // then verify Read-Your-Writes Playstate via POST /api/v1/playback/progress + GET /api/v1/home.
    const pauseProgressPromise = page
      .waitForResponse(
        (res) => res.url().includes('/api/v1/playback/progress') && res.request().method() === 'POST',
        { timeout: 5_000 },
      )
      .catch(() => null);
    await page.evaluate(() => {
      const video = document.querySelector('video');
      if (video && !video.paused) {
        video.pause();
      }
    });
    const pauseResponse = await pauseProgressPromise;
    expect(pauseResponse?.status()).toBe(204);
    const pauseEvent = pauseResponse!.request().postDataJSON();

    const progressRes = await page.request.post(`${PLAYER_URL}/api/v1/playback/progress`, {
      headers: { Authorization: `Bearer ${login.access_token}` },
      data: {
        item_id: session.item_id,
        asset_id: session.asset_id,
        tier: session.tier,
        playback_id: pauseEvent.playback_id,
        intent_revision: pauseEvent.intent_revision,
        plan_revision: pauseEvent.plan_revision,
        event_seq: pauseEvent.event_seq + 1,
        presented: true,
        position_ms: 8500,
        paused: true,
      },
    });
    expect(progressRes.status()).toBe(204);

    const homeRes = await page.request.get(`${PLAYER_URL}/api/v1/home`, {
      headers: { Authorization: `Bearer ${login.access_token}` },
    });
    expect(homeRes.status()).toBe(200);
    const home = (await homeRes.json()) as HomeResponse;
    const resumeEntry = home.resume.find((item) => item.id === session.item_id);
    expect(resumeEntry, `Expected ${EXPECTED_ITEM} in /api/v1/home resume list`).toBeDefined();
    expect(resumeEntry?.title).toBe(EXPECTED_ITEM);
    expect(resumeEntry?.user_state.position_ms).toBe(8500);

    // 7. Strictly zero /emby/ or /admin/v1/ requests.
    expect(forbiddenRequests).toEqual([]);
  });

  test('forced Tier 3 transcoded random-seek tfdt cache continuity and native MSE browser playback', async ({
    page,
  }) => {
    test.setTimeout(90_000);
    const forbiddenRequests = attachForbiddenRequestGuard(page);

    // 1. Authenticate via POST /api/v1/auth/login and resolve Cosmos Demo item ID from /api/v1/home.
    const loginRes = await page.request.post(`${PLAYER_URL}/api/v1/auth/login`, {
      data: {
        username: USERNAME,
        password: PASSWORD,
        client_name: 'goby-playwright-tier3',
        device_id: 'e2e-tier3-device',
      },
    });
    expect(loginRes.status()).toBe(200);
    const login = (await loginRes.json()) as LoginResponse;
    expect(login.access_token).toBeTruthy();

    let itemId = 0;
    await expect(async () => {
      const homeRes = await page.request.get(`${PLAYER_URL}/api/v1/home`, {
        headers: { Authorization: `Bearer ${login.access_token}` },
      });
      expect(homeRes.status()).toBe(200);
      const home = (await homeRes.json()) as HomeResponse;
      const candidates = [...home.latest, ...home.resume];
      const match = candidates.find((it) => it.title === EXPECTED_ITEM);
      expect(match, `Expected ${EXPECTED_ITEM} in /api/v1/home`).toBeDefined();
      itemId = match!.id;
    }).toPass({ timeout: 30_000, intervals: [1000, 2000] });

    // 2. Force Tier 3 window_transcode via constrained resolution/bitrate capability.
    const tier3Client = {
      containers: ['cmaf'],
      video_codecs: [TRANSCODE_VCODEC],
      audio_codecs: [TRANSCODE_ACODEC],
      max_width: 320,
      max_height: 180,
      max_bitrate_bps: 500_000,
      prefer_cmaf_hls: true,
    };

    const sessionRes = await page.request.post(`${PLAYER_URL}/api/v1/playback/sessions`, {
      headers: { Authorization: `Bearer ${login.access_token}` },
      data: {
        item_id: itemId,
        start_position_ms: 0,
        client: tier3Client,
      },
    });
    expect(sessionRes.status()).toBe(200);
    const session = (await sessionRes.json()) as PlaybackSessionResponse;
    expect(session.tier).toBe('window_transcode');
    expect(session.stream_url).toMatch(
      /^\/media\/v1\/assets\/\d+\/transcode\/[^/]+\/(?:master|main)\.m3u8\?ticket=/,
    );

    // 3. Follow master.m3u8 (asserting explicit RFC 6381 CODECS) -> main.m3u8 and parse init.mp4 + segments.
    let playlistUrl = new URL(session.stream_url, PLAYER_URL).toString();
    let playlistRes = await page.request.get(playlistUrl);
    expect(playlistRes.status()).toBe(200);
    let playlistText = await playlistRes.text();
    const masterText = playlistText;
    if (playlistText.includes('#EXT-X-STREAM-INF')) {
      expect(playlistText).toContain('CODECS="');
      const variantLine = playlistText
        .split(/\r?\n/)
        .map((l) => l.trim())
        .find((l) => l.length > 0 && !l.startsWith('#'));
      expect(variantLine, 'Expected media playlist URI inside Tier 3 master.m3u8').toBeTruthy();
      playlistUrl = new URL(variantLine!, playlistUrl).toString();
      playlistRes = await page.request.get(playlistUrl);
      expect(playlistRes.status()).toBe(200);
      playlistText = await playlistRes.text();
    }
    const { initUrl, segmentUrls, segmentDurationsSec } = parseMediaPlaylist(playlistText, playlistUrl);
    expect(segmentUrls.length).toBeGreaterThanOrEqual(3);
    expect(segmentDurationsSec.length).toBe(segmentUrls.length);
    const expectedStartMs = (idx: number): number => {
      let sumSec = 0;
      for (let i = 0; i < idx; i += 1) {
        sumSec += segmentDurationsSec[i];
      }
      return Math.round(sumSec * 1000);
    };
    const seekIdx = Math.max(2, Math.min(segmentUrls.length - 2, Math.floor(segmentUrls.length / 2)));
    const expectedSeekStartMs = expectedStartMs(seekIdx);
    const expectedSeg1StartMs = expectedStartMs(1);

    expect(segmentUrls[0]).toContain('/seg/0.m4s');
    expect(segmentUrls[1]).toContain('/seg/1.m4s');
    expect(segmentUrls[seekIdx]).toContain(`/seg/${seekIdx}.m4s`);

    // 4. Critical Cache-Pollution Regression Test:
    //    Fetch init.mp4, then fetch random-seek seg/<seekIdx>.m4s FIRST before seg/0.m4s!
    const initRes = await page.request.get(initUrl);
    expect(initRes.status()).toBe(200);
    const initBytes = new Uint8Array(await initRes.body());
    const trackTimescales = parseInitTrackTimescales(initBytes);

    const seekFirstRes = await page.request.get(segmentUrls[seekIdx]);
    expect(seekFirstRes.status()).toBe(200);
    const seekFirstBuf = await seekFirstRes.body();
    const seekMoof = parseSegmentMoof(new Uint8Array(seekFirstBuf));
    const seekTiming = primaryTrackTfdtMs(seekMoof, trackTimescales);
    // Chunked 4s CMAF uses canonical ChunkedSequenceStride=64 per segment (segIdx*64+1);
    // single-fragment mode uses segIdx+1. Either way, sequence is strictly canonical.
    const validFirstSeq = (idx: number): number[] => [idx + 1, idx * 64 + 1];
    expect(validFirstSeq(seekIdx)).toContain(seekMoof.sequenceNumber);
    expect(
      Math.abs(seekTiming.tfdtMs - expectedSeekStartMs),
      `Random-seek seg/${seekIdx}.m4s must carry canonical ~${expectedSeekStartMs}ms tfdt (got ${seekTiming.tfdtMs}ms)`,
    ).toBeLessThanOrEqual(1000);

    // 5. Now fetch seg/0.m4s (0ms) and seg/1.m4s (playlist-derived grid duration) and verify canonical sequence + tfdt.
    const seg0Res = await page.request.get(segmentUrls[0]);
    expect(seg0Res.status()).toBe(200);
    const seg0Moof = parseSegmentMoof(new Uint8Array(await seg0Res.body()));
    const seg0Timing = primaryTrackTfdtMs(seg0Moof, trackTimescales);
    expect(seg0Moof.sequenceNumber).toBe(1);
    expect(seg0Timing.tfdtMs).toBeLessThan(1000);

    const seg1Res = await page.request.get(segmentUrls[1]);
    expect(seg1Res.status()).toBe(200);
    const seg1Moof = parseSegmentMoof(new Uint8Array(await seg1Res.body()));
    const seg1Timing = primaryTrackTfdtMs(seg1Moof, trackTimescales);
    expect(validFirstSeq(1)).toContain(seg1Moof.sequenceNumber);
    expect(seg1Moof.sequenceNumber).toBeGreaterThan(seg0Moof.sequenceNumber);
    expect(seekMoof.sequenceNumber).toBeGreaterThan(seg1Moof.sequenceNumber);
    expect(
      Math.abs(seg1Timing.tfdtMs - expectedSeg1StartMs),
      `seg/1.m4s must carry canonical ~${expectedSeg1StartMs}ms tfdt (got ${seg1Timing.tfdtMs}ms)`,
    ).toBeLessThanOrEqual(1000);

    // 6. Re-fetch seg/<seekIdx>.m4s and verify segcache serves the exact canonical cached segment.
    const seekSecondRes = await page.request.get(segmentUrls[seekIdx]);
    expect(seekSecondRes.status()).toBe(200);
    const seekSecondBuf = await seekSecondRes.body();
    expect(Buffer.compare(seekFirstBuf, seekSecondBuf)).toBe(0);

    const mseCalls: string[] = [];
    await page.addInitScript(() => {
      const orig = MediaSource.prototype.addSourceBuffer;
      MediaSource.prototype.addSourceBuffer = function (mimeType: string) {
        try {
          console.log('[MSE_ADD_SB]', mimeType, 'supported=', MediaSource.isTypeSupported(mimeType));
        } catch {}
        return orig.call(this, mimeType);
      };
    });
    page.on('console', (msg) => {
      const txt = msg.text();
      if (txt.includes('[MSE_ADD_SB]') || msg.type() === 'error') {
        mseCalls.push(txt);
      }
    });

    // 7. Load that live Tier 3 stream in Chromium <video> via web/player's unified Chunked CMAF MSE player.
    const transcodeResponses: Array<{ url: string; status: number }> = [];
    page.on('response', (res) => {
      try {
        const u = new URL(res.url());
        const isTier3 = u.pathname.includes('/transcode/');
        if (isTier3 && res.status() === 200) {
          transcodeResponses.push({ url: u.pathname + u.search, status: res.status() });
        }
      } catch {
        // Ignore non-HTTP URLs.
      }
    });

    await page.route('**/api/v1/playback/sessions', async (route) => {
      const req = route.request();
      if (req.method() !== 'POST') {
        await route.continue();
        return;
      }
      const orig = req.postDataJSON() as Record<string, unknown>;
      await route.continue({
        postData: JSON.stringify({
          ...orig,
          start_position_ms: 0,
          client: tier3Client,
        }),
      });
    });

    await signInAndOpenItem(page);
    const browserSession = await startPlaybackFromDetail(page);
    expect(browserSession.tier).toBe('window_transcode');
    expect(browserSession.profile_hash).toBe(session.profile_hash);

    await expect
      .poll(() => transcodeResponses.length, {
        timeout: 25_000,
        message: 'Expected browser native MSE player to fetch Tier 3 stream resources with HTTP 200',
      })
      .toBeGreaterThan(0);

    const mseCodecSupported = await page.evaluate(
      ({ vcodec, acodec }) => {
        if (typeof MediaSource === 'undefined' || typeof MediaSource.isTypeSupported !== 'function') {
          return false;
        }
        const aTag = acodec === 'opus' ? 'opus' : 'mp4a.40.2';
        if (vcodec === 'av1') {
          return MediaSource.isTypeSupported(`video/mp4; codecs="av01.0.04M.08, ${aTag}"`);
        }
        if (vcodec === 'hevc') {
          return (
            MediaSource.isTypeSupported(`video/mp4; codecs="hvc1.1.6.L93.B0, ${aTag}"`) ||
            MediaSource.isTypeSupported(`video/mp4; codecs="hev1.1.6.L93.B0, ${aTag}"`)
          );
        }
        return MediaSource.isTypeSupported(`video/mp4; codecs="avc1.64001E, ${aTag}"`);
      },
      { vcodec: TRANSCODE_VCODEC, acodec: TRANSCODE_ACODEC },
    );

    if (mseCodecSupported) {
      try {
        await ensureMutedPlayingAndReady(page, 10);
      } catch (e) {
        throw new Error(`${e instanceof Error ? e.message : String(e)}\nmseCalls=${JSON.stringify(mseCalls)} master=${JSON.stringify(masterText)}`);
      }
      await verifyPlaybackAdvances(page, 0.8, 1500);
      await seekAndVerifyContinuity(page, 8.5, 7.0, 10.5, 0.6);
      await expect(page.locator('.player-overlay .alert--error')).toHaveCount(0);
    }

    await page.unroute('**/api/v1/playback/sessions');
    expect(forbiddenRequests).toEqual([]);
  });

  test('live quality switching (Auto <-> 480p Tier 3) and live sidecar subtitle switching (EN SRT -> ZH VTT -> Off)', async ({
    page,
  }) => {
    test.setTimeout(90_000);
    const forbiddenRequests = attachForbiddenRequestGuard(page);

    // 1. Sign in, open item, and wait until background subtitle extraction populates both sidecar blob URLs.
    const login = await signInAndOpenItem(page);
    await expect
      .poll(
        async () => {
          const homeRes = await page.request.get(`${PLAYER_URL}/api/v1/home`, {
            headers: { Authorization: `Bearer ${login.access_token}` },
          });
          if (homeRes.status() !== 200) return 0;
          const home = (await homeRes.json()) as HomeResponse;
          const item = [...home.latest, ...home.resume].find((it) => it.title === EXPECTED_ITEM);
          if (!item) return 0;
          const detailRes = await page.request.get(`${PLAYER_URL}/api/v1/items/${item.id}`, {
            headers: { Authorization: `Bearer ${login.access_token}` },
          });
          if (detailRes.status() !== 200) return 0;
          const detail = (await detailRes.json()) as {
            versions?: Array<{ assets?: Array<{ streams?: Array<{ kind?: string; blob_key?: string }> }> }>;
          };
          const subStreams =
            detail.versions?.[0]?.assets?.[0]?.streams?.filter(
              (s) => s.kind === 'subtitle' && Boolean(s.blob_key),
            ) ?? [];
          return subStreams.length;
        },
        {
          timeout: 20_000,
          intervals: [500, 1000],
          message: 'Expected both sidecar subtitles (EN SRT + ZH VTT) to finish BlobStore extraction',
        },
      )
      .toBeGreaterThanOrEqual(2);

    // 2. Start playback and verify real Chromium playback advances cleanly.
    const initialSession = await startPlaybackFromDetail(page);
    await ensureMutedPlayingAndReady(page, 10);
    await verifyPlaybackAdvances(page, 0.8, 1200);

    // 3. Subtitle live switching: EN SRT -> ZH VTT -> Subtitles Off (zero session renegotiation).
    const subtitleSelect = page.getByLabel('Subtitle track');
    await expect(subtitleSelect).toBeVisible();

    const subOptions = await subtitleSelect.locator('option').evaluateAll((els) =>
      els.map((el) => ({
        value: (el as HTMLOptionElement).value,
        text: (el.textContent ?? '').trim(),
      })),
    );
    const enOption = subOptions.find((o) => o.value !== '-1' && /en|srt|subrip/i.test(o.text));
    const zhOption = subOptions.find((o) => o.value !== '-1' && /zh|vtt|webvtt/i.test(o.text));
    expect(enOption, `Expected EN SRT subtitle option in ${JSON.stringify(subOptions)}`).toBeDefined();
    expect(zhOption, `Expected ZH VTT subtitle option in ${JSON.stringify(subOptions)}`).toBeDefined();

    let sessionPostCount = 0;
    const onSessionReq = (req: { method: () => string; url: () => string }) => {
      if (req.method() === 'POST' && req.url().includes('/api/v1/playback/sessions')) {
        sessionPostCount += 1;
      }
    };
    page.on('request', onSessionReq);

    const readActiveCueTexts = () =>
      page.evaluate(() => {
        const video = document.querySelector('video');
        if (!video) return { showingCount: 0, cues: [] as string[] };
        let showingCount = 0;
        const cues: string[] = [];
        for (let i = 0; i < video.textTracks.length; i += 1) {
          const tt = video.textTracks[i]!;
          if (tt.mode === 'showing') {
            showingCount += 1;
            const active = tt.activeCues;
            if (active) {
              for (let j = 0; j < active.length; j += 1) {
                const cue = active[j] as VTTCue;
                if (typeof cue.text === 'string') {
                  cues.push(cue.text.trim());
                }
              }
            }
          }
        }
        return { showingCount, cues };
      });

    await subtitleSelect.selectOption(enOption!.value);
    await expect
      .poll(async () => (await readActiveCueTexts()).cues.join(' '), {
        timeout: 10_000,
        intervals: [200, 400],
        message: 'Expected English SRT subtitle cue to become active in <video>.textTracks',
      })
      .toContain('Hello from English SRT');

    await subtitleSelect.selectOption(zhOption!.value);
    await expect
      .poll(async () => (await readActiveCueTexts()).cues.join(' '), {
        timeout: 10_000,
        intervals: [200, 400],
        message: 'Expected Chinese VTT subtitle cue to replace English cue',
      })
      .toContain('你好，中文字幕');

    await subtitleSelect.selectOption('-1');
    await expect
      .poll(async () => {
        const res = await readActiveCueTexts();
        return res.showingCount === 0 && res.cues.length === 0;
      }, {
        timeout: 10_000,
        intervals: [200, 400],
        message: 'Expected Subtitles Off to disable all textTracks and clear active cues',
      })
      .toBe(true);

    // Switching external client subtitles must not renegotiate the video stream.
    expect(sessionPostCount).toBe(0);
    page.off('request', onSessionReq);

    // 4. Quality live switching: switch to 480p (1.5 Mbps), verify active playback & 480p badge, then switch back to Auto.
    const failedMediaResponses: string[] = [];
    page.on('response', async (res) => {
      if (res.status() >= 400 && res.url().includes('/media/v1/')) {
        const body = await res.text().catch(() => '');
        failedMediaResponses.push(`${res.status()} ${res.url()} ${body.slice(0, 200)}`);
      }
    });

    const qualitySelect = page.getByLabel('Video quality');
    await expect(qualitySelect).toBeVisible();

    const qualityOptions = await qualitySelect.locator('option').evaluateAll((els) =>
      els.map((el) => ({
        value: (el as HTMLOptionElement).value,
        text: (el.textContent ?? '').trim(),
      })),
    );
    const rung480 = qualityOptions.find((o) => o.value === 'rung:480p-1500k' || /480p/i.test(o.text));
    expect(rung480, `Expected 480p option in ${JSON.stringify(qualityOptions)}`).toBeDefined();

    // If initial session is not already multi-rung HLS, selecting 480p triggers a Tier 3 session renegotiation.
    const renegotiate480Promise =
      initialSession.tier !== 'window_transcode'
        ? page.waitForResponse(
            (res) => res.url().includes('/api/v1/playback/sessions') && res.request().method() === 'POST',
            { timeout: 15_000 },
          )
        : Promise.resolve(null);

    await qualitySelect.selectOption(rung480!.value);
    const renegotiated480Res = await renegotiate480Promise;
    let body480: PlaybackSessionResponse | null = null;
    if (renegotiated480Res) {
      expect(renegotiated480Res.status()).toBe(200);
      body480 = (await renegotiated480Res.json()) as PlaybackSessionResponse;
      expect(body480.tier).toBe('window_transcode');
    }

    try {
      await ensureMutedPlayingAndReady(page, 10);
    } catch (e) {
      throw new Error(
        `${e instanceof Error ? e.message : String(e)}\nsession480=${JSON.stringify(body480)} failedMedia=${JSON.stringify(failedMediaResponses)}`,
      );
    }
    await expect(page.getByTestId('active-quality-badge')).toHaveText('480p', { timeout: 15_000 });
    await verifyPlaybackAdvances(page, 0.7, 1200);

    // Switch back to Auto and verify continuous playback with zero errors.
    await qualitySelect.selectOption('auto');
    await ensureMutedPlayingAndReady(page, 10);
    await verifyPlaybackAdvances(page, 0.7, 1200);
    await expect(page.locator('.player-overlay .alert--error')).toHaveCount(0);

    expect(forbiddenRequests).toEqual([]);
  });
});
