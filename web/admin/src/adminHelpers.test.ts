import assert from 'node:assert/strict';
import test from 'node:test';
import { AdminApiError, AdminClient } from './api/adminClient.ts';
import type {
  FetchFn,
  JobSummary,
  LibrarySummary,
  MediaDiagnosticsSummary,
} from './api/adminClient.ts';
import {
  buildOverviewPendingItems,
  buildUserPolicyUpdateRequest,
  classifyWebhookIngestError,
  deriveRecentLibraryScans,
  enqueueAllLibraryScans,
  formatJobKindLabel,
  formatJobStateLabel,
  formatLibraryKindLabel,
  formatScanAllSummaryZh,
  parseExternalIdsStrict,
  pickPrimaryDiagnosticsCategory,
} from './lib/adminHelpers.ts';
import { formatCountZh, formatRelativeTimeZh } from './lib/format.ts';

test('parseExternalIdsStrict accepts valid key=value lines and rejects malformed lines inline', () => {
  const empty = parseExternalIdsStrict('   \n\n  ');
  assert.equal(empty.value, undefined);
  assert.deepEqual(empty.errors, []);

  const valid = parseExternalIdsStrict('tmdb=603\n  imdb = tt0133093  \ncustom=a=b\n');
  assert.deepEqual(valid.errors, []);
  assert.deepEqual(valid.value, {
    tmdb: '603',
    imdb: 'tt0133093',
    custom: 'a=b',
  });

  const malformed = parseExternalIdsStrict('tmdb=603\ntt0133093\n=missingkey\nemptyval=\n');
  assert.equal(malformed.errors.length, 3);
  assert.match(malformed.errors[0], /第 2 行.*=/);
  assert.match(malformed.errors[1], /第 3 行.*左侧/);
  assert.match(malformed.errors[2], /第 4 行.*右侧/);
});

test('buildUserPolicyUpdateRequest automatically sets clear_max_parental and guards restricted library mode', () => {
  const baseValues = {
    role: 'user' as const,
    maxBitrateMbps: '8',
    maxActiveSessions: '2',
    allowTranscode: true,
    allowDownload: false,
    maxParentalRating: '',
    blockedTags: 'gore, spoiler',
    libraryAccessMode: 'all' as const,
    allowedLibraryIds: [] as number[],
  };

  // Clearing a previously set non-null rating sends clear_max_parental=true.
  const clearedFrom13 = buildUserPolicyUpdateRequest(13, baseValues);
  assert.equal(clearedFrom13.ok, true);
  if (clearedFrom13.ok) {
    assert.equal(clearedFrom13.request.clear_max_parental, true);
    assert.equal(clearedFrom13.request.max_parental_rating, undefined);
    assert.deepEqual(clearedFrom13.request.allowed_libraries, []);
  }

  // Clearing rating=0 (G) must ALSO send clear_max_parental=true (0 is non-null).
  const clearedFromZero = buildUserPolicyUpdateRequest(0, baseValues);
  assert.equal(clearedFromZero.ok, true);
  if (clearedFromZero.ok) {
    assert.equal(clearedFromZero.request.clear_max_parental, true);
    assert.equal(clearedFromZero.request.max_parental_rating, undefined);
  }

  // Leaving blank when user already had no parental rating omits clear_max_parental.
  const stayedUnlimited = buildUserPolicyUpdateRequest(null, baseValues);
  assert.equal(stayedUnlimited.ok, true);
  if (stayedUnlimited.ok) {
    assert.equal(stayedUnlimited.request.clear_max_parental, undefined);
    assert.equal(stayedUnlimited.request.max_parental_rating, undefined);
  }

  // Setting an explicit rating sends max_parental_rating and omits clear_max_parental.
  const updatedRating = buildUserPolicyUpdateRequest(13, {
    ...baseValues,
    maxParentalRating: '17',
    libraryAccessMode: 'restricted',
    allowedLibraryIds: [3, 1],
  });
  assert.equal(updatedRating.ok, true);
  if (updatedRating.ok) {
    assert.equal(updatedRating.request.max_parental_rating, 17);
    assert.equal(updatedRating.request.clear_max_parental, undefined);
    assert.deepEqual(updatedRating.request.allowed_libraries, [1, 3]);
  }

  // Restricted library mode with zero libraries selected is rejected (no silent escalation to All).
  const emptyRestricted = buildUserPolicyUpdateRequest(null, {
    ...baseValues,
    libraryAccessMode: 'restricted',
    allowedLibraryIds: [],
  });
  assert.equal(emptyRestricted.ok, false);
  if (!emptyRestricted.ok) {
    assert.match(emptyRestricted.error, /至少选择一个媒体库/);
  }
});

test('classifyWebhookIngestError preserves admin session when custom X-Webhook-Token gets HTTP 401', async () => {
  let capturedHeaders: Record<string, string> = {};
  const mockFetch: FetchFn = async (_url, init) => {
    capturedHeaders = (init?.headers as Record<string, string>) ?? {};
    return new Response(
      JSON.stringify({ error: { code: 'unauthorized', message: 'invalid webhook token' } }),
      { status: 401, headers: { 'Content-Type': 'application/json' } },
    );
  };

  const client = new AdminClient('http://node.local', mockFetch);
  client.setSession('active-admin-bearer');

  // 1. Custom X-Webhook-Token rejected with 401 => must NOT log out admin session.
  let thrownCustom: unknown;
  try {
    await client.triggerWebhookIngest({ library_id: 1, paths: ['Movies/Dune.mkv'] }, 'bad-hook-token');
  } catch (err) {
    thrownCustom = err;
  }
  assert.ok(thrownCustom instanceof AdminApiError && thrownCustom.status === 401);
  assert.equal(capturedHeaders['X-Webhook-Token'], 'bad-hook-token');
  assert.equal(capturedHeaders.Authorization, undefined);
  assert.equal(client.hasSession(), true);

  const customClassification = classifyWebhookIngestError(thrownCustom, 'bad-hook-token');
  assert.equal(customClassification.shouldLogout, false);
  assert.match(customClassification.message, /401/);

  // 2. No custom webhook token (admin Bearer session used) + 401 => SHOULD trigger logout.
  let thrownBearer: unknown;
  try {
    await client.triggerWebhookIngest({ library_id: 1, paths: ['Movies/Dune.mkv'] }, undefined);
  } catch (err) {
    thrownBearer = err;
  }
  assert.ok(thrownBearer instanceof AdminApiError && thrownBearer.status === 401);
  assert.equal(capturedHeaders.Authorization, 'Bearer active-admin-bearer');
  assert.equal(capturedHeaders['X-Webhook-Token'], undefined);

  const bearerClassification = classifyWebhookIngestError(thrownBearer, '   ');
  assert.equal(bearerClassification.shouldLogout, true);

  // 3. Non-401 error never triggers logout.
  const serverErr = classifyWebhookIngestError(
    new AdminApiError(500, 'internal', 'scan queue unavailable'),
    '',
  );
  assert.equal(serverErr.shouldLogout, false);
  assert.equal(serverErr.message, 'scan queue unavailable');
});

test('pickPrimaryDiagnosticsCategory prioritizes probe_failed -> missing_files -> unmatched -> remaining', () => {
  const base: MediaDiagnosticsSummary = {
    unmatched_items: 0,
    missing_artwork_items: 0,
    probe_failed_assets: 0,
    probe_pending_assets: 0,
    missing_assets: 0,
    orphan_assets: 0,
    duplicate_groups: 0,
  };

  assert.equal(pickPrimaryDiagnosticsCategory(null), 'unmatched');
  assert.equal(pickPrimaryDiagnosticsCategory(base), 'unmatched');
  assert.equal(
    pickPrimaryDiagnosticsCategory({
      ...base,
      unmatched_items: 4,
      missing_assets: 2,
      probe_failed_assets: 1,
    }),
    'probe_failed',
  );
  assert.equal(
    pickPrimaryDiagnosticsCategory({
      ...base,
      unmatched_items: 4,
      missing_assets: 2,
    }),
    'missing_files',
  );
  assert.equal(
    pickPrimaryDiagnosticsCategory({
      ...base,
      unmatched_items: 3,
      missing_artwork_items: 5,
    }),
    'unmatched',
  );
  assert.equal(
    pickPrimaryDiagnosticsCategory({
      ...base,
      missing_artwork_items: 5,
      duplicate_groups: 2,
    }),
    'missing_artwork',
  );
  assert.equal(
    pickPrimaryDiagnosticsCategory({
      ...base,
      probe_pending_assets: 2,
      duplicate_groups: 2,
    }),
    'probe_pending',
  );
  assert.equal(
    pickPrimaryDiagnosticsCategory({
      ...base,
      duplicate_groups: 2,
    }),
    'duplicates',
  );
});

test('buildOverviewPendingItems prioritizes error findings before warnings and handles clean state', () => {
  const zeroDiag: MediaDiagnosticsSummary = {
    unmatched_items: 0,
    missing_artwork_items: 0,
    probe_failed_assets: 0,
    probe_pending_assets: 0,
    missing_assets: 0,
    orphan_assets: 0,
    duplicate_groups: 0,
  };

  assert.deepEqual(
    buildOverviewPendingItems({
      health: { status: 'ok', node_id: 'node-1' },
      diagnostics: zeroDiag,
      failedJobs: [],
    }),
    [],
  );

  const failedJob: JobSummary = {
    id: 91,
    kind: 'library_scan',
    resource_key: 'library:2',
    priority: 50,
    state: 'failed',
    attempts: 3,
    max_attempts: 3,
    last_error: 'permission denied',
    created_at: '2026-12-20T08:00:00Z',
    updated_at: '2026-12-20T08:05:00Z',
  };

  const pending = buildOverviewPendingItems({
    health: { status: 'ok', node_id: 'node-1' },
    diagnostics: {
      ...zeroDiag,
      missing_assets: 3,
      probe_failed_assets: 2,
      unmatched_items: 7,
      duplicate_groups: 1,
    },
    failedJobs: [failedJob],
  });

  assert.deepEqual(
    pending.map((p) => p.id),
    [
      'pending:missing_files',
      'pending:probe_failed',
      'pending:failed_jobs',
      'pending:unmatched',
      'pending:duplicates',
    ],
  );
  assert.equal(pending[0].severity, 'err');
  assert.equal(pending[1].severity, 'err');
  assert.equal(pending[2].severity, 'warn');
  assert.match(pending[2].description, /permission denied/);
});

test('deriveRecentLibraryScans picks latest library_scan job per library and caps at limit', () => {
  const libraries: LibrarySummary[] = [
    { id: 1, name: '电影', kind: 'movie', storage_uri: '/media/movies', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 120 },
    { id: 2, name: '剧集', kind: 'tv', storage_uri: '/media/tv', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 45 },
    { id: 3, name: '音乐', kind: 'music', storage_uri: '/media/music', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 300 },
  ];

  const jobs: JobSummary[] = [
    {
      id: 10,
      kind: 'library_scan',
      resource_key: 'library:1',
      priority: 50,
      state: 'done',
      attempts: 1,
      max_attempts: 3,
      created_at: '2026-12-20T08:00:00Z',
      updated_at: '2026-12-20T08:02:00Z',
    },
    {
      id: 11,
      kind: 'library_scan',
      resource_key: 'library:2',
      priority: 50,
      state: 'failed',
      attempts: 3,
      max_attempts: 3,
      last_error: '目录不可读',
      created_at: '2026-12-20T09:00:00Z',
      updated_at: '2026-12-20T09:01:00Z',
    },
    {
      id: 12,
      kind: 'metadata_scrape',
      resource_key: 'library:3',
      priority: 50,
      state: 'done',
      attempts: 1,
      max_attempts: 3,
      created_at: '2026-12-20T10:00:00Z',
      updated_at: '2026-12-20T10:01:00Z',
    },
  ];

  const scans = deriveRecentLibraryScans(libraries, jobs, 6);
  assert.equal(scans.length, 3);
  assert.equal(scans[0].library.id, 2);
  assert.equal(scans[0].stateBucket, 'failed');
  assert.equal(scans[0].statusLabel, '失败');
  assert.equal(scans[0].detail, '目录不可读');

  assert.equal(scans[1].library.id, 1);
  assert.equal(scans[1].stateBucket, 'done');
  assert.equal(scans[1].statusLabel, '已完成');

  assert.equal(scans[2].library.id, 3);
  assert.equal(scans[2].stateBucket, 'never');
  assert.equal(scans[2].statusLabel, '尚未扫描');
});

test('Chinese display formatters format kinds, states, scan summaries, and relative timestamps', () => {
  assert.equal(formatLibraryKindLabel('movie'), '电影');
  assert.equal(formatLibraryKindLabel('tv'), '剧集');
  assert.equal(formatJobKindLabel('library_scan'), '媒体库扫描');
  assert.equal(formatJobStateLabel('running'), '进行中');
  assert.equal(formatJobStateLabel('done'), '已完成');
  assert.equal(formatCountZh(12345), '12,345');

  const now = new Date(2026, 11, 20, 14, 30, 0).getTime();
  assert.equal(formatRelativeTimeZh(now - 20_000, now), '刚刚');
  assert.equal(formatRelativeTimeZh(now - 5 * 60_000, now), '5 分钟前');
  assert.equal(formatRelativeTimeZh(new Date(2026, 11, 20, 10, 5, 0).getTime(), now), '今天 10:05');
  assert.equal(formatRelativeTimeZh(new Date(2026, 11, 19, 21, 15, 0).getTime(), now), '昨天 21:15');
  assert.equal(formatRelativeTimeZh('', now), '—');

  assert.equal(formatScanAllSummaryZh(3, 0, 0).tone, 'ok');
  assert.equal(formatScanAllSummaryZh(2, 0, 1).tone, 'warn');
  assert.equal(formatScanAllSummaryZh(0, 0, 2).tone, 'err');
});

test('enqueueAllLibraryScans dispatches all library scan requests concurrently and tallies results', async () => {
  const libs: LibrarySummary[] = [
    { id: 1, name: 'Movies', kind: 'movie', storage_uri: '/movies', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 10 },
    { id: 2, name: 'Series', kind: 'tv', storage_uri: '/series', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 20 },
    { id: 3, name: 'Music', kind: 'music', storage_uri: '/music', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 30 },
  ];

  const started: number[] = [];
  const finished: Array<{ id: number; completed: number; total: number }> = [];
  const resolvers: Array<() => void> = [];
  let inFlight = 0;
  let maxInFlight = 0;

  const mockClient = {
    enqueueLibraryScan(libraryId: number) {
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      return new Promise<{ library_id: number; job_id: number; kind: string; enqueued: boolean }>(
        (resolve, reject) => {
          resolvers.push(() => {
            inFlight -= 1;
            if (libraryId === 1) {
              resolve({ library_id: 1, job_id: 101, kind: 'library_scan', enqueued: true });
            } else if (libraryId === 2) {
              resolve({ library_id: 2, job_id: 102, kind: 'library_scan', enqueued: false });
            } else {
              reject(new Error('offline'));
            }
          });
        },
      );
    },
  };

  const scanPromise = enqueueAllLibraryScans(mockClient, libs, {
    force: true,
    onLibraryStart: (lib) => started.push(lib.id),
    onLibraryFinish: (lib, completed, total) => finished.push({ id: lib.id, completed, total }),
  });

  // All 3 requests must be dispatched concurrently before any resolves.
  assert.deepEqual(started, [1, 2, 3]);
  assert.equal(maxInFlight, 3);

  for (const r of resolvers) r();
  const outcome = await scanPromise;

  assert.equal(outcome.enqueued, 1);
  assert.equal(outcome.deduplicated, 1);
  assert.equal(outcome.failed, 1);
  assert.equal(outcome.results.length, 2);
  assert.equal(finished.length, 3);
  assert.equal(finished[2]?.completed, 3);
  assert.equal(finished[2]?.total, 3);
});
