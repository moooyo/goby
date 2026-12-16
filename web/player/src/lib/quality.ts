// Quality ladder selection, HLS ABR level matching, and subtitle switch routing helpers.

import type {
  ItemDetail,
  PlaybackSessionResponse,
  PlaybackSubtitleTrack,
  RenditionInfo,
} from '@goby/shared/nativeSdk';
import { formatBitrateBps } from './format.ts';
import { isAssCodec, isPgsCodec, isVobSubCodec, isVttOrSrtCodec } from './subtitles/vtt.ts';

export const DEFAULT_RENDITION_LADDER: readonly RenditionInfo[] = [
  { name: '2160p-20m', width: 3840, height: 2160, bitrate_bps: 20_000_000 },
  { name: '1080p-8m', width: 1920, height: 1080, bitrate_bps: 8_000_000 },
  { name: '1080p-4m', width: 1920, height: 1080, bitrate_bps: 4_000_000 },
  { name: '720p-3m', width: 1280, height: 720, bitrate_bps: 3_000_000 },
  { name: '480p-1500k', width: 854, height: 480, bitrate_bps: 1_500_000 },
];

export interface SourceVideoMeta {
  readonly width: number;
  readonly height: number;
  readonly bitrateBps: number;
}

export interface HlsLevelSummary {
  readonly index: number;
  readonly width: number;
  readonly height: number;
  readonly bitrate: number;
}

export interface QualityCap {
  readonly id: string;
  readonly width: number;
  readonly height: number;
  readonly bitrateBps: number;
}

export interface QualityOption {
  readonly id: string;
  readonly label: string;
  readonly width?: number;
  readonly height?: number;
  readonly bitrateBps?: number;
  readonly hlsLevelIndex?: number;
}

export function extractSourceVideoMeta(
  detail: ItemDetail | null,
  assetId?: number,
): SourceVideoMeta | null {
  if (!detail?.versions?.length) return null;

  let chosenAsset = null;
  for (const version of detail.versions) {
    for (const asset of version.assets ?? []) {
      if (assetId && asset.id === assetId) {
        chosenAsset = asset;
        break;
      }
      if (!chosenAsset) {
        chosenAsset = asset;
      }
    }
    if (chosenAsset && assetId && chosenAsset.id === assetId) {
      break;
    }
  }
  if (!chosenAsset) return null;

  const videoStream = chosenAsset.streams?.find(
    (s) => s.kind?.toLowerCase() === 'video',
  );
  const width = videoStream?.width ?? 0;
  const height = videoStream?.height ?? 0;
  const bitrateBps = chosenAsset.bitrate_bps ?? 0;
  if (width <= 0 && height <= 0 && bitrateBps <= 0) {
    return null;
  }
  return { width, height, bitrateBps };
}

export function formatQualityLabel(height?: number, bitrateBps?: number): string {
  const parts: string[] = [];
  if (typeof height === 'number' && Number.isFinite(height) && height > 0) {
    parts.push(`${Math.round(height)}p`);
  }
  const br = formatBitrateBps(bitrateBps);
  if (br) {
    parts.push(br);
  }
  return parts.join(' · ') || 'Auto';
}

function isRungAboveSource(rung: RenditionInfo, source: SourceVideoMeta | null): boolean {
  if (!source) return false;
  if (source.width > 0 && source.height > 0) {
    return rung.width > source.width && rung.height > source.height;
  }
  if (source.width > 0) {
    return rung.width > source.width;
  }
  if (source.height > 0) {
    return rung.height > source.height;
  }
  return false;
}

function matchHlsLevel(
  rung: RenditionInfo,
  hlsLevels: readonly HlsLevelSummary[],
): HlsLevelSummary | undefined {
  if (hlsLevels.length === 0) return undefined;
  let best: HlsLevelSummary | undefined;
  let bestDelta = Number.POSITIVE_INFINITY;
  for (const lvl of hlsLevels) {
    // Match height within 24px (covers widescreen/even-rounding variations) OR
    // matching width for ultrawide movies (e.g. 1920x800 on 1080p rung).
    const heightMatches = lvl.height > 0 && Math.abs(lvl.height - rung.height) <= 24;
    const widthMatches = lvl.width > 0 && Math.abs(lvl.width - rung.width) <= 24;
    if (!heightMatches && !widthMatches) continue;
    const delta =
      lvl.bitrate > 0 && rung.bitrate_bps > 0
        ? Math.abs(lvl.bitrate - rung.bitrate_bps) / rung.bitrate_bps
        : 0;
    if (delta <= 0.35 && delta < bestDelta) {
      best = lvl;
      bestDelta = delta;
    }
  }
  return best;
}

export interface BuildQualityOptionsParams {
  readonly ladder?: readonly RenditionInfo[];
  readonly source: SourceVideoMeta | null;
  readonly session: PlaybackSessionResponse | null;
  readonly hlsLevels: readonly HlsLevelSummary[];
  readonly activeHlsLevelIdx: number;
  readonly hasManualCap: boolean;
}

export function buildQualityOptions(params: BuildQualityOptionsParams): QualityOption[] {
  const ladder =
    params.ladder && params.ladder.length > 0 ? params.ladder : DEFAULT_RENDITION_LADDER;
  const activeHls =
    params.activeHlsLevelIdx >= 0
      ? params.hlsLevels.find((l) => l.index === params.activeHlsLevelIdx)
      : undefined;

  let autoLabel = 'Auto';
  if (!params.hasManualCap) {
    if (params.session?.tier === 'window_transcode' && activeHls?.height) {
      autoLabel = `Auto (${activeHls.height}p)`;
    } else if (
      params.session &&
      params.session.tier !== 'window_transcode' &&
      params.source?.height
    ) {
      autoLabel = `Auto (${params.source.height}p Original)`;
    } else if (params.session && params.session.tier !== 'window_transcode') {
      autoLabel = 'Auto (Original)';
    }
  } else {
    autoLabel = params.source?.height
      ? `Auto (${params.source.height}p Original)`
      : 'Auto (Original)';
  }

  const options: QualityOption[] = [{ id: 'auto', label: autoLabel }];
  const matchedHlsIndices = new Set<number>();

  const candidateRungs = ladder.filter((r) => !isRungAboveSource(r, params.source));
  const rungs =
    candidateRungs.length > 0 ? candidateRungs : [ladder[ladder.length - 1]!];

  for (const rung of rungs) {
    const matched = matchHlsLevel(rung, params.hlsLevels);
    if (matched) {
      matchedHlsIndices.add(matched.index);
    }
    options.push({
      id: `rung:${rung.name}`,
      label: formatQualityLabel(rung.height, rung.bitrate_bps),
      width: rung.width,
      height: rung.height,
      bitrateBps: rung.bitrate_bps,
      hlsLevelIndex: matched?.index,
    });
  }

  // Include any additional live HLS ABR levels not covered by the canonical ladder
  // (e.g. a 360p source rung in a multi-rung Tier 3 master playlist).
  const extraLevels = params.hlsLevels
    .filter((lvl) => !matchedHlsIndices.has(lvl.index) && (lvl.height > 0 || lvl.bitrate > 0))
    .sort((a, b) => b.height - a.height || b.bitrate - a.bitrate);

  for (const lvl of extraLevels) {
    options.push({
      id: `hls:${lvl.index}`,
      label: formatQualityLabel(lvl.height, lvl.bitrate),
      width: lvl.width || undefined,
      height: lvl.height || undefined,
      bitrateBps: lvl.bitrate || undefined,
      hlsLevelIndex: lvl.index,
    });
  }

  return options;
}

export interface SubtitleSwitchDecision {
  readonly mode: 'off' | 'client' | 'renegotiate';
  readonly reason?: 'disable_burn_in' | 'server_burn_in' | 'missing_external_url';
}

export function canRenderSubtitleOnClient(
  track: PlaybackSubtitleTrack | undefined,
  opts: { clientAssEnabled: boolean; clientPgsEnabled?: boolean; clientVobSubEnabled?: boolean },
): boolean {
  if (!track || (!track.url && !track.manifest_url)) return false;
  if (isVttOrSrtCodec(track.codec)) return Boolean(track.url);
  if (isAssCodec(track.codec)) return opts.clientAssEnabled && Boolean(track.url);
  if (isPgsCodec(track.codec)) return Boolean(opts.clientPgsEnabled);
  if (isVobSubCodec(track.codec)) return Boolean(opts.clientVobSubEnabled) && Boolean(track.url);
  return false;
}

export function resolveSubtitleSwitchAction(params: {
  readonly nextIdx: number;
  readonly session: PlaybackSessionResponse | null;
  readonly clientAssEnabled: boolean;
  readonly clientPgsEnabled?: boolean;
  readonly clientVobSubEnabled?: boolean;
}): SubtitleSwitchDecision {
  const { nextIdx, session, clientAssEnabled, clientPgsEnabled, clientVobSubEnabled } = params;
  const currentlyBurnIn = session?.subtitle_delivery === 'burn_in';

  if (nextIdx < 0) {
    if (currentlyBurnIn) {
      return { mode: 'renegotiate', reason: 'disable_burn_in' };
    }
    return { mode: 'off' };
  }

  const track = session?.subtitle_tracks.find((t) => t.index === nextIdx);
  if (!track) {
    return currentlyBurnIn
      ? { mode: 'renegotiate', reason: 'disable_burn_in' }
      : { mode: 'off' };
  }

  if (canRenderSubtitleOnClient(track, { clientAssEnabled, clientPgsEnabled, clientVobSubEnabled })) {
    if (currentlyBurnIn) {
      // Leaving server burn-in so the video stream no longer has baked-in subtitles.
      return { mode: 'renegotiate', reason: 'disable_burn_in' };
    }
    return { mode: 'client' };
  }

  if (currentlyBurnIn && session?.selected_sub_idx === nextIdx) {
    // The active stream already has this exact subtitle track burned in (e.g., 1-RTT language negotiation).
    return { mode: 'client' };
  }

  return {
    mode: 'renegotiate',
    reason: track.url ? 'server_burn_in' : 'missing_external_url',
  };
}
