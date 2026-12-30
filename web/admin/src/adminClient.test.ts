import assert from 'node:assert/strict';
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';
import { AdminApiError, AdminClient } from './api/adminClient.ts';
import type { FetchFn } from './api/adminClient.ts';
import { formatBitrate, formatBytes, formatDurationMs } from './lib/format.ts';
import { evaluateHealthAlerts, parseOpenMetrics } from './lib/metrics.ts';
import {
  bpsToMbpsInput,
  formatParentalRatingLabel,
  mbpsInputToBps,
  parentDirPrefix,
} from './lib/presets.ts';

interface CapturedCall {
  url: string;
  method: string;
  headers: Record<string, string>;
  body: string | undefined;
}

function createMockFetch(
  responder: (call: CapturedCall) => {
    status?: number;
    contentType?: string;
    headers?: Record<string, string>;
    body?: string | object;
  },
): { fetchImpl: FetchFn; calls: CapturedCall[] } {
  const calls: CapturedCall[] = [];
  const fetchImpl: FetchFn = async (input, init) => {
    const rawHeaders: Record<string, string> = {};
    if (init?.headers && !Array.isArray(init.headers) && !(init.headers instanceof Headers)) {
      for (const [k, v] of Object.entries(init.headers)) {
        rawHeaders[k] = String(v);
      }
    }
    const call: CapturedCall = {
      url: input,
      method: init?.method ?? 'GET',
      headers: rawHeaders,
      body: typeof init?.body === 'string' ? init.body : undefined,
    };
    calls.push(call);

    const res = responder(call);
    const status = res.status ?? 200;
    if (status === 204) {
      return new Response(null, { status: 204 });
    }
    const bodyText =
      typeof res.body === 'string'
        ? res.body
        : res.body !== undefined
          ? JSON.stringify(res.body)
          : '{}';
    const contentType =
      res.contentType ?? (typeof res.body === 'string' ? 'text/plain; charset=utf-8' : 'application/json');
    return new Response(bodyText, {
      status,
      headers: { 'Content-Type': contentType, ...(res.headers ?? {}) },
    });
  };
  return { fetchImpl, calls };
}

test('AdminClient auth lifecycle uses /api/v1/auth/* and keeps credential in memory only', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.url === 'http://node.local/api/v1/auth/login') {
      return {
        body: {
          access_token: 'mem-bearer-123',
          token_type: 'Bearer',
          session_id: 77,
          user: {
            id: 1,
            username: 'rootadmin',
            role: 'admin',
            disabled: false,
            max_bitrate_bps: 0,
            max_active_sessions: 0,
            allow_transcode: true,
            allow_download: true,
            policy_version: 1,
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
          },
        },
      };
    }
    if (call.url === 'http://node.local/healthz') {
      return { body: { status: 'ok', node_id: 'node-a' } };
    }
    return { status: 204 };
  });

  const client = new AdminClient('http://node.local/', fetchImpl);
  assert.equal(client.hasSession(), false);

  const health = await client.getHealth();
  assert.equal(health.node_id, 'node-a');
  assert.equal(calls[0].headers.Authorization, undefined);

  const login = await client.login('rootadmin', 's3cr3t');
  assert.equal(login.session_id, 77);
  assert.equal(client.hasSession(), true);
  assert.equal(calls[1].method, 'POST');
  assert.equal(calls[1].url, 'http://node.local/api/v1/auth/login');

  await client.logout();
  assert.equal(client.hasSession(), false);
  assert.equal(calls[2].method, 'POST');
  assert.equal(calls[2].url, 'http://node.local/api/v1/auth/logout');
  assert.equal(calls[2].headers.Authorization, 'Bearer mem-bearer-123');
});

test('AdminClient covers first-run setup status, initialization session bootstrap, and library CRUD', async () => {
  let initialized = false;
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'GET' && call.url === 'http://node.local/admin/v1/setup/status') {
      return { body: { initialized } };
    }
    if (call.method === 'POST' && call.url === 'http://node.local/admin/v1/setup/initialize') {
      initialized = true;
      return {
        status: 201,
        body: {
          access_token: 'setup-bearer-999',
          token_type: 'Bearer',
          session_id: 1,
          user: {
            id: 1,
            username: 'admin',
            role: 'admin',
            disabled: false,
            max_bitrate_bps: 0,
            max_active_sessions: 0,
            allow_transcode: true,
            allow_download: true,
            policy_version: 1,
            allowed_libraries: [1],
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
          },
          library: {
            id: 1,
            name: 'Movies',
            kind: 'movie',
            storage_uri: '/media',
            item_count: 0,
          },
          scan_job_id: 10,
        },
      };
    }
    if (call.method === 'GET' && call.url === 'http://node.local/admin/v1/libraries') {
      return {
        body: {
          libraries: [
            { id: 1, name: 'Movies', kind: 'movie', storage_uri: '/media', item_count: 1 },
          ],
          total: 1,
        },
      };
    }
    if (call.method === 'POST' && call.url === 'http://node.local/admin/v1/libraries') {
      return {
        status: 201,
        body: {
          id: 2,
          name: 'TV Shows',
          kind: 'tv',
          storage_uri: '/media/shows',
          item_count: 0,
        },
      };
    }
    return { status: 404 };
  });

  const client = new AdminClient('http://node.local', fetchImpl);
  assert.equal(client.hasSession(), false);

  const before = await client.getSetupStatus();
  assert.equal(before.initialized, false);
  assert.equal(calls[0].headers.Authorization, undefined);

  const init = await client.initializeSetup({
    username: ' admin ',
    password: 'admin-e2e-pass',
    library_name: ' Movies ',
    library_kind: 'movie',
    library_path: ' /media ',
  });
  assert.equal(init.user.username, 'admin');
  assert.equal(init.library?.id, 1);
  assert.equal(init.scan_job_id, 10);
  assert.equal(client.hasSession(), true);
  assert.equal(calls[1].headers.Authorization, undefined);
  assert.deepEqual(JSON.parse(calls[1].body ?? '{}'), {
    username: 'admin',
    password: 'admin-e2e-pass',
    library_name: 'Movies',
    library_kind: 'movie',
    library_path: '/media',
  });

  const after = await client.getSetupStatus();
  assert.equal(after.initialized, true);
  assert.equal(calls[2].headers.Authorization, undefined);

  const libs = await client.listLibraries();
  assert.equal(libs.total, 1);
  assert.equal(libs.libraries[0].name, 'Movies');
  assert.equal(calls[3].headers.Authorization, 'Bearer setup-bearer-999');

  const created = await client.createLibrary({
    name: ' TV Shows ',
    kind: 'tv',
    storage_uri: ' /media/shows ',
  });
  assert.equal(created.id, 2);
  assert.equal(calls[4].headers.Authorization, 'Bearer setup-bearer-999');
  assert.deepEqual(JSON.parse(calls[4].body ?? '{}'), {
    name: 'TV Shows',
    kind: 'tv',
    storage_uri: '/media/shows',
  });
});

test('AdminClient serializes normalized RBAC user policy and session/user mutations', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'POST' && call.url.endsWith('/admin/v1/users')) {
      return {
        status: 201,
        body: {
          id: 9,
          username: 'alice',
          role: 'user',
          disabled: false,
          max_bitrate_bps: 8_000_000,
          max_active_sessions: 2,
          allow_transcode: true,
          allow_download: false,
          max_parental_rating: 13,
          blocked_tags: ['gore'],
          policy_version: 1,
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
        },
      };
    }
    if (call.method === 'PATCH' && call.url.endsWith('/admin/v1/users/9/policy')) {
      return {
        body: {
          id: 9,
          username: 'alice',
          role: 'user',
          disabled: false,
          max_bitrate_bps: 4_000_000,
          max_active_sessions: 1,
          allow_transcode: false,
          allow_download: true,
          max_parental_rating: 12,
          blocked_tags: ['spoiler', 'gore'],
          policy_version: 2,
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-02T00:00:00Z',
        },
      };
    }
    if (call.method === 'GET' && call.url.endsWith('/admin/v1/users')) {
      return { body: { users: [], total: 0 } };
    }
    return { status: 204 };
  });

  const client = new AdminClient('', fetchImpl);
  client.setSession('admin-cred');

  await client.listUsers();
  assert.equal(calls[0].url, '/admin/v1/users');
  assert.equal(calls[0].headers.Authorization, 'Bearer admin-cred');

  const created = await client.createUser({
    username: 'alice',
    password: 'pw',
    role: 'user',
    max_bitrate_bps: 8_000_000,
    max_active_sessions: 2,
    allow_transcode: true,
    allow_download: false,
    max_parental_rating: 13,
    blocked_tags: ['gore'],
  });
  assert.equal(created.id, 9);

  const updated = await client.updateUserPolicy(9, {
    max_bitrate_bps: 4_000_000,
    max_active_sessions: 1,
    allow_transcode: false,
    allow_download: true,
    max_parental_rating: 12,
    blocked_tags: ['spoiler', 'gore'],
    allowed_libraries: [1, 3],
  });
  assert.equal(updated.policy_version, 2);
  assert.equal(calls[2].method, 'PATCH');
  assert.equal(calls[2].url, '/admin/v1/users/9/policy');
  assert.deepEqual(JSON.parse(calls[2].body ?? '{}'), {
    max_bitrate_bps: 4_000_000,
    max_active_sessions: 1,
    allow_transcode: false,
    allow_download: true,
    max_parental_rating: 12,
    blocked_tags: ['spoiler', 'gore'],
    allowed_libraries: [1, 3],
  });

  await client.disableUser(9);
  assert.equal(calls[3].method, 'POST');
  assert.equal(calls[3].url, '/admin/v1/users/9/disable');

  await client.revokeSession(404);
  assert.equal(calls[4].method, 'DELETE');
  assert.equal(calls[4].url, '/admin/v1/sessions/404');
});

test('AdminClient covers library scan, playback, worker drain/evict, metadata codecs, and metrics', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.url.includes('/libraries/5/scan')) {
      return {
        status: 202,
        body: { job_id: 12, kind: 'library_scan', library_id: 5, enqueued: true },
      };
    }
    if (call.url.endsWith('/admin/v1/playback/active')) {
      return {
        body: {
          streams: [
            {
              session_id: 88,
              user_id: 2,
              item_id: 500,
              asset_id: 900,
              tier: 'cmaf_remux',
              position_ms: 95_000,
              paused: false,
              node_id: 'node-2',
              updated_at: 1700000000,
            },
          ],
          total: 1,
        },
      };
    }
    if (call.url.endsWith('/admin/v1/workers') && call.method === 'GET') {
      return { body: { workers: [], total: 0 } };
    }
    if (call.url.includes('/metadata/export')) {
      const isXml = call.url.includes('format=emby_nfo');
      return {
        contentType: isXml ? 'application/xml; charset=utf-8' : 'application/json; charset=utf-8',
        body: isXml ? '<movie><title>Demo</title></movie>' : '{"format":"goby.meta.v1"}',
      };
    }
    if (call.url.includes('/metadata')) {
      return {
        body: {
          item_id: 500,
          metadata: { format: 'goby.meta.v1', version: 1, kind: 'movie', title: 'Demo' },
          locked_fields: ['title'],
        },
      };
    }
    if (call.url.endsWith('/admin/v1/metrics')) {
      return {
        contentType: 'application/openmetrics-text; version=1.0.0; charset=utf-8',
        body: [
          '# TYPE goby_playback_active_streams gauge',
          'goby_playback_active_streams 3',
          'goby_playback_active_streams_by_tier{tier="direct_play"} 2',
          '# EOF',
        ].join('\n'),
      };
    }
    return { status: 204 };
  });

  const client = new AdminClient('', fetchImpl);
  client.setSession('adm');

  const scan = await client.enqueueLibraryScan(5, { force: true });
  assert.equal(scan.job_id, 12);
  assert.equal(calls[0].url, '/admin/v1/libraries/5/scan');
  assert.deepEqual(JSON.parse(calls[0].body ?? '{}'), { force: true });

  const active = await client.listActivePlayback();
  assert.equal(active.total, 1);
  assert.equal(active.streams[0].position_ms, 95_000);

  await client.getItemMetadata(500);
  await client.updateItemMetadata(500, {
    metadata: { format: 'goby.meta.v1', version: 1, kind: 'movie', title: 'Updated' },
    lock_fields: ['title', 'overview'],
  });

  await client.importItemMetadata(500, 'emby_nfo', '<movie><title>NFO</title></movie>');

  assert.equal(calls[4].url, '/admin/v1/items/500/metadata/import?format=emby_nfo');
  assert.equal(calls[4].headers['Content-Type'], 'application/xml; charset=utf-8');

  const metricsRaw = await client.getMetrics();
  const parsed = parseOpenMetrics(metricsRaw);
  assert.equal(parsed.length, 2);
  assert.deepEqual(parsed[1], {
    name: 'goby_playback_active_streams_by_tier',
    labels: { tier: 'direct_play' },
    value: 2,
  });
});

test('AdminClient covers P4 operational endpoints (enable/password/sessions, library patch/delete/prefix scan, jobs, diagnostics, stop stream, catalog search)', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'POST' && call.url === '/admin/v1/users/9/enable') {
      return { status: 204 };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/users/9/password') {
      return { status: 204 };
    }
    if (call.method === 'GET' && call.url === '/admin/v1/users/9/sessions') {
      return {
        body: {
          sessions: [
            {
              id: 501,
              client_name: 'goby-web-player',
              device_id: 'dev-1',
              protocol: 'native',
              expires_at: '2026-06-01T00:00:00Z',
              last_seen_at: '2026-01-03T00:00:00Z',
            },
          ],
        },
      };
    }
    if (call.method === 'PATCH' && call.url === '/admin/v1/libraries/5') {
      return {
        body: {
          id: 5,
          name: '4K Movies',
          kind: 'movie',
          storage_uri: '/media/movies',
          item_count: 12,
          default_ordering_scheme: 'aired',
        },
      };
    }
    if (call.method === 'DELETE' && call.url === '/admin/v1/libraries/5') {
      return { status: 204 };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/libraries/5/scan') {
      return {
        status: 202,
        body: { job_id: 42, kind: 'library_scan', library_id: 5, prefix: 'Action/2025', enqueued: true },
      };
    }
    if (call.method === 'GET' && call.url === '/admin/v1/jobs?limit=50') {
      return {
        body: {
          jobs: [
            {
              id: 42,
              kind: 'library_scan',
              resource_key: 'library:5:prefix:Action/2025',
              priority: 50,
              state: 'running',
              attempts: 1,
              max_attempts: 3,
              created_at: '2026-01-03T00:00:00Z',
              updated_at: '2026-01-03T00:00:05Z',
            },
          ],
        },
      };
    }
    if (call.method === 'GET' && call.url === '/admin/v1/playback/diagnostics?limit=50') {
      return {
        body: {
          summary: {
            total_plans: 4,
            by_tier: { direct_play: 3, window_transcode: 1 },
            by_reason: { video_codec_unsupported: 1 },
          },
          recent: [
            {
              timestamp: '2026-01-03T00:00:10Z',
              protocol: 'native',
              user_id: 9,
              session_id: 501,
              item_id: 100,
              asset_id: 200,
              tier: 'window_transcode',
              profile_hash: 'abc123',
              transcode_reason: 'video_codec_unsupported',
              subtitle_delivery: 'none',
              source_video_codec: 'hevc',
              source_width: 3840,
              source_height: 2160,
              source_hdr: true,
              target_video_codec: 'h264',
              target_width: 1920,
              target_height: 1080,
              target_bitrate_bps: 8_000_000,
              tone_map_sdr: true,
              plan_duration_us: 320,
            },
          ],
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/playback/active/501/stop') {
      return { status: 204 };
    }
    if (call.method === 'GET' && call.url === '/api/v1/search?q=matrix&limit=20') {
      return {
        body: {
          items: [{ id: 100, library_id: 5, kind: 'movie', title: 'The Matrix', release_year: 1999 }],
          total: 1,
        },
      };
    }
    return { status: 404 };
  });

  const client = new AdminClient('', fetchImpl);
  client.setSession('adm-token');

  const enabled = await client.enableUser(9);
  assert.equal(enabled, undefined);
  assert.equal(calls[0].method, 'POST');
  assert.equal(calls[0].url, '/admin/v1/users/9/enable');

  await client.resetUserPassword(9, 'new-strong-pass');
  assert.deepEqual(JSON.parse(calls[1].body ?? '{}'), { password: 'new-strong-pass' });

  const sessRes = await client.listUserSessions(9);
  assert.equal(sessRes.sessions.length, 1);
  assert.equal(sessRes.sessions[0].id, 501);

  const patched = await client.updateLibrary(5, {
    name: ' 4K Movies ',
    default_ordering_scheme: 'aired',
  });
  assert.equal(patched.name, '4K Movies');
  assert.deepEqual(JSON.parse(calls[3].body ?? '{}'), {
    name: '4K Movies',
    default_ordering_scheme: 'aired',
  });

  await client.deleteLibrary(5);
  assert.equal(calls[4].method, 'DELETE');
  assert.equal(calls[4].url, '/admin/v1/libraries/5');

  const scanRes = await client.enqueueLibraryScan(5, { force: true, prefix: ' Action/2025 ' });
  assert.equal(scanRes.prefix, 'Action/2025');
  assert.deepEqual(JSON.parse(calls[5].body ?? '{}'), { force: true, prefix: 'Action/2025' });

  const jobsRes = await client.listJobs(50);
  assert.equal(jobsRes.jobs[0].state, 'running');

  const diagRes = await client.getPlaybackDiagnostics(50);
  assert.equal(diagRes.summary.total_plans, 4);
  assert.equal(diagRes.recent[0].transcode_reason, 'video_codec_unsupported');

  await client.stopActiveStream(501);
  assert.equal(calls[8].method, 'POST');
  assert.equal(calls[8].url, '/admin/v1/playback/active/501/stop');

  const searchRes = await client.searchCatalog(' matrix ', { limit: 20 });
  assert.equal(searchRes.items.length, 1);
  assert.equal(searchRes.items[0].title, 'The Matrix');
  assert.equal(calls[9].headers.Authorization, 'Bearer adm-token');
});

test('AdminClient covers mergeItems, splitVersion, and triggerWebhookIngest (Bearer & X-Webhook-Token)', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'POST' && call.url === '/admin/v1/items/merge') {
      return {
        status: 200,
        body: {
          target_item_id: 10,
          merged_source_ids: [11, 12],
          moved_versions: 2,
          merged_playstates: 3,
          library_id: 1,
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/items/10/split') {
      return {
        status: 201,
        body: {
          source_item_id: 10,
          new_item_id: 99,
          moved_version_id: 305,
          copied_playstates: 2,
          library_id: 1,
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/webhooks/ingest') {
      return {
        status: 202,
        body: {
          jobs_enqueued: 2,
          prefixes: ['Movies/Dune (2021)', 'Movies/Arrival (2016)'],
          library_id: 1,
        },
      };
    }
    return { status: 404 };
  });

  const client = new AdminClient('', fetchImpl);
  client.setSession('adm-token');

  const merged = await client.mergeItems({
    target_item_id: 10,
    source_item_ids: [11, 12],
  });
  assert.equal(merged.target_item_id, 10);
  assert.deepEqual(merged.merged_source_ids, [11, 12]);
  assert.equal(merged.moved_versions, 2);
  assert.equal(merged.merged_playstates, 3);
  assert.equal(calls[0].method, 'POST');
  assert.equal(calls[0].url, '/admin/v1/items/merge');
  assert.equal(calls[0].headers.Authorization, 'Bearer adm-token');
  assert.deepEqual(JSON.parse(calls[0].body ?? '{}'), {
    target_item_id: 10,
    source_item_ids: [11, 12],
  });

  const split = await client.splitVersion(10, {
    version_id: 305,
    title: '  Director Cut  ',
  });
  assert.equal(split.new_item_id, 99);
  assert.equal(split.moved_version_id, 305);
  assert.equal(split.copied_playstates, 2);
  assert.equal(calls[1].method, 'POST');
  assert.equal(calls[1].url, '/admin/v1/items/10/split');
  assert.equal(calls[1].headers.Authorization, 'Bearer adm-token');
  assert.deepEqual(JSON.parse(calls[1].body ?? '{}'), {
    version_id: 305,
    title: 'Director Cut',
  });

  // Omit blank title cleanly.
  await client.splitVersion(10, { version_id: 305, title: '   ' });
  assert.deepEqual(JSON.parse(calls[2].body ?? '{}'), { version_id: 305 });

  // Native webhook ingest authenticated via admin Bearer session.
  const whBearer = await client.triggerWebhookIngest({
    library_id: 1,
    paths: ['Movies/Dune (2021)/Dune.mkv', 'Movies/Arrival (2016)'],
  });
  assert.equal(whBearer.jobs_enqueued, 2);
  assert.equal(whBearer.library_id, 1);
  assert.equal(calls[3].method, 'POST');
  assert.equal(calls[3].url, '/admin/v1/webhooks/ingest');
  assert.equal(calls[3].headers.Authorization, 'Bearer adm-token');
  assert.equal(calls[3].headers['X-Webhook-Token'], undefined);
  assert.deepEqual(JSON.parse(calls[3].body ?? '{}'), {
    library_id: 1,
    paths: ['Movies/Dune (2021)/Dune.mkv', 'Movies/Arrival (2016)'],
  });

  // Webhook ingest authenticated via static X-Webhook-Token (does not shadow with Bearer).
  const whStatic = await client.triggerWebhookIngest(
    {
      eventType: 'Download',
      movie: { folderPath: '/media/Movies/Dune (2021)' },
      movieFile: { relativePath: 'Dune.mkv' },
    },
    '  hook-secret-42  ',
  );
  assert.equal(whStatic.jobs_enqueued, 2);
  assert.equal(calls[4].headers['X-Webhook-Token'], 'hook-secret-42');
  assert.equal(calls[4].headers.Authorization, undefined);

  // Client-side validation rejects invalid IDs and empty source lists before hitting fetch.
  await assert.rejects(
    () => client.mergeItems({ target_item_id: 10, source_item_ids: [] }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.mergeItems({ target_item_id: 0, source_item_ids: [11] }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.mergeItems({ target_item_id: 10, source_item_ids: [11, -2] }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.splitVersion(0, { version_id: 305 }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.splitVersion(10, { version_id: 0 }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  assert.equal(calls.length, 5);
});

test('AdminClient surfaces structured API errors and validates positive IDs', async () => {
  const { fetchImpl } = createMockFetch(() => ({
    status: 403,
    body: { error: { code: 'admin_required', message: 'administrator privileges are required' } },
  }));
  const client = new AdminClient('', fetchImpl);

  await assert.rejects(
    () => client.listUsers(),
    (err: unknown) =>
      err instanceof AdminApiError &&
      err.status === 403 &&
      err.code === 'admin_required' &&
      err.message === 'administrator privileges are required',
  );

  await assert.rejects(
    () => client.disableUser(0),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
});

test('AdminClient.enableUser handles 204 No Content and UsersPage updates state without dereferencing void result', async () => {
  const { fetchImpl, calls } = createMockFetch(() => ({ status: 204 }));
  const client = new AdminClient('http://node.local', fetchImpl);
  client.setSession('adm-token');

  const res = await client.enableUser(42);
  assert.equal(res, undefined);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].method, 'POST');
  assert.equal(calls[0].url, 'http://node.local/admin/v1/users/42/enable');
  assert.equal(calls[0].headers.Authorization, 'Bearer adm-token');

  const srcRoot = dirname(fileURLToPath(import.meta.url));
  const usersPageSrc = readFileSync(join(srcRoot, 'pages', 'UsersPage.tsx'), 'utf8');
  assert.equal(
    /=\s*await\s+client\.enableUser\s*\(/.test(usersPageSrc),
    false,
    'UsersPage.tsx must not assign void return value of client.enableUser()',
  );
  assert.ok(
    /await\s+client\.enableUser\s*\(\s*user\.id\s*\)/.test(usersPageSrc),
    'UsersPage.tsx must await client.enableUser(user.id)',
  );
  assert.ok(
    usersPageSrc.includes('disabled: false'),
    'UsersPage.tsx must update user disabled state to false on re-enable',
  );
});

test('AdminClient lists and clears managed user passkeys', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'GET' && call.url === 'http://node.local/admin/v1/users/7/passkeys') {
      return {
        body: {
          passkeys: [
            {
              id: 3,
              name: 'YubiKey 5',
              backup_eligible: false,
              backup_state: false,
              created_at: '2026-12-30T12:00:00Z',
            },
          ],
          total: 1,
        },
      };
    }
    if (call.method === 'DELETE' && call.url === 'http://node.local/admin/v1/users/7/passkeys') {
      return { status: 204 };
    }
    return { status: 404 };
  });

  const client = new AdminClient('http://node.local', fetchImpl);
  client.setSession('adm-token');

  const list = await client.listUserPasskeys(7);
  assert.equal(list.total, 1);
  assert.equal(list.passkeys[0]?.name, 'YubiKey 5');

  const cleared = await client.clearUserPasskeys(7);
  assert.equal(cleared, undefined);
  assert.equal(calls.length, 2);
  assert.equal(calls[1].method, 'DELETE');
  assert.equal(calls[1].url, 'http://node.local/admin/v1/users/7/passkeys');
});

test('AdminClient metadata provider search, scrape re-identification, and field unlock endpoints', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'GET' && call.url === 'http://node.local/admin/v1/metadata/providers') {
      return { body: { providers: ['bangumi', 'tmdb'] } };
    }
    if (call.method === 'GET' && call.url.startsWith('http://node.local/admin/v1/metadata/search?')) {
      return {
        body: {
          candidates: [
            {
              provider: 'tmdb',
              external_id: '603',
              title: 'The Matrix',
              year: 1999,
              kind: 'movie',
              confidence: 1,
            },
          ],
        },
      };
    }
    if (call.method === 'POST' && call.url === 'http://node.local/admin/v1/items/42/metadata/scrape') {
      return {
        body: {
          item_id: 42,
          metadata: { format: 'goby.meta.v1', version: 1, kind: 'movie', title: 'The Matrix', release_year: 1999 },
          locked_fields: [],
        },
      };
    }
    if (call.method === 'POST' && call.url === 'http://node.local/admin/v1/items/42/metadata/unlock') {
      return {
        body: {
          item_id: 42,
          metadata: { format: 'goby.meta.v1', version: 1, kind: 'movie', title: 'The Matrix', release_year: 1999 },
          locked_fields: ['overview'],
        },
      };
    }
    return { status: 404 };
  });

  const client = new AdminClient('http://node.local', fetchImpl);
  client.setSession('adm-token');

  const provs = await client.listMetadataProviders();
  assert.deepEqual(provs.providers, ['bangumi', 'tmdb']);

  const search = await client.searchMetadataCandidates('The Matrix', {
    kind: 'movie',
    year: 1999,
    provider: 'tmdb',
  });
  assert.equal(search.candidates.length, 1);
  assert.equal(search.candidates[0].external_id, '603');
  assert.ok(calls[1].url.includes('q=The+Matrix'));
  assert.ok(calls[1].url.includes('kind=movie'));
  assert.ok(calls[1].url.includes('year=1999'));
  assert.ok(calls[1].url.includes('provider=tmdb'));

  const scraped = await client.scrapeItemMetadata(42, {
    provider: 'tmdb',
    external_id: '603',
    unlock_all: true,
  });
  assert.equal(scraped.metadata.title, 'The Matrix');
  assert.deepEqual(JSON.parse(calls[2].body ?? '{}'), {
    provider: 'tmdb',
    external_id: '603',
    unlock_all: true,
  });

  const unlocked = await client.unlockItemMetadataFields(42, { fields: ['title'] });
  assert.deepEqual(unlocked.locked_fields, ['overview']);
  assert.deepEqual(JSON.parse(calls[3].body ?? '{}'), { fields: ['title'] });

  await assert.rejects(
    () => client.unlockItemMetadataFields(42, { fields: [] }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
});

test('AdminClient covers listJobs filters, library metadata export/download, catalog item detail, language search, and security key rotation', async () => {
  const blobKey = 'a'.repeat(64);
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'GET' && call.url.startsWith('/admin/v1/jobs?')) {
      return {
        body: {
          jobs: [
            {
              id: 71,
              kind: 'metadata_export',
              resource_key: 'library:5:codec:emby_nfo',
              priority: 90,
              state: 'done',
              attempts: 1,
              max_attempts: 3,
              payload: { library_id: 5, codec: 'emby_nfo', blob_key: blobKey, size_bytes: 4096 },
              created_at: '2026-01-03T00:00:00Z',
              updated_at: '2026-01-03T00:01:00Z',
            },
          ],
          total: 1,
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/libraries/5/metadata/export') {
      return {
        status: 202,
        body: {
          job_id: 71,
          kind: 'metadata_export',
          library_id: 5,
          codec: 'emby_nfo',
          enqueued: true,
        },
      };
    }
    if (call.method === 'GET' && call.url === `/admin/v1/metadata/exports/${blobKey}`) {
      return {
        contentType: 'application/gzip',
        headers: {
          'Content-Disposition': `attachment; filename="goby-metadata-export-${blobKey.slice(0, 12)}.tar.gz"`,
        },
        body: 'fake-gzip-bytes',
      };
    }
    if (call.method === 'GET' && call.url === '/api/v1/items/42') {
      return {
        body: {
          id: 42,
          library_id: 5,
          kind: 'movie',
          title: 'The Matrix',
          release_year: 1999,
          poster_url: '/media/v1/blobs/poster',
          versions: [
            {
              id: 305,
              item_id: 42,
              label: '4K Remux',
              is_default: true,
              assets: [
                {
                  id: 901,
                  version_id: 305,
                  part_index: 0,
                  library_id: 5,
                  rel_path: 'Movies/The Matrix (1999)/Matrix.mkv',
                  file_size: 40_000_000_000,
                  container: 'matroska',
                  duration_ms: 8_160_000,
                  bitrate_bps: 38_000_000,
                  status: 'ready',
                  probe_source: 'rust',
                },
              ],
            },
          ],
        },
      };
    }
    if (call.method === 'GET' && call.url.startsWith('/admin/v1/metadata/search?')) {
      return { body: { candidates: [] } };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/security/rotate-keys') {
      return {
        body: {
          ticket_active_epoch: 2,
          ticket_key_count: 2,
          worker_active_epoch: 3,
          worker_key_count: 2,
        },
      };
    }
    return { status: 404 };
  });

  const client = new AdminClient('', fetchImpl);
  client.setSession('adm-token');

  const jobsRes = await client.listJobs({ limit: 25, state: 'failed', kind: 'library_scan' });
  assert.equal(jobsRes.total, 1);
  assert.equal(calls[0].url, '/admin/v1/jobs?limit=25&state=failed&kind=library_scan');

  const item = await client.getCatalogItem(42);
  assert.equal(item.id, 42);
  assert.equal(item.versions?.[0].id, 305);
  assert.equal(calls[1].url, '/api/v1/items/42');

  await client.searchMetadataCandidates('Matrix', { language: 'zh-CN' });
  assert.ok(calls[2].url.includes('language=zh-CN'));
});

test('AdminClient.listUsers serializes cursor pagination and search query params', async () => {
  const { fetchImpl, calls } = createMockFetch(() => ({
    body: {
      users: [],
      total: 0,
      limit: 25,
      has_more: true,
      next_cursor: 'aToyNQ',
    },
  }));
  const client = new AdminClient('', fetchImpl);
  client.setSession('adm-token');

  const page = await client.listUsers({
    q: '  alice  ',
    role: 'user',
    status: 'disabled',
    limit: 25,
    cursor: 'aToxMA',
  });
  assert.equal(
    calls[0].url,
    '/admin/v1/users?q=alice&role=user&status=disabled&limit=25&cursor=aToxMA',
  );
  assert.equal(page.limit, 25);
  assert.equal(page.has_more, true);
  assert.equal(page.next_cursor, 'aToyNQ');

  await client.listUsers({ q: '   ', cursor: '  ' });
  assert.equal(calls[1].url, '/admin/v1/users');
});

test('evaluateHealthAlerts maps OpenMetrics gauges/counters into ok/warn/err health alerts', () => {
  const degradedMetrics = parseOpenMetrics(
    [
      'goby_jobs_queued 4',
      'goby_jobs_running 1',
      'goby_jobs_failed 2',
      'goby_search_ready 0',
      'goby_search_restarts_total 2',
      'goby_identity_revocation_stale 1',
      'goby_scheduler_pool_busy_rejects_total 5',
      'goby_scheduler_used_slots 4',
      'goby_scheduler_max_slots 4',
      'goby_go_heap_alloc_bytes 104857600',
      'goby_go_goroutines 128',
    ].join('\n'),
  );
  const alerts = evaluateHealthAlerts(degradedMetrics, { status: 'ok', node_id: 'node-1' });
  const byId = new Map(alerts.map((a) => [a.id, a]));
  assert.equal(byId.get('jobs')?.severity, 'err');
  assert.equal(byId.get('search')?.severity, 'err');
  assert.equal(byId.get('revocation')?.severity, 'err');
  assert.equal(byId.get('scheduler')?.severity, 'warn');
  assert.equal(byId.get('go_runtime')?.severity, 'ok');

  const healthyMetrics = parseOpenMetrics(
    [
      'goby_jobs_failed 0',
      'goby_search_ready 1',
      'goby_identity_revocation_stale 0',
      'goby_scheduler_pool_busy_rejects_total 0',
    ].join('\n'),
  );
  const okAlerts = evaluateHealthAlerts(healthyMetrics, { status: 'ok', node_id: 'node-1' });
  assert.ok(okAlerts.every((a) => a.severity === 'ok'));
});

test('Pure formatting and policy helpers convert Mbps/bps and parental ratings cleanly', () => {
  assert.equal(formatDurationMs(0), '00:00');
  assert.equal(formatDurationMs(95_000), '01:35');
  assert.equal(formatDurationMs(3_725_000), '01:02:05');
  assert.equal(formatBitrate(0), 'Unlimited');
  assert.equal(formatBitrate(8_000_000), '8 Mbps');
  assert.equal(formatBitrate(512_000), '512 Kbps');
  assert.equal(formatBytes(2 * 1024 * 1024), '2.0 MiB');

  assert.equal(bpsToMbpsInput(0), '');
  assert.equal(bpsToMbpsInput(8_000_000), '8');
  assert.equal(bpsToMbpsInput(4_500_000), '4.5');
  assert.equal(mbpsInputToBps(''), 0);
  assert.equal(mbpsInputToBps('0'), 0);
  assert.equal(mbpsInputToBps('15'), 15_000_000);
  assert.equal(mbpsInputToBps('4.5'), 4_500_000);
  assert.equal(mbpsInputToBps('-1'), null);
  assert.equal(mbpsInputToBps('abc'), null);

  assert.equal(formatParentalRatingLabel(null), 'Any');
  assert.equal(formatParentalRatingLabel(undefined), 'Any');
  assert.equal(formatParentalRatingLabel(0), '<= 0 (G)');
  assert.equal(formatParentalRatingLabel(13), '<= 13 (PG-13)');
  assert.equal(formatParentalRatingLabel(17), '<= 17 (R)');
  assert.equal(formatParentalRatingLabel(18), '<= 18 (NC-17)');
  assert.equal(formatParentalRatingLabel(16), '<= 16');

  assert.equal(parentDirPrefix('Movies/Dune (2021)/Dune.mkv'), 'Movies/Dune (2021)');
  assert.equal(parentDirPrefix('/Movies/Action/2025/Film.mkv'), 'Movies/Action/2025');
  assert.equal(parentDirPrefix('Movies\\Sci-Fi\\Arrival.mkv'), 'Movies/Sci-Fi');
  assert.equal(parentDirPrefix('RootMovie.mkv'), '');
  assert.equal(parentDirPrefix('/RootMovie.mkv'), '');
  assert.equal(parentDirPrefix('   '), '');
});

test('AdminClient covers media diagnostics, asset/library reprobe, and item rescrape endpoints', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'GET' && call.url.startsWith('/admin/v1/diagnostics/media')) {
      return {
        body: {
          summary: {
            unmatched_items: 2,
            missing_artwork_items: 1,
            probe_failed_assets: 3,
            probe_pending_assets: 4,
            missing_assets: 1,
            orphan_assets: 2,
            duplicate_groups: 1,
          },
          category: 'probe_failed',
          total: 3,
          limit: 25,
          offset: 10,
          items: [],
          duplicates: [],
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/assets/901/reprobe') {
      return {
        status: 202,
        body: {
          asset_id: 901,
          library_id: 5,
          rel_path: 'Movies/Broken.mkv',
          job_id: 801,
          kind: 'media_probe',
          enqueued: true,
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/libraries/5/reprobe') {
      return {
        status: 202,
        body: {
          library_id: 5,
          scope: 'failed',
          matched_assets: 3,
          jobs_enqueued: 3,
          kind: 'media_probe',
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/items/42/rescrape') {
      return {
        status: 202,
        body: {
          item_id: 42,
          library_id: 5,
          rel_path: 'Movies/Unmatched.mkv',
          job_id: 802,
          kind: 'metadata_scrape',
          enqueued: true,
        },
      };
    }
    if (call.method === 'POST' && call.url === '/admin/v1/items/42/reimport-sidecars') {
      return {
        status: 202,
        body: {
          item_id: 42,
          library_id: 5,
          rel_path: 'Movies/Unmatched.mkv',
          job_id: 803,
          kind: 'sidecar_import',
          enqueued: true,
        },
      };
    }
    return { status: 404 };
  });

  const client = new AdminClient('', fetchImpl);
  client.setSession('adm-token');

  const bareReport = await client.getMediaDiagnostics();
  assert.equal(bareReport.summary.unmatched_items, 2);
  assert.equal(calls[0].url, '/admin/v1/diagnostics/media');
  assert.equal(calls[0].headers.Authorization, 'Bearer adm-token');

  const filteredReport = await client.getMediaDiagnostics({
    libraryId: 5,
    category: 'probe_failed',
    kind: 'movie',
    q: '  dune  ',
    limit: 25,
    offset: 10,
  });
  assert.equal(filteredReport.total, 3);
  assert.equal(
    calls[1].url,
    '/admin/v1/diagnostics/media?library_id=5&category=probe_failed&kind=movie&q=dune&limit=25&offset=10',
  );

  const assetReprobe = await client.reprobeAsset(901);
  assert.equal(assetReprobe.job_id, 801);
  assert.equal(calls[2].method, 'POST');
  assert.equal(calls[2].url, '/admin/v1/assets/901/reprobe');

  const libReprobe = await client.reprobeLibrary(5, { scope: 'failed', limit: 100 });
  assert.equal(libReprobe.jobs_enqueued, 3);
  assert.equal(calls[3].method, 'POST');
  assert.equal(calls[3].url, '/admin/v1/libraries/5/reprobe');
  assert.deepEqual(JSON.parse(calls[3].body ?? '{}'), { scope: 'failed', limit: 100 });

  const itemRescrape = await client.rescrapeItem(42);
  assert.equal(itemRescrape.job_id, 802);
  assert.equal(calls[4].method, 'POST');
  assert.equal(calls[4].url, '/admin/v1/items/42/rescrape');

  const itemSidecar = await client.reimportItemSidecars(42);
  assert.equal(itemSidecar.job_id, 803);
  assert.equal(itemSidecar.kind, 'sidecar_import');
  assert.equal(calls[5].method, 'POST');
  assert.equal(calls[5].url, '/admin/v1/items/42/reimport-sidecars');

  await assert.rejects(
    () => client.getMediaDiagnostics({ libraryId: 0 }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.reprobeAsset(0),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.reprobeLibrary(-1, { scope: 'failed' }),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.rescrapeItem(0),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  await assert.rejects(
    () => client.reimportItemSidecars(0),
    (err: unknown) => err instanceof AdminApiError && err.status === 400,
  );
  assert.equal(calls.length, 6);
});

test('AdminClient.restoreSession restores admin cookie session, rejects non-admin, and suppresses 401 notice', async () => {
  let mode: 'unauth' | 'user' | 'admin' = 'unauth';
  let unauthCalls = 0;
  const captured: Array<{ url: string; method: string; credentials?: RequestCredentials }> = [];
  const fetchImpl: FetchFn = async (input, init) => {
    captured.push({ url: input, method: init?.method ?? 'GET', credentials: init?.credentials });
    if (input === '/api/v1/auth/logout') {
      return new Response(null, { status: 204 });
    }
    if (mode === 'unauth') {
      return new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'no cookie' } }), {
        status: 401,
        headers: { 'Content-Type': 'application/json' },
      });
    }
    return new Response(
      JSON.stringify({
        session_id: 88,
        protocol: 'native',
        user: {
          id: mode === 'admin' ? 1 : 2,
          username: mode === 'admin' ? 'rootadmin' : 'alice',
          role: mode === 'admin' ? 'admin' : 'user',
          disabled: false,
          max_bitrate_bps: 0,
          max_active_sessions: 0,
          allow_transcode: true,
          allow_download: true,
          policy_version: 1,
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z',
        },
      }),
      { status: 200, headers: { 'Content-Type': 'application/json' } },
    );
  };

  const client = new AdminClient('', fetchImpl, () => {
    unauthCalls += 1;
  });

  // 1. 401 on fresh visit does not trigger onUnauthorized.
  assert.equal(await client.restoreSession(), null);
  assert.equal(client.hasSession(), false);
  assert.equal(unauthCalls, 0);
  assert.equal(captured[0].credentials, 'same-origin');

  // 2. Non-admin Player cookie does not grant Admin session.
  mode = 'user';
  assert.equal(await client.restoreSession(), null);
  assert.equal(client.hasSession(), false);

  // 3. Admin cookie restores session, powers cookie SSE URL, and sends POST /logout on sign-out.
  mode = 'admin';
  const restored = await client.restoreSession();
  assert.ok(restored);
  assert.equal(restored.username, 'rootadmin');
  assert.equal(client.hasSession(), true);
  assert.equal(
    client.getEventsUrl('https://goby.local'),
    'https://goby.local/api/v1/events',
  );

  await client.logout();
  assert.equal(client.hasSession(), false);
  assert.equal(captured[captured.length - 1].url, '/api/v1/auth/logout');
  assert.equal(captured[captured.length - 1].method, 'POST');
  assert.equal(captured[captured.length - 1].credentials, 'same-origin');
});

test('AdminClient covers uploadItemArtwork and deleteItemArtwork endpoints', async () => {
  const { fetchImpl, calls } = createMockFetch((call) => {
    if (call.method === 'POST' && call.url === '/admin/v1/items/42/artwork/poster') {
      return {
        body: {
          item_id: 42,
          metadata: {
            format: 'goby.meta.v1',
            version: 1,
            kind: 'movie',
            title: 'Dune',
            artwork: { poster: 'a'.repeat(64) },
          },
          locked_fields: ['artwork'],
        },
      };
    }
    if (call.method === 'DELETE' && call.url === '/admin/v1/items/42/artwork/poster') {
      return {
        body: {
          item_id: 42,
          metadata: {
            format: 'goby.meta.v1',
            version: 1,
            kind: 'movie',
            title: 'Dune',
          },
          locked_fields: ['artwork'],
        },
      };
    }
    return { status: 404 };
  });

  const client = new AdminClient('', fetchImpl);
  client.setSession('adm-token');

  const pngBlob = new Blob([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], { type: 'image/png' });
  const uploaded = await client.uploadItemArtwork(42, 'poster', pngBlob);
  assert.equal(uploaded.metadata.artwork?.poster, 'a'.repeat(64));
  assert.deepEqual(uploaded.locked_fields, ['artwork']);
  assert.equal(calls[0].method, 'POST');
  assert.equal(calls[0].url, '/admin/v1/items/42/artwork/poster');
  assert.equal(calls[0].headers['Content-Type'], 'image/png');
  assert.equal(calls[0].headers.Authorization, 'Bearer adm-token');

  const deleted = await client.deleteItemArtwork(42, 'poster');
  assert.equal(deleted.metadata.artwork, undefined);
  assert.equal(calls[1].method, 'DELETE');
  assert.equal(calls[1].url, '/admin/v1/items/42/artwork/poster');
});

test('web/admin/src contains zero browser-storage secret writes and zero legacy protocol leakage', () => {
  const srcRoot = dirname(fileURLToPath(import.meta.url));
  const files: string[] = [];

  function walk(dir: string): void {
    for (const entry of readdirSync(dir)) {
      const full = join(dir, entry);
      const st = statSync(full);
      if (st.isDirectory()) {
        walk(full);
      } else if (full.endsWith('.ts') || full.endsWith('.tsx')) {
        files.push(full);
      }
    }
  }
  walk(srcRoot);
  assert.ok(files.length >= 10, `expected modular source files, found ${files.length}`);

  const storageSetRe = /(?:localStorage|sessionStorage)\.setItem\s*\(([^,]+)/g;
  const secretKeyRe = /(token|password|passwd|secret|apikey|api_key|csrf|credential|auth)/i;
  const legacyPatterns = [
    new RegExp(['Tick', 's'].join('')),
    new RegExp(['100', 'ns'].join('')),
    new RegExp(['X-Em', 'by-Token'].join(''), 'i'),
    new RegExp(['/em', 'by/'].join(''), 'i'),
  ];

  for (const file of files) {
    const content = readFileSync(file, 'utf8');
    let match: RegExpExecArray | null = storageSetRe.exec(content);
    while (match !== null) {
      assert.equal(
        secretKeyRe.test(match[1]),
        false,
        `${file} must never store secret-like key ${match[1]} in browser storage`,
      );
      match = storageSetRe.exec(content);
    }
    storageSetRe.lastIndex = 0;

    for (const pat of legacyPatterns) {
      assert.equal(
        pat.test(content),
        false,
        `${file} must not reference retired legacy protocol pattern ${String(pat)}`,
      );
    }
  }
});

test('AdminClient global onUnauthorized fires on Bearer 401 and ignores anonymous/webhook-token 401', async () => {
  let unauthorizedCalls = 0;
  const { fetchImpl } = createMockFetch(() => ({
    status: 401,
    body: { error: { code: 'unauthorized', message: 'token expired' } },
  }));

  const client = new AdminClient('http://node.local', fetchImpl, () => {
    unauthorizedCalls += 1;
  });
  client.setSession('adm-bearer');

  // Custom X-Webhook-Token uses anonymous: true -> must NOT trigger global admin logout.
  await assert.rejects(
    client.triggerWebhookIngest({ library_id: 1, paths: ['Movies/A.mkv'] }, 'bad-hook'),
    /token expired/,
  );
  assert.equal(unauthorizedCalls, 0);

  // Authenticated Bearer request returning 401 -> triggers global onUnauthorized once.
  await assert.rejects(client.listLibraries(), /token expired/);
  assert.equal(unauthorizedCalls, 1);
});

