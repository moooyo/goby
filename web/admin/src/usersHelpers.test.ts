import assert from 'node:assert/strict';
import test from 'node:test';
import {
  advanceUsersPage,
  currentUsersCursor,
  formatTimestamp,
  hasActiveUserFilters,
  initialUsersPaginationState,
  parseCsvStrings,
  parseManualSessionId,
  ratingPresetValue,
  retreatUsersPage,
  toggleLibraryId,
  userToPolicyDraft,
  validateResetPassword,
} from './pages/users/usersHelpers.ts';

test('userToPolicyDraft maps AdminUser fields and library restriction mode accurately', () => {
  const restricted = userToPolicyDraft({
    id: 2,
    username: 'alice',
    role: 'user',
    disabled: false,
    max_bitrate_bps: 8_000_000,
    max_active_sessions: 2,
    allow_transcode: true,
    allow_download: false,
    max_parental_rating: 13,
    blocked_tags: ['gore', 'spoiler'],
    allowed_libraries: [3, 1],
    policy_version: 4,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  });
  assert.deepEqual(restricted, {
    role: 'user',
    maxBitrateMbps: '8',
    maxActiveSessions: '2',
    allowTranscode: true,
    allowDownload: false,
    maxParentalRating: '13',
    blockedTags: 'gore, spoiler',
    libraryAccessMode: 'restricted',
    allowedLibraryIds: [1, 3],
  });

  const unrestricted = userToPolicyDraft({
    id: 1,
    username: 'admin',
    role: 'admin',
    disabled: false,
    max_bitrate_bps: 0,
    max_active_sessions: 0,
    allow_transcode: true,
    allow_download: true,
    max_parental_rating: null,
    blocked_tags: [],
    allowed_libraries: [],
    policy_version: 1,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  });
  assert.equal(unrestricted.libraryAccessMode, 'all');
  assert.equal(unrestricted.maxBitrateMbps, '');
  assert.equal(unrestricted.maxParentalRating, '');
});

test('toggleLibraryId, parseCsvStrings, ratingPresetValue, and formatTimestamp handle edge cases', () => {
  assert.deepEqual(toggleLibraryId([1, 5], 3), [1, 3, 5]);
  assert.deepEqual(toggleLibraryId([1, 3, 5], 3), [1, 5]);
  assert.deepEqual(parseCsvStrings(' gore , , adult '), ['gore', 'adult']);
  assert.equal(ratingPresetValue('13'), '13');
  assert.equal(ratingPresetValue(''), '');
  assert.equal(ratingPresetValue('16'), '__custom__');
  assert.equal(formatTimestamp(''), '—');
  assert.equal(formatTimestamp('not-a-date'), 'not-a-date');
});

test('Users cursor pagination helpers track forward/backward navigation and filters cleanly', () => {
  const p0 = initialUsersPaginationState();
  assert.equal(p0.pageIndex, 0);
  assert.equal(currentUsersCursor(p0), '');
  assert.deepEqual(retreatUsersPage(p0), p0);

  // Empty nextCursor does not advance.
  assert.deepEqual(advanceUsersPage(p0, '   '), p0);

  const p1 = advanceUsersPage(p0, 'cursor-1');
  assert.equal(p1.pageIndex, 1);
  assert.equal(currentUsersCursor(p1), 'cursor-1');

  const p2 = advanceUsersPage(p1, 'cursor-2');
  assert.equal(p2.pageIndex, 2);
  assert.equal(currentUsersCursor(p2), 'cursor-2');

  const back1 = retreatUsersPage(p2);
  assert.equal(back1.pageIndex, 1);
  assert.equal(currentUsersCursor(back1), 'cursor-1');

  // Advancing again after retreating overwrites stale forward cursors cleanly.
  const p2Fresh = advanceUsersPage(back1, 'cursor-2-fresh');
  assert.equal(p2Fresh.pageIndex, 2);
  assert.equal(currentUsersCursor(p2Fresh), 'cursor-2-fresh');
  assert.deepEqual(p2Fresh.cursorStack, ['', 'cursor-1', 'cursor-2-fresh']);

  assert.equal(hasActiveUserFilters('', '', ''), false);
  assert.equal(hasActiveUserFilters('   ', '', ''), false);
  assert.equal(hasActiveUserFilters('ali', '', ''), true);
  assert.equal(hasActiveUserFilters('', 'admin', ''), true);
  assert.equal(hasActiveUserFilters('', '', 'disabled'), true);
});

test('parseManualSessionId and validateResetPassword validate user management inputs', () => {
  assert.equal(parseManualSessionId('42'), 42);
  assert.equal(parseManualSessionId('  109 '), 109);
  assert.equal(parseManualSessionId('0'), null);
  assert.equal(parseManualSessionId('-5'), null);
  assert.equal(parseManualSessionId('12abc'), null);
  assert.equal(parseManualSessionId(''), null);

  assert.equal(
    validateResetPassword('short', 'short'),
    'New password must be at least 8 characters.',
  );
  assert.equal(
    validateResetPassword('longpassword', 'differentpass'),
    'Password confirmation does not match.',
  );
  assert.equal(validateResetPassword('longpassword', 'longpassword'), null);
});
