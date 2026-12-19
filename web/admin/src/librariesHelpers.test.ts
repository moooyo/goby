import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildWebhookEndpointSnippet,
  collectAvailableJobKinds,
  countJobsByState,
  extractJobLibraryId,
  formatJobKind,
  formatJobState,
  formatJobTimestamp,
  formatLibraryKind,
  formatLibraryScanToast,
  formatOrderingScheme,
  formatScanAllSummary,
  JOB_STATE_PILLS,
  jobStateBadgeClass,
  LIBRARY_KINDS,
  matchesJobStateFilter,
  normalizeJobStateFilter,
  parseWebhookPaths,
  STANDARD_JOB_KINDS,
  summarizeJobPayload,
  summarizeLatestLibraryJobs,
  summarizeLibraryJobStatuses,
} from './pages/libraries/librariesHelpers.ts';

test('formatLibraryKind and LIBRARY_KINDS map library kinds to Simplified Chinese', () => {
  assert.equal(formatLibraryKind('movie'), '电影');
  assert.equal(formatLibraryKind('tv'), '剧集');
  assert.equal(formatLibraryKind('music'), '音乐');
  assert.equal(formatLibraryKind('mixed'), '混合');
  assert.equal(formatLibraryKind('custom_kind'), 'custom_kind');
  assert.deepEqual(
    LIBRARY_KINDS.map((k) => k.label),
    ['电影', '剧集', '音乐', '混合'],
  );
  assert.equal(formatOrderingScheme('aired'), '播出顺序');
  assert.equal(formatOrderingScheme('dvd'), 'DVD 顺序');
  assert.equal(formatOrderingScheme('absolute'), '绝对集数');
  assert.equal(formatOrderingScheme('custom'), '自定义顺序');
  assert.equal(formatOrderingScheme(undefined), '');
});

test('formatJobKind and formatJobState map raw job enums to Simplified Chinese', () => {
  assert.equal(formatJobKind('scan'), '媒体库扫描');
  assert.equal(formatJobKind('library_scan'), '媒体库扫描');
  assert.equal(formatJobKind('probe'), '媒体探针');
  assert.equal(formatJobKind('probe_media'), '媒体探针');
  assert.equal(formatJobKind('metadata'), '元数据刮削');
  assert.equal(formatJobKind('metadata_scrape'), '元数据刮削');
  assert.equal(formatJobKind('trickplay'), '缩略图生成');
  assert.equal(formatJobKind('custom_worker'), 'custom_worker');

  assert.equal(formatJobState('running'), '进行中');
  assert.equal(formatJobState('queued'), '排队中');
  assert.equal(formatJobState('done'), '已完成');
  assert.equal(formatJobState('succeeded'), '已完成');
  assert.equal(formatJobState('failed'), '失败');
  assert.equal(formatJobState('cancelled'), '已取消');
  assert.equal(formatJobState('canceled'), '已取消');
});

test('jobStateBadgeClass maps job lifecycle states to badge classes', () => {
  assert.equal(jobStateBadgeClass('done'), 'badge-ok');
  assert.equal(jobStateBadgeClass('COMPLETED'), 'badge-ok');
  assert.equal(jobStateBadgeClass('succeeded'), 'badge-ok');
  assert.equal(jobStateBadgeClass('running'), 'badge-acc');
  assert.equal(jobStateBadgeClass('claimed'), 'badge-acc');
  assert.equal(jobStateBadgeClass('in_progress'), 'badge-acc');
  assert.equal(jobStateBadgeClass('failed'), 'badge-err');
  assert.equal(jobStateBadgeClass('dead'), 'badge-err');
  assert.equal(jobStateBadgeClass('error'), 'badge-err');
  assert.equal(jobStateBadgeClass('cancelled'), 'badge-neutral');
  assert.equal(jobStateBadgeClass('canceled'), 'badge-neutral');
  assert.equal(jobStateBadgeClass('queued'), 'badge-warn');
  assert.equal(jobStateBadgeClass('pending'), 'badge-warn');
});

test('normalizeJobStateFilter and matchesJobStateFilter merge running and queued into active', () => {
  assert.equal(normalizeJobStateFilter(undefined), '');
  assert.equal(normalizeJobStateFilter(''), '');
  assert.equal(normalizeJobStateFilter('running'), 'active');
  assert.equal(normalizeJobStateFilter('queued'), 'active');
  assert.equal(normalizeJobStateFilter('active'), 'active');
  assert.equal(normalizeJobStateFilter('done'), 'done');
  assert.equal(normalizeJobStateFilter('failed'), 'failed');
  assert.equal(normalizeJobStateFilter('cancelled'), 'cancelled');

  assert.equal(matchesJobStateFilter('running', 'active'), true);
  assert.equal(matchesJobStateFilter('queued', 'active'), true);
  assert.equal(matchesJobStateFilter('done', 'active'), false);
  assert.equal(matchesJobStateFilter('failed', 'failed'), true);
  assert.equal(matchesJobStateFilter('canceled', 'cancelled'), true);
  assert.equal(matchesJobStateFilter('done', ''), true);
});

test('formatJobTimestamp handles empty, invalid, and valid ISO strings', () => {
  assert.equal(formatJobTimestamp(''), '—');
  assert.equal(formatJobTimestamp('not-a-timestamp'), 'not-a-timestamp');
  const formatted = formatJobTimestamp('2026-05-01T12:34:56Z');
  assert.ok(formatted.length > 0 && formatted !== '—' && formatted !== '2026-05-01T12:34:56Z');
});

test('summarizeJobPayload formats library, prefix, force, codec, size, and truncated blob key', () => {
  assert.deepEqual(summarizeJobPayload(undefined), []);
  assert.deepEqual(
    summarizeJobPayload({
      library_id: 7,
      prefix: ' Action/2025 ',
      force: true,
      codec: 'emby_nfo',
      size_bytes: 2048,
      blob_key: 'abcdefghijklmnop',
    }),
    ['媒体库 #7', '子路径：Action/2025', '强制刷新', '格式：emby_nfo', '2.0 KiB', '对象：abcdefghijkl…'],
  );
  assert.deepEqual(
    summarizeJobPayload({
      library_id: 0,
      prefix: '   ',
      force: false,
      size_bytes: 0,
    }),
    [],
  );
});

test('collectAvailableJobKinds merges standard kinds with custom job kinds and sorts them', () => {
  const kinds = collectAvailableJobKinds([
    { kind: 'custom_worker' },
    { kind: 'library_scan' },
    { kind: '' },
  ]);
  for (const standardKind of STANDARD_JOB_KINDS) {
    assert.ok(kinds.includes(standardKind));
  }
  assert.ok(kinds.includes('custom_worker'));
  assert.ok(!kinds.includes(''));
  assert.deepEqual(kinds, [...kinds].sort());
});

test('parseWebhookPaths and buildWebhookEndpointSnippet normalize paths and render example payload', () => {
  assert.deepEqual(
    parseWebhookPaths('  Action/Dune.mkv \r\n\n Sci-Fi/Arrival \n  '),
    ['Action/Dune.mkv', 'Sci-Fi/Arrival'],
  );
  assert.deepEqual(parseWebhookPaths('  \n\r\n '), []);

  const snippet = buildWebhookEndpointSnippet('https://goby.local/admin/v1/webhooks/ingest', 42);
  assert.ok(snippet.includes('POST https://goby.local/admin/v1/webhooks/ingest'));
  assert.ok(snippet.includes('"library_id": 42'));
  assert.ok(snippet.includes('X-Webhook-Token: <GOBY_WEBHOOK_TOKEN>'));
});

test('extractJobLibraryId resolves library IDs from payload and resource_key formats', () => {
  assert.equal(extractJobLibraryId({ resource_key: 'library:7', payload: undefined }), 7);
  assert.equal(
    extractJobLibraryId({ resource_key: 'library:12:prefix:TV/Andor', payload: undefined }),
    12,
  );
  assert.equal(
    extractJobLibraryId({ resource_key: 'item:99', payload: { library_id: 5 } }),
    5,
  );
  assert.equal(
    extractJobLibraryId({ resource_key: 'item:99', payload: { library_id: '14' } }),
    14,
  );
  // Payload library_id takes precedence when valid.
  assert.equal(
    extractJobLibraryId({ resource_key: 'library:2', payload: { library_id: 9 } }),
    9,
  );
  // Falls back to resource_key when payload library_id is invalid/zero.
  assert.equal(
    extractJobLibraryId({ resource_key: 'library:3', payload: { library_id: 0 } }),
    3,
  );
  assert.equal(extractJobLibraryId({ resource_key: 'asset:42', payload: {} }), null);
  assert.equal(extractJobLibraryId({ resource_key: 'library:0', payload: {} }), null);
  assert.equal(extractJobLibraryId({ resource_key: '', payload: undefined }), null);
});

test('summarizeLibraryJobStatuses and summarizeLatestLibraryJobs aggregate per-library jobs', () => {
  const statuses = summarizeLibraryJobStatuses([
    { state: 'running', resource_key: 'library:1', payload: { library_id: 1 } },
    { state: 'queued', resource_key: 'library:1:prefix:Action', payload: undefined },
    { state: 'failed', resource_key: 'library:1:prefix:Drama', payload: { library_id: 1 } },
    { state: 'done', resource_key: 'library:1', payload: { library_id: 1 } },
    { state: 'queued', resource_key: 'library:2', payload: undefined },
    { state: 'done', resource_key: 'library:3', payload: { library_id: 3 } },
    { state: 'failed', resource_key: 'asset:88', payload: {} },
  ]);

  assert.equal(statuses[3], undefined);
  assert.deepEqual(statuses, {
    1: { running: 1, queued: 1, failed: 1 },
    2: { running: 0, queued: 1, failed: 0 },
  });

  const latest = summarizeLatestLibraryJobs([
    {
      id: 10,
      kind: 'library_scan',
      state: 'failed',
      updated_at: '2026-05-01T10:00:00Z',
      resource_key: 'library:1',
      payload: { library_id: 1 },
    },
    {
      id: 12,
      kind: 'library_scan',
      state: 'done',
      updated_at: '2026-05-01T11:00:00Z',
      resource_key: 'library:1',
      payload: { library_id: 1 },
    },
  ]);
  assert.equal(latest[1]?.id, 12);
  assert.equal(latest[1]?.state, 'done');
});

test('countJobsByState tallies job counts globally and with optional kind filter', () => {
  const sampleJobs = [
    { state: 'running' as const, kind: 'library_scan' },
    { state: 'queued' as const, kind: 'library_scan' },
    { state: 'failed' as const, kind: 'library_scan' },
    { state: 'done' as const, kind: 'library_scan' },
    { state: 'failed' as const, kind: 'metadata_scrape' },
    { state: 'done' as const, kind: 'metadata_scrape' },
  ];

  assert.deepEqual(countJobsByState(sampleJobs), {
    all: 6,
    active: 2,
    running: 1,
    queued: 1,
    done: 2,
    failed: 2,
    cancelled: 0,
  });

  assert.deepEqual(countJobsByState(sampleJobs, 'library_scan'), {
    all: 4,
    active: 2,
    running: 1,
    queued: 1,
    done: 1,
    failed: 1,
    cancelled: 0,
  });

  assert.deepEqual(countJobsByState(sampleJobs, 'metadata_scrape'), {
    all: 2,
    active: 0,
    running: 0,
    queued: 0,
    done: 1,
    failed: 1,
    cancelled: 0,
  });

  assert.deepEqual(
    JOB_STATE_PILLS.map((p) => p.label),
    ['全部', '进行中', '已完成', '失败', '已取消'],
  );
});

test('formatLibraryScanToast includes library name and scan scope in Simplified Chinese', () => {
  assert.equal(
    formatLibraryScanToast('电影', 15, true),
    '已受理扫描「电影」的请求（任务 #15）。',
  );
  assert.equal(
    formatLibraryScanToast('电影', 15, false),
    '「电影」已有扫描任务排队中（任务 #15）。',
  );
  assert.equal(
    formatLibraryScanToast('剧集', 22, true, 'Sci-Fi/2026'),
    '已受理扫描「剧集」子路径「Sci-Fi/2026」的请求（任务 #22）。',
  );
  assert.equal(
    formatLibraryScanToast('剧集', 22, false, 'Sci-Fi/2026'),
    '「剧集」子路径「Sci-Fi/2026」已有扫描任务排队中（任务 #22）。',
  );
});

test('formatScanAllSummary produces a single concise Simplified Chinese toast message per outcome', () => {
  assert.deepEqual(formatScanAllSummary(3, 0, 0), {
    tone: 'ok',
    message: '已发起全部媒体库扫描：已入队 3 个。',
  });
  assert.deepEqual(formatScanAllSummary(2, 1, 0), {
    tone: 'ok',
    message: '已发起全部媒体库扫描：已入队 2 个，已在队列 1 个。',
  });
  assert.deepEqual(formatScanAllSummary(1, 1, 1), {
    tone: 'warn',
    message: '全部媒体库扫描已提交，部分出错：已入队 1 个，已在队列 1 个，失败 1 个。',
  });
  assert.deepEqual(formatScanAllSummary(0, 0, 2), {
    tone: 'err',
    message: '全部 2 个媒体库的扫描请求均失败。',
  });
  assert.deepEqual(formatScanAllSummary(0, 0, 1), {
    tone: 'err',
    message: '全部 1 个媒体库的扫描请求均失败。',
  });
});
