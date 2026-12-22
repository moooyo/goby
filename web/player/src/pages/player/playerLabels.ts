// Shared Simplified Chinese display helpers for player tracks, markers, quality, and fit modes.

import type { ItemDetail, PlaybackAudioTrack, PlaybackMarker, PlaybackSubtitleTrack } from '../../lib/api.ts';
import type { QualityOption } from '../../lib/quality.ts';
import type { VideoFitMode } from '../../lib/videoFit.ts';

const SUB_SHORT_LANG_MAP: readonly (readonly [RegExp, string, string])[] = [
  [/zh[-_]?hans|zh[-_]?cn|chs|简|简体|\bsc\b/i, '简中', '简体中文'],
  [/zh[-_]?hant|zh[-_]?tw|zh[-_]?hk|cht|繁|繁体|\btc\b/i, '繁中', '繁体中文'],
  [/^zh\b|^zho\b|^chi\b|^cmn\b|中文|中字|国语/i, '中文', '中文'],
  [/^yue\b|粤/i, '粤语', '粤语'],
  [/^en\b|^eng\b|english|英/i, '英', '英语'],
  [/^ja\b|^jpn\b|^jp\b|japanese|日/i, '日', '日语'],
  [/^ko\b|^kor\b|^kr\b|korean|韩/i, '韩', '韩语'],
  [/^fr\b|^fra\b|^fre\b|french|法/i, '法', '法语'],
  [/^de\b|^deu\b|^ger\b|german|德/i, '德', '德语'],
  [/^es\b|^spa\b|spanish|西/i, '西', '西班牙语'],
];

const AUDIO_LANG_MAP: readonly (readonly [RegExp, string])[] = [
  [/^yue\b|cantonese|粤/i, '粤语'],
  [/^zh\b|^zho\b|^chi\b|^cmn\b|mandarin|chinese|国语|普通话|中文/i, '国语'],
  [/^en\b|^eng\b|english|英/i, '英语'],
  [/^ja\b|^jpn\b|^jp\b|japanese|日/i, '日语'],
  [/^ko\b|^kor\b|^kr\b|korean|韩/i, '韩语'],
  [/^fr\b|^fra\b|^fre\b|french|法/i, '法语'],
  [/^de\b|^deu\b|^ger\b|german|德/i, '德语'],
  [/^es\b|^spa\b|spanish|西/i, '西语'],
];

export function formatSubtitleShortLabel(track: PlaybackSubtitleTrack | undefined, hasLocal: boolean): string {
  if (hasLocal) return '本地';
  if (!track) return '关';
  const probe = `${track.title ?? ''} ${track.language ?? ''}`.trim();
  for (const [pattern, shortLabel] of SUB_SHORT_LANG_MAP) {
    if (pattern.test(probe)) return shortLabel;
  }
  if (track.language) return track.language.toUpperCase();
  if (track.title) return track.title.slice(0, 4);
  return '字幕';
}

export function formatSubtitleOptionParts(track: PlaybackSubtitleTrack): { title: string; detail: string } {
  const probe = `${track.title ?? ''} ${track.language ?? ''}`.trim();
  let langFull = '';
  for (const [pattern, , fullLabel] of SUB_SHORT_LANG_MAP) {
    if (pattern.test(probe)) {
      langFull = fullLabel;
      break;
    }
  }
  const title = track.title?.trim() || langFull || track.language?.toUpperCase() || `字幕 ${track.index}`;
  const detail = [
    track.codec ? track.codec.toUpperCase() : '',
    track.is_forced ? '强制字幕' : '',
    track.is_default ? '默认' : '',
  ]
    .filter(Boolean)
    .join(' · ');
  return { title, detail };
}

export function formatAudioShortLabel(track: PlaybackAudioTrack | undefined): string {
  if (!track) return '音轨';
  const probe = `${track.title ?? ''} ${track.language ?? ''}`.trim();
  for (const [pattern, shortLabel] of AUDIO_LANG_MAP) {
    if (pattern.test(probe)) return shortLabel;
  }
  if (track.title?.trim()) return track.title.trim().slice(0, 6);
  if (track.language) return track.language.toUpperCase();
  return '音轨';
}

export function formatAudioChannels(channels?: number): string {
  if (!channels || channels <= 0) return '';
  if (channels === 1) return '单声道';
  if (channels === 2) return '立体声';
  if (channels === 6) return '5.1';
  if (channels === 8) return '7.1';
  return `${channels} 声道`;
}

export function formatAudioOptionParts(track: PlaybackAudioTrack): { title: string; detail: string } {
  const probe = `${track.title ?? ''} ${track.language ?? ''}`.trim();
  let langName = '';
  for (const [pattern, label] of AUDIO_LANG_MAP) {
    if (pattern.test(probe)) {
      langName = label;
      break;
    }
  }
  const title = track.title?.trim() || langName || track.language?.toUpperCase() || `音轨 ${track.index}`;
  const detail = [
    track.codec ? track.codec.toUpperCase() : '',
    formatAudioChannels(track.channels),
    track.is_default ? '默认' : '',
  ]
    .filter(Boolean)
    .join(' · ');
  return { title, detail };
}

export function formatQualityOptionParts(
  opt: QualityOption,
  isTranscodeAuto: boolean,
): { title: string; detail: string } {
  if (opt.id === 'auto') {
    const title = isTranscodeAuto ? '自动' : '原画';
    const match = opt.label.match(/[（(]([^）)]+)[）)]/);
    const rawDetail = match?.[1]?.trim() ?? '';
    const detail = rawDetail ? rawDetail.replace(/\bOriginal\b/gi, '原画') : '';
    return {
      title,
      detail: detail && detail !== title ? detail : isTranscodeAuto ? '自适应网络' : '最高可用画质',
    };
  }
  const parts = opt.label.split(' · ').map((s) => s.trim()).filter(Boolean);
  if (parts.length > 1) {
    return { title: parts[0]!, detail: parts.slice(1).join(' · ') };
  }
  return { title: opt.label, detail: '' };
}

export function formatMarkerNounZh(marker: Pick<PlaybackMarker, 'kind' | 'title'>): string {
  const rawTitle = marker.title?.trim();
  if (rawTitle) {
    const lower = rawTitle.toLowerCase();
    if (lower === 'intro' || lower === 'opening') return '片头';
    if (lower === 'recap') return '前情提要';
    if (lower === 'credits' || lower === 'outro' || lower === 'ending') return '片尾';
    return rawTitle;
  }
  if (marker.kind === 'credits') return '片尾';
  if (marker.kind === 'recap') return '前情提要';
  return '片头';
}

export function formatVideoFitLabelZh(mode: VideoFitMode): string {
  switch (mode) {
    case 'cover':
      return '铺满';
    case 'fill':
      return '拉伸';
    default:
      return '适应';
  }
}

export function formatPlayerTitleParts(
  item: ItemDetail | null,
  seriesTitle?: string,
): { headingTitle: string; subtitleText: string; seasonEpisode: string } {
  const isEpisode = item?.kind === 'episode';
  const seasonEpisode = isEpisode
    ? [
        item.group_num != null ? `第 ${item.group_num} 季` : '',
        item.item_num != null ? `第 ${item.item_num} 集` : '',
      ]
        .filter(Boolean)
        .join(' ')
    : '';
  const headingTitle = isEpisode
    ? seriesTitle || item.title
    : (item?.title ?? '正在载入');
  const subtitleText = isEpisode
    ? [seasonEpisode, seriesTitle ? item.title : ''].filter(Boolean).join(' · ')
    : [item?.release_year, item?.genres?.slice(0, 3).join(' / ')].filter(Boolean).join(' · ');
  return { headingTitle, subtitleText, seasonEpisode };
}

export function formatEndClockTime(remainingMs: number, playbackRate: number): string {
  if (!Number.isFinite(remainingMs) || remainingMs <= 0) return '';
  const safeRate = playbackRate > 0 ? playbackRate : 1;
  const endDate = new Date(Date.now() + remainingMs / safeRate);
  const hh = String(endDate.getHours()).padStart(2, '0');
  const mm = String(endDate.getMinutes()).padStart(2, '0');
  return `${hh}:${mm}`;
}
