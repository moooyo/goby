import type { ItemDetail, ItemSummary, MediaVersion } from '../../lib/api.ts';

export type DetailMarker = NonNullable<ItemDetail['markers']>[number];

export const UPLOAD_SUBTITLE_EXTENSIONS = new Set(['srt', 'vtt', 'ass', 'ssa', 'sup', 'pgs']);

export function defaultVersion(detail: ItemDetail): MediaVersion | undefined {
  const versions = detail.versions ?? [];
  return versions.find((v) => v.is_default) ?? versions[0];
}

export function playbackAsset(version: MediaVersion | undefined) {
  return version?.assets?.find((asset) => asset.id > 0 && asset.status !== 'missing');
}

export function automaticPlaybackAsset(detail: ItemDetail) {
  return playbackAsset(defaultVersion(detail))
    ?? detail.versions?.map(playbackAsset).find((asset) => asset !== undefined);
}

export function availableSeasons(seasons: ItemSummary[], episodes: ItemSummary[]) {
  const parentIds = new Set(episodes.map((episode) => episode.parent_id));
  return seasons.filter((season) => parentIds.has(season.id));
}

export function isPlayableDetailKind(kind: string): boolean {
  return kind === 'movie' || kind === 'episode' || kind === 'track' || kind === 'other';
}

export function arrayBufferToBase64(buffer: ArrayBuffer): string {
  const bytes = new Uint8Array(buffer);
  let binary = '';
  const chunkSize = 0x8000;
  for (let i = 0; i < bytes.length; i += chunkSize) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunkSize));
  }
  return btoa(binary);
}

export function extractSupportedSubtitleExtension(filename: string): string | null {
  const idx = filename.lastIndexOf('.');
  if (idx < 0 || idx === filename.length - 1) return null;
  const ext = filename.slice(idx + 1).toLowerCase();
  return UPLOAD_SUBTITLE_EXTENSIONS.has(ext) ? ext : null;
}

export function deriveSubtitleDisplayTitle(titleInput: string, filename: string): string {
  const trimmed = titleInput.trim();
  if (trimmed) return trimmed;
  return filename.replace(/\.[^.]+$/, '');
}

export function filterCalibratableMarkers(
  markers: readonly DetailMarker[] | undefined,
  assetId: number | undefined,
): DetailMarker[] {
  return (markers ?? []).filter(
    (m) =>
      (!assetId || m.asset_id === assetId) &&
      (m.kind === 'intro' || m.kind === 'credits' || m.kind === 'recap'),
  );
}
