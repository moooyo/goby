import assert from 'node:assert/strict';
import test from 'node:test';
import type {
  BackgroundJob,
  MediaDiagnosticEntry,
  MediaDuplicateGroup,
  MediaDuplicateItem,
} from './api/adminClient.ts';
import {
  collectSelectableItemIds,
  computePagination,
  duplicateGroupKey,
  extractAssetIdFromJob,
  formatBatchRescrapeSummary,
  formatIssueLabel,
  formatLastSeen,
  indexFailedProbeJobsByAsset,
  PAGE_LIMIT,
  parsePositiveIntFilter,
  pickDefaultDuplicateTarget,
  probeStateBadgeClass,
  rescanActionKey,
  resolveDuplicateTargetId,
  resolveProbeFailureDetail,
  truncateErrorPreview,
} from './pages/diagnostics/diagnosticsHelpers.ts';

function makeDuplicateItem(overrides: Partial<MediaDuplicateItem> = {}): MediaDuplicateItem {
  return {
    item_id: 1,
    title: 'Sample Movie',
    version_count: 1,
    asset_count: 1,
    has_poster: false,
    ...overrides,
  };
}

function makeDuplicateGroup(items: MediaDuplicateItem[]): MediaDuplicateGroup {
  return {
    library_id: 7,
    library_name: 'Movies',
    kind: 'movie',
    match_type: 'external_id',
    match_key: 'tmdb:438631',
    items,
  };
}

test('duplicateGroupKey builds a stable composite key', () => {
  const group = makeDuplicateGroup([]);
  assert.equal(duplicateGroupKey(group), '7:movie:external_id:tmdb:438631');
});

test('pickDefaultDuplicateTarget ranks by version_count, then has_poster, then asset_count', () => {
  assert.equal(pickDefaultDuplicateTarget([]), 0);

  // Higher version_count wins regardless of poster/assets
  assert.equal(
    pickDefaultDuplicateTarget([
      makeDuplicateItem({ item_id: 10, version_count: 1, has_poster: true, asset_count: 5 }),
      makeDuplicateItem({ item_id: 20, version_count: 2, has_poster: false, asset_count: 1 }),
    ]),
    20,
  );

  // Tied version_count: has_poster wins
  assert.equal(
    pickDefaultDuplicateTarget([
      makeDuplicateItem({ item_id: 10, version_count: 2, has_poster: false, asset_count: 4 }),
      makeDuplicateItem({ item_id: 20, version_count: 2, has_poster: true, asset_count: 1 }),
    ]),
    20,
  );

  // Tied version_count and has_poster: higher asset_count wins
  assert.equal(
    pickDefaultDuplicateTarget([
      makeDuplicateItem({ item_id: 10, version_count: 2, has_poster: true, asset_count: 2 }),
      makeDuplicateItem({ item_id: 20, version_count: 2, has_poster: true, asset_count: 3 }),
    ]),
    20,
  );

  // Full tie keeps first item
  assert.equal(
    pickDefaultDuplicateTarget([
      makeDuplicateItem({ item_id: 10, version_count: 1, has_poster: true, asset_count: 1 }),
      makeDuplicateItem({ item_id: 20, version_count: 1, has_poster: true, asset_count: 1 }),
    ]),
    10,
  );
});

test('resolveDuplicateTargetId honors valid selection and falls back to default when stale or unset', () => {
  const group = makeDuplicateGroup([
    makeDuplicateItem({ item_id: 11, version_count: 1, has_poster: false }),
    makeDuplicateItem({ item_id: 22, version_count: 3, has_poster: true }),
  ]);
  const key = duplicateGroupKey(group);

  assert.equal(resolveDuplicateTargetId(group, {}), 22);
  assert.equal(resolveDuplicateTargetId(group, { [key]: 11 }), 11);
  assert.equal(resolveDuplicateTargetId(group, { [key]: 999 }), 22);
});

test('formatLastSeen, formatIssueLabel, and probeStateBadgeClass handle edge cases', () => {
  assert.equal(formatLastSeen(''), '—');
  assert.equal(formatLastSeen('not-a-timestamp'), 'not-a-timestamp');
  assert.notEqual(formatLastSeen('2026-01-15T12:30:00Z'), '—');
  assert.notEqual(formatLastSeen('2026-01-15T12:30:00Z'), '2026-01-15T12:30:00Z');

  assert.equal(formatIssueLabel('missing_poster_artwork'), 'missing poster artwork');
  assert.equal(formatIssueLabel('unmatched'), 'unmatched');

  assert.equal(probeStateBadgeClass('probe_failed'), 'badge-err');
  assert.equal(probeStateBadgeClass('ERROR'), 'badge-err');
  assert.equal(probeStateBadgeClass('Pending'), 'badge-warn');
  assert.equal(probeStateBadgeClass('ffprobe'), 'badge-neutral');
});

test('parsePositiveIntFilter and rescanActionKey validate and build deterministic keys', () => {
  assert.equal(parsePositiveIntFilter(''), undefined);
  assert.equal(parsePositiveIntFilter('   '), undefined);
  assert.equal(parsePositiveIntFilter('0'), undefined);
  assert.equal(parsePositiveIntFilter('-5'), undefined);
  assert.equal(parsePositiveIntFilter('12abc'), undefined);
  assert.equal(parsePositiveIntFilter(' 42 '), 42);

  assert.equal(
    rescanActionKey({ library_id: 3, asset_id: 99, rel_path: 'Movies/Foo.mkv' }),
    'rescan:3:99',
  );
  assert.equal(
    rescanActionKey({ library_id: 3, asset_id: undefined, rel_path: 'Movies/Foo.mkv' }),
    'rescan:3:Movies/Foo.mkv',
  );
  assert.equal(
    rescanActionKey({ library_id: 3, asset_id: undefined, rel_path: undefined }),
    'rescan:3:',
  );
});

test('computePagination calculates page ranges and navigation flags accurately', () => {
  assert.deepEqual(computePagination(0, undefined, 0, 0), {
    pageLimit: PAGE_LIMIT,
    rangeStart: 0,
    rangeEnd: 0,
    showPagination: false,
    hasPrevPage: false,
    hasNextPage: false,
  });

  assert.deepEqual(computePagination(120, 50, 50, 50), {
    pageLimit: 50,
    rangeStart: 51,
    rangeEnd: 100,
    showPagination: true,
    hasPrevPage: true,
    hasNextPage: true,
  });

  assert.deepEqual(computePagination(120, 0, 20, 100), {
    pageLimit: PAGE_LIMIT,
    rangeStart: 101,
    rangeEnd: 120,
    showPagination: true,
    hasPrevPage: true,
    hasNextPage: false,
  });
});

function makeDiagEntry(overrides: Partial<MediaDiagnosticEntry> = {}): MediaDiagnosticEntry {
  return {
    item_id: 10,
    library_id: 1,
    library_name: 'Movies',
    kind: 'movie',
    title: 'Sample',
    asset_id: 500,
    rel_path: 'Movies/Sample.mkv',
    status: 'active',
    probe_source: 'probe_failed',
    has_poster: false,
    has_overview: false,
    external_id_count: 0,
    issues: ['probe_failed'],
    updated_at: '2026-12-15T10:00:00Z',
    ...overrides,
  };
}

function makeJob(overrides: Partial<BackgroundJob> = {}): BackgroundJob {
  return {
    id: 1,
    kind: 'build_media_index',
    resource_key: 'asset:500:rev:1',
    priority: 50,
    state: 'failed',
    attempts: 3,
    max_attempts: 3,
    last_error: 'rust probe error: moov atom not found',
    created_at: '2026-12-15T09:55:00Z',
    updated_at: '2026-12-15T10:00:00Z',
    ...overrides,
  };
}

test('collectSelectableItemIds extracts unique positive item IDs in order', () => {
  const items = [
    makeDiagEntry({ item_id: 12 }),
    makeDiagEntry({ item_id: undefined }),
    makeDiagEntry({ item_id: 0 }),
    makeDiagEntry({ item_id: 12 }),
    makeDiagEntry({ item_id: 34 }),
  ];
  assert.deepEqual(collectSelectableItemIds(items), [12, 34]);
});

test('formatBatchRescrapeSummary selects tone and summary copy for ok, partial, and total failure', () => {
  assert.deepEqual(formatBatchRescrapeSummary(5, 0), {
    tone: 'ok',
    message: 'Queued 5 rescrape job(s).',
  });
  assert.deepEqual(formatBatchRescrapeSummary(3, 2), {
    tone: 'warn',
    message: 'Queued 3 rescrape job(s) (2 failed).',
  });
  assert.deepEqual(formatBatchRescrapeSummary(0, 4), {
    tone: 'err',
    message: 'Queued 0 rescrape job(s) (4 failed).',
  });
});

test('extractAssetIdFromJob and indexFailedProbeJobsByAsset keep latest failed probe error per asset', () => {
  assert.equal(extractAssetIdFromJob({ resource_key: 'asset:42:rev:2' }), 42);
  assert.equal(extractAssetIdFromJob({ resource_key: 'reprobe:asset:99' }), 99);
  assert.equal(
    extractAssetIdFromJob({ resource_key: 'other', payload: { asset_id: 77 } }),
    77,
  );
  assert.equal(extractAssetIdFromJob({ resource_key: 'library:3' }), undefined);

  const jobs = [
    makeJob({
      id: 10,
      resource_key: 'asset:500:rev:1',
      last_error: 'older probe error',
      updated_at: '2026-12-15T09:00:00Z',
    }),
    makeJob({
      id: 11,
      resource_key: 'reprobe:asset:500',
      last_error: 'newer probe stderr\nline 2',
      updated_at: '2026-12-15T10:00:00Z',
    }),
    makeJob({
      id: 12,
      kind: 'library_scan',
      resource_key: 'library:1',
      last_error: 'unrelated scan error',
    }),
    makeJob({
      id: 13,
      state: 'done',
      resource_key: 'asset:501:rev:1',
      last_error: 'should ignore done job',
    }),
  ];

  const indexed = indexFailedProbeJobsByAsset(jobs);
  assert.equal(indexed.size, 1);
  assert.equal(indexed.get(500)?.jobId, 11);
  assert.equal(indexed.get(500)?.error, 'newer probe stderr\nline 2');
});

test('truncateErrorPreview and resolveProbeFailureDetail handle both job errors and fallback diagnostics', () => {
  assert.equal(truncateErrorPreview('first line\nsecond line'), 'first line…');
  assert.equal(truncateErrorPreview('short error'), 'short error');
  assert.equal(truncateErrorPreview('x'.repeat(100), 10), `${'x'.repeat(10)}…`);

  const entry = makeDiagEntry({ asset_id: 500, rel_path: 'Movies/Corrupt.mkv' });
  const withJob = resolveProbeFailureDetail(entry, {
    jobId: 88,
    kind: 'build_media_index',
    error: 'ffmpeg stderr: invalid data found when processing input\nfull trace',
    attempts: 3,
    maxAttempts: 3,
    updatedAt: '2026-12-15T10:00:00Z',
  });
  assert.equal(withJob.hasJobError, true);
  assert.ok(withJob.fullText.includes('full trace'));
  assert.ok(withJob.headerMeta.includes('Job #88'));

  const withoutJob = resolveProbeFailureDetail(entry, undefined);
  assert.equal(withoutJob.hasJobError, false);
  assert.ok(withoutJob.fullText.includes('Movies/Corrupt.mkv'));
  assert.ok(withoutJob.fullText.includes('Asset ID: 500'));
});
