// Pure technical playback statistics collector for the Stats for Nerds overlay.

import type { PlaybackSessionResponse } from './api.ts';
import { formatBitrateBps, formatTierLabel } from './format.ts';

export interface VideoStatsSource {
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly currentTime: number;
  readonly playbackRate: number;
  readonly buffered: {
    readonly length: number;
    start(index: number): number;
    end(index: number): number;
  };
  readonly getVideoPlaybackQuality?: () => {
    readonly droppedVideoFrames?: number;
    readonly totalVideoFrames?: number;
  };
}

export interface PlaybackStatsSnapshot {
  readonly tierLabel: string;
  readonly engineLabel: string;
  readonly resolutionLabel: string;
  readonly videoCodecLabel: string;
  readonly audioLabel: string;
  readonly wasmAudioActive: boolean;
  readonly subtitleLabel: string;
  readonly bitrateLabel: string;
  readonly bufferAheadLabel: string;
  readonly framesLabel: string;
  readonly playbackRateLabel: string;
}

export function computeBufferAheadSec(
  buffered: VideoStatsSource['buffered'] | null | undefined,
  currentTimeSec: number,
): number {
  if (!buffered || buffered.length === 0 || !Number.isFinite(currentTimeSec)) {
    return 0;
  }
  const t = Math.max(0, currentTimeSec);
  for (let i = 0; i < buffered.length; i += 1) {
    const start = buffered.start(i);
    const end = buffered.end(i);
    if (t >= start - 0.1 && t <= end) {
      return Math.max(0, end - t);
    }
  }
  return 0;
}

export function isWasmAudioActiveForSession(
  session: PlaybackSessionResponse | null,
  selectedAudioIdx: number | undefined,
): boolean {
  const ns = session?.native_stream;
  if (!ns) return false;
  if (selectedAudioIdx !== undefined && ns.audio_tracks && ns.audio_tracks.length > 0) {
    const matched = ns.audio_tracks.find((t) => t.index === selectedAudioIdx);
    if (matched) return Boolean(matched.wasm_raw);
  }
  return Boolean(ns.audio?.wasm_raw);
}

function formatChannelsTag(channels?: number): string {
  if (!channels || channels <= 0) return '';
  if (channels === 1) return '1.0';
  if (channels === 2) return '2.0';
  if (channels === 6) return '5.1';
  if (channels === 8) return '7.1';
  return `${channels}ch`;
}

export function collectPlaybackStats(params: {
  readonly video: VideoStatsSource | null;
  readonly session: PlaybackSessionResponse | null;
  readonly selectedAudioIdx: number | undefined;
  readonly selectedSubIdx: number;
  readonly activeBitrateBps?: number;
}): PlaybackStatsSnapshot {
  const { video, session, selectedAudioIdx, selectedSubIdx, activeBitrateBps } = params;
  const tierLabel = session ? formatTierLabel(session.tier) : '—';

  const engineLabel = !session
    ? '—'
    : session.tier === 'direct_play'
      ? 'Direct Stream'
      : session.native_stream
        ? 'Native MSE (CMAF)'
        : 'HLS';

  const primaryVariant = session?.native_stream?.video_variants?.[0];
  const w = video && video.videoWidth > 0 ? video.videoWidth : primaryVariant?.width ?? 0;
  const h = video && video.videoHeight > 0 ? video.videoHeight : primaryVariant?.height ?? 0;
  const resolutionLabel = w > 0 && h > 0 ? `${w} × ${h}` : '—';

  const videoCodec =
    session?.native_stream?.video?.codec ||
    primaryVariant?.codec ||
    '—';
  const videoCodecLabel = session?.transcode_reason
    ? `${videoCodec} (${session.transcode_reason})`
    : videoCodec;

  const wasmAudioActive = isWasmAudioActiveForSession(session, selectedAudioIdx);
  const activeAudioTrack =
    selectedAudioIdx !== undefined
      ? session?.audio_tracks?.find((t) => t.index === selectedAudioIdx)
      : session?.audio_tracks?.find((t) => t.index === session.selected_audio_idx) ??
        session?.audio_tracks?.[0];
  const srcAudioCodec =
    activeAudioTrack?.codec || session?.native_stream?.audio?.codec || '—';
  const chTag = formatChannelsTag(
    wasmAudioActive
      ? session?.native_stream?.audio?.channels ?? activeAudioTrack?.channels
      : activeAudioTrack?.channels ?? session?.native_stream?.audio?.channels,
  );
  const baseAudio = chTag ? `${srcAudioCodec.toUpperCase()} ${chTag}` : srcAudioCodec.toUpperCase();
  const audioLabel = wasmAudioActive ? `${baseAudio} → WASM Lossless FLAC` : baseAudio;

  let subtitleLabel = 'Off';
  if (selectedSubIdx >= 0 && session) {
    const sub = session.subtitle_tracks?.find((t) => t.index === selectedSubIdx);
    const codec = (sub?.codec || '').toLowerCase();
    if (session.subtitle_delivery === 'burn_in') {
      subtitleLabel = `${codec.toUpperCase() || 'SUB'} (Server Burn-in)`;
    } else if (codec === 'ass' || codec === 'ssa') {
      subtitleLabel = 'ASS (Client JASSUB)';
    } else if (codec === 'pgs' || codec === 'hdmv_pgs_subtitle' || codec === 'sup') {
      subtitleLabel = 'PGS (Client Bitmap)';
    } else if (codec === 'vobsub' || codec === 'dvdsub' || codec === 'dvd_subtitle') {
      subtitleLabel = 'VobSub (Client Bitmap)';
    } else {
      subtitleLabel = `${(codec || 'VTT').toUpperCase()} (Client Text)`;
    }
  }

  const bps = activeBitrateBps || primaryVariant?.bitrate_bps || 0;
  const bitrateLabel = bps > 0 ? formatBitrateBps(bps) : 'Source';

  const bufSec = video ? computeBufferAheadSec(video.buffered, video.currentTime) : 0;
  const bufferAheadLabel = `${bufSec.toFixed(1)} s`;

  let framesLabel = '—';
  if (video && typeof video.getVideoPlaybackQuality === 'function') {
    const q = video.getVideoPlaybackQuality();
    const dropped = q?.droppedVideoFrames ?? 0;
    const total = q?.totalVideoFrames ?? 0;
    if (total > 0) {
      const pct = ((dropped / total) * 100).toFixed(2);
      framesLabel = `${dropped} / ${total} (${pct}%)`;
    } else {
      framesLabel = `${dropped} dropped`;
    }
  }

  const rate = video && Number.isFinite(video.playbackRate) ? video.playbackRate : 1;
  const playbackRateLabel = `${rate}×`;

  return {
    tierLabel,
    engineLabel,
    resolutionLabel,
    videoCodecLabel,
    audioLabel,
    wasmAudioActive,
    subtitleLabel,
    bitrateLabel,
    bufferAheadLabel,
    framesLabel,
    playbackRateLabel,
  };
}
