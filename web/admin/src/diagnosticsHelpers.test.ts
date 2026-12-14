import assert from 'node:assert/strict';
import test from 'node:test';
import type { MediaDuplicateGroup, MediaDuplicateItem } from './api/adminClient.ts';
import {
  computePagination,
  duplicateGroupKey,
  formatIssueLabel,
  formatLastSeen,
  PAGE_LIMIT,
  parsePositiveIntFilter,
  pickDefaultDuplicateTarget,
  probeStateBadgeClass,
  rescanActionKey,
  resolveDuplicateTargetId,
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
