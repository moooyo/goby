import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildWebhookEndpointSnippet,
  collectAvailableJobKinds,
  formatJobTimestamp,
  jobStateBadgeClass,
  parseWebhookPaths,
  STANDARD_JOB_KINDS,
  summarizeJobPayload,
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
