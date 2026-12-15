import { formatBitrate, formatBytes } from '../../api/adminClient.ts';
import type {
  ArtworkSlot,
  CanonicalKind,
  CatalogMediaVersion,
  MetadataCandidate,
  MetadataFormat,
} from '../../api/adminClient.ts';

export const ITEM_KINDS: ReadonlyArray<CanonicalKind> = [
  'movie',
  'series',
  'season',
  'episode',
  'album',
  'track',
  'other',
];

export const CODEC_FORMATS: ReadonlyArray<{ id: MetadataFormat; label: string; ext: string }> = [
  { id: 'emby_nfo', label: 'NFO XML Codec (emby_nfo)', ext: '.nfo' },
  { id: 'plex', label: 'Plex Metadata Codec (plex)', ext: '.plex.json' },
];

export type MetadataWorkspaceTab = 'details' | 'match' | 'versions' | 'codec';

export const METADATA_WORKSPACE_TABS: ReadonlyArray<{
  readonly id: MetadataWorkspaceTab;
  readonly label: string;
}> = [
  { id: 'details', label: 'Details' },
  { id: 'match', label: 'Match & Scrape' },
  { id: 'versions', label: 'Versions & Graph' },
  { id: 'codec', label: 'Import / Export' },
];

export const INSTANT_SEARCH_MIN_CHARS = 2;
export const INSTANT_SEARCH_DEBOUNCE_MS = 250;
export const INSTANT_SEARCH_LIMIT = 15;

export function shouldAutoSearchCatalog(query: string): boolean {
  return query.trim().length >= INSTANT_SEARCH_MIN_CHARS;
}

export function stepSearchSelectionIndex(
  currentIndex: number,
  resultCount: number,
  direction: 'next' | 'prev',
): number {
  if (resultCount <= 0) {
    return -1;
  }
  if (direction === 'next') {
    if (currentIndex < 0 || currentIndex >= resultCount - 1) {
      return 0;
    }
    return currentIndex + 1;
  }
  if (currentIndex <= 0 || currentIndex >= resultCount) {
    return resultCount - 1;
  }
  return currentIndex - 1;
}

export type PendingMetadataConfirm =
  | { kind: 'unlock_all'; itemId: number; lockedCount: number }
  | {
      kind: 'apply_match';
      itemId: number;
      candidate: MetadataCandidate;
      unlockAll: boolean;
      lockedCount: number;
    }
  | { kind: 'merge'; targetId: number; sourceIds: number[] }
  | { kind: 'split'; sourceItemId: number; versionId: number; title?: string }
  | { kind: 'delete_artwork'; itemId: number; slot: ArtworkSlot };

export function listToCsv(values?: string[]): string {
  return (values ?? []).join(', ');
}

export function csvToList(raw: string): string[] {
  return raw
    .split(',')
    .map((s) => s.trim())
    .filter((s) => s.length > 0);
}

export function formatExternalIds(ids?: Record<string, string>): string {
  if (!ids) {
    return '';
  }
  return Object.entries(ids)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([k, v]) => `${k}=${v}`)
    .join('\n');
}

export function parsePositiveIdList(raw: string): number[] | null {
  const parts = raw
    .split(/[\s,]+/)
    .map((s) => s.trim())
    .filter((s) => s.length > 0);
  if (parts.length === 0) {
    return null;
  }
  const seen = new Set<number>();
  const ids: number[] = [];
  for (const part of parts) {
    if (!/^\d+$/.test(part)) {
      return null;
    }
    const id = Number.parseInt(part, 10);
    if (!Number.isSafeInteger(id) || id <= 0) {
      return null;
    }
    if (!seen.has(id)) {
      seen.add(id);
      ids.push(id);
    }
  }
  return ids;
}

export function formatConfidencePercent(
  confidence?: number,
): { label: string; badgeClass: string } | null {
  if (confidence === undefined || !Number.isFinite(confidence) || confidence <= 0) {
    return null;
  }
  const pct = confidence <= 1 ? Math.round(confidence * 100) : Math.round(confidence);
  const clamped = Math.max(0, Math.min(100, pct));
  const badgeClass =
    clamped >= 80 ? 'badge-ok' : clamped >= 50 ? 'badge-warn' : 'badge-neutral';
  return { label: `${clamped}% match`, badgeClass };
}

export function describeMediaVersion(version: CatalogMediaVersion): {
  summary: string;
  filePath: string;
  sizeLabel: string;
} {
  const firstAsset = version.assets?.[0];
  if (!firstAsset) {
    return { summary: 'No probed media asset', filePath: '—', sizeLabel: '—' };
  }
  const video = firstAsset.streams?.find((s) => s.kind === 'video');
  const audio = firstAsset.streams?.find((s) => s.kind === 'audio');
  const parts: string[] = [];
  if (video?.width && video?.height) {
    parts.push(`${video.width}×${video.height}`);
  }
  if (video?.codec) {
    parts.push(video.codec.toUpperCase());
  }
  if (video?.bit_depth && video.bit_depth >= 10) {
    parts.push(`${video.bit_depth}-bit`);
  }
  if (video?.dv_profile) {
    parts.push(`DV P${video.dv_profile}`);
  } else if (
    video?.color_transfer &&
    /smpte2084|arib-std-b67|pq|hlg/i.test(video.color_transfer)
  ) {
    parts.push('HDR');
  }
  if (audio?.codec) {
    const ch = audio.channels ? ` ${audio.channels}ch` : '';
    parts.push(`${audio.codec.toUpperCase()}${ch}`);
  }
  if (firstAsset.container) {
    parts.push(firstAsset.container.toUpperCase());
  }
  if (firstAsset.bitrate_bps > 0) {
    parts.push(formatBitrate(firstAsset.bitrate_bps));
  }
  const assetCountSuffix =
    version.assets && version.assets.length > 1 ? ` (+${version.assets.length - 1} part)` : '';
  return {
    summary: (parts.join(' · ') || 'Media asset') + assetCountSuffix,
    filePath: firstAsset.rel_path || '—',
    sizeLabel: firstAsset.file_size > 0 ? formatBytes(firstAsset.file_size) : '—',
  };
}
