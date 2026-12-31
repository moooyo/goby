import { expect, test, type Locator, type Page } from '@playwright/test';

const PLAYER_URL = (process.env.GOBY_PLAYER_URL || 'http://127.0.0.1:18180').replace(/\/+$/, '');
const LOCAL_PREFS_KEY = 'goby.player.local.prefs.v1';

/** Builds a valid silent 8kHz 8-bit mono PCM WAV buffer so Chromium decodes & seeks natively. */
function buildSilentWav(durationSec: number): Buffer {
  const sampleRate = 8000;
  const numSamples = Math.max(1, Math.round(durationSec * sampleRate));
  const buf = Buffer.alloc(44 + numSamples);
  buf.write('RIFF', 0, 'ascii');
  buf.writeUInt32LE(36 + numSamples, 4);
  buf.write('WAVE', 8, 'ascii');
  buf.write('fmt ', 12, 'ascii');
  buf.writeUInt32LE(16, 16); // PCM fmt chunk size
  buf.writeUInt16LE(1, 20); // PCM format
  buf.writeUInt16LE(1, 22); // mono
  buf.writeUInt32LE(sampleRate, 24);
  buf.writeUInt32LE(sampleRate, 28); // byte rate
  buf.writeUInt16LE(1, 32); // block align
  buf.writeUInt16LE(8, 34); // bits per sample
  buf.write('data', 36, 'ascii');
  buf.writeUInt32LE(numSamples, 40);
  buf.fill(0x80, 44); // 8-bit unsigned PCM silence
  return buf;
}

const MOCK_MEDIA_WAV = buildSilentWav(65);

interface MockState {
  user: {
    id: number;
    username: string;
    role: string;
    allow_download: boolean;
    ui_prefs: Record<string, unknown>;
  };
  itemStates: Map<
    number,
    {
      watched: boolean;
      favorite: boolean;
      position_ms: number;
      play_count: number;
      last_played_unix: number;
      unplayed_count: number;
      played_percent: number;
    }
  >;
  prefsPatches: Array<Record<string, unknown>>;
  libraryRequests: string[];
  failNextHome: boolean;
  failNextSearch: boolean;
  homeFailuresServed: number;
  searchFailuresServed: number;
}

interface MockFixtureOptions {
  failFirstHome?: boolean;
  failFirstSearch?: boolean;
}

function createMockBackend(opts: MockFixtureOptions = {}) {
  const state: MockState = {
    user: {
      id: 7,
      username: 'viewer',
      role: 'user',
      allow_download: true,
      ui_prefs: {
        preferred_audio_lang: '',
        preferred_sub_lang: '',
        auto_play_next: true,
        auto_skip_intro: false,
        auto_skip_credits: false,
        subtitle_font_scale: 1,
        subtitle_bg_opacity: 0.72,
        subtitle_bottom_offset: 4,
      },
    },
    itemStates: new Map([
      [
        101,
        {
          watched: false,
          favorite: false,
          position_ms: 15_000,
          play_count: 0,
          last_played_unix: 1700000100,
          unplayed_count: 0,
          played_percent: 12.5,
        },
      ],
      [
        102,
        {
          watched: false,
          favorite: true,
          position_ms: 1_200_000,
          play_count: 0,
          last_played_unix: 1700000090,
          unplayed_count: 0,
          played_percent: 22,
        },
      ],
      [
        103,
        {
          watched: false,
          favorite: false,
          position_ms: 600_000,
          play_count: 0,
          last_played_unix: 1700000080,
          unplayed_count: 0,
          played_percent: 15,
        },
      ],
      [
        200,
        {
          watched: false,
          favorite: false,
          position_ms: 0,
          play_count: 0,
          last_played_unix: 0,
          unplayed_count: 4,
          played_percent: 0,
        },
      ],
      [
        201,
        {
          watched: false,
          favorite: false,
          position_ms: 0,
          play_count: 0,
          last_played_unix: 0,
          unplayed_count: 2,
          played_percent: 0,
        },
      ],
      [
        202,
        {
          watched: false,
          favorite: false,
          position_ms: 0,
          play_count: 0,
          last_played_unix: 0,
          unplayed_count: 2,
          played_percent: 0,
        },
      ],
      [
        211,
        {
          watched: false,
          favorite: false,
          position_ms: 420_000,
          play_count: 0,
          last_played_unix: 1700000070,
          unplayed_count: 0,
          played_percent: 25,
        },
      ],
      [
        212,
        {
          watched: false,
          favorite: false,
          position_ms: 300_000,
          play_count: 0,
          last_played_unix: 1700000060,
          unplayed_count: 0,
          played_percent: 18,
        },
      ],
      [
        221,
        {
          watched: false,
          favorite: false,
          position_ms: 510_000,
          play_count: 0,
          last_played_unix: 1700000050,
          unplayed_count: 0,
          played_percent: 30,
        },
      ],
      [
        222,
        {
          watched: false,
          favorite: false,
          position_ms: 0,
          play_count: 0,
          last_played_unix: 0,
          unplayed_count: 0,
          played_percent: 0,
        },
      ],
      [
        300,
        {
          watched: false,
          favorite: false,
          position_ms: 0,
          play_count: 0,
          last_played_unix: 0,
          unplayed_count: 0,
          played_percent: 0,
        },
      ],
      [
        301,
        {
          watched: false,
          favorite: false,
          position_ms: 0,
          play_count: 0,
          last_played_unix: 0,
          unplayed_count: 0,
          played_percent: 0,
        },
      ],
      [
        302,
        {
          watched: false,
          favorite: false,
          position_ms: 0,
          play_count: 0,
          last_played_unix: 0,
          unplayed_count: 0,
          played_percent: 0,
        },
      ],
    ]),
    prefsPatches: [],
    libraryRequests: [],
    failNextHome: Boolean(opts.failFirstHome),
    failNextSearch: Boolean(opts.failFirstSearch),
    homeFailuresServed: 0,
    searchFailuresServed: 0,
  };

  const getUserState = (id: number) =>
    state.itemStates.get(id) ?? {
      watched: false,
      favorite: false,
      position_ms: 0,
      play_count: 0,
      last_played_unix: 0,
      unplayed_count: 0,
      played_percent: 0,
    };

  const views = [
    { id: 10, name: 'Cinema Vault', kind: 'mixed', item_count: 4 },
    { id: 20, name: 'Music Room', kind: 'music', item_count: 3 },
  ];

  const baseItems: Array<Record<string, unknown>> = [
    {
      id: 101,
      library_id: 10,
      kind: 'movie',
      title: 'Solar Drift',
      sort_title: 'solar drift',
      release_year: 2025,
      community_rating: 8.7,
      duration_ms: 120_000,
      overview: 'A quiet probe navigates the outer heliosphere.',
      genres: ['Sci-Fi', 'Drama'],
      versions: [
        {
          id: 1001,
          item_id: 101,
          label: '4K HDR Remux',
          is_default: true,
          assets: [
            {
              id: 501,
              version_id: 1001,
              part_index: 0,
              library_id: 10,
              rel_path: 'Solar Drift (2025) [2160p].mkv',
              file_size: 8_500_000_000,
              mtime_ns: 1,
              container: 'mkv',
              duration_ms: 120_000,
              bitrate_bps: 22_000_000,
              media_revision: 1,
              status: 'ready',
              probe_source: 'rust',
              streams: [
                {
                  asset_id: 501,
                  stream_index: 0,
                  kind: 'video',
                  codec: 'hevc',
                  width: 3840,
                  height: 2160,
                  bit_depth: 10,
                },
                {
                  asset_id: 501,
                  stream_index: 1,
                  kind: 'audio',
                  codec: 'aac',
                  channels: 6,
                  language: 'eng',
                  title: 'English 5.1',
                  is_default: true,
                },
                {
                  asset_id: 501,
                  stream_index: 2,
                  kind: 'subtitle',
                  codec: 'vtt',
                  language: 'eng',
                  title: 'English',
                  is_default: true,
                },
              ],
            },
          ],
        },
        {
          id: 1002,
          item_id: 101,
          label: '1080p WebDL',
          is_default: false,
          assets: [
            {
              id: 502,
              version_id: 1002,
              part_index: 0,
              library_id: 10,
              rel_path: 'Solar Drift (2025) [1080p].mp4',
              file_size: 2_100_000_000,
              mtime_ns: 1,
              container: 'mp4',
              duration_ms: 120_000,
              bitrate_bps: 6_500_000,
              media_revision: 1,
              status: 'ready',
              probe_source: 'rust',
              streams: [
                {
                  asset_id: 502,
                  stream_index: 0,
                  kind: 'video',
                  codec: 'h264',
                  width: 1920,
                  height: 1080,
                  bit_depth: 8,
                },
              ],
            },
          ],
        },
      ],
    },
    {
      id: 102,
      library_id: 10,
      kind: 'movie',
      title: 'Glass Horizon',
      sort_title: 'glass horizon',
      release_year: 2024,
      community_rating: 9.2,
      duration_ms: 5_400_000,
      overview: 'Coastal architects map an ancient tidal sanctuary.',
      genres: ['Mystery'],
    },
    {
      id: 103,
      library_id: 10,
      kind: 'movie',
      title: 'Amber Meridian',
      sort_title: 'amber meridian',
      release_year: 2022,
      community_rating: 7.9,
      duration_ms: 4_800_000,
    },
    {
      id: 200,
      library_id: 10,
      kind: 'series',
      title: 'Starlight Archive',
      sort_title: 'starlight archive',
      release_year: 2023,
      community_rating: 8.9,
      overview: 'Two-season anthology chronicling orbital relay stations.',
      genres: ['Sci-Fi', 'Anthology'],
      versions: [
        { id: 2001, item_id: 200, label: '4K Master', is_default: true, assets: [] },
        { id: 2002, item_id: 200, label: '1080p Archive', is_default: false, assets: [] },
      ],
    },
    {
      id: 201,
      library_id: 10,
      kind: 'season',
      title: 'Season 1',
      sort_title: 'season 01',
      series_id: 200,
      parent_id: 200,
      group_num: 1,
    },
    {
      id: 202,
      library_id: 10,
      kind: 'season',
      title: 'Season 2',
      sort_title: 'season 02',
      series_id: 200,
      parent_id: 200,
      group_num: 2,
    },
    {
      id: 211,
      library_id: 10,
      kind: 'episode',
      title: 'First Signal',
      sort_title: 's01e01 first signal',
      series_id: 200,
      parent_id: 201,
      group_num: 1,
      item_num: 1,
      duration_ms: 1_800_000,
    },
    {
      id: 212,
      library_id: 10,
      kind: 'episode',
      title: 'Deep Echo',
      sort_title: 's01e02 deep echo',
      series_id: 200,
      parent_id: 201,
      group_num: 1,
      item_num: 2,
      duration_ms: 1_920_000,
    },
    {
      id: 221,
      library_id: 10,
      kind: 'episode',
      title: 'Return Orbit',
      sort_title: 's02e01 return orbit',
      series_id: 200,
      parent_id: 202,
      group_num: 2,
      item_num: 1,
      duration_ms: 2_100_000,
      versions: [
        {
          id: 2211,
          item_id: 221,
          label: 'Director Cut 4K',
          is_default: true,
          assets: [
            {
              id: 621,
              version_id: 2211,
              part_index: 0,
              library_id: 10,
              rel_path: 'S02E01-4K.mkv',
              file_size: 4_200_000_000,
              mtime_ns: 1,
              container: 'mkv',
              duration_ms: 2_100_000,
              bitrate_bps: 16_000_000,
              media_revision: 1,
              status: 'ready',
              probe_source: 'rust',
              streams: [
                {
                  asset_id: 621,
                  stream_index: 0,
                  kind: 'video',
                  codec: 'hevc',
                  width: 3840,
                  height: 2160,
                  bit_depth: 10,
                },
              ],
            },
          ],
        },
        {
          id: 2212,
          item_id: 221,
          label: 'Broadcast 1080p',
          is_default: false,
          assets: [
            {
              id: 622,
              version_id: 2212,
              part_index: 0,
              library_id: 10,
              rel_path: 'S02E01-1080p.mp4',
              file_size: 1_400_000_000,
              mtime_ns: 1,
              container: 'mp4',
              duration_ms: 2_100_000,
              bitrate_bps: 5_200_000,
              media_revision: 1,
              status: 'ready',
              probe_source: 'rust',
              streams: [
                {
                  asset_id: 622,
                  stream_index: 0,
                  kind: 'video',
                  codec: 'h264',
                  width: 1920,
                  height: 1080,
                  bit_depth: 8,
                },
              ],
            },
          ],
        },
      ],
    },
    {
      id: 222,
      library_id: 10,
      kind: 'episode',
      title: 'Final Beacon',
      sort_title: 's02e02 final beacon',
      series_id: 200,
      parent_id: 202,
      group_num: 2,
      item_num: 2,
      duration_ms: 2_040_000,
    },
    {
      id: 300,
      library_id: 20,
      kind: 'album',
      title: 'Orbital Suites',
      sort_title: 'orbital suites',
      release_year: 2025,
      overview: 'Ambient synthesizer sketches recorded live.',
    },
    {
      id: 301,
      library_id: 20,
      kind: 'track',
      title: 'Orbital Overture',
      sort_title: 'orbital overture',
      parent_id: 300,
      item_num: 1,
      duration_ms: 215_000,
    },
    {
      id: 302,
      library_id: 20,
      kind: 'track',
      title: 'Orbital Telemetry',
      sort_title: 'orbital telemetry',
      parent_id: 300,
      item_num: 2,
      duration_ms: 198_000,
    },
  ];

  const withState = (entry: Record<string, unknown>) => ({
    ...entry,
    user_state: { ...getUserState(Number(entry.id)) },
  });

  const findItem = (id: number) => {
    const entry = baseItems.find((item) => item.id === id);
    return entry ? withState(entry) : null;
  };

  async function install(page: Page) {
    const pageErrors: string[] = [];
    const forbiddenRequests: string[] = [];
    let signedIn = false;

    page.on('pageerror', (err) => {
      pageErrors.push(err.message);
    });
    page.on('request', (req) => {
      const url = req.url();
      if (/\/emby\//i.test(url) || /\/admin\/v1\b/i.test(url)) {
        forbiddenRequests.push(`${req.method()} ${url}`);
      }
    });

    await page.routeWebSocket('**/api/v1/events*', () => {
      // Keep native realtime event socket accepted without backend dependency.
    });

    // The direct bridge fetches media in a Service Worker, outside page routes.
    await page.context().route('**/media/v1/**', async (route) => {
      const url = new URL(route.request().url());
      if (url.pathname.endsWith('.vtt')) {
        await route.fulfill({
          status: 200,
          contentType: 'text/vtt; charset=utf-8',
          body: ['WEBVTT', '', '00:00:01.000 --> 00:01:00.000', 'Mock subtitle line', ''].join(
            '\n',
          ),
        });
        return;
      }
      if (url.pathname.endsWith('trickplay.bif')) {
        await route.fulfill({ status: 404, body: '' });
        return;
      }
      const rangeHeader = route.request().headers()['range'];
      if (rangeHeader) {
        const match = rangeHeader.match(/bytes=(\d+)-(\d*)/);
        if (match) {
          const start = Number(match[1]);
          const end = match[2] ? Math.min(Number(match[2]), MOCK_MEDIA_WAV.length - 1) : MOCK_MEDIA_WAV.length - 1;
          const slice = MOCK_MEDIA_WAV.subarray(start, end + 1);
          await route.fulfill({
            status: 206,
            headers: {
              'Content-Type': 'audio/wav',
              'Accept-Ranges': 'bytes',
              'Content-Range': `bytes ${start}-${end}/${MOCK_MEDIA_WAV.length}`,
              'Content-Length': String(slice.length),
            },
            body: slice,
          });
          return;
        }
      }
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'audio/wav',
          'Accept-Ranges': 'bytes',
          'Content-Length': String(MOCK_MEDIA_WAV.length),
        },
        body: MOCK_MEDIA_WAV,
      });
    });

    await page.route('**/api/v1/**', async (route) => {
      const req = route.request();
      const method = req.method();
      const url = new URL(req.url());
      const path = url.pathname;

      const json = (status: number, body: unknown) =>
        route.fulfill({
          status,
          contentType: 'application/json',
          body: JSON.stringify(body),
        });

      if (method === 'POST' && path === '/api/v1/auth/login') {
        signedIn = true;
        await json(200, {
          access_token: 'mock-access-token',
          session_id: 42,
          user: state.user,
        });
        return;
      }

      if (method === 'POST' && path === '/api/v1/auth/logout') {
        signedIn = false;
        await route.fulfill({ status: 204, body: '' });
        return;
      }

      if (method === 'GET' && path === '/api/v1/auth/me') {
        if (!signedIn) return json(401, { message: 'Unauthorized' });
        await json(200, {
          session_id: 42,
          user: state.user,
        });
        return;
      }

      if (method === 'GET' && path === '/api/v1/auth/me/sessions') {
        await json(200, { sessions: [] });
        return;
      }

      if (method === 'GET' && path === '/api/v1/auth/me/passkeys') {
        await json(200, { passkeys: [] });
        return;
      }

      if (method === 'PATCH' && path === '/api/v1/auth/me/preferences') {
        const payload = (req.postDataJSON() ?? {}) as { ui_prefs?: Record<string, unknown> };
        const patch = payload.ui_prefs ?? {};
        state.prefsPatches.push(patch);
        state.user = {
          ...state.user,
          ui_prefs: {
            ...state.user.ui_prefs,
            ...patch,
          },
        };
        await json(200, {
          session_id: 42,
          user: state.user,
        });
        return;
      }

      if (method === 'GET' && path === '/api/v1/home') {
        if (state.failNextHome) {
          state.failNextHome = false;
          state.homeFailuresServed += 1;
          await json(500, {
            error: { code: 'internal_error', message: 'Temporary home feed outage.' },
          });
          return;
        }
        const resumeIds = [101, 102, 103, 211, 212, 221];
        const nextUpIds = [212, 221, 222];
        const latestIds = [101, 102, 200, 300];
        await json(200, {
          views,
          resume: resumeIds.map((id) => findItem(id)).filter(Boolean),
          next_up: nextUpIds.map((id) => findItem(id)).filter(Boolean),
          latest: latestIds.map((id) => findItem(id)).filter(Boolean),
        });
        return;
      }

      if (method === 'GET' && path === '/api/v1/browse') {
        const kind = url.searchParams.get('kind');
        const favorite = url.searchParams.get('favorite') === 'true';
        const eligible = baseItems.filter((entry) => entry.kind === 'movie' || entry.kind === 'series')
          .filter((entry) => !favorite || getUserState(Number(entry.id)).favorite);
        const items = eligible.filter((entry) => !kind || entry.kind === kind).map(withState);
        const offset = Number(url.searchParams.get('offset'));
        const limit = Number(url.searchParams.get('limit')) || 40;
        await json(200, { items: items.slice(offset, offset + limit), total: items.length, offset, limit,
          kind_counts: favorite ? { movie: eligible.filter((entry) => entry.kind === 'movie').length, series: eligible.filter((entry) => entry.kind === 'series').length } : undefined });
        return;
      }

      const libMatch = path.match(/^\/api\/v1\/libraries\/(\d+)\/items$/);
      if (method === 'GET' && libMatch) {
        const libraryId = Number(libMatch[1]);
        state.libraryRequests.push(url.search);
        const kind = url.searchParams.get('kind') || '';
        const sortBy = url.searchParams.get('sort_by') || 'sort_title';
        const desc = url.searchParams.get('desc') === 'true';
        const favoritesOnly = url.searchParams.get('favorite') === 'true';

        let items = baseItems
          .filter(
            (entry) =>
              entry.library_id === libraryId &&
              entry.kind !== 'season' &&
              (!kind || entry.kind === kind),
          )
          .map(withState)
          .filter((entry) => !favoritesOnly || entry.user_state.favorite);

        items.sort((a, b) => {
          let cmp = 0;
          if (sortBy === 'community_rating') {
            cmp = Number(a.community_rating ?? 0) - Number(b.community_rating ?? 0);
          } else {
            cmp = String(a.sort_title ?? '').localeCompare(String(b.sort_title ?? ''));
          }
          return desc ? -cmp : cmp;
        });

        await json(200, {
          items,
          total: items.length,
          offset: Number(url.searchParams.get('offset') ?? 0),
          limit: Number(url.searchParams.get('limit') ?? 48),
        });
        return;
      }

      if (method === 'GET' && path === '/api/v1/search') {
        if (state.failNextSearch) {
          state.failNextSearch = false;
          state.searchFailuresServed += 1;
          await json(500, {
            error: { code: 'search_unavailable', message: 'Search service temporarily unavailable.' },
          });
          return;
        }
        const q = (url.searchParams.get('q') ?? '').trim().toLowerCase();
        const kindsParam = (url.searchParams.get('kinds') ?? '').trim();
        const kinds = kindsParam ? kindsParam.split(',').filter(Boolean) : [];
        const items = baseItems
          .filter((entry) => {
            if (entry.kind === 'season') return false;
            const titleMatch = !q || String(entry.title).toLowerCase().includes(q);
            const kindMatch = kinds.length === 0 || kinds.includes(String(entry.kind));
            return titleMatch && kindMatch;
          })
          .map(withState);
        await json(200, { items, total: items.length });
        return;
      }

      const itemMatch = path.match(/^\/api\/v1\/items\/(\d+)$/);
      if (method === 'GET' && itemMatch) {
        const item = findItem(Number(itemMatch[1]));
        if (!item) {
          await json(404, { error: { code: 'not_found', message: 'Item not found.' } });
          return;
        }
        await json(200, item);
        return;
      }

      const watchedMatch = path.match(/^\/api\/v1\/items\/(\d+)\/watched$/);
      if (method === 'POST' && watchedMatch) {
        const id = Number(watchedMatch[1]);
        const payload = (req.postDataJSON() ?? {}) as { watched?: boolean };
        const prev = getUserState(id);
        const next = {
          ...prev,
          watched: Boolean(payload.watched),
          played_percent: payload.watched ? 100 : 0,
        };
        state.itemStates.set(id, next);
        await json(200, {
          item_id: id,
          watched: next.watched,
          position_ms: next.position_ms,
          play_count: next.play_count,
          favorite: next.favorite,
          last_played_unix: next.last_played_unix,
        });
        return;
      }

      const favMatch = path.match(/^\/api\/v1\/items\/(\d+)\/favorite$/);
      if (method === 'POST' && favMatch) {
        const id = Number(favMatch[1]);
        const payload = (req.postDataJSON() ?? {}) as { favorite?: boolean };
        const prev = getUserState(id);
        const next = {
          ...prev,
          favorite: Boolean(payload.favorite),
        };
        state.itemStates.set(id, next);
        await json(200, {
          item_id: id,
          watched: next.watched,
          position_ms: next.position_ms,
          play_count: next.play_count,
          favorite: next.favorite,
          last_played_unix: next.last_played_unix,
        });
        return;
      }

      const seasonsMatch = path.match(/^\/api\/v1\/series\/(\d+)\/seasons$/);
      if (method === 'GET' && seasonsMatch) {
        const parentId = Number(seasonsMatch[1]);
        const children = baseItems
          .filter((entry) => entry.parent_id === parentId)
          .map(withState);
        await json(200, { items: children, total: children.length });
        return;
      }

      const episodesMatch = path.match(/^\/api\/v1\/series\/(\d+)\/episodes$/);
      if (method === 'GET' && episodesMatch) {
        const seriesId = Number(episodesMatch[1]);
        const seasonId = Number(url.searchParams.get('season_id') ?? 0);
        const episodes = baseItems
          .filter(
            (entry) =>
              entry.kind === 'episode' &&
              entry.series_id === seriesId &&
              (!seasonId || entry.parent_id === seasonId),
          )
          .map(withState);
        await json(200, { items: episodes, total: episodes.length });
        return;
      }

      if (method === 'GET' && path === '/api/v1/playback/capabilities') {
        await json(200, {
          api_version: 'v1',
          parallel_limit: 4,
          media_base_path: '/media/v1',
          ticket_query_param: 'ticket',
          ticket_max_ttl_ms: 3600_000,
          grid_duration_ms: 4_000,
          supported_tiers: ['direct_play', 'cmaf_remux', 'window_transcode'],
          rendition_ladder: [
            { name: '2160p-20m', width: 3840, height: 2160, bitrate_bps: 20_000_000 },
            { name: '1080p-8m', width: 1920, height: 1080, bitrate_bps: 8_000_000 },
            { name: '720p-4m', width: 1280, height: 720, bitrate_bps: 4_000_000 },
          ],
          features: {
            cmaf_remux: true,
            demuxed_hybrid: true,
            window_transcode: true,
            signed_tickets: true,
            external_subtitles: true,
            single_rtt_bootstrap: true,
          },
        });
        return;
      }

      if (method === 'POST' && path === '/api/v1/playback/sessions') {
        const payload = (req.postDataJSON() ?? {}) as {
          item_id?: number;
          start_position_ms?: number;
        };
        const itemId = payload.item_id ?? 101;
        const isAudio = itemId === 301 || itemId === 302;
        if (isAudio) {
          await json(200, {
            playback_id: String(900 + itemId), intent_revision: 1, plan_revision: 1,
            session_id: 900 + itemId,
            item_id: itemId,
            asset_id: 601,
            media_revision: 1,
            tier: 'direct_play',
            profile_hash: 'audio-direct',
            stream_url: `/media/v1/assets/601/direct?ticket=mock-audio-${itemId}`,
            ticket: `mock-audio-${itemId}`,
            expires_at_unix_ms: Date.now() + 3600_000,
            duration_ms: itemId === 301 ? 215_000 : 198_000,
            position_ms: 0,
            grid_duration_ms: 4_000,
            selected_audio_idx: 0,
            selected_sub_idx: -1,
            subtitle_delivery: 'none',
            audio_tracks: [],
            subtitle_tracks: [],
            markers: [],
          });
          return;
        }

        await json(200, {
          playback_id: '801', intent_revision: 1, plan_revision: 1,
          session_id: 801,
          parallel_limit: 4,
          item_id: itemId,
          asset_id: 501,
          media_revision: 1,
          tier: 'direct_play',
          profile_hash: 'direct-v1',
          stream_url: '/media/v1/assets/501/direct?ticket=mock-video-ticket',
          ticket: 'mock-video-ticket',
          expires_at_unix_ms: Date.now() + 3600_000,
          duration_ms: 65_000,
          position_ms:
            typeof payload.start_position_ms === 'number' ? payload.start_position_ms : 15_000,
          grid_duration_ms: 4_000,
          selected_audio_idx: 1,
          selected_sub_idx: 2,
          subtitle_delivery: 'external',
          audio_tracks: [
            {
              index: 1,
              codec: 'aac',
              channels: 6,
              language: 'eng',
              title: 'English 5.1',
              is_default: true,
            },
            {
              index: 3,
              codec: 'aac',
              channels: 2,
              language: 'jpn',
              title: 'Japanese Stereo',
              is_default: false,
            },
          ],
          subtitle_tracks: [
            {
              index: 2,
              codec: 'vtt',
              language: 'eng',
              title: 'English',
              is_default: true,
              is_forced: false,
              is_external: true,
              url: '/media/v1/assets/501/subtitles/2.vtt?ticket=mock-video-ticket',
            },
            {
              index: 4,
              codec: 'vtt',
              language: 'zho',
              title: 'Chinese',
              is_default: false,
              is_forced: false,
              is_external: true,
              url: '/media/v1/assets/501/subtitles/4.vtt?ticket=mock-video-ticket',
            },
          ],
          markers: [
            { kind: 'intro', start_ms: 5_000, end_ms: 45_000, title: 'Opening', source: 'manual' },
            { kind: 'chapter', start_ms: 0, end_ms: 30_000, title: 'Act I' },
            { kind: 'chapter', start_ms: 30_000, end_ms: 65_000, title: 'Act II' },
          ],
        });
        return;
      }

      if (method === 'POST' && path === '/api/v1/playback/progress') {
        await route.fulfill({ status: 204, body: '' });
        return;
      }

      if (method === 'POST' && path === '/api/v1/playback/stop') {
        const payload = (req.postDataJSON() ?? {}) as { item_id?: number; position_ms?: number };
        const id = payload.item_id ?? 101;
        const cur = getUserState(id);
        await json(200, {
          item_id: id,
          watched: cur.watched,
          position_ms: payload.position_ms ?? cur.position_ms,
          play_count: cur.play_count,
          favorite: cur.favorite,
          last_played_unix: cur.last_played_unix,
        });
        return;
      }

      if (method === 'GET' && path === '/api/v1/collections') {
        await json(200, { collections: [], total: 0, offset: 0, limit: 100 });
        return;
      }

      await json(404, { error: { code: 'unmocked_route', message: `Unmocked ${method} ${path}` } });
    });

    return {
      state,
      assertClean() {
        expect(pageErrors, 'Expected zero uncaught pageerror exceptions').toEqual([]);
        expect(forbiddenRequests, 'Expected zero /emby/ or /admin/v1 requests').toEqual([]);
      },
    };
  }

  return { state, install };
}

async function signIn(page: Page) {
  await page.goto(PLAYER_URL);
  await page.getByLabel('用户名', { exact: true }).fill('viewer');
  await page.getByLabel('密码', { exact: true }).fill('viewer-pass');
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await expect(page.locator('.topbar')).toBeVisible();
}

async function assertNoHorizontalOverflow(page: Page, screenName: string) {
  const metrics = await page.evaluate(() => ({
    scrollWidth: document.documentElement.scrollWidth,
    innerWidth: window.innerWidth,
  }));
  expect(
    metrics.scrollWidth,
    `${screenName}: scrollWidth (${metrics.scrollWidth}) exceeded innerWidth (${metrics.innerWidth})`,
  ).toBeLessThanOrEqual(metrics.innerWidth + 1);
}

test.describe('Player UX Polish E2E (Hermetic Chromium)', () => {
  test('1. Desktop Browse, URL State Persistence & Error Retry (1440x900)', async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    const mock = createMockBackend({ failFirstHome: true, failFirstSearch: true });
    const guard = await mock.install(page);

    await signIn(page);
    await expect(page.getByRole('alert')).toHaveText('无法加载片库');
    await page.getByRole('button', { name: '重试', exact: true }).click();

    const nav = page.getByRole('navigation', { name: '主导航' });
    const search = nav.getByRole('button', { name: '搜索', exact: true });
    const avatar = nav.locator('.avatar');
    const avatarBackground = await avatar.evaluate((el) => getComputedStyle(el).backgroundImage);
    await expect(nav.locator('.nav-ink')).toBeVisible();
    await expect(nav.getByRole('button', { name: '首页' })).toHaveAttribute('aria-current', 'page');
    await expect(search).toHaveAttribute('data-tip', '搜索  /');

    const featured = page.getByRole('region', { name: '精选', exact: true });
    await expect(featured.getByRole('heading', { name: 'Solar Drift' })).toBeVisible();
    const alternate = featured.getByRole('button', { name: '精选：Glass Horizon' });
    await alternate.click();
    await expect(alternate).toHaveAttribute('aria-pressed', 'true');
    await expect(featured.getByRole('heading', { name: 'Glass Horizon' })).toBeVisible();
    const featuredDots = featured.getByRole('group', { name: '精选分页' });
    await expect(featuredDots.getByRole('button', { name: '切换到Glass Horizon' })).toHaveAttribute('aria-pressed', 'true');
    await featuredDots.getByRole('button', { name: '切换到Solar Drift' }).click();
    await expect(featured.getByRole('heading', { name: 'Solar Drift' })).toBeVisible();

    const rail = page.getByRole('navigation', { name: '页面分页' });
    await rail.getByRole('button', { name: '继续观看', exact: true }).click();
    const continueShelf = page.getByRole('group', { name: '继续观看影片' });
    await expect(continueShelf).toBeVisible();
    await page.setViewportSize({ width: 900, height: 900 });
    const shelfMetrics = await continueShelf.evaluate((el) => {
      const cs = getComputedStyle(el);
      return { overflowX: cs.overflowX, scrollWidth: el.scrollWidth, clientWidth: el.clientWidth };
    });
    expect(shelfMetrics.overflowX).toBe('auto');
    expect(shelfMetrics.scrollWidth).toBeGreaterThan(shelfMetrics.clientWidth);
    await page.setViewportSize({ width: 1440, height: 900 });
    await rail.getByRole('button', { name: '下一集', exact: true }).click();
    await expect(page.getByRole('group', { name: '下一集影片' })).toBeVisible();
    await assertNoHorizontalOverflow(page, 'Desktop Home');

    await nav.getByRole('button', { name: 'Cinema Vault', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Cinema Vault' })).toBeVisible();
    const kind = page.getByRole('group', { name: '作品类型' }).getByRole('button', { name: '电影', exact: true });
    await kind.click();
    await page.getByRole('button', { name: '排序：片名' }).click();
    await page.getByRole('button', { name: '评分', exact: true }).click();
    await page.getByRole('button', { name: '升序', exact: true }).click();
    await page.keyboard.press('Escape');
    await expect(page).toHaveURL(/#\/library\/10\?kind=movie&sort=community_rating&desc=1$/);

    await page.getByRole('button', { name: 'Glass Horizon', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Glass Horizon' })).toBeVisible();
    expect(await page.evaluate(() => location.hash)).toBe('#/item/102');

    await page.goBack();
    await expect(page.getByRole('heading', { name: 'Cinema Vault' })).toBeVisible();
    await expect(page).toHaveURL(/#\/library\/10\?kind=movie&sort=community_rating&desc=1$/);
    await expect(kind).toHaveAttribute('aria-pressed', 'true');
    await page.getByRole('button', { name: '排序：评分' }).click();
    await expect(page.getByRole('button', { name: '降序', exact: true })).toBeVisible();
    await page.keyboard.press('Escape');

    await nav.getByRole('button', { name: '收藏', exact: true }).click();
    const favorites = page.locator('.favorite-catalog');
    await expect(favorites.getByRole('heading', { name: '收藏', exact: true })).toBeVisible();
    await expect(favorites.getByRole('button', { name: 'Glass Horizon', exact: true })).toBeVisible();
    await expect(favorites.getByRole('button', { name: 'Solar Drift', exact: true })).toHaveCount(0);

    await search.click();
    await expect(search).toHaveAttribute('aria-current', 'page');
    await expect(search).toHaveCSS('background-color', 'rgb(243, 242, 240)');
    await expect(avatar).toHaveCSS('background-image', avatarBackground);
    const searchInput = page.getByLabel('搜索媒体库', { exact: true });
    await expect(searchInput).toBeVisible();
    const kinds = page.getByRole('group', { name: '搜索结果类型' });
    const albums = kinds.getByRole('button', { name: '专辑' });
    const tracks = kinds.getByRole('button', { name: '曲目' });
    await expect(albums).toBeVisible();
    await expect(tracks).toBeVisible();

    await searchInput.fill('Orbital');
    await albums.click();
    await expect(page).toHaveURL(/#\/search\?q=Orbital&kind=album$/);
    await expect(page.getByRole('alert')).toContainText('搜索失败');
    await page.getByRole('button', { name: '重新搜索' }).click();
    await expect(page.getByRole('button', { name: 'Orbital Suites', exact: true })).toBeVisible();
    await expect(page.getByRole('alert')).toHaveCount(0);

    await tracks.click();
    await expect(page).toHaveURL(/#\/search\?q=Orbital&kind=track$/);
    await expect(page.getByRole('button', { name: 'Orbital Overture', exact: true })).toBeVisible();

    expect(mock.state.homeFailuresServed).toBe(1);
    expect(mock.state.searchFailuresServed).toBe(1);
    guard.assertClean();
  });

  test('2. DetailPage Revision Stability for Seasons & Versions (1440x900)', async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    const mock = createMockBackend();
    const guard = await mock.install(page);

    await signIn(page);
    await page.evaluate(() => {
      location.hash = '#/item/200';
      window.dispatchEvent(new PopStateEvent('popstate'));
    });

    await expect(page.getByRole('heading', { name: 'Starlight Archive' })).toBeVisible();
    const detailRail = page.getByRole('navigation', { name: '页面分页' });
    const episodes = detailRail.getByRole('button', { name: '剧集', exact: true });
    const overview = detailRail.getByRole('button', { name: '概览', exact: true });
    const season1Tab = page.getByRole('button', { name: /Season 1/i });
    const season2Tab = page.getByRole('button', { name: /Season 2/i });
    await episodes.click();
    await expect(season1Tab).toHaveAttribute('aria-pressed', 'true');
    await expect(page.getByRole('button', { name: '查看 First Signal' })).toBeVisible();

    // Select Season 2 and wait for Season 2 episodes.
    await season2Tab.click();
    await expect(season2Tab).toHaveAttribute('aria-pressed', 'true');
    await expect(page.getByRole('button', { name: '查看 Return Orbit', exact: true })).toBeVisible();

    // Observe DOM during Favorite & Watched mutations to ensure no full-page loading skeleton flash.
    await page.evaluate(() => {
      (window as unknown as { __sawDetailSkeleton: boolean }).__sawDetailSkeleton = false;
      const obs = new MutationObserver(() => {
        if (document.querySelector('.page--detail[aria-busy="true"]')) {
          (window as unknown as { __sawDetailSkeleton: boolean }).__sawDetailSkeleton = true;
        }
      });
      obs.observe(document.body, { childList: true, subtree: true, attributes: true });
      (window as unknown as { __detailObs: MutationObserver }).__detailObs = obs;
    });

    await overview.click();
    const favorite = page.getByRole('main').getByRole('button', { name: '收藏', exact: true });
    await favorite.click();
    await expect(favorite).toHaveAttribute('aria-pressed', 'true');
    await episodes.click();
    await expect(season2Tab).toHaveAttribute('aria-pressed', 'true');
    await expect(page.getByRole('button', { name: '查看 Return Orbit', exact: true })).toBeVisible();

    await overview.click();
    const watched = page.getByRole('button', { name: '看过', exact: true });
    await watched.click();
    await expect(watched).toHaveAttribute('aria-pressed', 'true');
    await episodes.click();
    await expect(season2Tab).toHaveAttribute('aria-pressed', 'true');
    await expect(page.getByRole('button', { name: '查看 Final Beacon', exact: true })).toBeVisible();

    const sawSeriesSkeleton = await page.evaluate(() => {
      const w = window as unknown as {
        __sawDetailSkeleton: boolean;
        __detailObs: MutationObserver;
      };
      w.__detailObs.disconnect();
      return w.__sawDetailSkeleton;
    });
    expect(sawSeriesSkeleton, 'Series DetailPage must not flash full-page loading skeleton on revision bump').toBe(false);

    // Also verify version picker stability on a playable episode with 2 versions.
    await page.getByRole('button', { name: '查看 Return Orbit', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Return Orbit' })).toBeVisible();

    const versionSelect = page.getByLabel('片源版本');
    await expect(versionSelect).toHaveValue('');
    await expect(versionSelect.locator('option:checked')).toHaveText('自动选择');
    await versionSelect.selectOption('2212');
    await expect(versionSelect).toHaveValue('2212');

    await favorite.click();
    await expect(favorite).toHaveAttribute('aria-pressed', 'true');
    await expect(versionSelect).toHaveValue('2212');

    guard.assertClean();
  });

  test('3. Player Immersive Layout, Shortcuts, Focus Trap Fix, Subtitle Bottom Offset & Local Prefs (1440x900)', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    const mock = createMockBackend();
    const guard = await mock.install(page);

    await signIn(page);
    await page.goto(`${PLAYER_URL}/#/play/101`);

    const shell = page.locator('.player-shell');
    const topbar = page.locator('.player-topbar');
    const controls = page.locator('.player-controls');
    const video = page.locator('.player-video');

    await expect(shell).toBeVisible();
    await expect(page.locator('.player-title strong')).toHaveText('Solar Drift');
    await expect(page.getByTestId('buffer-status')).toHaveText(/(?:↓ [0-9.]+ (?:[kM]?B)\/s · )?\d+\.\d+ s buffered/);
    await expect(page.locator('.skip-marker-btn')).toContainText('Skip Opening');

    // Verify full-bleed 100vh/100dvh layout with overlaid topbar & controls and uncapped video.
    const layout = await page.evaluate(() => {
      const shellEl = document.querySelector('.player-shell')!;
      const topbarEl = document.querySelector('.player-topbar')!;
      const controlsEl = document.querySelector('.player-controls')!;
      const videoEl = document.querySelector('.player-video')!;
      return {
        viewportW: window.innerWidth,
        viewportH: window.innerHeight,
        shellRect: shellEl.getBoundingClientRect().toJSON(),
        videoRect: videoEl.getBoundingClientRect().toJSON(),
        topbarPos: getComputedStyle(topbarEl).position,
        controlsPos: getComputedStyle(controlsEl).position,
      };
    });
    expect(layout.shellRect.height).toBeCloseTo(layout.viewportH, 0);
    expect(layout.shellRect.width).toBeCloseTo(layout.viewportW, 0);
    expect(layout.topbarPos).toBe('absolute');
    expect(layout.controlsPos).toBe('absolute');
    expect(layout.videoRect.height).toBeGreaterThanOrEqual(layout.viewportH - 2);

    // Click Mute control button (pointer click) and also explicitly focus a button to verify focus trap fix.
    const muteBtn = page.getByRole('button', { name: /^Mute$/i });
    await muteBtn.click();
    await expect(page.getByRole('button', { name: /^Unmute$/i })).toBeVisible();
    await page.getByRole('button', { name: /^Unmute$/i }).focus();

    // Press '?' while button is focused -> shortcuts overlay opens.
    await page.keyboard.press('?');
    const shortcutsDialog = page.getByRole('dialog', { name: 'Keyboard shortcuts' });
    await expect(shortcutsDialog).toBeVisible();

    // Press Escape -> closes shortcuts overlay WITHOUT exiting player!
    await page.keyboard.press('Escape');
    await expect(shortcutsDialog).toHaveCount(0);
    await expect(shell).toBeVisible();
    expect(await page.evaluate(() => location.hash)).toBe('#/play/101');

    // Focus Sync trigger button and press ']' -> subtitle sync nudges to +100ms.
    const syncBtn = page.getByRole('button', { name: 'Subtitle timing and style' });
    await syncBtn.focus();
    await page.keyboard.press(']');
    await expect(syncBtn).toContainText('+100ms');

    // Press 'S' while button is focused -> skips active intro marker [5s..45s] to 00:45!
    await expect(page.locator('.skip-marker-btn')).toContainText('Skip Opening');
    await page.keyboard.press('s');
    await expect(page.locator('.skip-marker-btn')).toHaveCount(0);
    await expect(page.locator('.player-hud-feedback')).toContainText('Skipped Opening');
    await expect
      .poll(() => page.evaluate(() => Math.round((document.querySelector('video') as HTMLVideoElement).currentTime)))
      .toBeGreaterThanOrEqual(45);

    // Open Sync popover -> verify Escape closes popover without exiting player.
    await syncBtn.click();
    const subDialog = page.getByRole('dialog', { name: 'Subtitle timing and style controls' });
    await expect(subDialog).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(subDialog).toHaveCount(0);
    await expect(shell).toBeVisible();

    // Re-open Sync popover -> adjust Bottom Offset slider rapidly -> verify debounced PATCH (single call) & live offset update.
    await syncBtn.click();
    await expect(subDialog).toBeVisible();
    const bottomSlider = page.getByLabel('Inline subtitle bottom offset');
    await expect(bottomSlider).toHaveValue('4');

    const patchCountBefore = mock.state.prefsPatches.length;
    await bottomSlider.fill('7');
    await bottomSlider.fill('10');
    await bottomSlider.fill('12');

    await expect(subDialog).toContainText('Bottom Offset (12%)');
    expect(await shell.evaluate((el) => (el as HTMLElement).style.getPropertyValue('--goby-sub-bottom'))).toBe('12%');

    // Wait past the 300ms debounce window and confirm exactly ONE PATCH was sent with final value 12.
    await expect
      .poll(() => mock.state.prefsPatches.length, { timeout: 2_000 })
      .toBe(patchCountBefore + 1);
    await page.waitForTimeout(450);
    expect(mock.state.prefsPatches.length).toBe(patchCountBefore + 1);
    expect(mock.state.prefsPatches[patchCountBefore]).toEqual({ subtitle_bottom_offset: 12 });

    // Adjust HDR Brightness slider -> updates --goby-sub-brightness live and debounces PATCH.
    const brightnessSlider = page.getByLabel('Inline subtitle brightness');
    await expect(brightnessSlider).toHaveValue('1');
    const brightPatchBefore = mock.state.prefsPatches.length;
    await brightnessSlider.fill('0.75');
    await expect(subDialog).toContainText('HDR Brightness (75%)');
    expect(
      await shell.evaluate((el) => (el as HTMLElement).style.getPropertyValue('--goby-sub-brightness')),
    ).toBe('0.75');
    await expect
      .poll(() => mock.state.prefsPatches.length, { timeout: 2_000 })
      .toBe(brightPatchBefore + 1);
    expect(mock.state.prefsPatches[brightPatchBefore]).toEqual({ subtitle_brightness: 0.75 });

    // Windowed playback renders DOM captions; only native PiP/fullscreen publishes a VTT track.
    await expect(page.getByTestId('player-primary-sub')).toContainText('Mock subtitle line');
    await video.dispatchEvent('enterpictureinpicture');
    const nativeTrack = video.locator('track');
    await expect(nativeTrack).toHaveAttribute('src', /^blob:/);
    const trackVttText = await nativeTrack.evaluate(async (el: HTMLTrackElement) => {
      const resp = await fetch(el.src);
      return resp.text();
    });
    expect(trackVttText).toContain('00:00:01.100 --> 00:01:00.100');
    expect(trackVttText).toContain('line:84%');
    await video.dispatchEvent('leavepictureinpicture');

    // Adjust local playback prefs (volume + playbackRate), verify localStorage persistence across reload.
    await page.getByRole('button', { name: 'Close subtitle controls' }).click();
    const volumeSlider = page.getByLabel('Volume', { exact: true });
    const speedSelect = page.getByLabel('Playback speed');

    await volumeSlider.fill('0.65');
    await speedSelect.selectOption('1.5');

    const storedPrefs = await page.evaluate((key) => {
      const raw = localStorage.getItem(key);
      return raw ? JSON.parse(raw) : null;
    }, LOCAL_PREFS_KEY);
    expect(storedPrefs).toMatchObject({
      volume: 0.65,
      muted: false,
      playbackRate: 1.5,
    });

    await page.reload();
    await expect(page.locator('.player-title strong')).toHaveText('Solar Drift');
    await expect(page.getByTestId('buffer-status')).toHaveText(/(?:↓ [0-9.]+ (?:[kM]?B)\/s · )?\d+\.\d+ s buffered/);
    await expect(page.getByLabel('Volume', { exact: true })).toHaveValue('0.65');
    await expect(page.getByLabel('Playback speed')).toHaveValue('1.5');

    guard.assertClean();
  });

  test('4. Mobile Viewport Ergonomics & Zero Horizontal Overflow (375x812)', async ({ page }) => {
    await page.setViewportSize({ width: 375, height: 812 });
    const mock = createMockBackend();
    const guard = await mock.install(page);

    // Home at 375x812
    await signIn(page);
    await expect(page.getByRole('region', { name: '精选', exact: true })).toBeVisible();
    await assertNoHorizontalOverflow(page, 'Mobile Home (375x812)');

    await page.setViewportSize({ width: 667, height: 375 });
    const mobileNav = await page.getByRole('navigation', { name: '主导航' }).boundingBox();
    const featuredAction = page.getByRole('region', { name: '精选', exact: true }).getByRole('button', { name: '详情', exact: true });
    const action = await featuredAction.boundingBox();
    expect(action!.y + action!.height).toBeLessThan(mobileNav!.y);
    await featuredAction.click({ trial: true });
    await page.setViewportSize({ width: 375, height: 812 });

    // Library at 375x812
    await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: 'Cinema Vault', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Cinema Vault' })).toBeVisible();
    await expect(page.locator('.media-card').first()).toBeVisible();
    await assertNoHorizontalOverflow(page, 'Mobile Library (375x812)');

    // Search at 375x812
    await page.getByRole('button', { name: '搜索', exact: true }).click();
    await page.getByLabel('搜索媒体库', { exact: true }).fill('Orbital');
    await expect(page.locator('.media-card__hit', { hasText: 'Orbital Suites' })).toBeVisible();
    await assertNoHorizontalOverflow(page, 'Mobile Search (375x812)');

    // Series Detail at 375x812
    await page.goto(`${PLAYER_URL}/#/item/200`);
    await expect(page.getByRole('heading', { name: 'Starlight Archive' })).toBeVisible();
    await page.getByRole('navigation', { name: '页面分页' }).getByRole('button', { name: '剧集', exact: true }).click();
    await expect(page.getByRole('button', { name: '查看 First Signal' })).toBeVisible();
    await assertNoHorizontalOverflow(page, 'Mobile Series Detail (375x812)');

    // Album Detail + active MusicPlayerBar at 375x812
    await page.goto(`${PLAYER_URL}/#/item/300`);
    await expect(page.getByRole('heading', { name: 'Orbital Suites' })).toBeVisible();
    await page.getByRole('button', { name: '播放专辑' }).click();

    const musicBar = page.locator('.music-bar');
    await expect(musicBar).toBeVisible();
    await expect(musicBar).toContainText('Orbital Overture');

    const musicBarInnerBounds = await page.locator('.music-bar__inner').evaluate((el) => {
      const rect = el.getBoundingClientRect();
      return {
        left: rect.left,
        right: rect.right,
        scrollWidth: el.scrollWidth,
        clientWidth: el.clientWidth,
        viewportWidth: window.innerWidth,
      };
    });
    expect(musicBarInnerBounds.left).toBeGreaterThanOrEqual(-1);
    expect(musicBarInnerBounds.right).toBeLessThanOrEqual(musicBarInnerBounds.viewportWidth + 1);
    expect(musicBarInnerBounds.scrollWidth).toBeLessThanOrEqual(musicBarInnerBounds.clientWidth + 1);
    await assertNoHorizontalOverflow(page, 'Mobile Album Detail + MusicPlayerBar (375x812)');

    // Open Music Queue drawer on mobile and verify zero overflow.
    await musicBar.getByRole('button', { name: /Queue \(2\)/i }).click();
    await expect(page.getByRole('region', { name: 'Playback queue' })).toBeVisible();
    await assertNoHorizontalOverflow(page, 'Mobile MusicPlayerBar + Queue Drawer (375x812)');

    // PlayerPage at 375x812: verify compact mobile Tracks & Settings sheet opens/closes cleanly and Escape closes it before exiting.
    await page.goto(`${PLAYER_URL}/#/play/101`);
    await expect(page.locator('.player-shell')).toBeVisible();
    await expect(page.locator('.player-title strong')).toHaveText('Solar Drift');
    await expect(page.getByTestId('buffer-status')).toHaveText(/(?:↓ [0-9.]+ (?:[kM]?B)\/s · )?\d+\.\d+ s buffered/);
    await expect(page.locator('.player-bar__secondary')).toBeHidden();

    const sheetToggle = page.getByRole('button', { name: 'Playback settings and tracks' });
    await expect(sheetToggle).toBeVisible();
    await assertNoHorizontalOverflow(page, 'Mobile PlayerPage (375x812)');

    // Open mobile sheet via toggle -> verify controls inside and zero overflow.
    await sheetToggle.click();
    const mobileSheet = page.getByRole('dialog', { name: 'Playback settings and tracks' });
    await expect(mobileSheet).toBeVisible();
    await expect(mobileSheet).toContainText('Tracks & Settings');
    await assertNoHorizontalOverflow(page, 'Mobile PlayerPage + Settings Sheet (375x812)');

    // Escape closes mobile sheet WITHOUT exiting player.
    await page.keyboard.press('Escape');
    await expect(mobileSheet).toHaveCount(0);
    await expect(page.locator('.player-shell')).toBeVisible();
    expect(await page.evaluate(() => location.hash)).toBe('#/play/101');

    // Re-open and close via sheet close button cleanly.
    await sheetToggle.click();
    await expect(mobileSheet).toBeVisible();
    await page.getByRole('button', { name: 'Close playback settings' }).click();
    await expect(mobileSheet).toHaveCount(0);

    guard.assertClean();
  });
});


test('playback episode selector restores the bottom artwork rail and only plays an activated card', async ({ page }) => {
  const mock = createMockBackend();
  const guard = await mock.install(page);
  await page.emulateMedia({ reducedMotion: 'reduce' });
  const wideArt = '/media/v1/images/episode-wide?ticket=episode-art';
  const posterArt = '/media/v1/images/episode-poster?ticket=episode-art';
  const episode = (id: number, number: number, title: string, season = 1, watched = false, position = 0) => ({
    id, title, library_id: 10, series_id: 200, parent_id: season === 1 ? 201 : 202,
    kind: 'episode', group_num: season, item_num: number, duration_ms: 120_000,
    user_state: { watched, favorite: false, position_ms: position },
  });
  await page.route('**/api/v1/series/200/episodes', (route) => route.fulfill({ json: { items: [
    { ...episode(211, 1, 'First Signal', 1, false, 30_000), backdrop_url: wideArt },
    { ...episode(212, 2, 'Deep Echo', 1, true), backdrop_url: '/media/v1/images/episode-missing?ticket=episode-art', poster_url: posterArt },
    ...Array.from({ length: 10 }, (_, index) => episode(500 + index, index + 3, `Signal ${index + 3}`)),
    episode(221, 1, 'Return Orbit', 2), episode(222, 2, 'Final Beacon', 2),
  ], total: 14 } }));
  await page.route('**/media/v1/images/episode-*', (route) => new URL(route.request().url()).pathname.endsWith('-missing')
    ? route.fulfill({ status: 404 }) : route.fulfill({ contentType: 'image/svg+xml', body:
      '<svg xmlns="http://www.w3.org/2000/svg" width="64" height="36"><rect width="64" height="36" fill="darkslateblue"/></svg>' }));
  const sessions: number[] = [];
  page.on('request', (request) => {
    if (request.method() === 'POST' && request.url().endsWith('/api/v1/playback/sessions')) {
      sessions.push(request.postDataJSON().item_id);
    }
  });
  await signIn(page);
  await page.goto(`${PLAYER_URL}/#/play/211`);
  const opener = page.getByTestId('toggle-episodes-btn');
  await expect(opener).toBeVisible();
  await opener.focus();
  await opener.press('Enter');
  const drawer = page.getByRole('dialog', { name: '选集', exact: true });
  const current = drawer.getByRole('button', { name: /S01E01 · First Signal/ });
  const played = drawer.getByRole('button', { name: 'S01E02 · Deep Echo · 已看完' });
  await expect(current).toBeFocused();
  await expect(current).toHaveAttribute('aria-current', 'true');
  await expect(current.locator('img')).toHaveAttribute('src', wideArt);
  await expect(current.locator('.player-episode-row__progress')).toHaveAttribute('style', 'width: 25%;');
  await expect(played.locator('img')).toHaveAttribute('src', posterArt);
  await current.press('ArrowRight');
  await expect(played).toBeFocused();
  await expect.poll(() => sessions.length).toBeGreaterThan(0);
  const initialSessions = sessions.length;
  await page.keyboard.press('n');
  await expect(page).toHaveURL(/#\/play\/211$/);
  expect(sessions).toHaveLength(initialSessions);

  const firstSeason = drawer.getByRole('button', { name: '第 1 季', exact: true });
  const secondSeason = drawer.getByRole('button', { name: '第 2 季', exact: true });
  await firstSeason.press('ArrowRight');
  await expect(secondSeason).toBeFocused();
  await expect(secondSeason).toHaveAttribute('aria-pressed', 'true');
  await expect(drawer.getByRole('button', { name: /Return Orbit/ })).toBeVisible();
  await expect(page).toHaveURL(/#\/play\/211$/);
  expect(sessions).toHaveLength(initialSessions);
  await secondSeason.press('ArrowLeft');
  await expect(firstSeason).toHaveAttribute('aria-pressed', 'true');
  const list = drawer.getByRole('group', { name: '第 1 季剧集' });
  const previous = drawer.getByRole('button', { name: '向前浏览剧集' });
  const next = drawer.getByRole('button', { name: '向后浏览剧集' });
  await expect(previous).toBeDisabled();
  await next.click();
  await expect.poll(() => list.evaluate((element) => element.scrollLeft)).toBeGreaterThan(0);
  await expect(previous).toBeEnabled();
  await previous.click();
  await expect(previous).toBeDisabled();
  await next.focus();
  await page.keyboard.press('Tab');
  await expect(firstSeason).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(drawer).toHaveCount(0);
  await expect(opener).toBeFocused();

  await page.setViewportSize({ width: 667, height: 375 });
  await page.keyboard.press('e');
  await expect(drawer).toBeVisible();
  const bounds = await drawer.boundingBox();
  expect(bounds?.width).toBeCloseTo(667, 0);
  expect((bounds?.y ?? 0) + (bounds?.height ?? 0)).toBeCloseTo(375, 0);
  await expect(next).toBeVisible();
  await page.setViewportSize({ width: 375, height: 812 });
  await expect(next).toBeHidden();
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(375);
  await secondSeason.click();
  await expect(page).toHaveURL(/#\/play\/211$/);
  expect(sessions).toHaveLength(initialSessions);
  await drawer.getByRole('button', { name: /Return Orbit/ }).click();
  await expect(page).toHaveURL(/#\/play\/221$/);
  await expect.poll(() => sessions.at(-1)).toBe(221);
  await expect(drawer).toHaveCount(0);
  guard.assertClean();
});

test('playback handoff chrome waits for source tracks and preserves keyboard controls', async ({ page }) => {
  const mock = createMockBackend();
  const guard = await mock.install(page);
  let releaseSession!: () => void;
  const pendingSession = new Promise<void>((resolve) => { releaseSession = resolve; });
  await page.route('**/api/v1/playback/sessions', async (route) => {
    await pendingSession;
    await route.fulfill({ json: {
      playback_id: '801', intent_revision: 1, plan_revision: 1, session_id: 801,
      item_id: 101, asset_id: 501, media_revision: 1, tier: 'direct_play',
      profile_hash: 'direct-v1', stream_url: '/media/v1/assets/501/direct?ticket=mock-video-ticket',
      ticket: 'mock-video-ticket', expires_at_unix_ms: Date.now() + 3600_000,
      duration_ms: 65_000, position_ms: 15_000, grid_duration_ms: 4_000,
      selected_audio_idx: -1, selected_sub_idx: -1, subtitle_delivery: 'none',
      audio_tracks: [], subtitle_tracks: [], markers: [],
    } });
  });

  await signIn(page);
  await page.goto(`${PLAYER_URL}/#/play/101`);
  const missingSubtitles = page.getByRole('button', { name: 'Subtitles unavailable' });
  try {
    await expect(page.getByRole('heading', { name: 'Solar Drift' })).toBeVisible();
    await expect(missingSubtitles).toHaveCount(0);
  } finally {
    releaseSession();
  }
  await expect(missingSubtitles).toBeDisabled();
  await expect(missingSubtitles).toHaveText('无字幕');
  await expect(page.getByRole('combobox', { name: 'Audio track' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Load local subtitle' })).toBeVisible();
  await page.keyboard.press('c');
  await expect(page.getByRole('dialog')).toHaveCount(0);

  const seek = page.getByRole('slider', { name: 'Seek position' });
  await expect(seek).toBeVisible();
  const controls = page.locator('.player-controls');
  expect((await seek.boundingBox())!.width).toBeCloseTo((await controls.boundingBox())!.width, 0);
  await expect(controls.locator('.player-scrubber__played')).toHaveCSS('background-color', 'rgb(227, 176, 99)');
  const video = page.locator('video');
  await expect.poll(() => video.evaluate((v) => v.readyState)).toBeGreaterThan(0);
  await video.evaluate((v) => v.pause());
  await expect(page.getByRole('button', { name: 'Resume playback' })).toBeVisible();
  await seek.focus();
  const seekBefore = await video.evaluate((v) => v.currentTime);
  await page.keyboard.press('ArrowRight');
  await expect.poll(() => video.evaluate((v) => v.currentTime)).toBeGreaterThan(seekBefore);

  await page.setViewportSize({ width: 375, height: 812 });
  await expect(missingSubtitles).toBeVisible();
  await page.getByRole('button', { name: 'Playback settings and tracks' }).click();
  const mobileSheet = page.getByRole('dialog', { name: 'Playback settings and tracks' });
  await expect(mobileSheet).toBeVisible();
  await expect(mobileSheet.getByRole('combobox', { name: 'Audio' })).toHaveCount(0);
  await page.keyboard.press('Escape');
  await expect(mobileSheet).toHaveCount(0);
  await assertNoHorizontalOverflow(page, 'Playback handoff chrome');
  guard.assertClean();
});

test('paused mobile playback keeps captions above the timeline and danmaku above resume', async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 812 });
  const mock = createMockBackend();
  const guard = await mock.install(page);
  await signIn(page);
  await page.goto(`${PLAYER_URL}/#/play/101`);
  const caption = page.getByTestId('player-primary-sub');
  await expect(caption).toHaveText('Mock subtitle line');
  await page.locator('video').evaluate((video) => video.pause());
  const resume = page.getByRole('button', { name: 'Resume playback' });
  await expect(resume).toBeVisible();
  const timeline = page.getByRole('slider', { name: 'Seek position' });
  const captionBox = (await caption.boundingBox())!;
  expect(captionBox.y + captionBox.height).toBeLessThan((await timeline.boundingBox())!.y);

  await page.setViewportSize({ width: 667, height: 375 });
  await page.getByRole('button', { name: '弹幕', exact: true }).click();
  const panel = page.getByRole('region', { name: '弹幕设置' });
  await expect(panel).toBeVisible();
  const resumeBox = (await resume.boundingBox())!;
  const panelBox = (await panel.boundingBox())!;
  expect(panelBox.y).toBeGreaterThanOrEqual(8);
  const x = (Math.max(resumeBox.x, panelBox.x) + Math.min(resumeBox.x + resumeBox.width, panelBox.x + panelBox.width)) / 2;
  const y = (Math.max(resumeBox.y, panelBox.y) + Math.min(resumeBox.y + resumeBox.height, panelBox.y + panelBox.height)) / 2;
  expect(x).toBeGreaterThan(Math.max(resumeBox.x, panelBox.x));
  expect(y).toBeGreaterThan(Math.max(resumeBox.y, panelBox.y));
  expect(await panel.evaluate((el, point) => el.contains(document.elementFromPoint(point.x, point.y)), { x, y })).toBe(true);
  guard.assertClean();
});

test('browser danmaku stays opt-in, follows playback, and remembers appearance', async ({ page }) => {
  const mock = createMockBackend();
  const guard = await mock.install(page);
  const calls: string[] = [];
  await page.route('https://ddplay-api.7o7o.cc/**', async (route) => {
    const request = route.request();
    const headers = { 'access-control-allow-origin': '*', 'access-control-allow-headers': '*' };
    if (request.method() === 'OPTIONS') return route.fulfill({ status: 204, headers });
    const suffix = request.url().split('/api/v2/')[1] ?? '';
    calls.push(suffix);
    expect(request.headers().cookie).toBeUndefined();
    expect(request.headers().authorization).toBeUndefined();
    if (suffix === 'search/episodes?anime=Solar+Drift') {
      return route.fulfill({ headers, json: { success: true, animes: [{
        animeTitle: 'Solar Drift', type: 'movie', episodes: [{ episodeId: 123, episodeTitle: 'Movie' }],
      }] } });
    }
    if (suffix === 'comment/123?withRelated=true&chConvert=1') {
      if (calls.length === 2) return route.fulfill({ headers, status: 503, json: {} });
      return route.fulfill({ headers, json: { comments: [
        { p: '2,5,16777215,fixture', m: '<b>fixture</b>' },
        { p: '7,4,16777215,fixture', m: 'bottom comment' },
        { p: '24,1,16777215,fixture', m: 'later' },
      ] } });
    }
    return route.fulfill({ headers, status: 404, json: {} });
  });
  await page.setViewportSize({ width: 375, height: 812 });
  await signIn(page);
  await page.goto(`${PLAYER_URL}/#/play/101`);
  const video = page.locator('video');
  await expect(page.locator('.player-title strong')).toHaveText('Solar Drift');
  await expect.poll(() => video.evaluate((v: HTMLVideoElement) => v.readyState)).toBeGreaterThan(0);
  const openDanmaku = page.getByRole('button', { name: '弹幕', exact: true });
  await openDanmaku.click();
  const panel = page.getByRole('region', { name: '弹幕设置' });
  await expect(panel).toBeVisible();
  await assertNoHorizontalOverflow(page, '弹幕设置');
  const toggle = panel.getByRole('switch', { name: '显示弹幕' });
  const displayArea = panel.getByRole('combobox', { name: '显示范围' });
  const scrollSpeed = panel.getByRole('combobox', { name: '滚动速度' });
  const opacity = panel.getByRole('combobox', { name: '不透明度' });
  const fontSize = panel.getByRole('combobox', { name: '字号' });
  const density = panel.getByRole('combobox', { name: '密度' });
  const scrolling = panel.getByRole('checkbox', { name: '滚动' });
  const top = panel.getByRole('checkbox', { name: '顶部' });
  const bottom = panel.getByRole('checkbox', { name: '底部' });
  const keywordSection = panel.locator('details').filter({ has: page.locator('summary', { hasText: '关键词屏蔽' }) });
  const keywordToggle = keywordSection.locator('summary');
  const blockedKeywords = keywordSection.getByRole('textbox', { name: '屏蔽关键词' });
  const applyKeywords = keywordSection.getByRole('button', { name: '应用', exact: true });
  const resetAppearance = panel.getByRole('button', { name: '恢复默认' });
  const expectAppearance = async (area: string, speed: string, alpha: string) => {
    await expect(displayArea).toHaveValue(area);
    await expect(scrollSpeed).toHaveValue(speed);
    await expect(opacity).toHaveValue(alpha);
  };
  const expectCommentSettings = async (size: string, densityValue: string, disabled: Locator[] = []) => {
    await expect(fontSize).toHaveValue(size);
    await expect(density).toHaveValue(densityValue);
    for (const control of [scrolling, top, bottom]) {
      await expect(control).toBeChecked({ checked: !disabled.includes(control) });
    }
  };
  await expect(toggle).not.toBeChecked();
  for (const control of [displayArea, scrollSpeed, opacity, resetAppearance]) {
    await expect(control).toBeVisible();
  }
  for (const [select, values] of [
    [fontSize, ['0.75', '1', '1.25']],
    [density, ['low', 'normal', 'high']],
  ] as const) {
    const options = await select.evaluate((el: HTMLSelectElement) => Array.from(el.options, ({ value }) => value));
    expect(options.sort()).toEqual([...values].sort());
  }
  await expectAppearance('55', '1', '100');
  await expectCommentSettings('1', 'normal');
  await expect(keywordSection).not.toHaveAttribute('open', '');
  await keywordToggle.click();
  await expect(blockedKeywords).toHaveValue('');
  await expect(applyKeywords).toHaveJSProperty('type', 'submit');
  expect(calls).toEqual([]);
  await toggle.check();
  await expect(panel.locator('[data-status]')).toContainText('暂时无法载入');
  await panel.getByRole('button', { name: '重试' }).click();
  await expect(panel.locator('[data-status]')).toHaveText('已载入 3 条弹幕');
  const timing = panel.getByRole('group', { name: '弹幕时间偏移' });
  await timing.getByRole('button', { name: '+0.5 秒', exact: true }).click();
  await expect(timing.locator('output')).toHaveText('+0.5 秒');
  await timing.getByRole('button', { name: '归零', exact: true }).click();
  await expect(timing.locator('output')).toHaveText('0 秒');
  await panel.getByText('手动搜索', { exact: true }).click();
  await expect(panel.getByRole('searchbox', { name: '片名' })).toHaveValue('Solar Drift');
  await panel.getByText('手动搜索', { exact: true }).click();
  const expectedCalls = [
    'search/episodes?anime=Solar+Drift',
    'comment/123?withRelated=true&chConvert=1',
    'comment/123?withRelated=true&chConvert=1',
  ];
  expect(calls).toEqual(expectedCalls);

  const canvas = page.locator('canvas.player-danmaku-canvas');
  await expect(canvas).toBeVisible();
  const canvasHeightRatio = () => canvas.evaluate((el) => (
    el.getBoundingClientRect().height / el.closest('.player-viewport')!.getBoundingClientRect().height
  ));
  await expect.poll(canvasHeightRatio).toBeCloseTo(0.55);
  await expect(canvas).toHaveCSS('opacity', '1');

  await displayArea.selectOption('30');
  const playbackRate = await video.evaluate((v: HTMLVideoElement) => v.playbackRate);
  await scrollSpeed.selectOption('1.5');
  await expect(video).toHaveJSProperty('playbackRate', playbackRate);
  await opacity.selectOption('60');
  await fontSize.selectOption('1.25');
  await density.selectOption('low');
  await expect.poll(canvasHeightRatio).toBeCloseTo(0.30);
  await expect(canvas).toHaveCSS('opacity', '0.6');

  await video.evaluate((v: HTMLVideoElement) => v.pause());
  const seek = (time: number) => video.evaluate((v: HTMLVideoElement, t) => { v.currentTime = t; }, time);
  const hasPixels = () => canvas.evaluate((el: HTMLCanvasElement) => {
    const data = el.getContext('2d')!.getImageData(0, 0, el.width, el.height).data;
    return data.some((value, i) => i % 4 === 3 && value > 0);
  });
  await seek(3);
  await expect.poll(hasPixels).toBe(true);
  await top.uncheck();
  await expect.poll(hasPixels).toBe(false);
  await seek(8);
  await expect.poll(hasPixels).toBe(true);
  await bottom.uncheck();
  await expect.poll(hasPixels).toBe(false);
  await top.check();
  await seek(3);
  await expect.poll(hasPixels).toBe(true);

  const keywords = 'unmatched\nfixture';
  await blockedKeywords.fill(keywords);
  await expect.poll(hasPixels).toBe(true);
  await applyKeywords.click();
  await expect.poll(hasPixels).toBe(false);
  await bottom.check();
  await seek(8);
  await expect.poll(hasPixels).toBe(true);
  await seek(12);
  await expect.poll(hasPixels).toBe(false);
  await seek(25);
  await expect.poll(hasPixels).toBe(true);
  await scrolling.uncheck();
  await expect.poll(hasPixels).toBe(false);
  await bottom.uncheck();
  expect(calls).toEqual(expectedCalls);

  // Reload while still enabled to prove consent does not persist with appearance.
  await expect(toggle).toBeChecked();
  await page.reload();
  await expect(page.locator('.player-title strong')).toHaveText('Solar Drift');
  await openDanmaku.click();
  await expect(toggle).not.toBeChecked();
  await expect(canvas).toHaveCount(0);
  await expectAppearance('30', '1.5', '60');
  await expectCommentSettings('1.25', 'low', [scrolling, bottom]);
  await expect(keywordToggle).toContainText('2 条');
  await keywordToggle.click();
  await expect(blockedKeywords).toHaveValue(keywords);
  await resetAppearance.click();
  await expectAppearance('55', '1', '100');
  await expectCommentSettings('1', 'normal');
  await expect(blockedKeywords).toHaveValue('');
  await expect(toggle).not.toBeChecked();
  expect(calls).toEqual(expectedCalls);
  expect(mock.state.prefsPatches).toEqual([]);
  await blockedKeywords.focus();
  await page.keyboard.press('Escape');
  await expect(panel).toHaveCount(0);
  await expect(openDanmaku).toBeFocused();
  guard.assertClean();
});

test('parallel video buffering persists and is requested on the next playback', async ({ page }) => {
  const mock = createMockBackend();
  const guard = await mock.install(page);
  await signIn(page);
  await page.getByRole('button', { name: '个人中心' }).click();
  const width = page.getByLabel('并行视频缓冲');
  await expect(width).toHaveValue('1');
  await width.selectOption('3');
  await page.getByRole('button', { name: '保存偏好' }).click();
  await expect(page.locator('.toast')).toContainText('已保存偏好');
  await page.reload();
  await expect(width).toHaveValue('3');
  await page.setViewportSize({ width: 375, height: 812 });
  await assertNoHorizontalOverflow(page, 'Buffer settings');
  const request = page.waitForRequest((r) => r.url().endsWith('/api/v1/playback/sessions'));
  await page.goto(`${PLAYER_URL}/#/play/101`);
  expect((await request).postDataJSON().client).toMatchObject({
    prefer_parallel_buffering: true,
  });
  guard.assertClean();
});


test('server policy caps a saved multi-download setting without replacing it', async ({ page }) => {
  const mock = createMockBackend();
  mock.state.user.ui_prefs.parallel_downloads = 4;
  await mock.install(page);
  let limit = 1;
  await page.route('**/api/v1/playback/capabilities', (route) => route.fulfill({ json: { parallel_limit: limit } }));
  await signIn(page);
  await page.getByRole('button', { name: '个人中心' }).click();
  const field = page.getByLabel('并行视频缓冲');
  await expect(field).toBeDisabled();
  await expect(field).toHaveValue('1');
  await expect(page.getByText(/服务器仅允许单路缓冲/)).toBeVisible();
  await page.getByRole('button', { name: '保存偏好' }).click();
  await expect(page.locator('.toast')).toContainText('已保存偏好');
  expect(mock.state.user.ui_prefs.parallel_downloads).toBe(4);
  for (limit of [2, 3]) {
    await page.reload();
    await expect(field).toBeEnabled();
    await expect(field).toHaveValue(String(limit));
    await expect(field.locator('option')).toHaveCount(limit);
    await expect(page.getByText(/已保留你的 4 路偏好/)).toBeVisible();
    await page.getByRole('button', { name: '保存偏好' }).click();
    await expect(page.locator('.toast')).toContainText('已保存偏好');
    expect(mock.state.user.ui_prefs.parallel_downloads).toBe(4);
  }
  await page.unroute('**/api/v1/playback/capabilities');
  await page.reload();
  await expect(field).toBeEnabled();
  await expect(field).toHaveValue('4');
});
