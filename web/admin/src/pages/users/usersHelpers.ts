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

export function ratingPresetValue(raw: string): string {
  const trimmed = raw.trim();
  if (PARENTAL_RATING_PRESETS.some((p) => p.value === trimmed)) {
    return trimmed;
  }
  return '__custom__';
}
