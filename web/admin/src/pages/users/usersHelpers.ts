import { bpsToMbpsInput, PARENTAL_RATING_PRESETS } from '../../api/adminClient.ts';
import type { AdminUser, UpdateUserPolicyRequest, UserRole } from '../../api/adminClient.ts';
import type { LibraryAccessMode } from '../../lib/adminHelpers.ts';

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

export type PendingUserConfirm =
  | { kind: 'disable_user'; user: AdminUser }
  | { kind: 'revoke_user_session'; userId: number; username: string; sessionId: number }
  | { kind: 'revoke_manual_session'; sessionId: number }
  | { kind: 'self_demote'; user: AdminUser; req: UpdateUserPolicyRequest }
  | { kind: 'self_reset_password'; user: AdminUser; password: string };

export function userToPolicyDraft(user: AdminUser): PolicyDraft {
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
    .split(',')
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
  return new Date(parsed).toLocaleString();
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
    return 'New password must be at least 8 characters.';
  }
  if (password !== confirmation) {
    return 'Password confirmation does not match.';
  }
  return null;
}
