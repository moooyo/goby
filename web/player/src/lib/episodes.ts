// Pure helpers for grouping and sorting series episodes in the in-player episode drawer.

import type { ItemSummary } from './api.ts';

export interface SeasonEpisodeGroup {
  readonly seasonNumber: number;
  readonly episodes: readonly ItemSummary[];
}

export function groupEpisodesBySeason(episodes: readonly ItemSummary[]): SeasonEpisodeGroup[] {
  if (episodes.length === 0) return [];
  const sorted = [...episodes].sort((a, b) => {
    const sa = a.group_num ?? 0;
    const sb = b.group_num ?? 0;
    if (sa !== sb) {
      // Keep Specials (season 0) after regular numbered seasons, matching DetailPage.
      if (sa === 0) return 1;
      if (sb === 0) return -1;
      return sa - sb;
    }
    const ea = a.item_num ?? 0;
    const eb = b.item_num ?? 0;
    if (ea !== eb) return ea - eb;
    return a.id - b.id;
  });

  const map = new Map<number, ItemSummary[]>();
  for (const ep of sorted) {
    const seasonNum = ep.group_num ?? 0;
    const bucket = map.get(seasonNum);
    if (bucket) {
      bucket.push(ep);
    } else {
      map.set(seasonNum, [ep]);
    }
  }

  return Array.from(map.entries()).map(([seasonNumber, eps]) => ({
    seasonNumber,
    episodes: eps,
  }));
}

export function computeEpisodeProgressPct(ep: Pick<ItemSummary, 'duration_ms' | 'user_state'>): number {
  if (ep.user_state?.watched) return 100;
  const dur = ep.duration_ms ?? 0;
  const pos = ep.user_state?.position_ms ?? 0;
  if (dur <= 0 || pos <= 0) return 0;
  return Math.min(100, Math.max(0, Math.round((pos / dur) * 100)));
}
