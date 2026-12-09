// Protocol-neutral millisecond formatting and metadata display helpers.

import type { DeliveryTier, ItemKind, ItemSummary, SubtitleTrackDTO } from '../../../shared/nativeSdk.ts';

export function msToSeconds(ms: number | undefined): number {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms <= 0) {
    return 0;
  }
  return ms / 1000;
}

export function secondsToMs(seconds: number | undefined): number {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds) || seconds <= 0) {
    return 0;
  }
  return Math.round(seconds * 1000);
}

export function formatDurationMs(ms: number | undefined): string {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms <= 0) {
    return '';
  }
  if (ms < 60_000) {
    return `${Math.max(1, Math.round(ms / 1000))}s`;
  }
  const totalMinutes = Math.round(ms / 60_000);
  const hours = Math.floor(totalMinutes / 60);
  const minutes = totalMinutes % 60;
  if (hours > 0) {
    return minutes > 0 ? `${hours}h ${minutes}m` : `${hours}h`;
  }
  return `${minutes}m`;
}

export function formatTimestampMs(ms: number | undefined): string {
  const safeMs = typeof ms === 'number' && Number.isFinite(ms) && ms > 0 ? ms : 0;
  const totalSeconds = Math.floor(safeMs / 1000);
  const hours = Math.floor(totalSeconds / 3600);
  const minutes = Math.floor((totalSeconds % 3600) / 60);
  const seconds = totalSeconds % 60;
  const pad = (n: number) => String(n).padStart(2, '0');
  if (hours > 0) {
    return `${hours}:${pad(minutes)}:${pad(seconds)}`;
  }
  return `${pad(minutes)}:${pad(seconds)}`;
}

export function formatRemainingMs(positionMs: number | undefined, durationMs: number | undefined): string {
  if (typeof durationMs !== 'number' || !Number.isFinite(durationMs) || durationMs <= 0) {
    return '';
  }
  const pos = typeof positionMs === 'number' && Number.isFinite(positionMs) && positionMs > 0 ? positionMs : 0;
  const remaining = Math.max(0, durationMs - pos);
  if (remaining <= 0) return '';
  return `${formatDurationMs(remaining)} left`;
}

export function progressPercent(item: Pick<ItemSummary, 'duration_ms' | 'user_state'>): number {
  const state = item.user_state;
  if (!state) return 0;
  if (typeof state.played_percent === 'number' && Number.isFinite(state.played_percent) && state.played_percent > 0) {
    return Math.min(100, Math.max(0, state.played_percent));
  }
  if (
    typeof item.duration_ms === 'number' &&
    item.duration_ms > 0 &&
    typeof state.position_ms === 'number' &&
    state.position_ms > 0
  ) {
    return Math.min(100, Math.max(0, (state.position_ms / item.duration_ms) * 100));
  }
  return 0;
}

export function formatEpisodeCode(groupNum?: number, itemNum?: number): string {
  if (!groupNum && !itemNum) return '';
  const pad = (n: number) => String(n).padStart(2, '0');
  if (groupNum && itemNum) {
    return `S${pad(groupNum)}E${pad(itemNum)}`;
  }
  if (itemNum) {
    return `E${pad(itemNum)}`;
  }
  return `S${pad(groupNum ?? 0)}`;
}

export function formatBitrateBps(bps: number | undefined): string {
  if (typeof bps !== 'number' || !Number.isFinite(bps) || bps <= 0) {
    return '';
  }
  if (bps >= 1_000_000) {
    return `${(bps / 1_000_000).toFixed(1)} Mbps`;
  }
  return `${Math.round(bps / 1000)} kbps`;
}

export function formatKindLabel(kind: ItemKind | string): string {
  switch (kind) {
    case 'movie':
      return 'Movie';
    case 'series':
      return 'Series';
    case 'season':
      return 'Season';
    case 'episode':
      return 'Episode';
    case 'album':
      return 'Album';
    case 'track':
      return 'Track';
    default:
      return 'Media';
  }
}

export function formatTierLabel(tier: DeliveryTier | string): string {
  switch (tier) {
    case 'direct_play':
      return 'Direct Play';
    case 'cmaf_remux':
      return 'CMAF Remux';
    case 'demuxed_hybrid':
      return 'Hybrid Audio';
    case 'window_transcode':
      return 'Transcode';
    default:
      return tier;
  }
}

export function formatSubtitleLabel(track: SubtitleTrackDTO): string {
  const parts = [
    track.title || track.language?.toUpperCase() || `Track ${track.index}`,
    track.codec ? track.codec.toUpperCase() : '',
    track.is_forced ? 'Forced' : '',
  ].filter(Boolean);
  return parts.join(' · ');
}
