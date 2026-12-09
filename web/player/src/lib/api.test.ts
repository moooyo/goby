import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { NativeApiError, PlayerApiClient } from './api.ts';
import type {
  HomeResponse,
  ItemDetail,
  NativeUser,
  PlaybackSessionResponse,
} from './api.ts';
import { buildClientCapability } from './capabilities.ts';
import {
  formatBitrateBps,
  formatDurationMs,
  formatEpisodeCode,
  formatRemainingMs,
  formatTierLabel,
  formatTimestampMs,
  msToSeconds,
  progressPercent,
  secondsToMs,
} from './format.ts';
import {
  disableClientASS,
  resetClientSubtitleCircuitBreakers,
} from './subtitles/subtitleCapabilities.ts';
import { isAssCodec, isVttOrSrtCodec, srtToWebVtt } from './subtitles/vtt.ts';

class MemoryStorage {
  private readonly map = new Map<string, string>();

  getItem(key: string): string | null {
    return this.map.get(key) ?? null;
  }

  setItem(key: string, value: string): void {
    this.map.set(key, value);
  }

  removeItem(key: string): void {
    this.map.delete(key);
  }
}

const SAMPLE_USER: NativeUser = {
  id: 7,
  username: 'alice',
  role: 'user',
  disabled: false,
  max_bitrate_bps: 40_000_000,
  allow_transcode: true,
  allow_download: false,
  policy_version: 1,
};

async function withMockFetch(
  mockFetch: typeof fetch,
  fn: () => Promise<void>,
): Promise<void> {
  const prevFetch = globalThis.fetch;
  globalThis.fetch = mockFetch;
  try {
    await fn();
  } finally {
    globalThis.fetch = prevFetch;
  }
}

test('PlayerApiClient exercises all native /api/v1 endpoints with Bearer auth and zero legacy routes', async () => {
  const requests: Array<{
    method: string;
    url: string;
    auth: string | null;
    body: unknown;
  }> = [];

  const mockFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const parsed = new URL(urlStr);
    const headers = new Headers(init?.headers);
    const body = init?.body ? (JSON.parse(String(init.body)) as unknown) : undefined;
    requests.push({
      method: init?.method ?? 'GET',
      url: `${parsed.pathname}${parsed.search}`,
      auth: headers.get('Authorization'),
      body,
    });

    if (parsed.pathname === '/api/v1/auth/login') {
      return new Response(
        JSON.stringify({
          access_token: 'tok-native-123',
          token_type: 'Bearer',
          session_id: 99,
          user: SAMPLE_USER,
          blob_ticket: 'blob-login-tok',
          blob_ticket_expires_at_unix_ms: Date.now() + 6 * 60 * 60 * 1000,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/auth/me') {
      return new Response(
        JSON.stringify({
          session_id: 99,
          protocol: 'native',
          client_name: 'goby-web-player',
          user: SAMPLE_USER,
          blob_ticket: 'blob-me-tok',
          blob_ticket_expires_at_unix_ms: Date.now() + 6 * 60 * 60 * 1000,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/home') {
      const payload: HomeResponse = {
        views: [{ id: 1, name: 'Movies', kind: 'movie', item_count: 12 }],
        resume: [],
        next_up: [],
        latest: [],
      };
      return new Response(JSON.stringify(payload), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/libraries/1/items') {
      return new Response(
        JSON.stringify({ items: [], total: 12, offset: 24, limit: 24 }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/series/50/seasons') {
      return new Response(JSON.stringify({ items: [], total: 0 }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/series/50/episodes') {
      return new Response(JSON.stringify({ items: [], total: 0 }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/items/42') {
      const detail: ItemDetail = {
        id: 42,
        library_id: 1,
        kind: 'movie',
        title: 'Arrival',
        sort_title: 'arrival',
        duration_ms: 6_960_000,
        user_state: {
          watched: false,
          position_ms: 120_000,
          play_count: 0,
          favorite: false,
          last_played_unix: 0,
          unplayed_count: 0,
          played_percent: 1.7,
        },
      };
      return new Response(JSON.stringify(detail), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/search') {
      return new Response(JSON.stringify({ items: [], total: 0 }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/playback/capabilities') {
      return new Response(
        JSON.stringify({
          api_version: 'v1',
          media_base_path: '/media/v1',
          ticket_query_param: 'ticket',
          ticket_max_ttl_ms: 900_000,
          grid_duration_ms: 4_000,
          supported_tiers: ['direct_play', 'cmaf_remux', 'demuxed_hybrid', 'window_transcode'],
          rendition_ladder: [],
          features: {
            cmaf_remux: true,
            demuxed_hybrid: true,
            window_transcode: true,
            signed_tickets: true,
            external_subtitles: true,
            single_rtt_bootstrap: true,
          },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/playback/sessions') {
      const sess: PlaybackSessionResponse = {
        session_id: 99,
        item_id: 42,
        asset_id: 420,
        media_revision: 1,
        tier: 'cmaf_remux',
        profile_hash: 'remux-default',
        stream_url: '/media/v1/assets/420/remux/master.m3u8?ticket=signed-tok',
        ticket: 'signed-tok',
        expires_at_unix_ms: 1_900_000_000_000,
        duration_ms: 6_960_000,
        position_ms: 120_000,
        grid_duration_ms: 4_000,
        selected_audio_idx: 1,
        selected_sub_idx: 2,
        subtitle_delivery: 'external',
        audio_tracks: [{ index: 1, codec: 'aac', channels: 2, language: 'eng', is_default: true }],
        subtitle_tracks: [
          {
            index: 2,
            codec: 'ass',
            language: 'zho',
            title: 'Chinese',
            is_default: true,
            is_forced: false,
            is_external: true,
            blob_key: 'abc123',
            url: '/media/v1/blobs/abc123?ticket=blob-tok',
          },
        ],
        markers: [{ kind: 'intro', start_ms: 10_000, end_ms: 95_000 }],
      };
      return new Response(JSON.stringify(sess), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/playback/progress' || parsed.pathname === '/api/v1/auth/logout') {
      return new Response(null, { status: 204 });
    }
    if (
      parsed.pathname === '/api/v1/playback/stop' ||
      parsed.pathname === '/api/v1/items/42/watched' ||
      parsed.pathname === '/api/v1/items/42/favorite'
    ) {
      return new Response(
        JSON.stringify({
          item_id: 42,
          watched: true,
          position_ms: 180_000,
          play_count: 1,
          favorite: true,
          last_played_unix: 1_800_000_000_000,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response('Not Found', { status: 404 });
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const storage = new MemoryStorage();
    const client = new PlayerApiClient('https://goby.example', storage);

    const session = await client.login('alice', 'secret');
    assert.equal(session.token, 'tok-native-123');
    assert.equal(session.sessionId, 99);
    assert.equal(session.blobTicket, 'blob-login-tok');
    assert.equal(client.getSession()?.user.username, 'alice');
    assert.equal(
      client.blobUrl('poster-sha256'),
      'https://goby.example/media/v1/blobs/poster-sha256?ticket=blob-login-tok',
    );

    const me = await client.getMe();
    assert.equal(me.user.id, 7);
    assert.equal(
      client.blobUrl('poster-sha256'),
      'https://goby.example/media/v1/blobs/poster-sha256?ticket=blob-me-tok',
    );

    const home = await client.getHome(16);
    assert.equal(home.views.length, 1);

    await client.browseLibrary(1, { kind: 'movie', sort_by: 'added_at', desc: true, offset: 24, limit: 24 });
    await client.getSeriesSeasons(50);
    await client.getSeriesEpisodes(50, 501);
    const detail = await client.getItem(42);
    assert.equal(detail.duration_ms, 6_960_000);

    await client.search('arrival', { kinds: ['movie'], limit: 12 });
    const caps = await client.getPlaybackCapabilities();
    assert.equal(caps.media_base_path, '/media/v1');

    const pb = await client.startPlaybackSession({
      item_id: 42,
      start_position_ms: 120_000,
      client: buildClientCapability({ supportsMseHls: true }),
    });
    assert.equal(pb.tier, 'cmaf_remux');
    assert.equal(
      client.resolveMediaUrl(pb.stream_url),
      'https://goby.example/media/v1/assets/420/remux/master.m3u8?ticket=signed-tok',
    );
    assert.equal(
      client.resolveMediaUrl(pb.subtitle_tracks[0].url!),
      'https://goby.example/media/v1/blobs/abc123?ticket=blob-tok',
    );

    await client.reportProgress({
      item_id: 42,
      asset_id: 420,
      tier: 'cmaf_remux',
      position_ms: 150_000,
      paused: false,
    });
    await client.reportStop({ item_id: 42, position_ms: 180_000, duration_ms: 6_960_000 });
    await client.setWatched(42, true);
    await client.setFavorite(42, true);
    await client.logout();

    assert.equal(client.getSession(), null);
  });

  const legacySegment = '/' + 'emby' + '/';
  for (const req of requests) {
    assert.ok(req.url.startsWith('/api/v1/'), `expected /api/v1/ request, got ${req.url}`);
    assert.equal(req.url.toLowerCase().includes(legacySegment), false, `legacy path found: ${req.url}`);
    if (req.url === '/api/v1/auth/login') {
      assert.equal(req.auth, null);
    } else {
      assert.equal(req.auth, 'Bearer tok-native-123', `missing Bearer auth on ${req.url}`);
    }
  }
});

test('media URL helpers enforce /media/v1/ origin boundaries and clear session on 401', async () => {
  const storage = new MemoryStorage();
  const client = new PlayerApiClient('https://goby.example', storage);

  assert.equal(client.blobUrl('sha256-abc'), 'https://goby.example/media/v1/blobs/sha256-abc');
  assert.equal(
    client.blobUrl('sha256-abc', 't1'),
    'https://goby.example/media/v1/blobs/sha256-abc?ticket=t1',
  );
  assert.equal(client.blobUrl(undefined), '');

  assert.throws(
    () => client.resolveMediaUrl('https://evil.example/media/v1/assets/1/direct?ticket=x'),
    (err: unknown) => err instanceof NativeApiError && err.code === 'untrusted_media_url',
  );
  assert.throws(
    () => client.resolveMediaUrl('/api/v1/home'),
    (err: unknown) => err instanceof NativeApiError && err.code === 'untrusted_media_url',
  );

  client.setSession({ token: 'expired', sessionId: 1, user: SAMPLE_USER });
  const unauthFetch = (async () =>
    new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'expired' } }), {
      status: 401,
      headers: { 'Content-Type': 'application/json' },
    })) as typeof fetch;

  await withMockFetch(unauthFetch, async () => {
    await assert.rejects(
      () => client.getHome(),
      (err: unknown) => err instanceof NativeApiError && err.status === 401 && err.code === 'unauthorized',
    );
    assert.equal(client.getSession(), null);
  });
});

test('PlayerApiClient coalesces near-expiry blob ticket refreshes and preserves explicit ticket overrides', async () => {
  let refreshCalls = 0;
  const mockFetch = (async (input: RequestInfo | URL) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const parsed = new URL(urlStr);
    if (parsed.pathname === '/api/v1/media/blob-ticket') {
      refreshCalls++;
      return new Response(
        JSON.stringify({
          ticket: 'blob-refreshed-tok',
          allowed_prefix: '/media/v1/blobs/',
          expires_at_unix_ms: Date.now() + 6 * 60 * 60 * 1000,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response('Not Found', { status: 404 });
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const storage = new MemoryStorage();
    const client = new PlayerApiClient('https://goby.example', storage);
    client.setSession({
      token: 'tok-1',
      sessionId: 11,
      user: SAMPLE_USER,
      blobTicket: 'blob-expiring-soon',
      blobTicketExpiresAtMs: Date.now() + 60_000, // within 5-minute refresh margin
    });

    // Multiple rapid poster renders must trigger only a single coalesced refresh.
    assert.equal(
      client.blobUrl('poster-1'),
      'https://goby.example/media/v1/blobs/poster-1?ticket=blob-expiring-soon',
    );
    assert.equal(
      client.blobUrl('poster-2'),
      'https://goby.example/media/v1/blobs/poster-2?ticket=blob-expiring-soon',
    );
    assert.equal(
      client.blobUrl('poster-3', 'explicit-tok'),
      'https://goby.example/media/v1/blobs/poster-3?ticket=explicit-tok',
    );

    const refreshed = await client.refreshBlobTicket();
    assert.equal(refreshed, 'blob-refreshed-tok');
    assert.equal(refreshCalls, 1);
    assert.equal(
      client.blobUrl('poster-1'),
      'https://goby.example/media/v1/blobs/poster-1?ticket=blob-refreshed-tok',
    );
  });
});

test('millisecond formatters convert and format positions, durations, and episode codes accurately', () => {
  assert.equal(msToSeconds(90_500), 90.5);
  assert.equal(msToSeconds(-10), 0);
  assert.equal(secondsToMs(90.5), 90_500);
  assert.equal(secondsToMs(Number.NaN), 0);

  assert.equal(formatDurationMs(45_000), '45s');
  assert.equal(formatDurationMs(2_700_000), '45m');
  assert.equal(formatDurationMs(5_400_000), '1h 30m');
  assert.equal(formatDurationMs(7_200_000), '2h');
  assert.equal(formatDurationMs(0), '');

  assert.equal(formatTimestampMs(0), '00:00');
  assert.equal(formatTimestampMs(65_000), '01:05');
  assert.equal(formatTimestampMs(3_661_000), '1:01:01');

  assert.equal(formatRemainingMs(600_000, 3_600_000), '50m left');
  assert.equal(formatRemainingMs(3_600_000, 3_600_000), '');

  assert.equal(
    progressPercent({
      duration_ms: 1_000_000,
      user_state: {
        watched: false,
        position_ms: 250_000,
        play_count: 0,
        favorite: false,
        last_played_unix: 0,
        unplayed_count: 0,
        played_percent: 0,
      },
    }),
    25,
  );

  assert.equal(formatEpisodeCode(1, 5), 'S01E05');
  assert.equal(formatEpisodeCode(undefined, 12), 'E12');
  assert.equal(formatBitrateBps(8_500_000), '8.5 Mbps');
  assert.equal(formatBitrateBps(320_000), '320 kbps');
  assert.equal(formatTierLabel('cmaf_remux'), 'CMAF Remux');
});

test('buildClientCapability probes codecs, prefers CMAF HLS, and honors ASS circuit breaker', () => {
  resetClientSubtitleCircuitBreakers();
  const cap = buildClientCapability({
    canPlayType: (mime) => {
      if (
        mime.includes('avc1') ||
        mime.includes('hvc1') ||
        mime.includes('mp4a.40.2') ||
        mime.includes('opus') ||
        mime.includes('webm')
      ) {
        return 'probably';
      }
      return '';
    },
    supportsMseHls: true,
    supportsNativeHls: false,
    maxWidth: 3840,
    maxHeight: 2160,
    subtitleEnv: {
      hasWebAssembly: true,
      hasWorker: true,
      hasCanvas: true,
      hasCreateImageBitmap: true,
      deviceMemory: 8,
    },
  });

  assert.ok(cap.containers.includes('mp4'));
  assert.ok(cap.containers.includes('webm'));
  assert.ok(cap.containers.includes('cmaf'));
  assert.ok(cap.video_codecs.includes('h264'));
  assert.ok(cap.video_codecs.includes('hevc'));
  assert.ok(cap.audio_codecs.includes('aac'));
  assert.ok(cap.audio_codecs.includes('opus'));
  assert.equal(cap.prefer_cmaf_hls, true);
  assert.equal(cap.client_ass, true);
  assert.equal(cap.client_vtt, true);
  assert.equal(cap.max_width, 3840);
  assert.equal(cap.max_height, 2160);

  disableClientASS();
  const fallbackCap = buildClientCapability({
    supportsMseHls: true,
    subtitleEnv: {
      hasWebAssembly: true,
      hasWorker: true,
      hasCanvas: true,
      deviceMemory: 8,
    },
  });
  assert.equal(fallbackCap.client_ass, false);
  assert.deepEqual(fallbackCap.video_codecs, ['h264']);
  assert.deepEqual(fallbackCap.audio_codecs, ['aac']);
  resetClientSubtitleCircuitBreakers();
});

test('buildClientCapability omits h264/aac when open-source browser probe supports only av1/vp9 and opus/flac', () => {
  const cap = buildClientCapability({
    canPlayType: (mime) => {
      if (
        mime.includes('av01') ||
        mime.includes('vp9') ||
        mime.includes('opus') ||
        mime.includes('flac') ||
        mime.includes('fLaC')
      ) {
        return 'probably';
      }
      return '';
    },
    supportsMseHls: true,
    supportsNativeHls: false,
  });

  assert.deepEqual(cap.containers, ['mp4', 'webm', 'cmaf']);
  assert.deepEqual(cap.video_codecs, ['av1', 'vp9']);
  assert.deepEqual(cap.audio_codecs, ['opus', 'flac']);
  assert.equal(cap.video_codecs.includes('h264'), false);
  assert.equal(cap.audio_codecs.includes('aac'), false);

  const minimalCap = buildClientCapability({
    canPlayType: () => '',
    supportsMseHls: false,
    supportsNativeHls: false,
  });
  assert.deepEqual(minimalCap.containers, ['mp4']);
  assert.deepEqual(minimalCap.video_codecs, ['h264']);
  assert.deepEqual(minimalCap.audio_codecs, ['aac']);
});

test('subtitle codec helpers classify ASS/VTT/SRT and convert SRT timestamps to WebVTT', () => {
  assert.equal(isAssCodec('ass'), true);
  assert.equal(isAssCodec('SSA'), true);
  assert.equal(isAssCodec('vtt'), false);
  assert.equal(isVttOrSrtCodec('srt'), true);
  assert.equal(isVttOrSrtCodec('subrip'), true);
  assert.equal(isVttOrSrtCodec('webvtt'), true);

  const srt = '1\r\n00:00:01,500 --> 00:00:04,250\r\nHello Goby\r\n';
  const vtt = srtToWebVtt(srt);
  assert.ok(vtt.startsWith('WEBVTT\n\n'));
  assert.ok(vtt.includes('00:00:01.500 --> 00:00:04.250'));
  assert.ok(vtt.includes('Hello Goby'));
});

test('web/player/src contains zero legacy Emby paths and zero admin API references', () => {
  const srcRoot = fileURLToPath(new URL('../', import.meta.url));
  const forbiddenLegacy = '/' + 'emby' + '/';
  const forbiddenAdmin = '/' + 'admin' + '/v1';
  const files: string[] = [];

  const walk = (dir: string) => {
    for (const entry of readdirSync(dir, { withFileTypes: true })) {
      const full = join(dir, entry.name);
      if (entry.isDirectory()) {
        walk(full);
      } else if (/\.(?:ts|tsx|js|mjs|css)$/.test(entry.name)) {
        files.push(full);
      }
    }
  };
  walk(srcRoot);
  assert.ok(files.length > 0, 'expected source files under web/player/src');

  for (const file of files) {
    const content = readFileSync(file, 'utf8');
    assert.equal(
      content.toLowerCase().includes(forbiddenLegacy),
      false,
      `Found forbidden legacy path in ${file}`,
    );
    assert.equal(
      content.includes(forbiddenAdmin),
      false,
      `Found forbidden admin path in ${file}`,
    );
  }
});
