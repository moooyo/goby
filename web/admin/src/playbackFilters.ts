import type { ActiveStream, PlaybackDecisionTrace } from './api/adminClient.ts';

export type PlaybackTierFilter =
  | 'all'
  | 'direct_play'
  | 'cmaf_remux'
  | 'demuxed_hybrid'
  | 'window_transcode';

export const PLAYBACK_TIER_FILTERS: ReadonlyArray<{
  readonly id: PlaybackTierFilter;
  readonly label: string;
}> = [
  { id: 'all', label: '全部模式' },
  { id: 'direct_play', label: '直通播放' },
  { id: 'cmaf_remux', label: '封装直出' },
  { id: 'demuxed_hybrid', label: '混合流' },
  { id: 'window_transcode', label: '实时转码' },
];

const TIER_LABELS: Readonly<Record<string, string>> = {
  direct_play: '直通播放',
  direct: '直通播放',
  cmaf_remux: '封装直出',
  remux: '封装直出',
  demuxed_hybrid: '混合流',
  hybrid: '混合流',
  window_transcode: '实时转码',
  transcode: '实时转码',
};

const STATE_LABELS: Readonly<Record<string, string>> = {
  planned: '已规划',
  presenting: '播放中',
  playing: '播放中',
  paused: '已暂停',
  seeking: '跳转中',
  recovering: '恢复中',
  terminal: '已结束',
};

const TRACK_ACTION_LABELS: Readonly<Record<string, string>> = {
  none: '无',
  direct: '直通',
  copy: '直接复用',
  wasm: '浏览器解码',
  transcode: '转码',
};

const SUBTITLE_DELIVERY_LABELS: Readonly<Record<string, string>> = {
  none: '无',
  external: '外挂字幕',
  sidecar: '外挂字幕',
  burn_in: '烧录字幕',
  bitmap: '图形字幕',
};

const TRANSCODE_REASON_LABELS: Readonly<Record<string, string>> = {
  audio_codec_incompatible: '音频编码不兼容',
  audio_transcode: '音频转码',
  video_incompatible_or_bitrate: '视频编码或码率超限',
  video_codec_unsupported: '视频编码不支持',
  video_transcode: '视频转码',
  subtitle_burn_in: '字幕烧录',
  container_incompatible: '容器格式不兼容',
  container_transcode: '容器格式转换',
  bitrate_cap: '码率限制',
  hdr_tonemap: 'HDR 色调映射',
};

const PROTOCOL_LABELS: Readonly<Record<string, string>> = {
  native: '原生',
  emby: 'Emby',
  hls: 'HLS',
  dash: 'DASH',
};

export function formatPlaybackTierLabel(tier?: string): string {
  const normalized = (tier ?? '').trim().toLowerCase();
  if (!normalized) return '未知模式';
  return TIER_LABELS[normalized] ?? tier ?? '未知模式';
}

export function formatPlaybackStateLabel(state: string | undefined, paused: boolean): string {
  const raw = (state ?? (paused ? 'paused' : 'playing')).trim().toLowerCase();
  return STATE_LABELS[raw] ?? state ?? (paused ? '已暂停' : '播放中');
}

export function formatTrackActionLabel(action?: string): string {
  const normalized = (action ?? '').trim().toLowerCase();
  if (!normalized) return '';
  return TRACK_ACTION_LABELS[normalized] ?? action ?? '';
}

export function formatSubtitleDeliveryLabel(delivery?: string): string {
  const normalized = (delivery ?? '').trim().toLowerCase();
  if (!normalized || normalized === 'none') return '';
  return SUBTITLE_DELIVERY_LABELS[normalized] ?? delivery ?? '';
}

export function formatTranscodeReasonLabel(reason?: string): string {
  const normalized = (reason ?? '').trim().toLowerCase();
  if (!normalized) return '';
  return TRANSCODE_REASON_LABELS[normalized] ?? reason ?? '';
}

export function formatProtocolLabel(protocol?: string): string {
  const normalized = (protocol ?? '').trim().toLowerCase();
  if (!normalized) return '原生';
  return PROTOCOL_LABELS[normalized] ?? protocol ?? '原生';
}

export function formatTraceSessionMeta(trace: PlaybackDecisionTrace): string | null {
  if (!trace.playback_id) {
    return null;
  }
  const parts = [`播放 #${trace.playback_id}`];
  if (trace.intent_revision !== undefined && trace.intent_revision !== null) {
    parts.push(`意向 v${trace.intent_revision}`);
  }
  return parts.join(' · ');
}

/**
 * Formats video/audio pipeline diagnostic lines for a decision trace,
 * omitting absent route/action fields instead of rendering empty dashes.
 */
export function buildTracePipelineLines(trace: PlaybackDecisionTrace): string[] {
  const lines: string[] = [];

  const actionParts: string[] = [];
  const videoAction = formatTrackActionLabel(trace.video_action);
  const audioAction = formatTrackActionLabel(trace.audio_action);
  if (videoAction) {
    actionParts.push(`视频 ${videoAction}`);
  }
  if (audioAction && trace.audio_action?.toLowerCase() !== 'none') {
    actionParts.push(`音频 ${audioAction}`);
  }
  if (trace.has_sub_window) {
    actionParts.push('窗口字幕');
  }
  if (trace.tier !== 'direct_play' && trace.grid_duration_ms && trace.grid_duration_ms > 0) {
    actionParts.push(`${trace.grid_duration_ms} ms 分片`);
  }
  if (actionParts.length > 0) {
    lines.push(actionParts.join(' · '));
  }

  const observedParts: string[] = [];
  const videoRoute = trace.observed_video_route?.trim();
  const audioRoute = trace.observed_audio_route?.trim();
  if (videoRoute) {
    observedParts.push(`实际视频 ${videoRoute}`);
  }
  if (audioRoute) {
    observedParts.push(`实际音频 ${audioRoute}`);
  }
  if (trace.presented) {
    observedParts.push('已上报首帧');
  }
  if (observedParts.length > 0) {
    lines.push(observedParts.join(' · '));
  }

  const subtitleLabel = formatSubtitleDeliveryLabel(trace.subtitle_delivery);
  if (subtitleLabel) {
    lines.push(`字幕 ${subtitleLabel}`);
  }

  return lines;
}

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
    const tierLabel = formatPlaybackTierLabel(s.tier);
    const stateLabel = formatPlaybackStateLabel(s.state, s.paused);
    const hay = `${s.playback_id ?? ''} ${s.session_id} ${s.user_id} ${username} ${s.item_id} ${s.asset_id} ${s.node_id} ${s.tier} ${tierLabel} ${s.state ?? (s.paused ? 'paused' : 'playing')} ${stateLabel}`.toLowerCase();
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
