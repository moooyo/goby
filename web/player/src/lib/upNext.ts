// Multi-version formatting, playback speed options, and Up Next episode resolution helpers.

import type { ItemSummary, MediaVersion } from '../../../shared/nativeSdk.ts';
import { formatBitrateBps } from './format.ts';

export const PLAYBACK_SPEED_OPTIONS = [0.75, 1, 1.25, 1.5, 2] as const;
export const DEFAULT_UP_NEXT_COUNTDOWN_SEC = 10;
export const DEFAULT_UP_NEXT_THRESHOLD_MS = 15_000;
const MIN_DURATION_FOR_EARLY_UP_NEXT_MS = 30_000;

export function formatPlaybackSpeedLabel(rate: number): string {
  return `${rate}×`;
}

export function formatVersionOptionLabel(version: MediaVersion): string {
  const asset = version.assets?.[0];
  const video = asset?.streams?.find((s) => s.kind?.toLowerCase() === 'video');
  const details: string[] = [];

  if (video?.width && video?.height) {
    details.push(`${video.width}×${video.height}`);
  }
  if (video?.codec) {
    details.push(video.codec.toUpperCase());
  }
  if (asset?.bitrate_bps && asset.bitrate_bps > 0) {
    const br = formatBitrateBps(asset.bitrate_bps);
    if (br) details.push(br);
  }

  const label = version.label?.trim() || `Version #${version.id}`;
  return details.length > 0 ? `${label} (${details.join(' · ')})` : label;
}

export function resolveNextEpisode(
  current: Pick<ItemSummary, 'id' | 'kind' | 'series_id' | 'group_num' | 'item_num'>,
  episodes: readonly ItemSummary[],
): ItemSummary | null {
  if (current.kind !== 'episode' || !current.series_id) {
    return null;
  }
  const onlyEpisodes = episodes.filter((ep) => ep.kind === 'episode');
  if (onlyEpisodes.length === 0) {
    return null;
  }

  const hasOrdering = onlyEpisodes.some(
    (ep) => (ep.group_num ?? 0) > 0 || (ep.item_num ?? 0) > 0,
  );

  const ordered = hasOrdering
    ? [...onlyEpisodes].sort((a, b) => {
        const seasonDelta = (a.group_num ?? 0) - (b.group_num ?? 0);
        if (seasonDelta !== 0) return seasonDelta;
        const epDelta = (a.item_num ?? 0) - (b.item_num ?? 0);
        if (epDelta !== 0) return epDelta;
        return a.id - b.id;
      })
    : [...onlyEpisodes];

  const currentIdx = ordered.findIndex((ep) => ep.id === current.id);
  if (currentIdx < 0 || currentIdx + 1 >= ordered.length) {
    return null;
  }
  return ordered[currentIdx + 1] ?? null;
}

export function resolvePreviousEpisode(
  current: Pick<ItemSummary, 'id' | 'kind' | 'series_id' | 'group_num' | 'item_num'>,
  episodes: readonly ItemSummary[],
): ItemSummary | null {
  if (current.kind !== 'episode' || !current.series_id) {
    return null;
  }
  const onlyEpisodes = episodes.filter((ep) => ep.kind === 'episode');
  if (onlyEpisodes.length === 0) {
    return null;
  }
  const hasOrdering = onlyEpisodes.some(
    (ep) => (ep.group_num ?? 0) > 0 || (ep.item_num ?? 0) > 0,
  );
  const ordered = hasOrdering
    ? [...onlyEpisodes].sort((a, b) => {
        const seasonDelta = (a.group_num ?? 0) - (b.group_num ?? 0);
        if (seasonDelta !== 0) return seasonDelta;
        const epDelta = (a.item_num ?? 0) - (b.item_num ?? 0);
        if (epDelta !== 0) return epDelta;
        return a.id - b.id;
      })
    : [...onlyEpisodes];
  const currentIdx = ordered.findIndex((ep) => ep.id === current.id);
  if (currentIdx <= 0) {
    return null;
  }
  return ordered[currentIdx - 1] ?? null;
}

export interface UpNextTriggerParams {
  readonly positionMs: number;
  readonly durationMs: number;
  readonly ended: boolean;
  readonly creditsStartMs?: number;
  readonly thresholdMs?: number;
}

export function shouldShowUpNext(params: UpNextTriggerParams): boolean {
  if (params.ended) {
    return true;
  }
  if (
    typeof params.creditsStartMs === 'number' &&
    Number.isFinite(params.creditsStartMs) &&
    params.creditsStartMs > 0 &&
    params.positionMs >= params.creditsStartMs
  ) {
    return true;
  }
  if (
    !Number.isFinite(params.durationMs) ||
    params.durationMs < MIN_DURATION_FOR_EARLY_UP_NEXT_MS ||
    !Number.isFinite(params.positionMs) ||
    params.positionMs <= 0
  ) {
    return false;
  }
  const threshold = params.thresholdMs ?? DEFAULT_UP_NEXT_THRESHOLD_MS;
  return params.durationMs - params.positionMs <= threshold;
}

export interface UpNextCountdownParams {
  readonly visible: boolean;
  readonly autoPlayNext: boolean;
  readonly paused: boolean;
  readonly ended: boolean;
}

/**
 * Returns true when the Up Next auto-play countdown should actively tick.
 * Pauses the countdown whenever the user pauses playback before the video ends.
 */
export function shouldTickUpNextCountdown(params: UpNextCountdownParams): boolean {
  return Boolean(params.visible && params.autoPlayNext && (!params.paused || params.ended));
}

export function stepPlaybackSpeed(currentRate: number, direction: -1 | 1): number {
  let closestIdx = 0;
  let bestDelta = Number.POSITIVE_INFINITY;
  for (let i = 0; i < PLAYBACK_SPEED_OPTIONS.length; i += 1) {
    const delta = Math.abs(PLAYBACK_SPEED_OPTIONS[i]! - currentRate);
    if (delta < bestDelta) {
      bestDelta = delta;
      closestIdx = i;
    }
  }
  const nextIdx = Math.max(0, Math.min(PLAYBACK_SPEED_OPTIONS.length - 1, closestIdx + direction));
  return PLAYBACK_SPEED_OPTIONS[nextIdx]!;
}

