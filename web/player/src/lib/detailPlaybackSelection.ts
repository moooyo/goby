import type { CapabilitiesResponse, ItemDetail, MediaAsset, MediaVersion } from './api.ts';
import type { QualityCap } from './quality.ts';

// Track indexes are only safe when the initial playback request fixes their source version.
export interface DetailPlaybackSelection {
  readonly versionId?: number;
  readonly audioIndex?: number;
  readonly subtitleIndex?: number;
  readonly qualityCap?: QualityCap | null;
}

export function detailTrackVersion(versions: MediaVersion[] | undefined, asset: MediaAsset | undefined): number | undefined {
  if (!asset) return undefined;
  const version = versions?.find((entry) => entry.id === asset.version_id) ?? versions?.find((entry) => entry.assets?.some(({ id }) => id === asset.id));
  if (!version || version.assets?.length !== 1 || (version.segments?.length ?? 0) > 1 || version.assets[0]?.id !== asset.id) return undefined;
  return version.id;
}

export function detailQualityCaps(asset: MediaAsset | undefined, capabilities: CapabilitiesResponse | undefined): QualityCap[] {
  const video = asset?.streams?.find(({ kind }) => kind === 'video');
  const { width, height } = video ?? {};
  if (!asset || !width || !height || !capabilities?.supported_tiers?.includes('window_transcode')) return [];
  return (capabilities.rendition_ladder ?? []).flatMap((rung) => {
    if (rung.width > width || rung.height > height ||
      (rung.width === width && rung.height === height && rung.bitrate_bps >= asset.bitrate_bps)) return [];
    return [{ id: `rung:${rung.name}`, width: rung.width, height: rung.height, bitrateBps: rung.bitrate_bps }];
  });
}

export function finishTimeEstimate(durationMs: number, positionMs: number, now = Date.now()): string {
  const remainingMs = durationMs - positionMs;
  if (!Number.isFinite(remainingMs) || remainingMs <= 0) return '';
  return new Intl.DateTimeFormat('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false }).format(now + remainingMs);
}

export function overviewPeople(detail: ItemDetail): { directors: string; actors: string } {
  const people = (detail.entities ?? []).filter(({ kind }) => kind === 'person');
  const names = (role: string, limit: number) => [...new Set(people.filter((entry) => entry.role?.toLowerCase() === role).map(({ name }) => name))].slice(0, limit).join(' / ');
  return { directors: names('director', 3), actors: names('actor', 3) };
}
