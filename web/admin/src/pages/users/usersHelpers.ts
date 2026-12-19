import type {
  LibrarySummary,
  User,
  UserRole,
  UserSessionSummary,
  UserStatusFilter,
} from '../../api/adminClient.ts';
import type { LibraryAccessMode } from '../../lib/adminHelpers.ts';
import { bpsToMbpsInput, mbpsInputToBps, PARENTAL_RATING_PRESETS } from '../../lib/presets.ts';

export interface PolicyDraft {
  role: UserRole;
  maxBitrateMbps: string;
  maxActiveSessions: string;
  allowTranscode: boolean;
  allowDownload: boolean;
  maxParentalRating: string;
  blockedTags: string;
  libraryAccessMode: LibraryAccessMode;
  allowedLibraryIds: number[];
}

export type UsersSegment = 'all' | 'admin' | 'disabled';

export const USER_BITRATE_PRESETS_ZH: ReadonlyArray<{ label: string; mbps: string }> = [
  { label: '不限制', mbps: '' },
  { label: '4 Mbps', mbps: '4' },
  { label: '8 Mbps', mbps: '8' },
  { label: '15 Mbps', mbps: '15' },
  { label: '25 Mbps', mbps: '25' },
];

export const USER_PARENTAL_RATING_PRESETS_ZH: ReadonlyArray<{ label: string; value: string }> = [
  { label: '不限制分级', value: '' },
  { label: 'G / 全年龄 (0)', value: '0' },
  { label: 'TV-Y7 (7)', value: '7' },
  { label: 'PG / 家长指导 (10)', value: '10' },
  { label: 'PG-13 (13)', value: '13' },
  { label: 'TV-14 (14)', value: '14' },
  { label: 'R / 限制级 (17)', value: '17' },
  { label: 'NC-17 / TV-MA (18)', value: '18' },
];

export function userToPolicyDraft(user: User): PolicyDraft {
  const allowedIds = [...(user.allowed_libraries ?? [])].sort((a, b) => a - b);
  return {
    role: user.role,
    maxBitrateMbps: bpsToMbpsInput(user.max_bitrate_bps ?? 0),
    maxActiveSessions: String(user.max_active_sessions ?? 0),
    allowTranscode: user.allow_transcode,
    allowDownload: user.allow_download,
    maxParentalRating:
      user.max_parental_rating !== undefined && user.max_parental_rating !== null
        ? String(user.max_parental_rating)
        : '',
    blockedTags: (user.blocked_tags ?? []).join(', '),
    libraryAccessMode: allowedIds.length > 0 ? 'restricted' : 'all',
    allowedLibraryIds: allowedIds,
  };
}

export function parseCsvStrings(raw: string): string[] {
  return raw
    .split(/[,，]/)
    .map((part) => part.trim())
    .filter((part) => part.length > 0);
}

export function toggleLibraryId(selected: number[], libraryId: number): number[] {
  if (selected.includes(libraryId)) {
    return selected.filter((id) => id !== libraryId);
  }
  return [...selected, libraryId].sort((a, b) => a - b);
}

export function formatTimestamp(iso: string): string {
  if (!iso) {
    return '—';
  }
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) {
    return iso;
  }
  return new Date(parsed).toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  });
}

export const DEFAULT_USERS_PAGE_SIZE = 50;
export const USERS_PAGE_SIZE_OPTIONS = [25, 50, 100] as const;

export interface UsersPaginationState {
  cursorStack: string[];
  pageIndex: number;
}

export function initialUsersPaginationState(): UsersPaginationState {
  return { cursorStack: [''], pageIndex: 0 };
}

export function currentUsersCursor(state: UsersPaginationState): string {
  return state.cursorStack[state.pageIndex] ?? '';
}

export function advanceUsersPage(
  state: UsersPaginationState,
  nextCursor: string,
): UsersPaginationState {
  const trimmed = nextCursor.trim();
  if (!trimmed) {
    return state;
  }
  const nextIndex = state.pageIndex + 1;
  const nextStack = state.cursorStack.slice(0, nextIndex);
  nextStack.push(trimmed);
  return {
    cursorStack: nextStack,
    pageIndex: nextIndex,
  };
}

export function retreatUsersPage(state: UsersPaginationState): UsersPaginationState {
  if (state.pageIndex <= 0) {
    return state;
  }
  return {
    cursorStack: state.cursorStack,
    pageIndex: state.pageIndex - 1,
  };
}

export function hasActiveUserFilters(query: string, role: string, status: string): boolean {
  return query.trim().length > 0 || role.trim().length > 0 || status.trim().length > 0;
}

export function segmentToFilters(segment: UsersSegment): {
  role: UserRole | '';
  status: UserStatusFilter | '';
} {
  if (segment === 'admin') {
    return { role: 'admin', status: '' };
  }
  if (segment === 'disabled') {
    return { role: '', status: 'disabled' };
  }
  return { role: '', status: '' };
}

export function filtersToSegment(
  role: UserRole | '',
  status: UserStatusFilter | '',
): UsersSegment {
  if (role === 'admin' && status === '') {
    return 'admin';
  }
  if (status === 'disabled' && role === '') {
    return 'disabled';
  }
  return 'all';
}

export function ratingPresetValue(raw: string): string {
  const trimmed = raw.trim();
  if (PARENTAL_RATING_PRESETS.some((p) => p.value === trimmed)) {
    return trimmed;
  }
  return '__custom__';
}

export function parseManualSessionId(raw: string): number | null {
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed)) {
    return null;
  }
  const parsed = Number.parseInt(trimmed, 10);
  if (!Number.isSafeInteger(parsed) || parsed <= 0) {
    return null;
  }
  return parsed;
}

export function validateResetPassword(password: string, confirmation: string): string | null {
  if (password.length < 8) {
    return '新密码至少需要 8 个字符。';
  }
  if (new TextEncoder().encode(password).length > 72) {
    return '密码长度不能超过 72 个 UTF-8 字节。';
  }
  if (password !== confirmation) {
    return '两次输入的密码不一致。';
  }
  return null;
}

export function validatePolicyDraftZh(draft: PolicyDraft): string | null {
  const maxBitrate = mbpsInputToBps(draft.maxBitrateMbps);
  if (maxBitrate === null) {
    return '最大码率必须为非负数字（留空表示不限制）。';
  }
  const maxSessions = Number.parseInt(draft.maxActiveSessions.trim() || '0', 10);
  if (!Number.isFinite(maxSessions) || maxSessions < 0) {
    return '同时在线会话上限必须为非负整数。';
  }
  if (draft.libraryAccessMode === 'restricted' && draft.allowedLibraryIds.length === 0) {
    return '限制访问范围时请至少选择一个媒体库，或切换为「全部媒体库」。';
  }
  const trimmedRating = draft.maxParentalRating.trim();
  if (trimmedRating !== '') {
    const parsedRating = Number.parseInt(trimmedRating, 10);
    if (!Number.isFinite(parsedRating) || parsedRating < 0) {
      return '最高分级必须为非负整数（留空表示不限制）。';
    }
  }
  return null;
}

export function hasPolicyDraftChanges(user: User, draft: PolicyDraft): boolean {
  const base = userToPolicyDraft(user);
  if (
    base.role !== draft.role ||
    base.allowTranscode !== draft.allowTranscode ||
    base.allowDownload !== draft.allowDownload ||
    base.libraryAccessMode !== draft.libraryAccessMode
  ) {
    return true;
  }
  const baseBps = mbpsInputToBps(base.maxBitrateMbps);
  const draftBps = mbpsInputToBps(draft.maxBitrateMbps);
  if (baseBps !== draftBps) {
    return true;
  }
  if ((base.maxActiveSessions.trim() || '0') !== (draft.maxActiveSessions.trim() || '0')) {
    return true;
  }
  if (base.maxParentalRating.trim() !== draft.maxParentalRating.trim()) {
    return true;
  }
  const baseTags = parseCsvStrings(base.blockedTags);
  const draftTags = parseCsvStrings(draft.blockedTags);
  if (baseTags.length !== draftTags.length || baseTags.some((t, i) => t !== draftTags[i])) {
    return true;
  }
  if (base.libraryAccessMode === 'restricted') {
    const a = [...base.allowedLibraryIds].sort((x, y) => x - y);
    const b = [...draft.allowedLibraryIds].sort((x, y) => x - y);
    if (a.length !== b.length || a.some((id, i) => id !== b[i])) {
      return true;
    }
  }
  return false;
}

export function getUserInitial(username: string): string {
  const trimmed = username.trim();
  if (!trimmed) {
    return '?';
  }
  return Array.from(trimmed)[0]!.toUpperCase();
}

export function formatUserRoleLabel(role: UserRole): string {
  return role === 'admin' ? '管理员' : '普通用户';
}

export function formatLibraryKindLabel(kind: LibrarySummary['kind']): string {
  switch (kind) {
    case 'movie':
      return '电影';
    case 'tv':
      return '剧集';
    case 'music':
      return '音乐';
    case 'mixed':
      return '混合';
  }
}

export function formatBitrateZh(bps: number): string {
  if (!Number.isFinite(bps) || bps <= 0) {
    return '不限制';
  }
  if (bps >= 1_000_000) {
    const mbps = bps / 1_000_000;
    const text = Number.isInteger(mbps) ? String(mbps) : mbps.toFixed(1).replace(/\.0$/, '');
    return `${text} Mbps`;
  }
  if (bps >= 1_000) {
    return `${Math.round(bps / 1_000)} Kbps`;
  }
  return `${Math.round(bps)} bps`;
}

export interface UserAccessScopeSummary {
  primary: string;
  tooltip?: string;
  capabilities: string;
}

export function formatAccessScope(
  user: User,
  libraries: LibrarySummary[],
): UserAccessScopeSummary {
  const allowed = user.allowed_libraries ?? [];
  let primary = '全部媒体库';
  let tooltip: string | undefined;

  if (user.role !== 'admin' && allowed.length > 0) {
    const resolvedNames = allowed.map((id) => {
      const lib = libraries.find((entry) => entry.id === id);
      return lib ? lib.name : `媒体库 #${id}`;
    });
    primary = `${allowed.length} 个媒体库`;
    tooltip = resolvedNames.join('、');
  }

  const caps: string[] = [];
  if (user.allow_transcode) {
    caps.push('可转码');
  }
  if (user.allow_download) {
    caps.push('可下载');
  }
  const capabilities = caps.length > 0 ? caps.join(' · ') : '仅直接播放';

  return { primary, tooltip, capabilities };
}

export interface RoleContextHint {
  text: string;
  tone: 'muted' | 'warn';
}

export function getRoleContextHint(
  user: User,
  nextRole: UserRole,
  isCurrentUser: boolean,
): RoleContextHint {
  const changed = nextRole !== user.role;
  if (changed && nextRole === 'admin') {
    return {
      text: `保存后，「${user.username}」将可以登录管理端，管理服务器、所有用户与全部设置。`,
      tone: 'warn',
    };
  }
  if (changed && nextRole === 'user') {
    if (isCurrentUser) {
      return {
        text: '你正在将自己的账户改为普通用户。保存后会立即失去管理端权限并退出登录。',
        tone: 'warn',
      };
    }
    return {
      text: `保存后，「${user.username}」的管理端登录将失效；客户端登录保留，按普通用户权限访问。`,
      tone: 'warn',
    };
  }
  if (nextRole === 'admin') {
    return {
      text: '管理员可以管理服务器、所有用户与全部设置；播放限制对管理员同样适用。',
      tone: 'muted',
    };
  }
  return {
    text: '普通用户仅可使用媒体服务，按下方配置的媒体库与播放权限访问。',
    tone: 'muted',
  };
}

export function getRoleChangeBannerText(username: string, nextRole: UserRole): string {
  if (nextRole === 'admin') {
    return `已将「${username}」设为管理员。`;
  }
  return `已将「${username}」改为普通用户，其管理端登录已失效。`;
}

export function isUserSelectableForBatchDisable(user: User, currentUserId: number): boolean {
  return user.id !== currentUserId && !user.disabled;
}

export function orderSessionsForRevokeAll(
  sessions: UserSessionSummary[],
  currentSessionId: number | null,
): UserSessionSummary[] {
  if (currentSessionId === null) {
    return [...sessions];
  }
  const others: UserSessionSummary[] = [];
  const current: UserSessionSummary[] = [];
  for (const session of sessions) {
    if (session.id === currentSessionId) {
      current.push(session);
    } else {
      others.push(session);
    }
  }
  return [...others, ...current];
}

export function formatProtocolLabel(protocol: string): string {
  const lower = (protocol || '').trim().toLowerCase();
  if (!lower || lower === 'native') {
    return '原生';
  }
  if (lower === 'emby') {
    return 'Emby 兼容';
  }
  return protocol;
}
