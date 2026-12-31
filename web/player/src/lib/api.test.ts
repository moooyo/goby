import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { NativeApiError, PlayerApiClient, safeResolveMediaUrl } from './api.ts';
import type {
  HomeResponse,
  ItemDetail,
  User,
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

const SAMPLE_USER: User = {
  id: 7,
  username: 'alice',
  role: 'user',
  disabled: false,
  max_bitrate_bps: 40_000_000,
  max_active_sessions: 2,
  allow_transcode: true,
  allow_download: false,
  policy_version: 1,
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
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
        poster_url: '/media/v1/images/poster-sha256?w=480&q=85&ticket=b1.poster-tok',
        backdrop_url: '/media/v1/images/backdrop-sha256?w=1920&q=85&ticket=b1.backdrop-tok',
        artwork_urls: {
          poster: '/media/v1/images/poster-sha256?w=480&q=85&ticket=b1.poster-tok',
          backdrop: '/media/v1/images/backdrop-sha256?w=1920&q=85&ticket=b1.backdrop-tok',
        },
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
        playback_id: '1200000000000', intent_revision: 1, plan_revision: 1,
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
    assert.equal(client.getSession()?.user.username, 'alice');

    const me = await client.getMe();
    assert.equal(me.user.id, 7);

    const home = await client.getHome(16);
    assert.equal(home.views.length, 1);

    await client.browseLibrary(1, { kind: 'movie', sort_by: 'added_at', desc: true, offset: 24, limit: 24 });
    await client.getSeriesSeasons(50);
    await client.getSeriesEpisodes(50, 501);
    const detail = await client.getItem(42);
    assert.equal(detail.duration_ms, 6_960_000);
    assert.equal(
      client.resolveMediaUrl(detail.poster_url!),
      'https://goby.example/media/v1/images/poster-sha256?w=480&q=85&ticket=b1.poster-tok',
    );
    assert.equal(
      client.resolveMediaUrl(detail.artwork_urls!.backdrop),
      'https://goby.example/media/v1/images/backdrop-sha256?w=1920&q=85&ticket=b1.backdrop-tok',
    );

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
      playback_id: '1200000000000', intent_revision: 1, plan_revision: 1, event_seq: 1, presented: true,
      item_id: 42,
      asset_id: 420,
      tier: 'cmaf_remux',
      position_ms: 150_000,
      paused: false,
    });
    await client.reportStop({
      playback_id: '1200000000000', intent_revision: 1, plan_revision: 1, event_seq: 1, presented: true,
      terminal_op_id: 'done', reason: 'normal', item_id: 42, position_ms: 180_000, duration_ms: 6_960_000 });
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

  assert.equal(
    client.resolveMediaUrl('/media/v1/images/sha256-abc?w=480&q=85&ticket=b1.t1'),
    'https://goby.example/media/v1/images/sha256-abc?w=480&q=85&ticket=b1.t1',
  );
  assert.equal(
    client.resolveMediaUrl('/media/v1/blobs/sha256-abc?ticket=b1.t1'),
    'https://goby.example/media/v1/blobs/sha256-abc?ticket=b1.t1',
  );
  assert.equal(client.resolveMediaUrl(''), '');

  assert.throws(
    () => client.resolveMediaUrl('https://evil.example/media/v1/assets/1/direct?ticket=x'),
    (err: unknown) => err instanceof NativeApiError && err.code === 'untrusted_media_url',
  );
  assert.throws(
    () => client.resolveMediaUrl('/api/v1/home'),
    (err: unknown) => err instanceof NativeApiError && err.code === 'untrusted_media_url',
  );

  assert.equal(
    safeResolveMediaUrl(client, '/media/v1/images/sha256-abc?ticket=b1.t1'),
    'https://goby.example/media/v1/images/sha256-abc?ticket=b1.t1',
  );
  assert.equal(safeResolveMediaUrl(client, ''), null);
  assert.equal(safeResolveMediaUrl(client, null), null);
  assert.equal(safeResolveMediaUrl(client, undefined), null);
  assert.equal(safeResolveMediaUrl(client, 'https://evil.example/media/v1/assets/1/direct'), null);
  assert.equal(safeResolveMediaUrl(client, '/api/v1/home'), null);
  assert.equal(safeResolveMediaUrl(client, 'http://[::1'), null);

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

  assert.equal(formatRemainingMs(600_000, 3_600_000), '剩余 50m');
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
  assert.equal(formatTierLabel('cmaf_remux'), '原画封装 (CMAF)');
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
  assert.equal(cap.prefer_cmaf_hls, false);
  assert.equal(cap.require_audio_selection, true);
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

test('PlayerApiClient exercises all native /api/v1/collections endpoints with Bearer auth', async () => {
  const requests: Array<{
    method: string;
    url: string;
    auth: string | null;
    body: unknown;
  }> = [];

  const sampleDetail = {
    id: 11,
    kind: 'playlist',
    owner_user_id: 7,
    visibility: 'private',
    title: 'Sci-Fi Queue',
    sort_title: 'sci-fi queue',
    item_count: 2,
    can_edit: true,
    created_at: '2026-12-10T12:00:00Z',
    updated_at: '2026-12-10T12:00:00Z',
    entries: [
      { item_id: 42, position: 0, added_at: '2026-12-10T12:00:00Z' },
      { item_id: 43, position: 1, added_at: '2026-12-10T12:01:00Z' },
    ],
    items: [],
    shares: [],
  };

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

    if (parsed.pathname === '/api/v1/collections' && (init?.method ?? 'GET') === 'GET') {
      return new Response(
        JSON.stringify({ collections: [sampleDetail], total: 1, offset: 0, limit: 25 }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/collections' && init?.method === 'POST') {
      return new Response(JSON.stringify(sampleDetail), {
        status: 201,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/collections/11' && (init?.method ?? 'GET') === 'GET') {
      return new Response(JSON.stringify(sampleDetail), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/collections/11' && init?.method === 'PATCH') {
      return new Response(JSON.stringify({ ...sampleDetail, title: 'Updated Queue' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/collections/11' && init?.method === 'DELETE') {
      return new Response(null, { status: 204 });
    }
    if (
      parsed.pathname === '/api/v1/collections/11/items' ||
      parsed.pathname === '/api/v1/collections/11/items/42' ||
      parsed.pathname === '/api/v1/collections/11/items/order'
    ) {
      return new Response(JSON.stringify(sampleDetail), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    if (parsed.pathname === '/api/v1/collections/11/shares/9' && init?.method === 'PUT') {
      return new Response(
        JSON.stringify({ collection_id: 11, user_id: 9, can_edit: true }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (parsed.pathname === '/api/v1/collections/11/shares/9' && init?.method === 'DELETE') {
      return new Response(null, { status: 204 });
    }
    return new Response('Not Found', { status: 404 });
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const storage = new MemoryStorage();
    const client = new PlayerApiClient('https://goby.example', storage);
    client.setSession({ token: 'tok-col-1', sessionId: 5, user: SAMPLE_USER });

    const list = await client.listCollections({ kind: 'playlist', offset: 0, limit: 25 });
    assert.equal(list.total, 1);

    const created = await client.createCollection({
      kind: 'playlist',
      title: 'Sci-Fi Queue',
      item_ids: [42],
    });
    assert.equal(created.id, 11);

    const fetched = await client.getCollection(11);
    assert.equal(fetched.entries.length, 2);

    const updated = await client.updateCollection(11, { title: 'Updated Queue' });
    assert.equal(updated.title, 'Updated Queue');

    await client.addCollectionItems(11, [43]);
    await client.reorderCollectionItems(11, [43, 42]);
    await client.removeCollectionItem(11, 42);

    const share = await client.setCollectionShare(11, 9, true);
    assert.equal(share.can_edit, true);
    await client.removeCollectionShare(11, 9);
    await client.deleteCollection(11);
  });

  assert.equal(requests.length, 10);
  for (const req of requests) {
    assert.ok(req.url.startsWith('/api/v1/collections'), `unexpected path: ${req.url}`);
    assert.equal(req.auth, 'Bearer tok-col-1');
  }
});

test('PlayerApiClient.browseLibrary encodes multi-facet filter query parameters accurately', async () => {
  const capturedUrls: URL[] = [];
  const mockFetch = (async (input: RequestInfo | URL) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    capturedUrls.push(new URL(urlStr));
    return new Response(JSON.stringify({ items: [], total: 0, offset: 0, limit: 48 }), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const client = new PlayerApiClient('https://goby.example', new MemoryStorage());
    client.setSession({ token: 'tok-facet', sessionId: 12, user: SAMPLE_USER });

    await client.browseLibrary(4, {
      kind: 'movie',
      sort_by: 'premiere_date',
      desc: true,
      offset: 48,
      limit: 48,
      genre: ['Sci-Fi', ' Drama ', ''],
      tag: ' 4k,hdr ',
      year: [2016, 2020],
      year_min: 2010,
      year_max: 2019,
      codec: 'HEVC',
      min_height: 2160,
      max_height: 4320,
      video_range: 'dv',
      watched: false,
      favorite: true,
      starts_with: 'A',
    });

    await client.browseLibrary(4, {
      genre: '   ',
      tag: [],
      year: 2024,
      codec: '',
      starts_with: ' ',
    });
  });

  assert.equal(capturedUrls.length, 2);

  const full = capturedUrls[0];
  assert.equal(full.pathname, '/api/v1/libraries/4/items');
  assert.equal(full.searchParams.get('kind'), 'movie');
  assert.equal(full.searchParams.get('sort_by'), 'premiere_date');
  assert.equal(full.searchParams.get('desc'), 'true');
  assert.equal(full.searchParams.get('offset'), '48');
  assert.equal(full.searchParams.get('limit'), '48');
  assert.equal(full.searchParams.get('genre'), 'Sci-Fi,Drama');
  assert.equal(full.searchParams.get('tag'), '4k,hdr');
  assert.equal(full.searchParams.get('year'), '2016,2020');
  assert.equal(full.searchParams.get('year_min'), '2010');
  assert.equal(full.searchParams.get('year_max'), '2019');
  assert.equal(full.searchParams.get('codec'), 'hevc');
  assert.equal(full.searchParams.get('min_height'), '2160');
  assert.equal(full.searchParams.get('max_height'), '4320');
  assert.equal(full.searchParams.get('video_range'), 'dv');
  assert.equal(full.searchParams.get('watched'), 'false');
  assert.equal(full.searchParams.get('favorite'), 'true');
  assert.equal(full.searchParams.get('starts_with'), 'A');

  const sparse = capturedUrls[1];
  assert.equal(sparse.searchParams.get('year'), '2024');
  assert.equal(sparse.searchParams.has('genre'), false);
  assert.equal(sparse.searchParams.has('tag'), false);
  assert.equal(sparse.searchParams.has('codec'), false);
  assert.equal(sparse.searchParams.has('starts_with'), false);
  assert.equal(sparse.searchParams.has('watched'), false);
  assert.equal(sparse.searchParams.has('favorite'), false);
});

test('PlayerApiClient.reportProgressKeepalive posts to /api/v1/playback/progress with keepalive and Bearer auth', async () => {
  const calls: Array<{ url: string; method?: string; keepalive?: boolean; auth: string | null }> = [];
  const mockFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const headers = new Headers(init?.headers);
    calls.push({
      url: urlStr,
      method: init?.method,
      keepalive: init?.keepalive,
      auth: headers.get('Authorization'),
    });
    return new Response(null, { status: 204 });
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const client = new PlayerApiClient('https://goby.example', new MemoryStorage());
    // Signed-out client is a no-op.
    client.reportProgressKeepalive({
      playback_id: '1200000000000', intent_revision: 1, plan_revision: 1, event_seq: 1, presented: true,
      item_id: 42,
      asset_id: 420,
      tier: 'cmaf_remux',
      position_ms: 90_000,
      paused: true,
    });
    assert.equal(calls.length, 0);

    client.setSession({ token: 'tok-keepalive', sessionId: 3, user: SAMPLE_USER });
    client.reportProgressKeepalive({
      playback_id: '1200000000000', intent_revision: 1, plan_revision: 1, event_seq: 1, presented: true,
      item_id: 42,
      asset_id: 420,
      tier: 'cmaf_remux',
      position_ms: 90_000,
      paused: true,
    });
  });

  assert.equal(calls.length, 1);
  assert.equal(calls[0]!.url, 'https://goby.example/api/v1/playback/progress');
  assert.equal(calls[0]!.method, 'POST');
  assert.equal(calls[0]!.keepalive, true);
  assert.equal(calls[0]!.auth, 'Bearer tok-keepalive');
});

test('PlayerApiClient.restoreCookieSession restores HttpOnly session without writing secrets to localStorage', async () => {
  const storage = new MemoryStorage();
  const captured: Array<{ url: string; credentials?: RequestCredentials; auth: string | null }> = [];
  const mockFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const headers = new Headers(init?.headers);
    captured.push({ url: urlStr, credentials: init?.credentials, auth: headers.get('Authorization') });
    if (urlStr.endsWith('/api/v1/auth/me')) {
      return new Response(
        JSON.stringify({ session_id: 55, protocol: 'native', user: SAMPLE_USER }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response(null, { status: 204 });
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const client = new PlayerApiClient('', storage);
    const restored = await client.restoreCookieSession();
    assert.ok(restored);
    assert.equal(restored.sessionId, 55);
    assert.equal(restored.token, '');
    assert.equal(restored.user.username, 'alice');
    assert.equal(storage.getItem('goby.player.native.session.v1'), null);
    assert.equal(
      client.getEventsUrl('http://localhost:8096'),
      'http://localhost:8096/api/v1/events',
    );
    await client.logout();
    assert.equal(client.getSession(), null);
  });

  assert.equal(captured.length, 2);
  assert.equal(captured[0]!.credentials, 'same-origin');
  assert.equal(captured[0]!.auth, null);
  assert.equal(captured[1]!.url, '/api/v1/auth/logout');
  assert.equal(captured[1]!.credentials, 'same-origin');
});

test('PlayerApiClient never writes access_token to localStorage and tolerates throwing storage', async () => {
  const writes: Array<{ key: string; value: string }> = [];
  const spyStorage = {
    getItem: () => null,
    setItem: (key: string, value: string) => {
      writes.push({ key, value });
    },
    removeItem: () => undefined,
  };

  const mockFetch = (async (input: RequestInfo | URL) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    if (urlStr.endsWith('/api/v1/auth/login') || urlStr.endsWith('/api/v1/auth/me/password')) {
      return new Response(
        JSON.stringify({
          access_token: 'secret-token-never-persisted',
          token_type: 'Bearer',
          session_id: 77,
          user: SAMPLE_USER,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response(
      JSON.stringify({
        session_id: 77,
        protocol: 'native',
        client_name: 'goby-web-player',
        user: SAMPLE_USER,
      }),
      { status: 200, headers: { 'Content-Type': 'application/json' } },
    );
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const client = new PlayerApiClient('https://goby.example', spyStorage);
    await client.login('alice', 'secret');
    await client.getMe();
    await client.changePassword('secret', 'new-secret-123');
    await client.updatePreferences({ subtitle_font_scale: 1.1 });

    // Only the non-secret device ID may be written to localStorage; no token or session JSON!
    for (const w of writes) {
      assert.equal(w.key, 'goby.player.device.v1');
      assert.equal(w.value.includes('secret-token-never-persisted'), false);
    }

    // Reloading a new client with the same storage starts signed out until restoreCookieSession runs.
    const reloaded = new PlayerApiClient('https://goby.example', spyStorage);
    assert.equal(reloaded.getSession(), null);

    // Safari Private Mode / QuotaExceededError throwing on every storage call must never break login.
    const throwingStorage = {
      getItem: () => {
        throw new DOMException('Blocked', 'SecurityError');
      },
      setItem: () => {
        throw new DOMException('Quota exceeded', 'QuotaExceededError');
      },
      removeItem: () => {
        throw new DOMException('Blocked', 'SecurityError');
      },
    };
    const restrictedClient = new PlayerApiClient('https://goby.example', throwingStorage);
    const session = await restrictedClient.login('alice', 'secret');
    assert.equal(session.sessionId, 77);
    assert.equal(restrictedClient.getSession()?.user.username, 'alice');
  });
});

test('PlayerApiClient lists and deletes own passkeys via /api/v1/auth/me/passkeys', async () => {
  const seen: { method: string; url: string }[] = [];
  await withMockFetch(async (input, init) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    const method = init?.method ?? 'GET';
    seen.push({ method, url });
    if (method === 'GET' && url.endsWith('/api/v1/auth/me/passkeys')) {
      return new Response(
        JSON.stringify({
          passkeys: [
            {
              id: 12,
              name: 'MacBook Touch ID',
              backup_eligible: true,
              backup_state: true,
              created_at: '2026-12-30T12:00:00Z',
            },
          ],
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      );
    }
    if (method === 'DELETE' && url.endsWith('/api/v1/auth/me/passkeys/12')) {
      return new Response(null, { status: 204 });
    }
    return new Response(
      JSON.stringify({ error: { code: 'not_found', message: 'not found' } }),
      { status: 404, headers: { 'Content-Type': 'application/json' } },
    );
  }, async () => {
    const client = new PlayerApiClient('https://goby.example', null);
    client.setToken('tok-pk');
    const res = await client.listOwnPasskeys();
    assert.equal(res.passkeys.length, 1);
    assert.equal(res.passkeys[0]!.name, 'MacBook Touch ID');
    await client.deleteOwnPasskey(12);
    assert.deepEqual(seen, [
      { method: 'GET', url: 'https://goby.example/api/v1/auth/me/passkeys' },
      { method: 'DELETE', url: 'https://goby.example/api/v1/auth/me/passkeys/12' },
    ]);
  });
});

test('PlayerApiClient preserves session on concurrent 401 during password change', async () => {
  let resolvePw: (resp: Response) => void = () => {};
  const mockFetch = (async (input: RequestInfo | URL) => {
    const urlStr = input instanceof URL ? input.href : typeof input === 'string' ? input : input.url;
    const pathname = new URL(urlStr).pathname;
    if (pathname === '/api/v1/auth/me/password') {
      return new Promise<Response>((resolve) => {
        resolvePw = resolve;
      });
    }
    if (pathname === '/api/v1/home') {
      return new Response(
        JSON.stringify({ error: { code: 'unauthorized', message: 'revoked old session' } }),
        { status: 401, headers: { 'Content-Type': 'application/json' } },
      );
    }
    return new Response('Not Found', { status: 404 });
  }) as typeof fetch;

  await withMockFetch(mockFetch, async () => {
    const client = new PlayerApiClient('https://goby.example', new MemoryStorage());
    client.setSession({ token: 'tok-s1', sessionId: 10, user: SAMPLE_USER });

    const pwPromise = client.changePassword('old-secret', 'new-secret-123');
    // Concurrent background call fails with 401 after backend rotated S1 -> S2.
    await assert.rejects(
      () => client.getHome(),
      (err: unknown) => err instanceof NativeApiError && err.status === 401,
    );
    assert.equal(client.getSession()?.sessionId, 10);

    resolvePw(
      new Response(
        JSON.stringify({
          access_token: 'tok-s2',
          token_type: 'Bearer',
          session_id: 11,
          user: SAMPLE_USER,
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } },
      ),
    );
    const rotated = await pwPromise;
    assert.equal(rotated.sessionId, 11);
    assert.equal(client.getSession()?.sessionId, 11);
    assert.equal(client.getToken(), 'tok-s2');
  });
});



