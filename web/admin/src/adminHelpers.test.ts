import assert from 'node:assert/strict';
import test from 'node:test';
import { AdminApiError, AdminClient } from './api/adminClient.ts';
import type { FetchFn, MediaDiagnosticsSummary } from './api/adminClient.ts';
import {
  buildUserPolicyUpdateRequest,
  classifyWebhookIngestError,
  parseExternalIdsStrict,
  pickPrimaryDiagnosticsCategory,
} from './lib/adminHelpers.ts';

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
  assert.match(malformed.errors[0], /Line 2: missing "="/);
  assert.match(malformed.errors[1], /Line 3:.*before "="/);
  assert.match(malformed.errors[2], /Line 4:.*after "="/);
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
    assert.match(emptyRestricted.error, /Select at least one library/i);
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
  assert.equal(customClassification.message, 'Webhook token rejected (401)');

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
