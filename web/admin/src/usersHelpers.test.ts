import assert from 'node:assert/strict';
import test from 'node:test';
import {
  formatTimestamp,
  parseCsvStrings,
  ratingPresetValue,
  toggleLibraryId,
  userToPolicyDraft,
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
