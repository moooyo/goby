import type { ActiveStream, PlaybackDecisionTrace } from './api/adminClient.ts';

export type PlaybackTierFilter = 'all' | 'direct_play' | 'cmaf_remux' | 'demuxed_hybrid' | 'window_transcode';

export const PLAYBACK_TIER_FILTERS: ReadonlyArray<{
  readonly id: PlaybackTierFilter;
  readonly label: string;
}> = [
  { id: 'all', label: 'All Tiers' },
  { id: 'direct_play', label: 'Direct Play' },
  { id: 'cmaf_remux', label: 'Remux' },
  { id: 'demuxed_hybrid', label: 'Hybrid' },
  { id: 'window_transcode', label: 'Transcode' },
];

export function formatUserDisplay(
  userId: number,
  userNames?: ReadonlyMap<number, string>,
): string {
  const username = userNames?.get(userId)?.trim();
  return username ? `${username} (#${userId})` : `#${userId}`;
}

export function normalizeStreamTierFilter(tier: string): PlaybackTierFilter {
  const t = tier.toLowerCase().trim();
  if (t === 'direct_play' || t === 'direct') return 'direct_play';
  if (t === 'cmaf_remux' || t === 'remux') return 'cmaf_remux';
  if (t === 'demuxed_hybrid' || t === 'hybrid') return 'demuxed_hybrid';
  if (t.includes('transcode')) return 'window_transcode';
  return 'all';
}

export function countStreamsByTier(
  streams: readonly ActiveStream[],
): Record<PlaybackTierFilter, number> {
  const counts: Record<PlaybackTierFilter, number> = {
    all: streams.length,
    direct_play: 0,
    cmaf_remux: 0,
    demuxed_hybrid: 0,
    window_transcode: 0,
  };
  for (const s of streams) {
    const key = normalizeStreamTierFilter(s.tier);
    if (key !== 'all') {
      counts[key] += 1;
    }
  }
  return counts;
}

export function filterActiveStreams(
  streams: readonly ActiveStream[],
  tierFilter: PlaybackTierFilter,
  query: string,
  userNames?: ReadonlyMap<number, string>,
): ActiveStream[] {
  const q = query.trim().toLowerCase();
  return streams.filter((s) => {
    if (tierFilter !== 'all' && normalizeStreamTierFilter(s.tier) !== tierFilter) {
      return false;
    }
    if (!q) return true;
    const username = userNames?.get(s.user_id) ?? '';
    const hay = `${s.playback_id ?? ''} ${s.session_id} ${s.user_id} ${username} ${s.item_id} ${s.asset_id} ${s.node_id} ${s.tier} ${s.state ?? (s.paused ? 'paused' : 'playing')}`.toLowerCase();
    return hay.includes(q);
  });
}

export function filterDecisionTraces(
  traces: readonly PlaybackDecisionTrace[],
  tierFilter: string | null,
  reasonFilter: string | null,
): PlaybackDecisionTrace[] {
  const normalizedTier = tierFilter?.trim().toLowerCase() ?? '';
  const normalizedReason = reasonFilter?.trim().toLowerCase() ?? '';
  if (!normalizedTier && !normalizedReason) {
    return [...traces];
  }
  return traces.filter((trace) => {
    if (normalizedTier && (trace.tier ?? '').trim().toLowerCase() !== normalizedTier) {
      return false;
    }
    if (
      normalizedReason &&
      (trace.transcode_reason ?? '').trim().toLowerCase() !== normalizedReason
    ) {
      return false;
    }
    return true;
  });
}
