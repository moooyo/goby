import type { ItemDetail, ItemSummary, MediaAsset, MediaStream, MediaVersion } from '../../lib/api.ts';
import { formatBitrateBps } from '../../lib/format.ts';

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

export function formatDurationZh(ms: number | undefined): string {
  if (typeof ms !== 'number' || !Number.isFinite(ms) || ms <= 0) return '';
  const totalMinutes = Math.max(1, Math.round(ms / 60_000));
  if (totalMinutes < 60) return `${totalMinutes} 分钟`;
  const hours = Math.floor(totalMinutes / 60);
  const minutes = totalMinutes % 60;
  return minutes === 0 ? `${hours} 小时` : `${hours} 小时 ${String(minutes).padStart(2, '0')} 分`;
}

export function formatParentalCertificate(rating: number | undefined, kind?: ItemSummary['kind']): string {
  if (typeof rating !== 'number' || !Number.isFinite(rating) || rating <= 0) return '';
  const isTv = kind === 'series' || kind === 'season' || kind === 'episode';
  switch (rating) {
    case 7:
      return 'TV-Y7';
    case 10:
      return isTv ? 'TV-PG' : 'PG';
    case 13:
      return 'PG-13';
    case 14:
      return 'TV-14';
    case 17:
      return 'R';
    case 18:
      return isTv ? 'TV-MA' : 'NC-17';
    default:
      return `${rating}+`;
  }
}

const CREDIT_ROLES: Record<string, string> = {
  director: '导演',
  actor: '演员',
  writer: '编剧',
  producer: '制片人',
  composer: '作曲',
  screenplay: '编剧',
  author: '原作者',
};

export function formatCharacterRole(characterName?: string, role?: string): string {
  const character = characterName?.trim();
  if (character) {
    return /^饰(?:\s|$)/.test(character) || character.startsWith('饰') ? character : `饰 ${character}`;
  }
  const normalizedRole = role?.trim();
  if (!normalizedRole) return '';
  return CREDIT_ROLES[normalizedRole.toLowerCase()] || normalizedRole;
}

const AUDIO_LANGUAGE_ZH: Record<string, string> = {
  zh: '国语',
  zho: '国语',
  chi: '国语',
  cmn: '国语',
  'zh-cn': '国语',
  'zh-hans': '国语',
  yue: '粤语',
  'zh-hk': '粤语',
  'zh-tw': '国语',
  en: '英语',
  eng: '英语',
  ja: '日语',
  jpn: '日语',
  ko: '韩语',
  kor: '韩语',
  fr: '法语',
  fra: '法语',
  fre: '法语',
  de: '德语',
  deu: '德语',
  ger: '德语',
  es: '西班牙语',
  spa: '西班牙语',
  ru: '俄语',
  rus: '俄语',
  it: '意大利语',
  ita: '意大利语',
  pt: '葡萄牙语',
  por: '葡萄牙语',
  und: '未知语言',
};

const SUBTITLE_LANGUAGE_ZH: Record<string, string> = {
  ...AUDIO_LANGUAGE_ZH,
  zh: '简体中文',
  zho: '简体中文',
  chi: '简体中文',
  cmn: '简体中文',
  'zh-cn': '简体中文',
  'zh-hans': '简体中文',
  'zh-tw': '繁體中文',
  'zh-hk': '繁體中文',
  'zh-hant': '繁體中文',
};

export function formatStreamLanguageZh(language: string | undefined, kind: 'audio' | 'subtitle'): string {
  const raw = language?.trim().toLowerCase();
  if (!raw) return '';
  const map = kind === 'audio' ? AUDIO_LANGUAGE_ZH : SUBTITLE_LANGUAGE_ZH;
  return map[raw] ?? map[raw.split('-')[0] ?? ''] ?? raw.toUpperCase();
}

export function formatAudioChannels(channels?: number, layout?: string, prose = false): string {
  if (channels === 8) return '7.1';
  if (channels === 6) return '5.1';
  if (channels === 2) return prose ? '立体声' : '2.0';
  if (channels === 1) return prose ? '单声道' : '1.0';
  if (layout && /5\.1|7\.1|2\.0|stereo|mono/i.test(layout)) {
    if (prose && /stereo/i.test(layout)) return '立体声';
    if (prose && /mono/i.test(layout)) return '单声道';
    return layout;
  }
  return channels ? `${channels}ch` : '';
}

export function formatStreamPrimaryLabel(stream: MediaStream, kind: 'audio' | 'subtitle'): string {
  const title = stream.title?.trim();
  if (title) return title;
  const lang = formatStreamLanguageZh(stream.language, kind);
  if (lang) return lang;
  return `轨道 ${stream.stream_index}`;
}

export function formatChineseEpisodeSuffix(episode: Pick<ItemSummary, 'item_num' | 'title'> | undefined): string {
  if (!episode) return '';
  if (episode.item_num != null && episode.item_num > 0) return ` 第 ${episode.item_num} 集`;
  return episode.title ? ` ${episode.title}` : '';
}

export function formatChineseMediaSubtitle(episode: Pick<ItemSummary, 'group_num' | 'item_num' | 'title'> | undefined, fallbackTitle?: string): string {
  if (!episode) return fallbackTitle || '';
  const prefix = [
    episode.group_num != null && episode.group_num > 0 ? `第 ${episode.group_num} 季` : '',
    episode.item_num != null && episode.item_num > 0 ? `第 ${episode.item_num} 集` : '',
  ].join('');
  return [prefix, episode.title].filter(Boolean).join(' · ');
}

export interface MediaFormatMark {
  title: string;
  spec: string;
}

function formatAspectRatio(width?: number, height?: number): string {
  if (!width || !height) return '';
  const ratio = width / height;
  if (Math.abs(ratio - 16 / 9) < 0.04) return '16 : 9';
  if (Math.abs(ratio - 4 / 3) < 0.04) return '4 : 3';
  if (Math.abs(ratio - 21 / 9) < 0.06) return '21 : 9';
  return `${ratio.toFixed(2)} : 1`;
}

export function formatResolutionMark(video?: MediaStream): MediaFormatMark {
  const width = video?.width;
  const height = video?.height;
  let title = 'VIDEO';
  if ((height && height >= 2100) || (width && width >= 3800)) title = '4K UHD';
  else if ((height && height >= 1400) || (width && width >= 2500)) title = '2K QHD';
  else if ((height && height >= 1000) || (width && width >= 1900)) title = 'Full HD 1080p';
  else if ((height && height >= 700) || (width && width >= 1200)) title = 'HD 720p';
  else if (height) title = `SD ${height}p`;
  const spec = [width && height ? `${width} × ${height}` : '', formatAspectRatio(width, height)].filter(Boolean).join(' · ');
  return { title, spec };
}

export function formatDynamicRangeMark(video?: MediaStream): MediaFormatMark {
  const bitDepth = video?.bit_depth ? `${video.bit_depth}-bit` : '';
  const colorSpace = video?.color_space?.toUpperCase().replace(/^BT(\d+)/, 'BT.$1') || '';
  if (video?.dv_profile) {
    return {
      title: 'Dolby Vision',
      spec: [`Profile ${video.dv_profile}`, colorSpace || 'BT.2020', bitDepth || '10-bit'].filter(Boolean).join(' · '),
    };
  }
  if (video?.color_transfer === 'smpte2084') {
    return {
      title: 'HDR10',
      spec: [colorSpace || 'BT.2020', bitDepth || '10-bit'].filter(Boolean).join(' · '),
    };
  }
  if (video?.color_transfer === 'arib-std-b67') {
    return {
      title: 'HLG',
      spec: [colorSpace || 'BT.2020', bitDepth || '10-bit'].filter(Boolean).join(' · '),
    };
  }
  return {
    title: 'SDR',
    spec: [colorSpace || 'BT.709', bitDepth || '8-bit'].filter(Boolean).join(' · '),
  };
}

export function formatAudioMark(audio?: MediaStream, asset?: MediaAsset): MediaFormatMark | null {
  if (!audio) return null;
  const codec = audio.codec.toLowerCase();
  const profile = audio.profile?.toLowerCase() ?? '';
  let title = audio.codec.toUpperCase();
  if (codec === 'eac3') title = profile.includes('atmos') ? 'Dolby Atmos' : 'Dolby Digital Plus';
  else if (codec === 'ac3') title = 'Dolby Digital';
  else if (codec === 'truehd') title = profile.includes('atmos') ? 'Dolby TrueHD Atmos' : 'Dolby TrueHD';
  else if (codec === 'dts') title = profile.includes('ma') ? 'DTS-HD MA' : profile.includes('x') ? 'DTS:X' : 'DTS Audio';
  else if (codec === 'flac') title = 'FLAC Lossless';
  else if (codec === 'aac') title = 'AAC Audio';
  else if (codec === 'opus') title = 'Opus Audio';
  else if (codec.startsWith('pcm')) title = 'PCM Lossless';
  const ch = formatAudioChannels(audio.channels, audio.channel_layout);
  const sampleRate = audio.sample_rate ? `${Math.round(audio.sample_rate / 1000)} kHz` : '';
  const bitrate = !sampleRate && asset?.bitrate_bps ? formatBitrateBps(asset.bitrate_bps) : '';
  const spec = [[audio.codec.toUpperCase(), ch].filter(Boolean).join(' '), sampleRate, bitrate].filter(Boolean).join(' · ');
  return { title, spec };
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
