import { expect, test } from '@playwright/test';
import type { Page, Route } from '@playwright/test';

const ADMIN_URL = (process.env.GOBY_ADMIN_URL || 'http://127.0.0.1:18181').replace(/\/+$/, '');

// 1x1 PNG pixel so <img> elements load cleanly with naturalWidth > 0 without external network access.
const TINY_PNG_BUFFER = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==',
  'base64',
);

interface RecordedRequest {
  method: string;
  pathname: string;
  search: string;
  searchParams: Record<string, string>;
  body: unknown;
}

interface MockState {
  metricsText: string;
  itemArtwork?: Record<number, Record<string, string>>;
  libraries: Array<{
    id: number;
    name: string;
    kind: 'movie' | 'tv' | 'music' | 'mixed';
    storage_uri: string;
    default_ordering_scheme?: 'aired' | 'dvd' | 'absolute' | 'custom';
    item_count: number;
  }>;
  jobs: Array<{
    id: number;
    kind: string;
    resource_key: string;
    priority: number;
    state: 'queued' | 'running' | 'done' | 'failed';
    attempts: number;
    max_attempts: number;
    last_error?: string;
    payload?: Record<string, unknown>;
    created_at: string;
    updated_at: string;
  }>;
  users: Array<{
    id: number;
    username: string;
    role: 'admin' | 'user';
    disabled: boolean;
    max_parental_rating?: number | null;
    blocked_tags?: string[];
    max_bitrate_bps: number;
    max_active_sessions: number;
    allow_transcode: boolean;
    allow_download: boolean;
    policy_version: number;
    allowed_libraries?: number[];
    created_at: string;
    updated_at: string;
  }>;
  sessionsByUser: Record<
    number,
    Array<{
      id: number;
      client_name: string;
      device_id: string;
      protocol: string;
      expires_at: string;
      last_seen_at: string;
    }>
  >;
  workers: Array<{
    worker_id: string;
    advertise_url: string;
    capabilities: {
      backend: string;
      device_path?: string;
      vendor?: string;
      decode: Array<{ codec: string; max_bit_depth: number; chroma?: string[] }>;
      encode: Array<{ codec: string; max_bit_depth: number; chroma?: string[] }>;
      filters: {
        scale_vaapi: boolean;
        deinterlace_vaapi: boolean;
        vulkan_libplacebo: boolean;
        vulkan_yadif: boolean;
      };
    };
    encode_slots: number;
    free_slots: number;
    ewma_load: number;
    draining: boolean;
    last_heartbeat_at: string;
  }>;
  streams: Array<{
    session_id: number;
    user_id: number;
    item_id: number;
    asset_id: number;
    tier: 'direct_play' | 'cmaf_remux' | 'demuxed_hybrid' | 'window_transcode';
    position_ms: number;
    paused: boolean;
    node_id: string;
    updated_at: number;
  }>;
  itemVersions: Record<
    number,
    Array<{
      id: number;
      item_id: number;
      label: string;
      edition_key: string;
      edition_revision: number;
      can_undo_edition: boolean;
      is_default: boolean;
      assets: Array<{
        id: number;
        version_id: number;
        part_index: number;
        library_id: number;
        rel_path: string;
        file_size: number;
        container: string;
        duration_ms: number;
        bitrate_bps: number;
        status: string;
        probe_source: string;
        streams: Array<{
          asset_id: number;
          stream_index: number;
          kind: string;
          codec: string;
          bit_depth?: number;
          width?: number;
          height?: number;
          color_transfer?: string;
          channels?: number;
        }>;
      }>;
    }>
  >;
  diagnostics: {
    orphanAssets: number;
    unmatched: Array<{
      item_id: number;
      library_id: number;
      library_name: string;
      kind: string;
      title: string;
      release_year?: number;
      rel_path: string;
      has_poster: boolean;
      has_overview: boolean;
      external_id_count: number;
      issues: string[];
      updated_at: string;
    }>;
    missingArtwork: Array<{
      item_id: number;
      library_id: number;
      library_name: string;
      kind: string;
      title: string;
      release_year?: number;
      rel_path: string;
      has_poster: boolean;
      has_overview: boolean;
      external_id_count: number;
      issues: string[];
      updated_at: string;
    }>;
    probeFailed: Array<{
      item_id?: number;
      library_id: number;
      library_name: string;
      kind?: string;
      title?: string;
      asset_id: number;
      rel_path: string;
      status: string;
      probe_source: string;
      file_size: number;
      has_poster: boolean;
      has_overview: boolean;
      external_id_count: number;
      issues: string[];
      updated_at: string;
    }>;
    probePending: Array<{
      item_id?: number;
      library_id: number;
      library_name: string;
      kind?: string;
      title?: string;
      asset_id: number;
      rel_path: string;
      status: string;
      probe_source: string;
      file_size: number;
      has_poster: boolean;
      has_overview: boolean;
      external_id_count: number;
      issues: string[];
      updated_at: string;
    }>;
    missingFiles: Array<{
      item_id?: number;
      library_id: number;
      library_name: string;
      kind?: string;
      title?: string;
      asset_id: number;
      rel_path: string;
      status: string;
      has_poster: boolean;
      has_overview: boolean;
      external_id_count: number;
      issues: string[];
      updated_at: string;
    }>;
    duplicates: Array<{
      match_type: 'external_id' | 'title_year';
      match_key: string;
      library_id: number;
      library_name: string;
      kind: string;
      items: Array<{
        item_id: number;
        title: string;
        release_year?: number;
        version_count: number;
        asset_count: number;
        rel_path?: string;
        has_poster: boolean;
      }>;
    }>;
  };
}

const DEGRADED_OPENMETRICS = [
  '# HELP goby_jobs_failed Number of failed background jobs',
  '# TYPE goby_jobs_failed gauge',
  'goby_jobs_failed 3',
  'goby_jobs_queued 2',
  'goby_jobs_running 1',
  'goby_search_ready 0',
  'goby_search_restarts_total 2',
  'goby_identity_revocation_stale 1',
  'goby_scheduler_pool_busy_rejects_total 0',
  'goby_scheduler_used_slots 1',
  'goby_scheduler_max_slots 4',
  'goby_go_heap_alloc_bytes 134217728',
  'goby_go_goroutines 86',
  'goby_segcache_hits_total 940',
  'goby_segcache_misses_total 60',
  'goby_segcache_used_bytes 536870912',
  'goby_segcache_max_bytes 2147483648',
  'goby_segcache_entries 312',
].join('\n');

function createInitialState(): MockState {
  const nowIso = '2026-12-13T10:00:00Z';
  const laterIso = '2026-12-20T10:00:00Z';
  return {
    metricsText: DEGRADED_OPENMETRICS,
    libraries: [
      {
        id: 1,
        name: 'Movies',
        kind: 'movie',
        storage_uri: '/media/movies',
        default_ordering_scheme: 'aired',
        item_count: 128,
      },
      {
        id: 2,
        name: 'Anime Vault',
        kind: 'tv',
        storage_uri: '/media/anime',
        default_ordering_scheme: 'absolute',
        item_count: 42,
      },
    ],
    jobs: [
      {
        id: 501,
        kind: 'library_scan',
        resource_key: 'library:1:Action/2025',
        priority: 10,
        state: 'failed',
        attempts: 3,
        max_attempts: 3,
        last_error:
          'probe timeout: ffprobe worker did not respond within 30s for /media/movies/Action/2025/corrupted-remux-4k.mkv (exit_code=124)',
        payload: {
          library_id: 1,
          prefix: 'Action/2025',
          force: true,
        },
        created_at: nowIso,
        updated_at: nowIso,
      },
      {
        id: 502,
        kind: 'metadata_export',
        resource_key: 'library:1:export:goby',
        priority: 5,
        state: 'done',
        attempts: 1,
        max_attempts: 3,
        payload: {
          library_id: 1,
          codec: 'goby',
          size_bytes: 2_621_440,
          blob_key: 'export-lib1-abcdef123456.tar.gz',
        },
        created_at: nowIso,
        updated_at: nowIso,
      },
      {
        id: 503,
        kind: 'subtitle_extract',
        resource_key: 'asset:4201',
        priority: 3,
        state: 'running',
        attempts: 1,
        max_attempts: 3,
        payload: {
          library_id: 1,
        },
        created_at: nowIso,
        updated_at: nowIso,
      },
    ],
    users: [
      {
        id: 1,
        username: 'admin',
        role: 'admin',
        disabled: false,
        max_parental_rating: null,
        blocked_tags: [],
        max_bitrate_bps: 0,
        max_active_sessions: 0,
        allow_transcode: true,
        allow_download: true,
        policy_version: 1,
        allowed_libraries: [],
        created_at: nowIso,
        updated_at: nowIso,
      },
      {
        id: 2,
        username: 'bob',
        role: 'user',
        disabled: false,
        max_parental_rating: 13,
        blocked_tags: ['spoiler'],
        max_bitrate_bps: 4_000_000,
        max_active_sessions: 2,
        allow_transcode: true,
        allow_download: false,
        policy_version: 2,
        allowed_libraries: [1],
        created_at: nowIso,
        updated_at: nowIso,
      },
    ],
    sessionsByUser: {
      1: [
        {
          id: 9001,
          client_name: 'goby-admin-web',
          device_id: 'admin-browser',
          protocol: 'native',
          last_seen_at: nowIso,
          expires_at: laterIso,
        },
      ],
      2: [
        {
          id: 9012,
          client_name: 'goby-player-tv',
          device_id: 'living-room-tv',
          protocol: 'native',
          last_seen_at: nowIso,
          expires_at: laterIso,
        },
      ],
    },
    workers: [
      {
        worker_id: 'gpu-worker-01',
        advertise_url: 'http://10.0.0.51:9090',
        capabilities: {
          backend: 'vaapi',
          device_path: '/dev/dri/renderD128',
          vendor: 'Intel Arc',
          decode: [
            { codec: 'hevc', max_bit_depth: 10, chroma: ['4:2:0'] },
            { codec: 'av1', max_bit_depth: 10, chroma: ['4:2:0'] },
          ],
          encode: [
            { codec: 'h264', max_bit_depth: 8, chroma: ['4:2:0'] },
            { codec: 'hevc', max_bit_depth: 10, chroma: ['4:2:0'] },
          ],
          filters: {
            scale_vaapi: true,
            deinterlace_vaapi: true,
            vulkan_libplacebo: true,
            vulkan_yadif: false,
          },
        },
        encode_slots: 4,
        free_slots: 3,
        ewma_load: 0.25,
        draining: false,
        last_heartbeat_at: nowIso,
      },
      {
        worker_id: 'cpu-worker-02',
        advertise_url: 'http://10.0.0.52:9090',
        capabilities: {
          backend: 'software',
          vendor: 'AMD EPYC',
          decode: [{ codec: 'h264', max_bit_depth: 8 }],
          encode: [{ codec: 'h264', max_bit_depth: 8 }],
          filters: {
            scale_vaapi: false,
            deinterlace_vaapi: false,
            vulkan_libplacebo: false,
            vulkan_yadif: false,
          },
        },
        encode_slots: 2,
        free_slots: 2,
        ewma_load: 0.1,
        draining: false,
        last_heartbeat_at: nowIso,
      },
    ],
    streams: [
      {
        session_id: 9012,
        user_id: 2,
        item_id: 42,
        asset_id: 4201,
        tier: 'cmaf_remux',
        position_ms: 1_845_000,
        paused: false,
        node_id: 'node-alpha',
        updated_at: 1797156000,
      },
    ],
    itemVersions: {
      42: [
        {
          id: 301,
          edition_key: '', edition_revision: 0, can_undo_edition: false,
          item_id: 42,
          label: '4K HDR Remux',
          is_default: true,
          assets: [
            {
              id: 4201,
              version_id: 301,
              part_index: 0,
              library_id: 1,
              rel_path: 'Sci-Fi/Dune (2021)/Dune.2021.2160p.HDR.Remux.mkv',
              file_size: 48_318_382_080,
              container: 'mkv',
              duration_ms: 9_300_000,
              bitrate_bps: 42_000_000,
              status: 'ready',
              probe_source: 'rust_probe',
              streams: [
                {
                  asset_id: 4201,
                  stream_index: 0,
                  kind: 'video',
                  codec: 'hevc',
                  bit_depth: 10,
                  width: 3840,
                  height: 2160,
                  color_transfer: 'smpte2084',
                },
                {
                  asset_id: 4201,
                  stream_index: 1,
                  kind: 'audio',
                  codec: 'truehd',
                  channels: 8,
                },
              ],
            },
          ],
        },
        {
          id: 302,
          edition_key: 'Theatrical', edition_revision: 1, can_undo_edition: true,
          item_id: 42,
          label: '1080p SDR BluRay',
          is_default: false,
          assets: [
            {
              id: 4202,
              version_id: 302,
              part_index: 0,
              library_id: 1,
              rel_path: 'Sci-Fi/Dune (2021)/Dune.2021.1080p.BluRay.mkv',
              file_size: 12_884_901_888,
              container: 'mkv',
              duration_ms: 9_300_000,
              bitrate_bps: 11_000_000,
              status: 'ready',
              probe_source: 'rust_probe',
              streams: [
                {
                  asset_id: 4202,
                  stream_index: 0,
                  kind: 'video',
                  codec: 'h264',
                  bit_depth: 8,
                  width: 1920,
                  height: 1080,
                },
                {
                  asset_id: 4202,
                  stream_index: 1,
                  kind: 'audio',
                  codec: 'aac',
                  channels: 6,
                },
              ],
            },
          ],
        },
      ],
    },
    diagnostics: {
      orphanAssets: 2,
      unmatched: [
        {
          item_id: 42,
          library_id: 1,
          library_name: 'Movies',
          kind: 'movie',
          title: 'Dune.2021.Unmatched.Rip',
          release_year: 2021,
          rel_path: 'Sci-Fi/Dune (2021)/Dune.2021.Unmatched.Rip.mkv',
          has_poster: false,
          has_overview: false,
          external_id_count: 0,
          issues: ['no_external_ids', 'missing_poster'],
          updated_at: nowIso,
        },
      ],
      missingArtwork: [
        {
          item_id: 43,
          library_id: 1,
          library_name: 'Movies',
          kind: 'movie',
          title: 'Arrival',
          release_year: 2016,
          rel_path: 'Sci-Fi/Arrival (2016)/Arrival.mkv',
          has_poster: false,
          has_overview: true,
          external_id_count: 2,
          issues: ['missing_poster'],
          updated_at: nowIso,
        },
      ],
      probeFailed: [
        {
          item_id: 42,
          library_id: 1,
          library_name: 'Movies',
          kind: 'movie',
          title: 'Dune',
          asset_id: 7101,
          rel_path: 'Sci-Fi/Dune (2021)/Dune.Corrupt.mkv',
          status: 'active',
          probe_source: 'failed',
          file_size: 8_589_934_592,
          has_poster: true,
          has_overview: true,
          external_id_count: 2,
          issues: ['probe_failed'],
          updated_at: nowIso,
        },
      ],
      probePending: [
        {
          item_id: 44,
          library_id: 2,
          library_name: 'Anime Vault',
          kind: 'episode',
          title: 'Frieren S01E01',
          asset_id: 7202,
          rel_path: 'Frieren/Season 01/Frieren.S01E01.mkv',
          status: 'active',
          probe_source: 'pending',
          file_size: 2_147_483_648,
          has_poster: true,
          has_overview: true,
          external_id_count: 1,
          issues: ['probe_pending'],
          updated_at: nowIso,
        },
      ],
      missingFiles: [
        {
          item_id: 45,
          library_id: 1,
          library_name: 'Movies',
          kind: 'movie',
          title: 'Lost Film',
          asset_id: 7303,
          rel_path: 'Sci-Fi/Lost Film (2020)/Lost.Film.2020.mkv',
          status: 'missing',
          has_poster: true,
          has_overview: true,
          external_id_count: 1,
          issues: ['file_missing'],
          updated_at: nowIso,
        },
      ],
      duplicates: [
        {
          match_type: 'external_id',
          match_key: 'tmdb:438631',
          library_id: 1,
          library_name: 'Movies',
          kind: 'movie',
          items: [
            {
              item_id: 42,
              title: 'Dune',
              release_year: 2021,
              version_count: 2,
              asset_count: 2,
              rel_path: 'Sci-Fi/Dune (2021)/Dune.2021.2160p.HDR.Remux.mkv',
              has_poster: true,
            },
            {
              item_id: 43,
              title: 'Dune (Duplicate Rip)',
              release_year: 2021,
              version_count: 1,
              asset_count: 1,
              rel_path: 'Sci-Fi/Dune (2021)/Dune.2021.1080p.WEB-DL.mkv',
              has_poster: false,
            },
          ],
        },
      ],
    },
  };
}

interface Harness {
  state: MockState;
  requests: RecordedRequest[];
  pageErrors: string[];
  legacyRequests: string[];
  findRequests: (method: string, pathPattern: string | RegExp) => RecordedRequest[];
}

async function installAdminMocks(page: Page): Promise<Harness> {
  const state = createInitialState();
  let policy = { enabled: true, max_parallel_downloads: 4 };
  const requests: RecordedRequest[] = [];
  const pageErrors: string[] = [];
  const legacyRequests: string[] = [];

  page.on('pageerror', (err) => {
    pageErrors.push(err.message);
  });

  page.on('request', (req) => {
    const url = new URL(req.url());
    if (/^\/emby(?:\/|$)/i.test(url.pathname)) {
      legacyRequests.push(`${req.method()} ${url.pathname}`);
    }
  });

  const record = (route: Route): RecordedRequest => {
    const req = route.request();
    const url = new URL(req.url());
    const searchParams: Record<string, string> = {};
    for (const [k, v] of url.searchParams.entries()) {
      searchParams[k] = v;
    }
    let body: unknown = undefined;
    const rawBody = req.postData();
    if (rawBody) {
      try {
        body = JSON.parse(rawBody);
      } catch {
        body = rawBody;
      }
    }
    const entry: RecordedRequest = {
      method: req.method(),
      pathname: url.pathname,
      search: url.search,
      searchParams,
      body,
    };
    requests.push(entry);
    return entry;
  };

  await page.route('**/healthz', async (route) => {
    record(route);
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ status: 'ok', node_id: 'node-alpha' }),
    });
  });

  await page.route('**/api/v1/**', async (route) => {
    const rec = record(route);
    const { method, pathname, searchParams } = rec;

    if (method === 'POST' && pathname === '/api/v1/auth/login') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          access_token: 'mock-admin-bearer-token',
          token_type: 'Bearer',
          session_id: 9001,
          user: state.users[0],
        }),
      });
      return;
    }

    if (method === 'POST' && pathname === '/api/v1/auth/logout') {
      await route.fulfill({ status: 204, body: '' });
      return;
    }

    if (method === 'GET' && pathname.startsWith('/api/v1/blobs/')) {
      await route.fulfill({
        status: 200,
        contentType: 'image/png',
        body: TINY_PNG_BUFFER,
      });
      return;
    }

    if (method === 'GET' && pathname === '/api/v1/search') {
      const q = (searchParams.q ?? '').toLowerCase();
      const catalog = [
        { id: 42, library_id: 1, kind: 'movie', title: 'Dune', release_year: 2021 },
        { id: 43, library_id: 1, kind: 'movie', title: 'Dune (Duplicate Rip)', release_year: 2021 },
        { id: 44, library_id: 1, kind: 'movie', title: 'Dune (Alt Cut)', release_year: 2021 },
      ];
      const matched = catalog.filter((item) => item.title.toLowerCase().includes(q));
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ items: matched, total: matched.length }),
      });
      return;
    }

    const itemMatch = /^\/api\/v1\/items\/(\d+)$/.exec(pathname);
    if (method === 'GET' && itemMatch) {
      const itemId = Number.parseInt(itemMatch[1], 10);
      const art = state.itemArtwork?.[itemId];
      const posterUrl =
        art && 'poster' in art
          ? art.poster || undefined
          : `/api/v1/blobs/poster-${itemId}.png`;
      const backdropUrl =
        art && 'backdrop' in art
          ? art.backdrop || undefined
          : `/api/v1/blobs/backdrop-${itemId}.png`;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          id: itemId,
          library_id: 1,
          kind: 'movie',
          title: itemId === 42 ? 'Dune' : `Catalog Item #${itemId}`,
          release_year: 2021,
          duration_ms: 9_300_000,
          poster_url: posterUrl,
          backdrop_url: backdropUrl,
          overview: 'Paul Atreides travels to the most dangerous planet in the universe.',
          versions: state.itemVersions[itemId] ?? [],
        }),
      });
      return;
    }

    await route.fulfill({
      status: 404,
      contentType: 'application/json',
      body: JSON.stringify({ error: { code: 'not_found', message: `Unhandled ${method} ${pathname}` } }),
    });
  });

  await page.route('**/admin/v1/**', async (route) => {
    const rec = record(route);
    const { method, pathname, searchParams, body } = rec;

    if (method === 'GET' && pathname === '/admin/v1/setup/status') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ initialized: true }),
      });
      return;
    }

    if (method === 'GET' && pathname === '/admin/v1/metrics') {
      await route.fulfill({
        status: 200,
        contentType: 'application/openmetrics-text; version=1.0.0; charset=utf-8',
        body: state.metricsText,
      });
      return;
    }

    if (method === 'POST' && pathname === '/admin/v1/security/rotate-keys') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          ticket_active_epoch: 2,
          ticket_key_count: 2,
          worker_active_epoch: 3,
          worker_key_count: 2,
        }),
      });
      return;
    }

    if (method === 'GET' && pathname === '/admin/v1/recovery/readiness') {
      const queued = state.jobs.filter((j) => j.state === 'queued').length;
      const running = state.jobs.filter((j) => j.state === 'running').length;
      const failed = state.jobs.filter((j) => j.state === 'failed').length;
      const activeWorkers = state.workers.filter((w) => !w.draining).length;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          node_id: 'goby-e2e-node',
          checked_at: '2026-12-15T12:00:00Z',
          health_status: 'ok',
          online_restore_supported: false,
          backup_format: 'goby.backup.v1',
          blob_store_configured: true,
          active_streams: state.streams.length,
          active_workers: activeWorkers,
          jobs_queued: queued,
          jobs_running: running,
          jobs_failed: failed,
          libraries_count: state.libraries.length,
          users_count: state.users.length,
          revocation_stale: false,
          search: {
            available: true,
            ready: true,
            rebuilding: false,
            degraded: false,
            last_seq: 4201,
            visibility_lag_seconds: 0.12,
          },
          key_ring: {
            configured: true,
            ticket_active_epoch: 2,
            ticket_key_count: 2,
            worker_active_epoch: 1,
            worker_key_count: 1,
          },
        }),
      });
      return;
    }

    // Playback
    if (pathname === '/admin/v1/playback/buffering' && (method === 'GET' || method === 'PUT')) {
      if (method === 'PUT') policy = body as typeof policy;
      await route.fulfill({ json: policy });
      return;
    }
    if (method === 'GET' && pathname === '/admin/v1/playback/active') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ streams: state.streams, total: state.streams.length }),
      });
      return;
    }

    if (method === 'GET' && pathname === '/admin/v1/playback/diagnostics') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          summary: {
            total_plans: 14,
            by_tier: { direct_play: 9, cmaf_remux: 4, window_transcode: 1 },
            by_reason: { bitrate_cap: 1 },
          },
          recent: [
            {
              timestamp: '2026-12-13T09:58:00Z',
              protocol: 'native',
              user_id: 2,
              session_id: 9012,
              item_id: 42,
              asset_id: 4201,
              tier: 'cmaf_remux',
              profile_hash: 'prof-abc',
              subtitle_delivery: 'sidecar_vtt',
              source_video_codec: 'hevc',
              source_width: 3840,
              source_height: 2160,
              source_hdr: true,
              target_video_codec: 'hevc',
              target_width: 3840,
              target_height: 2160,
              target_bitrate_bps: 42_000_000,
              plan_duration_us: 420,
            },
          ],
        }),
      });
      return;
    }

    const stopStreamMatch = /^\/admin\/v1\/playback\/active\/(\d+)\/stop$/.exec(pathname);
    if (method === 'POST' && stopStreamMatch) {
      const sid = Number.parseInt(stopStreamMatch[1], 10);
      state.streams = state.streams.filter((s) => s.session_id !== sid);
      await route.fulfill({ status: 204, body: '' });
      return;
    }

    // Workers
    if (method === 'GET' && pathname === '/admin/v1/workers') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ workers: state.workers, total: state.workers.length }),
      });
      return;
    }

    const deleteWorkerMatch = /^\/admin\/v1\/workers\/([^/]+)$/.exec(pathname);
    if (method === 'DELETE' && deleteWorkerMatch) {
      const workerId = decodeURIComponent(deleteWorkerMatch[1]);
      if (searchParams.drain === 'true') {
        state.workers = state.workers.map((w) =>
          w.worker_id === workerId ? { ...w, draining: true } : w,
        );
      } else {
        state.workers = state.workers.filter((w) => w.worker_id !== workerId);
      }
      await route.fulfill({ status: 204, body: '' });
      return;
    }

    // Libraries & Jobs
    if (method === 'GET' && pathname === '/admin/v1/libraries') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ libraries: state.libraries, total: state.libraries.length }),
      });
      return;
    }

    const deleteLibMatch = /^\/admin\/v1\/libraries\/(\d+)$/.exec(pathname);
    if (method === 'DELETE' && deleteLibMatch) {
      const libId = Number.parseInt(deleteLibMatch[1], 10);
      state.libraries = state.libraries.filter((l) => l.id !== libId);
      await route.fulfill({ status: 204, body: '' });
      return;
    }

    const scanLibMatch = /^\/admin\/v1\/libraries\/(\d+)\/scan$/.exec(pathname);
    if (method === 'POST' && scanLibMatch) {
      const libId = Number.parseInt(scanLibMatch[1], 10);
      const payload = (body ?? {}) as { force?: boolean; prefix?: string };
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({
          job_id: 612,
          kind: 'library_scan',
          library_id: libId,
          prefix: payload.prefix,
          enqueued: true,
        }),
      });
      return;
    }

    const reprobeLibMatch = /^\/admin\/v1\/libraries\/(\d+)\/reprobe$/.exec(pathname);
    if (method === 'POST' && reprobeLibMatch) {
      const libId = Number.parseInt(reprobeLibMatch[1], 10);
      const payload = (body ?? {}) as { scope?: 'failed' | 'pending' | 'all' };
      const scope = payload.scope ?? 'failed';
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({
          library_id: libId,
          scope,
          matched_assets: 1,
          jobs_enqueued: 1,
          kind: 'media_probe',
        }),
      });
      return;
    }

    const reprobeAssetMatch = /^\/admin\/v1\/assets\/(\d+)\/reprobe$/.exec(pathname);
    if (method === 'POST' && reprobeAssetMatch) {
      const assetId = Number.parseInt(reprobeAssetMatch[1], 10);
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({
          asset_id: assetId,
          library_id: 1,
          rel_path: 'Sci-Fi/Dune (2021)/Dune.Corrupt.mkv',
          job_id: 615,
          kind: 'media_probe',
          enqueued: true,
        }),
      });
      return;
    }

    const rescrapeItemMatch = /^\/admin\/v1\/items\/(\d+)\/rescrape$/.exec(pathname);
    if (method === 'POST' && rescrapeItemMatch) {
      const itemId = Number.parseInt(rescrapeItemMatch[1], 10);
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({
          item_id: itemId,
          library_id: 1,
          rel_path: 'Sci-Fi/Dune (2021)/Dune.2021.Unmatched.Rip.mkv',
          job_id: 618,
          kind: 'metadata_scrape',
          enqueued: true,
        }),
      });
      return;
    }

    if (method === 'GET' && pathname === '/admin/v1/diagnostics/media') {
      const category = (searchParams.category || 'unmatched') as
        | 'unmatched'
        | 'missing_artwork'
        | 'probe_failed'
        | 'probe_pending'
        | 'missing_files'
        | 'duplicates';
      const libFilter = searchParams.library_id ? Number.parseInt(searchParams.library_id, 10) : null;
      const kindFilter = searchParams.kind || '';
      const q = (searchParams.q || '').toLowerCase();
      const limit = searchParams.limit ? Number.parseInt(searchParams.limit, 10) : 50;
      const offset = searchParams.offset ? Number.parseInt(searchParams.offset, 10) : 0;

      const filterEntry = <T extends { library_id: number; kind?: string; title?: string; rel_path?: string }>(
        list: T[],
      ) =>
        list.filter((e) => {
          if (libFilter && e.library_id !== libFilter) return false;
          if (kindFilter && e.kind !== kindFilter) return false;
          if (
            q &&
            !(e.title ?? '').toLowerCase().includes(q) &&
            !(e.rel_path ?? '').toLowerCase().includes(q)
          ) {
            return false;
          }
          return true;
        });

      const unmatched = filterEntry(state.diagnostics.unmatched);
      const missingArtwork = filterEntry(state.diagnostics.missingArtwork);
      const probeFailed = filterEntry(state.diagnostics.probeFailed);
      const probePending = filterEntry(state.diagnostics.probePending);
      const missingFiles = filterEntry(state.diagnostics.missingFiles);
      const duplicates = state.diagnostics.duplicates.filter((g) => {
        if (libFilter && g.library_id !== libFilter) return false;
        if (kindFilter && g.kind !== kindFilter) return false;
        if (
          q &&
          !g.match_key.toLowerCase().includes(q) &&
          !g.items.some(
            (item) =>
              item.title.toLowerCase().includes(q) ||
              (item.rel_path ?? '').toLowerCase().includes(q),
          )
        ) {
          return false;
        }
        return true;
      });

      const summary = {
        unmatched_items: unmatched.length,
        missing_artwork_items: missingArtwork.length,
        probe_failed_assets: probeFailed.length,
        probe_pending_assets: probePending.length,
        missing_assets: missingFiles.length,
        orphan_assets: state.diagnostics.orphanAssets,
        duplicate_groups: duplicates.length,
      };

      const itemsByCategory = {
        unmatched,
        missing_artwork: missingArtwork,
        probe_failed: probeFailed,
        probe_pending: probePending,
        missing_files: missingFiles,
      };

      const allItems = category === 'duplicates' ? [] : itemsByCategory[category];
      const allDups = category === 'duplicates' ? duplicates : [];
      const total = category === 'duplicates' ? allDups.length : allItems.length;

      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          summary,
          category,
          total,
          limit,
          offset,
          items: allItems.slice(offset, offset + limit),
          duplicates: allDups.slice(offset, offset + limit),
        }),
      });
      return;
    }

    const exportLibMatch = /^\/admin\/v1\/libraries\/(\d+)\/metadata\/export$/.exec(pathname);
    if (method === 'POST' && exportLibMatch) {
      const libId = Number.parseInt(exportLibMatch[1], 10);
      const codec = ((body as { codec?: string } | undefined)?.codec ?? 'goby') as
        | 'goby'
        | 'emby_nfo'
        | 'plex';
      await route.fulfill({
        status: 202,
        contentType: 'application/json',
        body: JSON.stringify({
          job_id: 599,
          kind: 'metadata_export',
          library_id: libId,
          codec,
          enqueued: true,
        }),
      });
      return;
    }

    const downloadExportMatch = /^\/admin\/v1\/metadata\/exports\/([^/]+)$/.exec(pathname);
    if (method === 'GET' && downloadExportMatch) {
      const blobKey = decodeURIComponent(downloadExportMatch[1]);
      await route.fulfill({
        status: 200,
        headers: {
          'Content-Type': 'application/gzip',
          'Content-Disposition': `attachment; filename="${blobKey}"`,
        },
        body: Buffer.from('mock-tar-gz-bytes'),
      });
      return;
    }

    if (method === 'GET' && pathname === '/admin/v1/jobs') {
      let filtered = [...state.jobs];
      if (searchParams.state) {
        filtered = filtered.filter((j) => j.state === searchParams.state);
      }
      if (searchParams.kind) {
        filtered = filtered.filter((j) => j.kind === searchParams.kind);
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ jobs: filtered, total: filtered.length }),
      });
      return;
    }

    // Users & Sessions
    if (method === 'GET' && pathname === '/admin/v1/users') {
      const q = (searchParams.q ?? '').trim().toLowerCase();
      const role = (searchParams.role ?? '').trim().toLowerCase();
      const status = (searchParams.status ?? '').trim().toLowerCase();
      const rawLimit = Number.parseInt(searchParams.limit ?? '50', 10);
      const limit = Number.isFinite(rawLimit) && rawLimit > 0 ? Math.min(rawLimit, 200) : 50;
      const cursor = (searchParams.cursor ?? '').trim();

      let filtered = [...state.users];
      if (role === 'admin' || role === 'user') {
        filtered = filtered.filter((u) => u.role === role);
      }
      if (status === 'active') {
        filtered = filtered.filter((u) => !u.disabled);
      } else if (status === 'disabled') {
        filtered = filtered.filter((u) => u.disabled);
      }
      if (q) {
        filtered = filtered.filter((u) => u.username.toLowerCase().startsWith(q));
        filtered.sort((a, b) => {
          const cmp = a.username.toLowerCase().localeCompare(b.username.toLowerCase());
          return cmp !== 0 ? cmp : a.id - b.id;
        });
      } else {
        filtered.sort((a, b) => a.id - b.id);
      }
      if (cursor) {
        const startIdx = filtered.findIndex((u) => String(u.id) === cursor);
        filtered = startIdx >= 0 ? filtered.slice(startIdx + 1) : [];
      }
      const hasMore = filtered.length > limit;
      const pageUsers = hasMore ? filtered.slice(0, limit) : filtered;
      const nextCursor = hasMore ? String(pageUsers[pageUsers.length - 1].id) : undefined;
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          users: pageUsers,
          total: pageUsers.length,
          limit,
          has_more: hasMore,
          ...(nextCursor ? { next_cursor: nextCursor } : {}),
        }),
      });
      return;
    }

    if (method === 'POST' && pathname === '/admin/v1/users') {
      const payload = (body ?? {}) as Record<string, unknown>;
      const nextId = Math.max(0, ...state.users.map((u) => u.id)) + 1;
      const nowIso = '2026-12-13T10:05:00Z';
      const created = {
        id: nextId,
        username: String(payload.username ?? 'newuser'),
        role: (payload.role === 'admin' ? 'admin' : 'user') as 'admin' | 'user',
        disabled: false,
        max_parental_rating:
          payload.max_parental_rating !== undefined
            ? (payload.max_parental_rating as number | null)
            : null,
        blocked_tags: Array.isArray(payload.blocked_tags)
          ? (payload.blocked_tags as string[])
          : [],
        max_bitrate_bps: Number(payload.max_bitrate_bps ?? 0),
        max_active_sessions: Number(payload.max_active_sessions ?? 0),
        allow_transcode: Boolean(payload.allow_transcode ?? true),
        allow_download: Boolean(payload.allow_download ?? false),
        policy_version: 1,
        allowed_libraries: Array.isArray(payload.allowed_libraries)
          ? (payload.allowed_libraries as number[])
          : [],
        created_at: nowIso,
        updated_at: nowIso,
      };
      state.users.push(created);
      await route.fulfill({
        status: 201,
        contentType: 'application/json',
        body: JSON.stringify(created),
      });
      return;
    }

    const patchPolicyMatch = /^\/admin\/v1\/users\/(\d+)\/policy$/.exec(pathname);
    if (method === 'PATCH' && patchPolicyMatch) {
      const userId = Number.parseInt(patchPolicyMatch[1], 10);
      const payload = (body ?? {}) as Record<string, unknown>;
      let updatedUser = state.users.find((u) => u.id === userId);
      if (updatedUser) {
        updatedUser = {
          ...updatedUser,
          role: (payload.role as 'admin' | 'user') ?? updatedUser.role,
          max_bitrate_bps:
            payload.max_bitrate_bps !== undefined
              ? Number(payload.max_bitrate_bps)
              : updatedUser.max_bitrate_bps,
          max_active_sessions:
            payload.max_active_sessions !== undefined
              ? Number(payload.max_active_sessions)
              : updatedUser.max_active_sessions,
          allow_transcode:
            payload.allow_transcode !== undefined
              ? Boolean(payload.allow_transcode)
              : updatedUser.allow_transcode,
          allow_download:
            payload.allow_download !== undefined
              ? Boolean(payload.allow_download)
              : updatedUser.allow_download,
          max_parental_rating: payload.clear_max_parental
            ? null
            : payload.max_parental_rating !== undefined
              ? (payload.max_parental_rating as number)
              : updatedUser.max_parental_rating,
          blocked_tags: Array.isArray(payload.blocked_tags)
            ? (payload.blocked_tags as string[])
            : updatedUser.blocked_tags,
          allowed_libraries: Array.isArray(payload.allowed_libraries)
            ? (payload.allowed_libraries as number[])
            : updatedUser.allowed_libraries,
          policy_version: updatedUser.policy_version + 1,
        };
        state.users = state.users.map((u) => (u.id === userId ? updatedUser! : u));
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(updatedUser),
      });
      return;
    }

    const disableUserMatch = /^\/admin\/v1\/users\/(\d+)\/disable$/.exec(pathname);
    if (method === 'POST' && disableUserMatch) {
      const userId = Number.parseInt(disableUserMatch[1], 10);
      state.users = state.users.map((u) => (u.id === userId ? { ...u, disabled: true } : u));
      await route.fulfill({ status: 204, body: '' });
      return;
    }

    const userSessionsMatch = /^\/admin\/v1\/users\/(\d+)\/sessions$/.exec(pathname);
    if (method === 'GET' && userSessionsMatch) {
      const userId = Number.parseInt(userSessionsMatch[1], 10);
      const list = state.sessionsByUser[userId] ?? [];
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ sessions: list, total: list.length }),
      });
      return;
    }

    const revokeSessionMatch = /^\/admin\/v1\/sessions\/(\d+)$/.exec(pathname);
    if (method === 'DELETE' && revokeSessionMatch) {
      const sid = Number.parseInt(revokeSessionMatch[1], 10);
      for (const uid of Object.keys(state.sessionsByUser)) {
        state.sessionsByUser[Number(uid)] = state.sessionsByUser[Number(uid)].filter(
          (s) => s.id !== sid,
        );
      }
      await route.fulfill({ status: 204, body: '' });
      return;
    }

    // Metadata
    if (method === 'GET' && pathname === '/admin/v1/metadata/providers') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ providers: ['tmdb', 'tvdb'] }),
      });
      return;
    }

    if (method === 'GET' && pathname === '/admin/v1/metadata/search') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          candidates: [
            {
              provider: 'tmdb',
              external_id: '438631',
              title: '沙丘',
              original_title: 'Dune',
              year: 2021,
              kind: 'movie',
              confidence: 0.94,
              poster_url: '/api/v1/blobs/cand-tmdb-438631.png',
              overview:
                'Paul Atreides, a brilliant and gifted young man born into a great destiny beyond his understanding.',
            },
            {
              provider: 'tmdb',
              external_id: '841',
              title: 'Dune',
              year: 1984,
              kind: 'movie',
              confidence: 0.62,
              poster_url: '/api/v1/blobs/cand-tmdb-841.png',
              overview: 'In the year 10,191, the most precious substance in the universe is spice.',
            },
          ],
        }),
      });
      return;
    }

    const getMetaMatch = /^\/admin\/v1\/items\/(\d+)\/metadata$/.exec(pathname);
    if (method === 'GET' && getMetaMatch) {
      const itemId = Number.parseInt(getMetaMatch[1], 10);
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          item_id: itemId,
          metadata: {
            format: 'goby.meta.v1',
            version: 1,
            kind: 'movie',
            title: itemId === 42 ? 'Dune' : `Catalog Item #${itemId}`,
            sort_title: 'Dune',
            original_title: 'Dune',
            tagline: 'Beyond fear, destiny awaits.',
            overview: 'Paul Atreides travels to the most dangerous planet in the universe.',
            release_year: 2021,
            premiere_date: '2021-10-22',
            parental_rating: 'PG-13',
            community_rating: 8.1,
            genres: ['Sci-Fi', 'Adventure'],
            tags: ['imax', 'hdr'],
            studios: ['Legendary Pictures'],
            external_ids: { tmdb: '438631', imdb: 'tt1160419' },
          },
          locked_fields: ['title'],
        }),
      });
      return;
    }

    const artworkMatch = /^\/admin\/v1\/items\/(\d+)\/artwork\/([a-z]+)$/.exec(pathname);
    if ((method === 'POST' || method === 'DELETE') && artworkMatch) {
      const itemId = Number.parseInt(artworkMatch[1], 10);
      const slot = artworkMatch[2];
      if (!state.itemArtwork) {
        state.itemArtwork = {};
      }
      if (!state.itemArtwork[itemId]) {
        state.itemArtwork[itemId] = {
          poster: `/api/v1/blobs/poster-${itemId}.png`,
          backdrop: `/api/v1/blobs/backdrop-${itemId}.png`,
        };
      }
      const nextArtworkMap: Record<string, string> = {};
      if (method === 'POST') {
        state.itemArtwork[itemId][slot] = `/api/v1/blobs/custom-${slot}-${itemId}.png`;
      } else {
        state.itemArtwork[itemId][slot] = '';
      }
      for (const [k, v] of Object.entries(state.itemArtwork[itemId])) {
        if (v) nextArtworkMap[k] = `${k}000000000000`;
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          item_id: itemId,
          metadata: {
            format: 'goby.meta.v1',
            version: 1,
            kind: 'movie',
            title: itemId === 42 ? 'Dune' : `Catalog Item #${itemId}`,
            sort_title: 'Dune',
            original_title: 'Dune',
            tagline: 'Beyond fear, destiny awaits.',
            overview: 'Paul Atreides travels to the most dangerous planet in the universe.',
            release_year: 2021,
            premiere_date: '2021-10-22',
            parental_rating: 'PG-13',
            community_rating: 8.1,
            genres: ['Sci-Fi', 'Adventure'],
            tags: ['imax', 'hdr'],
            studios: ['Legendary Pictures'],
            external_ids: { tmdb: '438631', imdb: 'tt1160419' },
            artwork: Object.keys(nextArtworkMap).length > 0 ? nextArtworkMap : undefined,
          },
          locked_fields: ['title', 'artwork'],
        }),
      });
      return;
    }

    if (method === 'PUT' && pathname === '/admin/v1/items/42/edition') {
      const change = body as { version_id: number; edition_key?: string; edition_revision: number; undo?: boolean };
      const version = state.itemVersions[42]!.find((v) => v.id === change.version_id)!;
      if (version.edition_revision !== change.edition_revision) return route.fulfill({ status: 409 });
      version.edition_revision++;
      version.edition_key = change.undo ? '' : change.edition_key!;
      version.can_undo_edition = !change.undo;
      return route.fulfill({ json: { edition_key: version.edition_key, edition_revision: version.edition_revision,
        can_undo_edition: version.can_undo_edition } });
    }
    const splitMatch = /^\/admin\/v1\/items\/(\d+)\/split$/.exec(pathname);
    if (method === 'POST' && splitMatch) {
      const sourceItemId = Number.parseInt(splitMatch[1], 10);
      const payload = (body ?? {}) as { version_id: number; title?: string };
      if (state.itemVersions[sourceItemId]) {
        state.itemVersions[sourceItemId] = state.itemVersions[sourceItemId].filter(
          (v) => v.id !== payload.version_id,
        );
      }
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          source_item_id: sourceItemId,
          new_item_id: 99,
          moved_version_id: payload.version_id,
          copied_playstates: 2,
          library_id: 1,
        }),
      });
      return;
    }

    if (method === 'POST' && pathname === '/admin/v1/items/merge') {
      const payload = (body ?? {}) as { target_item_id: number; source_item_ids: number[] };
      const mergedSet = new Set(payload.source_item_ids);
      state.diagnostics.duplicates = state.diagnostics.duplicates
        .map((g) => ({
          ...g,
          items: g.items.filter((item) => !mergedSet.has(item.item_id)),
        }))
        .filter((g) => g.items.length > 1);
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          target_item_id: payload.target_item_id,
          merged_source_ids: payload.source_item_ids,
          moved_versions: payload.source_item_ids.length,
          merged_playstates: 1,
          library_id: 1,
        }),
      });
      return;
    }

    await route.fulfill({
      status: 404,
      contentType: 'application/json',
      body: JSON.stringify({ error: { code: 'not_found', message: `Unhandled ${method} ${pathname}` } }),
    });
  });

  return {
    state,
    requests,
    pageErrors,
    legacyRequests,
    findRequests: (method: string, pathPattern: string | RegExp) =>
      requests.filter((r) => {
        if (r.method !== method) return false;
        return typeof pathPattern === 'string'
          ? r.pathname === pathPattern
          : pathPattern.test(r.pathname);
      }),
  };
}

async function signIn(page: Page, initialHash = '') {
  await page.goto(`${ADMIN_URL}/${initialHash}`);
  await expect(page.getByRole('heading', { name: /GOBY ADMINISTRATION/i })).toBeVisible();
  await page.locator('#admin-username').fill('admin');
  await page.locator('#admin-password').fill('admin-secret-pass');
  await page.getByRole('button', { name: /^Sign in$/i }).click();
}

test.describe('Goby Admin UX Polish E2E (Hermetic Chromium)', () => {
  test('1. Overview health alerts strip & guarded security key rotation (1440x1000)', async ({
    page,
  }) => {
    const harness = await installAdminMocks(page);
    await signIn(page);

    await expect(page.getByRole('heading', { name: 'Cluster Overview' })).toBeVisible();

    // Verify structured System Health & Alerts panel renders ABOVE OpenMetrics Telemetry.
    const alertsPanel = page.locator('.panel', {
      has: page.getByRole('heading', { name: /System Health & Alerts/i }),
    });
    const metricsPanel = page.locator('.panel', {
      has: page.getByRole('heading', { name: /OpenMetrics Telemetry/i }),
    });
    await expect(alertsPanel).toBeVisible();
    await expect(metricsPanel).toBeVisible();

    const alertsBox = await alertsPanel.boundingBox();
    const metricsBox = await metricsPanel.boundingBox();
    expect(alertsBox).not.toBeNull();
    expect(metricsBox).not.toBeNull();
    expect(alertsBox!.y).toBeLessThan(metricsBox!.y);

    // Verify overall Degraded badge and individual degraded alert cards.
    await expect(alertsPanel.locator('.badge-err').first()).toHaveText('Degraded');

    const jobsCard = alertsPanel.locator('.health-alert-card.is-err', {
      hasText: 'Background Jobs',
    });
    await expect(jobsCard).toBeVisible();
    await expect(jobsCard).toContainText('3 failed');

    const revocationCard = alertsPanel.locator('.health-alert-card.is-err', {
      hasText: 'Revocation Cache',
    });
    await expect(revocationCard).toBeVisible();
    await expect(revocationCard).toContainText('Stale');

    const searchCard = alertsPanel.locator('.health-alert-card.is-err', {
      hasText: 'Search Index',
    });
    await expect(searchCard).toBeVisible();
    await expect(searchCard).toContainText('Not Ready');

    // Guarded Security Key Rotation: Escape cancels without calling POST /admin/v1/security/rotate-keys.
    const ticketSecret = '2:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa,1:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb';
    await page.locator('#rotate-ticket-keys').fill(ticketSecret);
    await page.getByRole('button', { name: /^Rotate Security Keys$/i }).click();

    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Confirm Live Security Key Rotation');

    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('POST', '/admin/v1/security/rotate-keys')).toHaveLength(0);

    // Confirm rotation -> calls POST /admin/v1/security/rotate-keys and surfaces sticky Toast.
    await page.getByRole('button', { name: /^Rotate Security Keys$/i }).click();
    await expect(dialog).toBeVisible();

    const rotateRespPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/admin/v1/security/rotate-keys') && res.request().method() === 'POST',
    );
    await dialog.getByRole('button', { name: /^Rotate Keys Now$/i }).click();
    const rotateResp = await rotateRespPromise;
    expect(rotateResp.status()).toBe(200);

    const rotateReqs = harness.findRequests('POST', '/admin/v1/security/rotate-keys');
    expect(rotateReqs).toHaveLength(1);
    expect(rotateReqs[0].body).toEqual({ ticket_keys: ticketSecret });

    const toast = page.locator('.toast-stack .toast-item.toast-ok');
    await expect(toast).toBeVisible();
    await expect(toast).toContainText(/Rotated security key ring/i);

    expect(harness.pageErrors).toEqual([]);
    expect(harness.legacyRequests).toEqual([]);
  });

  test('2. Libraries job diagnostics, filters, metadata export/download & guarded delete (1440x1000)', async ({
    page,
  }) => {
    const harness = await installAdminMocks(page);
    await signIn(page);

    await page.getByRole('button', { name: /^Libraries/i }).click();
    await expect(page.getByRole('heading', { name: 'Libraries & Scan Jobs' })).toBeVisible();

    // Verify failed job displays payload context and inline + expandable last_error diagnostic.
    const failedJobRow = page.locator('tbody tr', { hasText: '#501' }).first();
    await expect(failedJobRow).toBeVisible();
    await expect(failedJobRow).toContainText('lib:#1');
    await expect(failedJobRow).toContainText('prefix:Action/2025');
    await expect(failedJobRow).toContainText('force');
    await expect(failedJobRow.locator('.job-error-preview')).toContainText('probe timeout');

    await failedJobRow.getByRole('button', { name: /^Inspect Error$/i }).click();
    const errorBox = page.locator('.job-error-box');
    await expect(errorBox).toBeVisible();
    await expect(errorBox).toContainText('corrupted-remux-4k.mkv (exit_code=124)');
    await failedJobRow.getByRole('button', { name: /^Hide Error$/i }).click();
    await expect(errorBox).toBeHidden();

    // Change state & kind filters -> verify GET /admin/v1/jobs called with state= and kind=.
    const stateFilterPromise = page.waitForResponse((res) => {
      const url = new URL(res.url());
      return (
        url.pathname === '/admin/v1/jobs' &&
        url.searchParams.get('state') === 'failed'
      );
    });
    await page.locator('#jobs-state-filter').selectOption('failed');
    await stateFilterPromise;
    await expect(page.locator('tbody tr', { hasText: '#501' })).toBeVisible();
    await expect(page.locator('tbody tr', { hasText: '#502' })).toHaveCount(0);

    const kindFilterPromise = page.waitForResponse((res) => {
      const url = new URL(res.url());
      return (
        url.pathname === '/admin/v1/jobs' &&
        url.searchParams.get('state') === 'failed' &&
        url.searchParams.get('kind') === 'library_scan'
      );
    });
    await page.locator('#jobs-kind-filter').selectOption('library_scan');
    await kindFilterPromise;

    const filteredReqs = harness.findRequests('GET', '/admin/v1/jobs');
    expect(
      filteredReqs.some(
        (r) => r.searchParams.state === 'failed' && r.searchParams.kind === 'library_scan',
      ),
    ).toBe(true);

    // Reset filters so completed metadata_export job #502 is visible.
    await page.locator('#jobs-state-filter').selectOption('');
    await page.locator('#jobs-kind-filter').selectOption('');
    const exportJobRow = page.locator('tbody tr', { hasText: '#502' }).first();
    await expect(exportJobRow).toBeVisible();

    // Trigger Export Metadata on Movies library -> POST /admin/v1/libraries/1/metadata/export.
    const moviesRow = page.locator('tbody tr', { hasText: 'Movies' }).first();
    const exportRespPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/admin/v1/libraries/1/metadata/export') &&
        res.request().method() === 'POST',
    );
    await moviesRow.getByRole('button', { name: /^Export Metadata$/i }).click();
    const exportResp = await exportRespPromise;
    expect(exportResp.status()).toBe(202);
    expect(harness.findRequests('POST', '/admin/v1/libraries/1/metadata/export')).toHaveLength(1);

    // Download Archive on completed metadata_export job #502 -> GET /admin/v1/metadata/exports/{blobKey}.
    const downloadRespPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/admin/v1/metadata/exports/export-lib1-abcdef123456.tar.gz') &&
        res.request().method() === 'GET',
    );
    await exportJobRow.getByRole('button', { name: /^Download Archive$/i }).click();
    const downloadResp = await downloadRespPromise;
    expect(downloadResp.status()).toBe(200);
    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(
      /Downloaded archive/i,
    );

    // Delete Library opens ConfirmDialog before calling DELETE.
    const animeRow = page.locator('tbody tr', { hasText: 'Anime Vault' }).first();
    await animeRow.getByRole('button', { name: /^Delete$/i }).click();

    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Delete Library "Anime Vault"');
    await dialog.getByRole('button', { name: /^Cancel$/i }).click();
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('DELETE', '/admin/v1/libraries/2')).toHaveLength(0);

    await animeRow.getByRole('button', { name: /^Delete$/i }).click();
    await expect(dialog).toBeVisible();
    const deleteRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/libraries/2') && res.request().method() === 'DELETE',
    );
    await dialog.getByRole('button', { name: /^Delete Library$/i }).click();
    const deleteResp = await deleteRespPromise;
    expect(deleteResp.status()).toBe(204);
    await expect(page.locator('tbody tr', { hasText: 'Anime Vault' })).toHaveCount(0);

    expect(harness.pageErrors).toEqual([]);
    expect(harness.legacyRequests).toEqual([]);
  });

  test('3. Playback deep-link -> Metadata artwork/versions, Split, Re-ID posters/confidence & Merge chips (1440x1000)', async ({
    page,
  }) => {
    const harness = await installAdminMocks(page);
    await signIn(page);

    // Navigate to PlaybackPage and verify live stream item ID links to #/metadata/42.
    await page.getByRole('button', { name: /Active Playback/i }).click();
    await expect(page.getByRole('heading', { name: /Active Playback & Diagnostics/i })).toBeVisible();

    const liveStreamsPanel = page.locator('.panel', {
      has: page.getByRole('heading', { name: /Live Streams/i }),
    });
    const deepLink = liveStreamsPanel.locator('a.item-link[href="#/metadata/42"]');
    await expect(deepLink).toBeVisible();
    await expect(deepLink).toHaveText('#42');

    // Clicking the deep link auto-loads MetadataPage for item #42.
    const metaLoadPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/items/42/metadata') && res.request().method() === 'GET',
    );
    const detailLoadPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v1/items/42') && res.request().method() === 'GET',
    );
    await deepLink.click();
    await Promise.all([metaLoadPromise, detailLoadPromise]);

    await expect(page.getByRole('heading', { name: /Canonical Metadata/i })).toBeVisible();
    await expect(page).toHaveURL(/#\/metadata\/42$/);
    await expect(page.locator('#meta-title')).toHaveValue('Dune');

    // Verify item artwork preview & media versions table from GET /api/v1/items/42.
    const posterImg = page.locator('img.item-poster-thumb');
    const backdropImg = page.locator('img.item-backdrop-thumb');
    await expect(posterImg).toBeVisible();
    await expect(backdropImg).toBeVisible();
    await expect
      .poll(async () =>
        posterImg.evaluate((el) => (el as HTMLImageElement).complete && (el as HTMLImageElement).naturalWidth > 0),
      )
      .toBe(true);

    const artworkPanel = page.locator('.panel', {
      has: page.getByRole('heading', { name: /Item Artwork & Attached Media Versions \(2\)/i }),
    });
    await expect(artworkPanel).toContainText('4K HDR Remux');
    await expect(artworkPanel).toContainText('1080p SDR BluRay');
    await expect(artworkPanel).toContainText('3840×2160 · HEVC · 10-bit · HDR');

    // Upload custom PNG poster via ItemArtworkManager -> locks artwork & updates preview.
    const posterInput = page.getByLabel('Upload poster image');
    const uploadRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/items/42/artwork/poster') && res.request().method() === 'POST',
    );
    await posterInput.setInputFiles({
      name: 'custom-poster.png',
      mimeType: 'image/png',
      buffer: TINY_PNG_BUFFER,
    });
    expect((await uploadRespPromise).status()).toBe(200);
    await expect(page.getByTestId('artwork-manager')).toContainText('artwork locked');

    // Remove poster via guarded ConfirmDialog -> clears poster preview.
    const posterSlot = page.getByTestId('artwork-slot-poster');
    await posterSlot.getByRole('button', { name: /^Remove$/i }).click();
    const removeArtDialog = page.getByRole('dialog');
    await expect(removeArtDialog).toBeVisible();
    await expect(removeArtDialog).toContainText('Remove poster Artwork from Item #42');
    const delArtRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/items/42/artwork/poster') && res.request().method() === 'DELETE',
    );
    await removeArtDialog.getByRole('button', { name: /^Remove Artwork$/i }).click();
    expect((await delArtRespPromise).status()).toBe(200);
    await expect(posterSlot).toContainText('No Poster');

    // Verify Split Version lists actual media versions and opens ConfirmDialog before splitting.
    const splitSelect = page.locator('#split-version-select');
    await expect(splitSelect).toBeVisible();
    const optionTexts = await splitSelect.locator('option').allTextContents();
    expect(optionTexts.some((t) => t.includes('#301') && t.includes('4K HDR Remux'))).toBe(true);
    expect(optionTexts.some((t) => t.includes('#302') && t.includes('1080p SDR BluRay'))).toBe(true);

    await splitSelect.selectOption('302');
    await page.locator('#split-title').fill('Dune (1080p Cut)');
    await page.getByRole('button', { name: /^Split Version$/i }).click();

    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Split Version #302 Off Item #42');
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('POST', '/admin/v1/items/42/split')).toHaveLength(0);

    await page.getByRole('button', { name: /^Split Version$/i }).click();
    await expect(dialog).toBeVisible();
    const splitRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/items/42/split') && res.request().method() === 'POST',
    );
    await dialog.getByRole('button', { name: /^Confirm Split$/i }).click();
    const splitResp = await splitRespPromise;
    expect(splitResp.status()).toBe(200);
    expect(harness.findRequests('POST', '/admin/v1/items/42/split')[0].body).toEqual({
      version_id: 302,
      title: 'Dune (1080p Cut)',
    });

    // Run Search & Re-Identify with language filter -> verify language= sent, poster & confidence badge rendered.
    const reidPanel = page.locator('.panel', {
      has: page.getByRole('heading', { name: /Search & Re-Identify/i }),
    });
    await reidPanel.locator('#reid-language').fill('zh-CN');
    const reidSearchPromise = page.waitForResponse((res) => {
      const url = new URL(res.url());
      return (
        url.pathname === '/admin/v1/metadata/search' &&
        url.searchParams.get('language') === 'zh-CN'
      );
    });
    await reidPanel.getByRole('button', { name: /^Search$/i }).click();
    await reidSearchPromise;

    const firstCandidate = reidPanel.locator('.candidate-row').first();
    await expect(firstCandidate).toBeVisible();
    await expect(firstCandidate).toContainText('沙丘');
    await expect(firstCandidate).toContainText('94% match');
    const candPoster = firstCandidate.locator('img.candidate-poster');
    await expect(candPoster).toBeVisible();
    await expect
      .poll(async () =>
        candPoster.evaluate((el) => (el as HTMLImageElement).complete && (el as HTMLImageElement).naturalWidth > 0),
      )
      .toBe(true);

    // Verify Merge Items catalog search adds removable source item chips.
    const mergeSubpanel = page.locator('.subpanel', {
      has: page.getByRole('heading', { name: /Merge Duplicate Items/i }),
    });
    await mergeSubpanel.locator('#merge-search-query').fill('Dune');
    await mergeSubpanel.getByRole('button', { name: /^Find$/i }).click();

    const dupRow43 = mergeSubpanel.locator('.search-result-item', { hasText: '#43' });
    const dupRow44 = mergeSubpanel.locator('.search-result-item', { hasText: '#44' });
    await expect(dupRow43).toBeVisible();
    await expect(dupRow44).toBeVisible();

    await dupRow43.getByRole('button', { name: /\+ Add Source/i }).click();
    await dupRow44.getByRole('button', { name: /\+ Add Source/i }).click();

    const chips = mergeSubpanel.locator('.chip-list .item-chip');
    await expect(chips).toHaveCount(2);
    await expect(chips.nth(0)).toContainText('Dune (Duplicate Rip)');
    await expect(chips.nth(0)).toContainText('#43');
    await expect(chips.nth(1)).toContainText('#44');

    // Remove #44 chip and verify it disappears and input updates to "43".
    await mergeSubpanel.getByRole('button', { name: 'Remove item #44' }).click();
    await expect(chips).toHaveCount(1);
    await expect(mergeSubpanel.locator('#merge-source-ids')).toHaveValue('43');

    // Review Merge opens ConfirmDialog before calling POST /admin/v1/items/merge.
    await mergeSubpanel.getByRole('button', { name: /^Review Merge$/i }).click();
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Confirm Lossless Merge into Item #42');
    const mergeRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/items/merge') && res.request().method() === 'POST',
    );
    await dialog.getByRole('button', { name: /^Confirm Merge$/i }).click();
    const mergeResp = await mergeRespPromise;
    expect(mergeResp.status()).toBe(200);
    expect(harness.findRequests('POST', '/admin/v1/items/merge')[0].body).toEqual({
      target_item_id: 42,
      source_item_ids: [43],
    });

    expect(harness.pageErrors).toEqual([]);
    expect(harness.legacyRequests).toEqual([]);
  });

  test('directory pagination resets the cursor when the username prefix changes', async ({ page }) => {
    const { state } = await installAdminMocks(page);
    for (let id = 3; id <= 55; id++) {
      state.users.push({ ...state.users[1], id, username: `viewer-${id}` });
    }
    await signIn(page);
    await page.getByRole('button', { name: /Users & RBAC/i }).click();
    const nav = page.getByRole('navigation', { name: 'Users pagination' });
    await expect(nav).toContainText('Page 1 · Showing 50');
    await nav.getByRole('button', { name: 'Next' }).click();
    await expect(nav).toContainText('Page 2 · Showing 5');
    await expect(page.getByText('viewer-55', { exact: true })).toBeVisible();
    await nav.getByRole('button', { name: 'Previous' }).click();
    await expect(nav).toContainText('Page 1 · Showing 50');
    await nav.getByRole('button', { name: 'Next' }).click();
    await expect(nav).toContainText('Page 2 · Showing 5');
    await page.getByLabel('Search Username').fill('VIEWER-4');
    await expect(nav).toContainText('Page 1 · Showing 11');
    await expect(nav.getByRole('button', { name: 'Next' })).toBeDisabled();
    await expect(page.getByText('viewer-55', { exact: true })).toHaveCount(0);
  });

  test('4. Users Mbps/parental presets & destructive ConfirmDialogs on Users and Workers (1440x1000)', async ({
    page,
  }) => {
    const harness = await installAdminMocks(page);
    await signIn(page);

    await page.getByRole('button', { name: /Users & RBAC/i }).click();
    await expect(page.getByRole('heading', { name: /Users, RBAC Policies & Sessions/i })).toBeVisible();

    // Create user with 8 Mbps preset & PG-13 (13) parental rating preset -> max_bitrate_bps: 8000000.
    const createPanel = page.locator('.panel', {
      has: page.getByRole('heading', { name: 'Create Managed User' }),
    });
    await createPanel.locator('#create-username').fill('charlie');
    await createPanel.locator('#create-password').fill('charlie-secret-99');
    await createPanel.locator('#create-role').selectOption('user');
    await createPanel.getByRole('button', { name: /^8 Mbps$/i }).click();
    await expect(createPanel.locator('#create-bitrate')).toHaveValue('8');
    await createPanel.locator('#create-parental-preset').selectOption('13');
    await expect(createPanel.locator('#create-parental')).toHaveValue('13');

    const createRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/users') && res.request().method() === 'POST',
    );
    await createPanel.getByRole('button', { name: /^Create User$/i }).click();
    const createResp = await createRespPromise;
    expect(createResp.status()).toBe(201);

    const createReqs = harness.findRequests('POST', '/admin/v1/users');
    expect(createReqs).toHaveLength(1);
    expect((createReqs[0].body as Record<string, unknown>).max_bitrate_bps).toBe(8_000_000);
    expect((createReqs[0].body as Record<string, unknown>).max_parental_rating).toBe(13);

    // Edit user policy with 15 Mbps preset & PG / TV-PG (10) preset -> PATCH max_bitrate_bps: 15000000.
    const bobRow = page.locator('tbody tr', { hasText: 'bob' }).first();
    await bobRow.getByRole('button', { name: /^Edit Policy$/i }).click();
    const editPanel = page.locator('.panel-highlight', {
      has: page.getByRole('heading', { name: /Edit RBAC Policy: bob/i }),
    });
    await expect(editPanel).toBeVisible();
    await editPanel.getByRole('button', { name: /^15 Mbps$/i }).click();
    await editPanel.locator('#edit-parental-preset').selectOption('10');

    const patchRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/users/2/policy') && res.request().method() === 'PATCH',
    );
    await editPanel.getByRole('button', { name: /^Save Policy$/i }).click();
    const patchResp = await patchRespPromise;
    expect(patchResp.status()).toBe(200);
    const patchBody = harness.findRequests('PATCH', '/admin/v1/users/2/policy')[0].body as Record<
      string,
      unknown
    >;
    expect(patchBody.max_bitrate_bps).toBe(15_000_000);
    expect(patchBody.max_parental_rating).toBe(10);

    // Revoke Session opens ConfirmDialog before calling DELETE /admin/v1/sessions/9012.
    await bobRow.getByRole('button', { name: /^Sessions$/i }).click();
    const sessionRow = page.locator('tbody tr', { hasText: 'living-room-tv' }).first();
    await expect(sessionRow).toBeVisible();
    await sessionRow.getByRole('button', { name: /^Revoke$/i }).click();

    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Revoke Session #9012');
    await dialog.getByRole('button', { name: /^Cancel$/i }).click();
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('DELETE', '/admin/v1/sessions/9012')).toHaveLength(0);

    await sessionRow.getByRole('button', { name: /^Revoke$/i }).click();
    await expect(dialog).toBeVisible();
    const revokeRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/sessions/9012') && res.request().method() === 'DELETE',
    );
    await dialog.getByRole('button', { name: /^Revoke Session$/i }).click();
    const revokeResp = await revokeRespPromise;
    expect(revokeResp.status()).toBe(204);

    // Disable User opens ConfirmDialog before calling POST /admin/v1/users/2/disable.
    await bobRow.getByRole('button', { name: /^Disable$/i }).click();
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Disable User "bob"');
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('POST', '/admin/v1/users/2/disable')).toHaveLength(0);

    await bobRow.getByRole('button', { name: /^Disable$/i }).click();
    await expect(dialog).toBeVisible();
    const disableRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/users/2/disable') && res.request().method() === 'POST',
    );
    await dialog.getByRole('button', { name: /^Disable User$/i }).click();
    const disableResp = await disableRespPromise;
    expect(disableResp.status()).toBe(204);

    // Navigate to WorkersPage -> Drain & Evict open ConfirmDialog before calling API.
    await page.getByRole('button', { name: /Compute Workers/i }).click();
    await expect(page.getByRole('heading', { name: 'Compute Worker Fleet' })).toBeVisible();

    const gpuRow = page.locator('tbody tr', { hasText: 'gpu-worker-01' }).first();
    await expect(gpuRow).toBeVisible();

    // Drain -> Cancel first, then confirm.
    await gpuRow.getByRole('button', { name: /^Drain$/i }).click();
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Drain Worker "gpu-worker-01"');
    await dialog.getByRole('button', { name: /^Cancel$/i }).click();
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('DELETE', '/admin/v1/workers/gpu-worker-01')).toHaveLength(0);

    await gpuRow.getByRole('button', { name: /^Drain$/i }).click();
    await expect(dialog).toBeVisible();
    const drainRespPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/admin/v1/workers/gpu-worker-01?drain=true') &&
        res.request().method() === 'DELETE',
    );
    await dialog.getByRole('button', { name: /^Drain Worker$/i }).click();
    const drainResp = await drainRespPromise;
    expect(drainResp.status()).toBe(204);
    await expect(gpuRow).toContainText('draining');

    // Evict -> Cancel first, then confirm.
    const cpuRow = page.locator('tbody tr', { hasText: 'cpu-worker-02' }).first();
    await cpuRow.getByRole('button', { name: /^Evict$/i }).click();
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Evict Worker "cpu-worker-02"');
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('DELETE', '/admin/v1/workers/cpu-worker-02')).toHaveLength(0);

    await cpuRow.getByRole('button', { name: /^Evict$/i }).click();
    await expect(dialog).toBeVisible();
    const evictRespPromise = page.waitForResponse(
      (res) =>
        res.url().endsWith('/admin/v1/workers/cpu-worker-02') &&
        res.request().method() === 'DELETE',
    );
    await dialog.getByRole('button', { name: /^Evict Worker$/i }).click();
    const evictResp = await evictRespPromise;
    expect(evictResp.status()).toBe(204);
    await expect(page.locator('tbody tr', { hasText: 'cpu-worker-02' })).toHaveCount(0);

    expect(harness.pageErrors).toEqual([]);
    expect(harness.legacyRequests).toEqual([]);
  });

  test('5. Mobile viewport drawer & zero horizontal overflow across all 6 pages (375x812)', async ({
    page,
  }) => {
    await page.setViewportSize({ width: 375, height: 812 });
    const harness = await installAdminMocks(page);
    await signIn(page);

    const topbar = page.locator('.mobile-topbar');
    const sidebar = page.locator('#admin-sidebar-nav');
    const menuBtn = topbar.getByRole('button', { name: /^(Menu|Close)$/i });

    await expect(topbar).toBeVisible();
    await expect(menuBtn).toHaveAttribute('aria-expanded', 'false');
    await expect(sidebar).not.toHaveClass(/is-open/);

    // Open drawer -> closes on Escape.
    await menuBtn.click();
    await expect(menuBtn).toHaveAttribute('aria-expanded', 'true');
    await expect(sidebar).toHaveClass(/is-open/);

    await page.keyboard.press('Escape');
    await expect(menuBtn).toHaveAttribute('aria-expanded', 'false');
    await expect(sidebar).not.toHaveClass(/is-open/);

    const assertNoHorizontalOverflow = async (label: string) => {
      const metrics = await page.evaluate(() => ({
        scrollWidth: document.documentElement.scrollWidth,
        innerWidth: window.innerWidth,
      }));
      expect(
        metrics.scrollWidth,
        `${label}: horizontal overflow detected (scrollWidth=${metrics.scrollWidth} > innerWidth=${metrics.innerWidth})`,
      ).toBeLessThanOrEqual(metrics.innerWidth + 1);
    };

    const navigateViaDrawer = async (navRegex: RegExp, headingRegex: RegExp) => {
      await menuBtn.click();
      await expect(sidebar).toHaveClass(/is-open/);
      await sidebar.getByRole('button', { name: navRegex }).click();
      // Drawer closes automatically upon navigation.
      await expect(sidebar).not.toHaveClass(/is-open/);
      await expect(menuBtn).toHaveAttribute('aria-expanded', 'false');
      await expect(page.getByRole('heading', { name: headingRegex })).toBeVisible();
    };

    // 1. Overview
    await expect(page.getByRole('heading', { name: 'Cluster Overview' })).toBeVisible();
    await assertNoHorizontalOverflow('Overview');

    // 2. Libraries (including expanded failed job diagnostic box)
    await navigateViaDrawer(/^Libraries/i, /Libraries & Scan Jobs/i);
    await expect(page.locator('tbody tr', { hasText: 'Movies' }).first()).toBeVisible();
    await page
      .locator('tbody tr', { hasText: '#501' })
      .first()
      .getByRole('button', { name: /^Inspect Error$/i })
      .click();
    await expect(page.locator('.job-error-box')).toBeVisible();
    await assertNoHorizontalOverflow('Libraries (with expanded job error)');

    // 3. Metadata (load item #42 + Re-ID candidates + Merge chips)
    await navigateViaDrawer(/^Metadata/i, /Canonical Metadata/i);
    await page.locator('#meta-item-id').fill('42');
    await page.getByRole('button', { name: /^Load Metadata$/i }).click();
    await expect(page.locator('img.item-poster-thumb')).toBeVisible();
    const reidPanelMobile = page.locator('.panel', {
      has: page.getByRole('heading', { name: /Search & Re-Identify/i }),
    });
    await reidPanelMobile.getByRole('button', { name: /^Search$/i }).click();
    await expect(reidPanelMobile.locator('.candidate-row').first()).toBeVisible();
    await assertNoHorizontalOverflow('Metadata (loaded item + Re-ID candidates)');

    // 4. Users (including Edit Policy + Sessions panels)
    await navigateViaDrawer(/Users & RBAC/i, /Users, RBAC Policies & Sessions/i);
    const bobMobileRow = page.locator('tbody tr', { hasText: 'bob' }).first();
    await expect(bobMobileRow).toBeVisible();
    await bobMobileRow.getByRole('button', { name: /^Edit Policy$/i }).click();
    await expect(page.getByRole('heading', { name: /Edit RBAC Policy: bob/i })).toBeVisible();
    await assertNoHorizontalOverflow('Users (with Edit Policy)');

    // 5. Playback
    await navigateViaDrawer(/Active Playback/i, /Active Playback & Diagnostics/i);
    await expect(page.locator('a.item-link[href="#/metadata/42"]').first()).toBeVisible();
    await assertNoHorizontalOverflow('Playback');

    // 6. Workers
    await navigateViaDrawer(/Compute Workers/i, /Compute Worker Fleet/i);
    await expect(page.locator('tbody tr', { hasText: 'gpu-worker-01' }).first()).toBeVisible();
    await assertNoHorizontalOverflow('Workers');

    // 7. Media Health & Diagnostics (unmatched table + duplicate cards)
    await navigateViaDrawer(/Media Health/i, /Media Health & Diagnostics/i);
    await expect(page.locator('tbody tr', { hasText: 'Dune.2021.Unmatched.Rip' }).first()).toBeVisible();
    await assertNoHorizontalOverflow('Diagnostics (Unmatched table)');

    await page.getByRole('tab', { name: /Duplicates/i }).click();
    await expect(page.locator('.diag-dup-card').first()).toBeVisible();
    await assertNoHorizontalOverflow('Diagnostics (Duplicates cards)');

    expect(harness.pageErrors).toEqual([]);
    expect(harness.legacyRequests).toEqual([]);
  });

  test('6. Media Health & Diagnostics: all 6 tabs, Identify jump, Auto-Scrape, Re-probe single/batch, Rescan Folder & Duplicate Merge (1440x1000)', async ({
    page,
  }) => {
    const harness = await installAdminMocks(page);
    await signIn(page);

    // Overview displays the Media Health Summary callout and jumps to the highest-severity non-zero tab.
    const mediaCallout = page.locator('.media-health-callout');
    await expect(mediaCallout).toBeVisible();
    await expect(mediaCallout).toContainText('1 unmatched');
    await expect(mediaCallout).toContainText('1 probe failed');
    await mediaCallout.getByRole('button', { name: /Inspect Media Health/i }).click();

    await expect(page.getByRole('heading', { name: 'Media Health & Diagnostics' })).toBeVisible();
    await expect(page).toHaveURL(/#\/diagnostics\?category=probe_failed$/);
    await expect(page.getByText('Orphan Assets: 2')).toBeVisible();

    // 1. Unmatched tab: Auto-Scrape queues rescrape + Identify jumps directly to #/metadata/42.
    await page.getByRole('tab', { name: /Unmatched/i }).click();
    const unmatchedRow = page.locator('tbody tr', { hasText: 'Dune.2021.Unmatched.Rip' }).first();
    await expect(unmatchedRow).toBeVisible();

    const rescrapePromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/items/42/rescrape') && res.request().method() === 'POST',
    );
    await unmatchedRow.getByRole('button', { name: /^Auto-Scrape$/i }).click();
    const rescrapeResp = await rescrapePromise;
    expect(rescrapeResp.status()).toBe(202);
    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(
      /Queued metadata scrape job #618/i,
    );

    await unmatchedRow.getByRole('button', { name: /^Identify$/i }).click();
    await expect(page).toHaveURL(/#\/metadata\/42$/);
    await expect(page.getByRole('heading', { name: /Canonical Metadata/i })).toBeVisible();
    await expect(page.locator('#meta-title')).toHaveValue('Dune');

    // Navigate back to Media Health via sidebar.
    await page.getByRole('button', { name: /Media Health/i }).click();
    await expect(page.getByRole('heading', { name: 'Media Health & Diagnostics' })).toBeVisible();

    // 2. Missing Poster tab.
    await page.getByRole('tab', { name: /Missing Poster/i }).click();
    await expect(page.locator('tbody tr', { hasText: 'Arrival' }).first()).toBeVisible();

    // 3. Probe Failed tab: single Re-probe + guarded batch Re-probe All Failed.
    await page.getByRole('tab', { name: /Probe Failed/i }).click();
    const failedRow = page.locator('tbody tr', { hasText: 'Dune.Corrupt.mkv' }).first();
    await expect(failedRow).toBeVisible();

    const singleReprobePromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/assets/7101/reprobe') && res.request().method() === 'POST',
    );
    await failedRow.getByRole('button', { name: /^Re-probe$/i }).click();
    const singleReprobeResp = await singleReprobePromise;
    expect(singleReprobeResp.status()).toBe(202);
    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(
      /Queued re-probe job #615/i,
    );

    await page.getByRole('button', { name: /^Re-probe All Failed$/i }).click();
    const dialog = page.getByRole('dialog');
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Re-probe All Failed Assets');
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('POST', '/admin/v1/libraries/1/reprobe')).toHaveLength(0);

    await page.getByRole('button', { name: /^Re-probe All Failed$/i }).click();
    await expect(dialog).toBeVisible();
    const batchReprobePromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/libraries/1/reprobe') && res.request().method() === 'POST',
    );
    await dialog.getByRole('button', { name: /^Confirm Re-probe Failed$/i }).click();
    const batchReprobeResp = await batchReprobePromise;
    expect(batchReprobeResp.status()).toBe(202);
    expect(harness.findRequests('POST', '/admin/v1/libraries/1/reprobe')[0].body).toEqual({
      scope: 'failed',
    });
    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(
      /Queued 1 re-probe job/i,
    );

    // 4. Probe Pending tab.
    await page.getByRole('tab', { name: /Probe Pending/i }).click();
    await expect(page.locator('tbody tr', { hasText: 'Frieren.S01E01.mkv' }).first()).toBeVisible();
    await expect(page.getByRole('button', { name: /^Re-probe All Pending$/i })).toBeVisible();

    // 5. Missing Files tab: Rescan Folder sends parentDirPrefix.
    await page.getByRole('tab', { name: /Missing Files/i }).click();
    const missingRow = page.locator('tbody tr', { hasText: 'Lost.Film.2020.mkv' }).first();
    await expect(missingRow).toBeVisible();
    const rescanPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/libraries/1/scan') && res.request().method() === 'POST',
    );
    await missingRow.getByRole('button', { name: /^Rescan Folder$/i }).click();
    const rescanResp = await rescanPromise;
    expect(rescanResp.status()).toBe(202);
    expect(harness.findRequests('POST', '/admin/v1/libraries/1/scan')[0].body).toEqual({
      force: true,
      prefix: 'Sci-Fi/Lost Film (2020)',
    });
    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(
      /Queued folder rescan job #612/i,
    );

    // 6. Duplicates tab: select target and Merge into Target via ConfirmDialog.
    await page.getByRole('tab', { name: /Duplicates/i }).click();
    const dupCard = page.locator('.diag-dup-card').first();
    await expect(dupCard).toBeVisible();
    await expect(dupCard).toContainText('External ID');
    await expect(dupCard).toContainText('tmdb:438631');

    // Default target should be #42 (2 versions, has poster). Switch to #43, then back to #42.
    const radios = dupCard.locator('input[type="radio"]');
    await expect(radios.nth(0)).toBeChecked();
    await radios.nth(1).check();
    await expect(radios.nth(1)).toBeChecked();
    await radios.nth(0).check();
    await expect(radios.nth(0)).toBeChecked();

    await dupCard.getByRole('button', { name: /^Merge into Target$/i }).click();
    await expect(dialog).toBeVisible();
    await expect(dialog).toContainText('Merge Duplicate Group into #42');
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    expect(harness.findRequests('POST', '/admin/v1/items/merge')).toHaveLength(0);

    await dupCard.getByRole('button', { name: /^Merge into Target$/i }).click();
    await expect(dialog).toBeVisible();
    const mergeRespPromise = page.waitForResponse(
      (res) => res.url().includes('/admin/v1/items/merge') && res.request().method() === 'POST',
    );
    await dialog.getByRole('button', { name: /^Confirm Merge$/i }).click();
    const mergeResp = await mergeRespPromise;
    expect(mergeResp.status()).toBe(200);
    expect(harness.findRequests('POST', '/admin/v1/items/merge')[0].body).toEqual({
      target_item_id: 42,
      source_item_ids: [43],
    });
    await expect(page.locator('.toast-stack .toast-item.toast-ok').last()).toContainText(
      /Merged 1 item\(s\) into #42/i,
    );
    await expect(page.locator('.diag-dup-card')).toHaveCount(0);
    await expect(page.locator('.diag-empty-healthy')).toContainText(/No duplicate groups detected/i);

    expect(harness.pageErrors).toEqual([]);
    expect(harness.legacyRequests).toEqual([]);
  });
});


test('playback maximum survives refresh, disable and re-enable', async ({ page }) => {
  const harness = await installAdminMocks(page);
  await signIn(page, '#/playback');
  const control = page.getByRole('switch', { name: 'Allow parallel video buffering' });
  const maximum = page.getByLabel('Maximum downloads');
  await expect(control).toBeChecked();
  await expect(maximum).toHaveValue('4');
  await maximum.selectOption('3');
  await expect(maximum).toHaveValue('3');
  await control.click();
  await expect(page.getByText('Single only', { exact: true })).toBeVisible();
  await expect(maximum).toBeDisabled();
  await page.getByRole('button', { name: 'Refresh', exact: true }).click();
  await expect(maximum).toHaveValue('3');
  await control.click();
  await expect(maximum).toBeEnabled();
  await expect(maximum).toHaveValue('3');
  await page.setViewportSize({ width: 375, height: 812 });
  await maximum.selectOption('2');
  await expect(maximum).toHaveValue('2');
  expect(harness.findRequests('PUT', '/admin/v1/playback/buffering').map((r) => r.body))
    .toEqual([
      { enabled: true, max_parallel_downloads: 3 }, { enabled: false, max_parallel_downloads: 3 },
      { enabled: true, max_parallel_downloads: 3 }, { enabled: true, max_parallel_downloads: 2 },
    ]);
});

test('failed buffering policy write keeps the confirmed value and permits retry', async ({ page }) => {
  await installAdminMocks(page);
  await signIn(page, '#/playback');
  const control = page.getByRole('switch', { name: 'Allow parallel video buffering' });
  await expect(control).toBeChecked();
  await page.route('**/admin/v1/playback/buffering', (route) => route.fulfill({ status: 503 }), { times: 1 });
  const maximum = page.getByLabel('Maximum downloads');
  await maximum.selectOption('2');
  await expect(page.getByText(/Could not save the buffering policy/)).toBeVisible();
  await expect(control).toBeChecked();
  await expect(maximum).toHaveValue('4');
  await maximum.selectOption('2');
  await expect(maximum).toHaveValue('2');
});


test('edition matching previews alternatives, persists and undoes at the saved revision', async ({ page }) => {
  const harness = await installAdminMocks(page);
  await signIn(page, '#/metadata/42');
  const field = page.getByLabel('Edition group');
  await field.fill('Theatrical');
  await expect(page.getByText('Possible alternatives: 1080p SDR BluRay.')).toBeVisible();
  await page.getByRole('button', { name: 'Save edition' }).click();
  const undo = page.getByRole('button', { name: 'Undo edition change' });
  await expect(undo).toBeEnabled();
  await page.reload();
  await signIn(page, '#/metadata/42');
  await expect(field).toHaveValue('Theatrical');
  await undo.click();
  await expect(field).toHaveValue('');
  expect(harness.findRequests('PUT', '/admin/v1/items/42/edition').map((r) => r.body)).toEqual([
    { version_id: 301, edition_revision: 0, edition_key: 'Theatrical' },
    { version_id: 301, edition_revision: 1, undo: true },
  ]);
});

test('backup and offline restore wizard separates live telemetry from manual CLI runbooks', async ({
  page,
}) => {
  const harness = await installAdminMocks(page);
  await signIn(page, '#/backup');

  // Hash alias #/backup resolves to Backup & Offline Restore wizard.
  await expect(page.getByRole('heading', { name: 'Backup & Offline Restore' })).toBeVisible();
  await expect(page.getByTestId('offline-only-badge')).toContainText('Offline CLI Only');
  await expect(page.getByTestId('recovery-policy-banner')).toContainText(
    'Online restore execution is disabled by design',
  );

  // Live Server Telemetry panel displays real server facts from GET /admin/v1/recovery/readiness.
  const livePanel = page.getByTestId('recovery-live-telemetry');
  await expect(livePanel).toContainText('LIVE SERVER TELEMETRY');
  await expect(livePanel).toContainText('goby-e2e-node');
  await expect(livePanel).toContainText('goby.backup.v1');
  await expect(livePanel).toContainText('T#2 (2)');
  await expect(livePanel).toContainText('seq 4201');

  // Manual checklist starts unmarked and toggling notes never issues server requests.
  const requestCountBeforeNotes = harness.requests.length;
  await expect(page.getByTestId('manual-notes-counter')).toContainText('Local notes: 0 / 5 marked');
  await page.getByLabel(/Reviewed live server telemetry/i).check();
  await expect(page.getByTestId('manual-notes-counter')).toContainText('Local notes: 1 / 5 marked');
  expect(harness.requests.length).toBe(requestCountBeforeNotes);

  // Archive tag validation rejects paths/shell characters and never leaks them into commands.
  const tagInput = page.locator('#recovery-archive-tag');
  await tagInput.fill('../etc; $(whoami)');
  await expect(tagInput).toHaveAttribute('aria-invalid', 'true');
  await expect(page.locator('#recovery-archive-tag-help')).toContainText(/no paths/i);

  await page.getByRole('button', { name: /Show all steps/i }).click();
  const backupCmd = page.getByTestId('command-block-cmd-backup-run');
  await expect(backupCmd).toContainText('compose.single-node.yaml run --rm');
  await expect(backupCmd).not.toContainText('whoami');
  await expect(backupCmd).not.toContainText('--database-url');

  // Safe tag and metadata-only scope update the generated backup CLI command.
  await tagInput.fill('pre-v6');
  await expect(tagInput).toHaveAttribute('aria-invalid', 'false');
  await page.locator('#recovery-backup-scope').selectOption('metadata_only');
  await expect(backupCmd).toContainText('/backups/goby-backup-pre-v6.tar.gz --include-blobs=false');

  // Switch to Multi-Node HA Compose and Offline Restore workflow.
  await page.getByRole('radio', { name: /Multi-Node HA Compose/i }).click();
  await page.getByRole('tab', { name: /Offline Restore/i }).click();

  await expect(page.getByTestId('recovery-live-findings')).toContainText(
    'currently online and serving traffic',
  );
  await expect(page.getByTestId('command-block-cmd-restore-stop')).toContainText(
    '--env-file deploy/oci/.env -f deploy/oci/compose.homogeneous-ha.yaml stop goby goby-worker',
  );

  // Target database state controls --force flag cleanly.
  const restoreCmd = page.getByTestId('command-block-cmd-restore-run').locator('pre code');
  await expect(restoreCmd).toContainText('goby restore --in /backups/goby-backup-pre-v6.tar.gz');
  await expect(restoreCmd).not.toContainText('--force');

  await page.locator('#recovery-target-state').selectOption('overwrite');
  await expect(restoreCmd).toContainText('--force');

  // Rollback panel reflects the active scenario and pre-restore safety archive tag.
  const rollbackPanel = page.getByTestId('recovery-rollback-panel');
  await expect(rollbackPanel).toContainText('Offline Rollback Procedure');
  await expect(rollbackPanel).toContainText('goby-pre-restore-pre-v6.tar.gz --force');

  // Switch to Standalone Binary scenario and ensure zero credentials are generated.
  await page.getByRole('radio', { name: /Standalone Binary/i }).click();
  await expect(restoreCmd).toContainText(
    'goby restore --in ./backups/goby-backup-pre-v6.tar.gz --force',
  );
  await expect(restoreCmd).not.toContainText('--database-url');

  // Mobile viewport check: zero horizontal overflow.
  await page.setViewportSize({ width: 390, height: 844 });
  const overflow = await page.evaluate(
    () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
  );
  expect(overflow).toBeLessThanOrEqual(1);

  // Confirm only read-only GET /admin/v1/recovery/readiness was called — zero online restore calls.
  const recoveryReqs = harness.requests.filter((r) => r.pathname.includes('/recovery'));
  expect(recoveryReqs.length).toBeGreaterThanOrEqual(1);
  expect(recoveryReqs.every((r) => r.method === 'GET' && r.pathname === '/admin/v1/recovery/readiness')).toBe(
    true,
  );
  expect(harness.pageErrors).toEqual([]);
  expect(harness.legacyRequests).toEqual([]);
});
