import { formatBitrate, formatBytes } from '../../lib/format.ts';
import type {
  ArtworkSlot,
  CanonicalKind,
  MediaVersion,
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

export const ITEM_KIND_LABELS: Readonly<Record<CanonicalKind, string>> = {
  movie: '电影',
  series: '剧集',
  season: '季',
  episode: '单集',
  album: '专辑',
  track: '曲目',
  other: '其他',
};

export function formatItemKind(kind?: string): string {
  if (!kind) {
    return ITEM_KIND_LABELS.other;
  }
  const normalized = kind.trim().toLowerCase() as CanonicalKind;
  return ITEM_KIND_LABELS[normalized] ?? ITEM_KIND_LABELS.other;
}

export const METADATA_FIELD_LABELS: Readonly<Record<string, string>> = {
  title: '片名',
  sort_title: '排序名',
  original_title: '原名',
  overview: '简介',
  tagline: '宣传语',
  release_year: '年份',
  premiere_date: '上映日期',
  parental_rating: '内容分级',
  community_rating: '社区评分',
  genres: '类型',
  tags: '标签',
  studios: '出品方',
  credits: '演职员',
  entities: '演职员',
  external_ids: '外部编号',
  ratings: '评分来源',
  orderings: '剧集排序',
  artwork: '海报与背景图',
  poster: '海报',
  backdrop: '背景图',
  logo: '标志图',
};

export function formatMetadataFieldLabel(field: string): string {
  const normalized = field.trim().toLowerCase();
  return METADATA_FIELD_LABELS[normalized] ?? '自定义字段';
}

export const ARTWORK_SLOT_LABELS: Readonly<Record<ArtworkSlot, string>> = {
  poster: '海报',
  backdrop: '背景图',
  logo: '标志图',
  thumb: '缩略图',
  banner: '横幅图',
  clearart: '艺术图',
};

export function formatArtworkSlot(slot: ArtworkSlot): string {
  return ARTWORK_SLOT_LABELS[slot] ?? '图片';
}

export function formatExternalIdsError(rawError: string): string {
  const lineMatch = /^Line (\d+):\s*(.*)$/i.exec(rawError);
  const linePrefix = lineMatch ? `第 ${lineMatch[1]} 行：` : '';
  const body = lineMatch ? lineMatch[2] : rawError;
  if (body.includes('missing "="')) {
    return `${linePrefix}缺少「=」分隔符，请使用「提供方=编号」格式（例如 tmdb=12345）。`;
  }
  if (body.includes('before "="')) {
    return `${linePrefix}「=」左侧的提供方名称不能为空。`;
  }
  if (body.includes('after "="')) {
    return `${linePrefix}「=」右侧的外部编号不能为空。`;
  }
  return `${linePrefix}格式有误，每行应为「提供方=编号」。`;
}

export const CODEC_FORMATS: ReadonlyArray<{ id: MetadataFormat; label: string; ext: string }> = [
  { id: 'emby_nfo', label: '标准 NFO 元数据文件 (.nfo)', ext: '.nfo' },
];

export type MetadataWorkspaceTab = 'details' | 'match' | 'versions' | 'codec';

export const METADATA_WORKSPACE_TABS: ReadonlyArray<{
  readonly id: MetadataWorkspaceTab;
  readonly label: string;
}> = [
  { id: 'details', label: '基本元数据' },
  { id: 'match', label: '在线识别与刮削' },
  { id: 'versions', label: '版本与合并拆分' },
  { id: 'codec', label: 'NFO 导入' },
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

export function listToCsv(values?: string[]): string {
  return (values ?? []).join(', ');
}

export function csvToList(raw: string): string[] {
  return raw
    .split(/[,，]/)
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
    .split(/[\s,，]+/)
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
  return { label: `${clamped}% 匹配`, badgeClass };
}

export function describeMediaVersion(version: MediaVersion): {
  summary: string;
  filePath: string;
  sizeLabel: string;
} {
  const firstAsset = version.assets?.[0];
  if (!firstAsset) {
    return { summary: '尚未探测到媒体文件', filePath: '—', sizeLabel: '—' };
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
    version.assets && version.assets.length > 1
      ? `（+${version.assets.length - 1} 段）`
      : '';
  return {
    summary: (parts.join(' · ') || '媒体文件') + assetCountSuffix,
    filePath: firstAsset.rel_path || '—',
    sizeLabel: firstAsset.file_size > 0 ? formatBytes(firstAsset.file_size) : '—',
  };
}

export function artworkBrokenSlotKey(
  itemId: number,
  slot: ArtworkSlot,
  previewUrl?: string,
): string {
  return `${itemId}:${slot}:${previewUrl ?? ''}`;
}

export function clearBrokenArtworkSlot(
  prev: Record<string, boolean>,
  itemId: number,
  slot: ArtworkSlot,
): Record<string, boolean> {
  const prefix = `${itemId}:${slot}:`;
  let changed = false;
  const next: Record<string, boolean> = {};
  for (const [key, value] of Object.entries(prev)) {
    if (key.startsWith(prefix)) {
      if (value) changed = true;
      continue;
    }
    next[key] = value;
  }
  return changed ? next : prev;
}
