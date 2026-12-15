import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildWebhookEndpointSnippet,
  collectAvailableJobKinds,
  countJobsByState,
  extractJobLibraryId,
  formatJobTimestamp,
  formatScanAllSummary,
  JOB_STATE_PILLS,
  jobStateBadgeClass,
  parseWebhookPaths,
  STANDARD_JOB_KINDS,
  summarizeJobPayload,
  summarizeLibraryJobStatuses,
} from './pages/libraries/librariesHelpers.ts';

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
  assert.equal(jobStateBadgeClass('queued'), 'badge-warn');
  assert.equal(jobStateBadgeClass('pending'), 'badge-warn');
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
    ['lib:#7', 'prefix:Action/2025', 'force', 'codec:emby_nfo', '2.0 KiB', 'blob:abcdefghijkl…'],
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

test('summarizeLibraryJobStatuses aggregates running, queued, and failed counts per library', () => {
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
    running: 1,
    queued: 1,
    failed: 2,
    done: 2,
  });

  assert.deepEqual(countJobsByState(sampleJobs, 'library_scan'), {
    all: 4,
    running: 1,
    queued: 1,
    failed: 1,
    done: 1,
  });

  assert.deepEqual(countJobsByState(sampleJobs, 'metadata_scrape'), {
    all: 2,
    running: 0,
    queued: 0,
    failed: 1,
    done: 1,
  });

  assert.deepEqual(
    JOB_STATE_PILLS.map((p) => p.label),
    ['All', 'Running', 'Queued', 'Failed', 'Done'],
  );
});

test('formatScanAllSummary produces a single concise toast message per outcome', () => {
  assert.deepEqual(formatScanAllSummary(3, 0, 0), {
    tone: 'ok',
    message: 'Scan All triggered: 3 enqueued.',
  });
  assert.deepEqual(formatScanAllSummary(2, 1, 0), {
    tone: 'ok',
    message: 'Scan All triggered: 2 enqueued, 1 already queued.',
  });
  assert.deepEqual(formatScanAllSummary(1, 1, 1), {
    tone: 'warn',
    message: 'Scan All finished with errors: 1 enqueued, 1 already queued, 1 failed.',
  });
  assert.deepEqual(formatScanAllSummary(0, 0, 2), {
    tone: 'err',
    message: 'Scan All failed for all 2 libraries.',
  });
  assert.deepEqual(formatScanAllSummary(0, 0, 1), {
    tone: 'err',
    message: 'Scan All failed for all 1 library.',
  });
});
