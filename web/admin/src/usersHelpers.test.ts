import assert from 'node:assert/strict';
import test from 'node:test';
import type { LibrarySummary, User, UserSessionSummary } from './api/adminClient.ts';
import {
  advanceUsersPage,
  currentUsersCursor,
  filtersToSegment,
  formatAccessScope,
  formatBitrateZh,
  formatTimestamp,
  getRoleChangeBannerText,
  getRoleContextHint,
  getUserInitial,
  hasActiveUserFilters,
  hasPolicyDraftChanges,
  initialUsersPaginationState,
  isUserSelectableForBatchDisable,
  orderSessionsForRevokeAll,
  parseCsvStrings,
  parseManualSessionId,
  ratingPresetValue,
  retreatUsersPage,
  segmentToFilters,
  toggleLibraryId,
  userToPolicyDraft,
  validatePolicyDraftZh,
  validateResetPassword,
} from './pages/users/usersHelpers.ts';

function makeUser(overrides: Partial<User> = {}): User {
  return {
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
    ...overrides,
  };
}

test('userToPolicyDraft maps AdminUser fields and library restriction mode accurately', () => {
  const restricted = userToPolicyDraft(makeUser());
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

  const unrestricted = userToPolicyDraft(
    makeUser({
      id: 1,
      username: 'admin',
      role: 'admin',
      max_bitrate_bps: 0,
      max_active_sessions: 0,
      allow_download: true,
      max_parental_rating: null,
      blocked_tags: [],
      allowed_libraries: [],
      policy_version: 1,
    }),
  );
  assert.equal(unrestricted.libraryAccessMode, 'all');
  assert.equal(unrestricted.maxBitrateMbps, '');
  assert.equal(unrestricted.maxParentalRating, '');
});

test('toggleLibraryId, parseCsvStrings, ratingPresetValue, and formatTimestamp handle edge cases', () => {
  assert.deepEqual(toggleLibraryId([1, 5], 3), [1, 3, 5]);
  assert.deepEqual(toggleLibraryId([1, 3, 5], 3), [1, 5]);
  assert.deepEqual(parseCsvStrings(' gore , , adult，剧透 '), ['gore', 'adult', '剧透']);
  assert.equal(ratingPresetValue('13'), '13');
  assert.equal(ratingPresetValue(''), '');
  assert.equal(ratingPresetValue('16'), '__custom__');
  assert.equal(formatTimestamp(''), '—');
  assert.equal(formatTimestamp('not-a-date'), 'not-a-date');
});

test('Users cursor pagination helpers track forward/backward navigation and segmented filters cleanly', () => {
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

  assert.deepEqual(segmentToFilters('all'), { role: '', status: '' });
  assert.deepEqual(segmentToFilters('admin'), { role: 'admin', status: '' });
  assert.deepEqual(segmentToFilters('disabled'), { role: '', status: 'disabled' });
  assert.equal(filtersToSegment('', ''), 'all');
  assert.equal(filtersToSegment('admin', ''), 'admin');
  assert.equal(filtersToSegment('', 'disabled'), 'disabled');
});

test('parseManualSessionId and validateResetPassword validate user management inputs in Chinese', () => {
  assert.equal(parseManualSessionId('42'), 42);
  assert.equal(parseManualSessionId('  109 '), 109);
  assert.equal(parseManualSessionId('0'), null);
  assert.equal(parseManualSessionId('-5'), null);
  assert.equal(parseManualSessionId('12abc'), null);
  assert.equal(parseManualSessionId(''), null);

  assert.equal(validateResetPassword('short', 'short'), '新密码至少需要 8 个字符。');
  assert.equal(validateResetPassword('a'.repeat(73), 'a'.repeat(73)), '密码长度不能超过 72 个 UTF-8 字节。');
  assert.equal(validateResetPassword('longpassword', 'differentpass'), '两次输入的密码不一致。');
  assert.equal(validateResetPassword('longpassword', 'longpassword'), null);
});

test('Design 3 role hints, banners, access scope, and dirty detection work cleanly', () => {
  const user = makeUser();
  const draft = userToPolicyDraft(user);

  assert.equal(hasPolicyDraftChanges(user, draft), false);
  assert.equal(hasPolicyDraftChanges(user, { ...draft, allowDownload: true }), true);
  assert.equal(hasPolicyDraftChanges(user, { ...draft, role: 'admin' }), true);
  assert.equal(hasPolicyDraftChanges(user, { ...draft, allowedLibraryIds: [3, 1] }), false);
  assert.equal(hasPolicyDraftChanges(user, { ...draft, allowedLibraryIds: [1] }), true);

  assert.equal(validatePolicyDraftZh(draft), null);
  assert.ok(
    validatePolicyDraftZh({ ...draft, libraryAccessMode: 'restricted', allowedLibraryIds: [] }),
  );
  assert.ok(validatePolicyDraftZh({ ...draft, maxBitrateMbps: '-4' }));

  const promoteHint = getRoleContextHint(user, 'admin', false);
  assert.equal(promoteHint.tone, 'warn');
  assert.ok(promoteHint.text.includes('alice'));

  const admin = makeUser({ id: 1, username: 'root', role: 'admin', allowed_libraries: [1] });
  const selfDemoteHint = getRoleContextHint(admin, 'user', true);
  assert.equal(selfDemoteHint.tone, 'warn');
  assert.ok(selfDemoteHint.text.includes('退出登录'));

  assert.equal(getRoleChangeBannerText('alice', 'admin'), '已将「alice」设为管理员。');
  assert.equal(
    getRoleChangeBannerText('alice', 'user'),
    '已将「alice」改为普通用户，其管理端登录已失效。',
  );

  const libs: LibrarySummary[] = [
    { id: 1, name: '电影', kind: 'movie', storage_uri: '/movies', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 10 },
    { id: 3, name: '剧集', kind: 'tv', storage_uri: '/tv', auto_poster_enabled: false, auto_preview_enabled: false, item_count: 5 },
  ];
  assert.deepEqual(formatAccessScope(user, libs), {
    primary: '2 个媒体库',
    tooltip: '剧集、电影',
    capabilities: '可转码',
  });
  assert.deepEqual(
    formatAccessScope(
      makeUser({ role: 'admin', allow_transcode: true, allow_download: true }),
      libs,
    ),
    {
      primary: '全部媒体库',
      tooltip: undefined,
      capabilities: '可转码 · 可下载',
    },
  );
  assert.equal(
    formatAccessScope(makeUser({ allow_transcode: false, allow_download: false }), libs)
      .capabilities,
    '仅直接播放',
  );

  assert.equal(getUserInitial('alice'), 'A');
  assert.equal(getUserInitial('小树'), '小');
  assert.equal(formatBitrateZh(0), '不限制');
  assert.equal(formatBitrateZh(8_000_000), '8 Mbps');
});

test('Batch disable eligibility and revoke-all session ordering protect current admin session', () => {
  assert.equal(isUserSelectableForBatchDisable(makeUser({ id: 1, disabled: false }), 1), false);
  assert.equal(isUserSelectableForBatchDisable(makeUser({ id: 2, disabled: true }), 1), false);
  assert.equal(isUserSelectableForBatchDisable(makeUser({ id: 2, disabled: false }), 1), true);

  const sessions: UserSessionSummary[] = [
    {
      id: 10,
      client_name: 'Admin Web',
      device_id: 'browser',
      protocol: 'native',
      expires_at: '',
      last_seen_at: '',
    },
    {
      id: 11,
      client_name: 'Apple TV',
      device_id: 'atv',
      protocol: 'native',
      expires_at: '',
      last_seen_at: '',
    },
    {
      id: 12,
      client_name: 'iPhone',
      device_id: 'ios',
      protocol: 'emby',
      expires_at: '',
      last_seen_at: '',
    },
  ];
  const ordered = orderSessionsForRevokeAll(sessions, 10);
  assert.deepEqual(
    ordered.map((s) => s.id),
    [11, 12, 10],
  );
});
