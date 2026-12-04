import { ApiError, authenticatedRequest } from './api';
import type { RequestOptions } from './api';

export interface UserActivity {
  Id: string;
  LastLoginDate: string | null;
  LastActivityDate: string | null;
  LastPlayedDate: string | null;
  PlayedItemCount: number;
}

interface UserActivityPage { Items: UserActivity[]; ObservedAt: string }
export const maxUserActivityBatch = 200;

function parseTimestamp(value: unknown): number | null {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/.test(value) || value.slice(0, 4) === '0000') {
    return null;
  }
  const ms = Date.parse(value);
  return Number.isFinite(ms) ? ms : null;
}

function invalid(): never {
  throw new ApiError('The user activity response is incomplete. Refresh to try again.', { code: 'invalid_response' });
}

function decode(value: UserActivityPage, ids: readonly string[]): UserActivity[] {
  if (!value || typeof value !== 'object' || Array.isArray(value)
    || parseTimestamp(value.ObservedAt) === null
    || !Array.isArray(value.Items) || value.Items.length > ids.length) invalid();
  const allowed = new Set(ids);
  const seen = new Set<string>();
  for (const item of value.Items) {
    if (!item || typeof item !== 'object' || Array.isArray(item)
      || typeof item.Id !== 'string' || !allowed.has(item.Id) || seen.has(item.Id)) invalid();
    const loginMs = item.LastLoginDate === null ? null : parseTimestamp(item.LastLoginDate);
    if (item.LastLoginDate !== null && loginMs === null) invalid();
    const activityMs = item.LastActivityDate === null ? null : parseTimestamp(item.LastActivityDate);
    if (item.LastActivityDate !== null && activityMs === null) invalid();
    if (loginMs !== null && (activityMs === null || activityMs < loginMs)) invalid();
    if (item.LastPlayedDate !== null && parseTimestamp(item.LastPlayedDate) === null) invalid();
    if (!Number.isSafeInteger(item.PlayedItemCount) || item.PlayedItemCount < 0) invalid();
    seen.add(item.Id);
  }
  return value.Items;
}

export const userActivityApi = {
  async getBatch(ids: readonly string[], options: RequestOptions = {}): Promise<UserActivityPage> {
    const query = new URLSearchParams({ UserIds: ids.join(',') });
    const page = await authenticatedRequest<UserActivityPage>(`/users/activity?${query}`, options);
    return { Items: decode(page, ids), ObservedAt: page.ObservedAt };
  },
};
