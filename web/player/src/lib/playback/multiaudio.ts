// Framework-agnostic in-place multi-audio switching for HLS.js and native <video>.audioTracks.

import type { MediaStream, PlaybackOptions } from '../../types.ts';
import type {
  ProgressEventName,
  ReportProgressOptions,
} from './ProgressReporter.ts';

export interface HlsAudioTrackLike {
  readonly id?: number;
  readonly name?: string;
  readonly lang?: string;
  readonly groupId?: string;
  readonly channels?: string;
  readonly default?: boolean;
  readonly autoselect?: boolean;
  readonly url?: string;
}

export interface NativeAudioTrackLike {
  readonly id?: string;
  readonly label?: string;
  readonly language?: string;
  readonly kind?: string;
  enabled: boolean;
}

export interface NativeAudioTrackListLike {
  readonly length: number;
  readonly [index: number]: NativeAudioTrackLike | undefined;
}

export interface HlsAudioAdapter {
  audioTrack: number;
  readonly audioTracks?: readonly HlsAudioTrackLike[];
}

export interface AudioTrackChangeMetadata {
  readonly eventName: 'AudioTrackChange';
  readonly targetTrackIndex: number;
  readonly previousTrackIndex: number;
  readonly audioStreamIndex?: number;
  readonly language?: string;
  readonly title?: string;
}

export interface AudioSwitchProgressReporter {
  updateSelection?: (selection: PlaybackOptions) => void;
  reportProgress: (
    eventName?: ProgressEventName,
    options?: ReportProgressOptions,
  ) => Promise<void> | void;
}

export interface SwitchAudioInPlaceOptions {
  readonly stream?: MediaStream;
  readonly currentSelection?: PlaybackOptions;
  readonly positionSec?: number;
  readonly onProgress?: (metadata: AudioTrackChangeMetadata) => void;
  readonly reporter?: AudioSwitchProgressReporter | null;
}

export interface AudioSwitchResult {
  readonly switched: boolean;
  readonly changed: boolean;
  readonly metadata: AudioTrackChangeMetadata;
}

export interface MultiAudioControllerOptions {
  readonly streams?: readonly MediaStream[];
  readonly hlsAdapter?: HlsAudioAdapter | null;
  readonly nativeTracks?: NativeAudioTrackListLike | null;
  readonly onProgress?: (metadata: AudioTrackChangeMetadata) => void;
  readonly reporter?: AudioSwitchProgressReporter | null;
}

const LANGUAGE_ALIASES: Readonly<Record<string, string>> = {
  ara: 'ar',
  ces: 'cs',
  chi: 'zh',
  cmn: 'zh',
  cze: 'cs',
  dan: 'da',
  deu: 'de',
  dut: 'nl',
  ell: 'el',
  eng: 'en',
  fin: 'fi',
  fra: 'fr',
  fre: 'fr',
  ger: 'de',
  gre: 'el',
  heb: 'he',
  hin: 'hi',
  hun: 'hu',
  ind: 'id',
  ita: 'it',
  jpn: 'ja',
  kor: 'ko',
  nld: 'nl',
  nor: 'no',
  pol: 'pl',
  por: 'pt',
  ron: 'ro',
  rum: 'ro',
  rus: 'ru',
  spa: 'es',
  swe: 'sv',
  tha: 'th',
  tur: 'tr',
  ukr: 'uk',
  vie: 'vi',
  zho: 'zh',
};

const NAME_STREAM_INDEX_RE =
  /(?:^|[\s([\-_:/])(?:#|(?:stream|idx|index)[\s_:-]*|audio[_:-]+)(\d+)(?!\.\d)(?=$|[\s)\],;:/\-_])/i;
const URL_AUDIO_INDEX_QUERY_RE = /[?&]AudioStreamIndex=(\d+)(?:&|$)/i;
const URL_AUDIO_INDEX_PATH_RE = /\/(?:audio|stream)[/_-](\d+)(?:\/|\.m3u8|$|\?)/i;

function normalizeText(value: string | undefined): string {
  if (!value) return '';
  return value.trim().replace(/\s+/g, ' ').toLowerCase();
}

/**
 * Normalizes ISO 639-1, ISO 639-2/B, ISO 639-2/T, and BCP-47 language tags to
 * a canonical primary language code (e.g., `eng`/`en-US` -> `en`, `chi`/`zh-CN` -> `zh`).
 */
export function normalizeAudioLanguage(lang: string | undefined): string {
  const cleaned = normalizeText(lang).replace(/_/g, '-');
  if (!cleaned || cleaned === 'und' || cleaned === 'unknown') return '';
  const primary = cleaned.split('-')[0] ?? '';
  if (!primary || primary === 'und') return '';
  return LANGUAGE_ALIASES[primary] ?? primary;
}

function normalizedLanguageTag(lang: string | undefined): string {
  const cleaned = normalizeText(lang).replace(/_/g, '-');
  if (!cleaned || cleaned === 'und' || cleaned === 'unknown') return '';
  const parts = cleaned.split('-').filter(Boolean);
  if (parts.length === 0) return '';
  const primary = LANGUAGE_ALIASES[parts[0]] ?? parts[0];
  return [primary, ...parts.slice(1)].join('-');
}

function languagesConflict(a: string | undefined, b: string | undefined): boolean {
  const normA = normalizeAudioLanguage(a);
  const normB = normalizeAudioLanguage(b);
  return Boolean(normA && normB && normA !== normB);
}

/**
 * Parses an explicit server stream index tag embedded in an HLS audio track's
 * `name` (e.g. `"English #2"`, `"stream-3"`, `"audio_1"`) or rendition `url`.
 */
export function parseExplicitStreamIndex(track: HlsAudioTrackLike): number | null {
  if (track.name) {
    const match = NAME_STREAM_INDEX_RE.exec(track.name);
    if (match) {
      const parsed = Number.parseInt(match[1], 10);
      if (Number.isSafeInteger(parsed) && parsed >= 0) return parsed;
    }
  }
  if (track.url) {
    const queryMatch = URL_AUDIO_INDEX_QUERY_RE.exec(track.url);
    if (queryMatch) {
      const parsed = Number.parseInt(queryMatch[1], 10);
      if (Number.isSafeInteger(parsed) && parsed >= 0) return parsed;
    }
    const pathMatch = URL_AUDIO_INDEX_PATH_RE.exec(track.url);
    if (pathMatch) {
      const parsed = Number.parseInt(pathMatch[1], 10);
      if (Number.isSafeInteger(parsed) && parsed >= 0) return parsed;
    }
  }
  return null;
}

/**
 * Parses channel counts from HLS `CHANNELS` attribute strings (e.g. `"6"`,
 * `"6/JOC"`, `"2"`), layout labels (`"5.1"`, `"7.1"`, `"stereo"`), or numbers.
 */
export function parseChannelCount(
  channels: string | number | undefined,
): number | null {
  if (typeof channels === 'number') {
    return Number.isInteger(channels) && channels > 0 ? channels : null;
  }
  if (!channels) return null;
  const trimmed = channels.trim().toLowerCase();
  if (!trimmed) return null;
  if (trimmed === 'mono') return 1;
  if (trimmed === 'stereo') return 2;
  const layout = /^(\d+)\.(\d+)$/.exec(trimmed);
  if (layout) {
    return Number.parseInt(layout[1], 10) + Number.parseInt(layout[2], 10);
  }
  const hlsChannels = /^(\d+)(?:\/.*)?$/.exec(trimmed);
  if (hlsChannels) {
    const count = Number.parseInt(hlsChannels[1], 10);
    return count > 0 ? count : null;
  }
  return null;
}

function trackChannelCount(track: HlsAudioTrackLike): number | null {
  const fromAttr = parseChannelCount(track.channels);
  if (fromAttr !== null) return fromAttr;
  if (track.name) {
    const layoutMatch = /\b(\d\.\d)\b/.exec(track.name);
    if (layoutMatch) return parseChannelCount(layoutMatch[1]);
    const chMatch = /\b(\d+)\s*(?:ch|channels?)\b/i.exec(track.name);
    if (chMatch) {
      const parsed = Number.parseInt(chMatch[1], 10);
      if (parsed > 0) return parsed;
    }
  }
  return null;
}

function streamChannelCount(stream: MediaStream): number | null {
  const fromCount = parseChannelCount(stream.Channels);
  if (fromCount !== null) return fromCount;
  return parseChannelCount(stream.ChannelLayout);
}

/**
 * Converts a native `<video>.audioTracks` list into `HlsAudioTrackLike[]`
 * so the same matching logic works for both HLS.js and native Safari HLS.
 */
export function normalizeNativeAudioTracks(
  trackList: NativeAudioTrackListLike | null | undefined,
): HlsAudioTrackLike[] {
  if (!trackList || trackList.length <= 0) return [];
  const result: HlsAudioTrackLike[] = [];
  for (let i = 0; i < trackList.length; i += 1) {
    const track = trackList[i];
    if (!track) continue;
    const idName = track.id && NAME_STREAM_INDEX_RE.test(track.id) ? track.id : undefined;
    result.push({
      id: i,
      name: track.label || idName || undefined,
      lang: track.language || undefined,
      default: track.enabled,
    });
  }
  return result;
}

function filterAudioStreams(
  streams: readonly MediaStream[] | undefined,
): MediaStream[] {
  if (!streams || streams.length === 0) return [];
  return streams.filter((stream) => stream.Type === 'Audio');
}

function streamTitles(stream: MediaStream): string[] {
  const values: string[] = [];
  const title = normalizeText(stream.Title);
  const display = normalizeText(stream.DisplayTitle);
  if (title) values.push(title);
  if (display && display !== title) values.push(display);
  return values;
}

/**
 * Determines whether switching to `targetStream` can happen in-place on an
 * active demuxed multi-audio HLS manifest without renegotiating the session.
 *
 * Returns the target HLS `audioTrack` index (`>= 0`) when the active manifest
 * has at least 2 audio tracks and contains a matching track for `targetStream`,
 * or `-1` when a full `renegotiate()` is required (Direct Play, single-audio
 * Emby HLS, or target audio stream absent from the manifest).
 */
export function canSwitchAudioInPlace(
  hlsAudioTracks: readonly HlsAudioTrackLike[] | null | undefined,
  targetStream: MediaStream | null | undefined,
  allAudioStreams?: readonly MediaStream[],
): number {
  if (!targetStream || targetStream.Type !== 'Audio') return -1;
  if (!hlsAudioTracks || hlsAudioTracks.length < 2) return -1;

  const explicitIndices = hlsAudioTracks.map((track) =>
    parseExplicitStreamIndex(track),
  );

  // 1. Exact stream index tag match (e.g. `#2`, `stream-2`, `AudioStreamIndex=2`).
  const exactIndexMatch = explicitIndices.findIndex(
    (idx) => idx === targetStream.Index,
  );
  if (exactIndexMatch >= 0) return exactIndexMatch;

  // If every manifest track carries an explicit stream index tag and none
  // matched, the target stream is definitively absent from this manifest.
  if (explicitIndices.every((idx) => idx !== null)) return -1;

  const availableIndices: number[] = [];
  for (let i = 0; i < hlsAudioTracks.length; i += 1) {
    const explicit = explicitIndices[i];
    if (explicit === null || explicit === targetStream.Index) {
      availableIndices.push(i);
    }
  }
  if (availableIndices.length === 0) return -1;

  const audioStreams = filterAudioStreams(allAudioStreams);
  const targetLang = normalizeAudioLanguage(targetStream.Language);
  const targetLangTag = normalizedLanguageTag(targetStream.Language);
  const targetChannels = streamChannelCount(targetStream);
  const titles = streamTitles(targetStream);

  // 2. Exact title / displayTitle match (when language does not conflict).
  if (titles.length > 0) {
    const titleMatches = availableIndices.filter((idx) => {
      const track = hlsAudioTracks[idx];
      const trackName = normalizeText(track.name);
      return (
        Boolean(trackName) &&
        titles.includes(trackName) &&
        !languagesConflict(track.lang, targetStream.Language)
      );
    });
    if (titleMatches.length === 1) return titleMatches[0];
    if (titleMatches.length > 1) {
      const resolved = disambiguateCandidates(
        titleMatches,
        hlsAudioTracks,
        targetStream,
        audioStreams,
        targetChannels,
      );
      if (resolved >= 0) return resolved;
    }
  }

  // 3. Language match + title/channel/order disambiguation.
  if (targetLang) {
    const exactTagMatches = targetLangTag
      ? availableIndices.filter(
          (idx) => normalizedLanguageTag(hlsAudioTracks[idx].lang) === targetLangTag,
        )
      : [];
    const baseLangMatches = availableIndices.filter(
      (idx) => normalizeAudioLanguage(hlsAudioTracks[idx].lang) === targetLang,
    );
    const langCandidates =
      exactTagMatches.length > 0 ? exactTagMatches : baseLangMatches;

    if (langCandidates.length === 0) return -1;

    let narrowed = langCandidates;

    if (narrowed.length > 1 && titles.length > 0) {
      const partialTitle = narrowed.filter((idx) => {
        const trackName = normalizeText(hlsAudioTracks[idx].name);
        return (
          Boolean(trackName) &&
          titles.some((t) => trackName.includes(t) || t.includes(trackName))
        );
      });
      if (partialTitle.length > 0) narrowed = partialTitle;
    }

    if (narrowed.length > 1 && targetChannels !== null) {
      const channelMatches = narrowed.filter(
        (idx) => trackChannelCount(hlsAudioTracks[idx]) === targetChannels,
      );
      if (channelMatches.length > 0) narrowed = channelMatches;
    }

    if (narrowed.length === 1) {
      const candidateIdx = narrowed[0];
      const candidateChannels = trackChannelCount(hlsAudioTracks[candidateIdx]);
      if (
        candidateChannels !== null &&
        targetChannels !== null &&
        candidateChannels !== targetChannels &&
        audioStreams.some(
          (stream) =>
            stream.Index !== targetStream.Index &&
            normalizeAudioLanguage(stream.Language) === targetLang &&
            streamChannelCount(stream) === candidateChannels,
        )
      ) {
        return -1;
      }
      return candidateIdx;
    }

    return disambiguateCandidates(
      narrowed,
      hlsAudioTracks,
      targetStream,
      audioStreams,
      targetChannels,
    );
  }

  // 4. Unlabeled manifest tracks: fall back to track order only when every
  // track lacks language metadata and stream counts align 1:1.
  if (
    audioStreams.length === hlsAudioTracks.length &&
    hlsAudioTracks.every((track) => !normalizeAudioLanguage(track.lang))
  ) {
    const ordinal = audioStreams.findIndex(
      (stream) => stream.Index === targetStream.Index,
    );
    if (ordinal >= 0 && ordinal < hlsAudioTracks.length) return ordinal;
  }

  return -1;
}

function disambiguateCandidates(
  candidates: readonly number[],
  hlsAudioTracks: readonly HlsAudioTrackLike[],
  targetStream: MediaStream,
  audioStreams: readonly MediaStream[],
  targetChannels: number | null,
): number {
  if (candidates.length === 0) return -1;
  if (candidates.length === 1) return candidates[0];

  const targetLang = normalizeAudioLanguage(targetStream.Language);

  if (audioStreams.length > 0) {
    const peerStreams = audioStreams.filter((stream) => {
      if (targetLang && normalizeAudioLanguage(stream.Language) !== targetLang) {
        return false;
      }
      if (
        targetChannels !== null &&
        candidates.every(
          (idx) => trackChannelCount(hlsAudioTracks[idx]) === targetChannels,
        )
      ) {
        return streamChannelCount(stream) === targetChannels;
      }
      return true;
    });
    const ordinal = peerStreams.findIndex(
      (stream) => stream.Index === targetStream.Index,
    );
    if (ordinal >= 0) {
      return ordinal < candidates.length ? candidates[ordinal] : -1;
    }
  }

  if (targetStream.IsDefault) {
    const defaultMatch = candidates.find((idx) =>
      Boolean(hlsAudioTracks[idx].default),
    );
    if (defaultMatch !== undefined) return defaultMatch;
  }

  return candidates[0];
}

/**
 * Maps each server audio `MediaStream.Index` to its matching HLS manifest
 * `audioTrack` index (`>= 0`). Streams that cannot be switched in-place are
 * omitted from the returned map.
 */
export function mapAudioStreamsToHlsTracks(
  audioStreams: readonly MediaStream[],
  hlsAudioTracks: readonly HlsAudioTrackLike[] | null | undefined,
): Map<number, number> {
  const mapping = new Map<number, number>();
  const filtered = filterAudioStreams(audioStreams);
  if (!hlsAudioTracks || hlsAudioTracks.length < 2 || filtered.length === 0) {
    return mapping;
  }
  for (const stream of filtered) {
    const trackIndex = canSwitchAudioInPlace(hlsAudioTracks, stream, filtered);
    if (trackIndex >= 0) {
      mapping.set(stream.Index, trackIndex);
    }
  }
  return mapping;
}

function buildMetadata(
  targetTrackIndex: number,
  previousTrackIndex: number,
  matchedTrack: HlsAudioTrackLike | undefined,
  stream: MediaStream | undefined,
): AudioTrackChangeMetadata {
  const language = stream?.Language ?? matchedTrack?.lang;
  const title = stream?.DisplayTitle ?? stream?.Title ?? matchedTrack?.name;
  return {
    eventName: 'AudioTrackChange',
    targetTrackIndex,
    previousTrackIndex,
    ...(stream !== undefined ? { audioStreamIndex: stream.Index } : {}),
    ...(language ? { language } : {}),
    ...(title ? { title } : {}),
  };
}

function emitAudioTrackChange(
  metadata: AudioTrackChangeMetadata,
  options: SwitchAudioInPlaceOptions | undefined,
): void {
  options?.onProgress?.(metadata);
  const reporter = options?.reporter;
  if (!reporter) return;
  if (options?.stream !== undefined && reporter.updateSelection) {
    reporter.updateSelection({
      ...options.currentSelection,
      audioStreamIndex: options.stream.Index,
    });
  }
  void reporter.reportProgress(
    metadata.eventName,
    options?.positionSec !== undefined
      ? { positionSec: options.positionSec }
      : undefined,
  );
}

/**
 * Switches `hlsAdapter.audioTrack = targetTrackIndex` in-place with zero video
 * restart and emits `AudioTrackChange` progress metadata.
 */
export function switchAudioInPlace(
  hlsAdapter: HlsAudioAdapter | null | undefined,
  targetTrackIndex: number,
  options?: SwitchAudioInPlaceOptions,
): AudioSwitchResult {
  const previousTrackIndex = hlsAdapter ? hlsAdapter.audioTrack : -1;
  const tracks = hlsAdapter?.audioTracks;
  const validIndex =
    Boolean(hlsAdapter) &&
    Number.isInteger(targetTrackIndex) &&
    targetTrackIndex >= 0 &&
    (tracks === undefined ||
      (tracks.length >= 2 && targetTrackIndex < tracks.length));

  const metadata = buildMetadata(
    targetTrackIndex,
    previousTrackIndex,
    validIndex && tracks ? tracks[targetTrackIndex] : undefined,
    options?.stream,
  );

  if (!validIndex || !hlsAdapter) {
    return { switched: false, changed: false, metadata };
  }

  hlsAdapter.audioTrack = targetTrackIndex;
  emitAudioTrackChange(metadata, options);
  return {
    switched: true,
    changed: previousTrackIndex !== targetTrackIndex,
    metadata,
  };
}

/**
 * Switches a native `<video>.audioTracks` track list in-place by enabling
 * `targetTrackIndex` and disabling all sibling tracks, emitting
 * `AudioTrackChange` progress metadata.
 */
export function switchNativeAudioInPlace(
  trackList: NativeAudioTrackListLike | null | undefined,
  targetTrackIndex: number,
  options?: SwitchAudioInPlaceOptions,
): AudioSwitchResult {
  let previousTrackIndex = -1;
  if (trackList) {
    for (let i = 0; i < trackList.length; i += 1) {
      if (trackList[i]?.enabled) {
        previousTrackIndex = i;
        break;
      }
    }
  }
  const normalized = normalizeNativeAudioTracks(trackList);
  const validIndex =
    Boolean(trackList) &&
    trackList!.length >= 2 &&
    Number.isInteger(targetTrackIndex) &&
    targetTrackIndex >= 0 &&
    targetTrackIndex < trackList!.length &&
    Boolean(trackList![targetTrackIndex]);

  const metadata = buildMetadata(
    targetTrackIndex,
    previousTrackIndex,
    validIndex ? normalized[targetTrackIndex] : undefined,
    options?.stream,
  );

  if (!validIndex || !trackList) {
    return { switched: false, changed: false, metadata };
  }

  for (let i = 0; i < trackList.length; i += 1) {
    const track = trackList[i];
    if (track) track.enabled = i === targetTrackIndex;
  }
  emitAudioTrackChange(metadata, options);
  return {
    switched: true,
    changed: previousTrackIndex !== targetTrackIndex,
    metadata,
  };
}

/**
 * Framework-agnostic coordinator that tracks server `MediaStream` audio
 * metadata alongside an active HLS.js adapter or native `<video>.audioTracks`
 * list and performs zero-restart in-place audio switching when possible.
 */
export class MultiAudioController {
  private audioStreams: MediaStream[];
  private hlsAdapter: HlsAudioAdapter | null;
  private nativeTracks: NativeAudioTrackListLike | null;
  private readonly onProgress?: (metadata: AudioTrackChangeMetadata) => void;
  private reporter: AudioSwitchProgressReporter | null;

  constructor(options: MultiAudioControllerOptions = {}) {
    this.audioStreams = filterAudioStreams(options.streams);
    this.hlsAdapter = options.hlsAdapter ?? null;
    this.nativeTracks = options.nativeTracks ?? null;
    this.onProgress = options.onProgress;
    this.reporter = options.reporter ?? null;
  }

  setStreams(streams: readonly MediaStream[] | undefined): void {
    this.audioStreams = filterAudioStreams(streams);
  }

  attachHls(adapter: HlsAudioAdapter | null): void {
    this.hlsAdapter = adapter;
  }

  attachNative(trackList: NativeAudioTrackListLike | null): void {
    this.nativeTracks = trackList;
  }

  setReporter(reporter: AudioSwitchProgressReporter | null): void {
    this.reporter = reporter;
  }

  getAudioTracks(): readonly HlsAudioTrackLike[] {
    if (this.hlsAdapter?.audioTracks) {
      return this.hlsAdapter.audioTracks;
    }
    if (this.nativeTracks) {
      return normalizeNativeAudioTracks(this.nativeTracks);
    }
    return [];
  }

  getActiveTrackIndex(): number {
    if (this.hlsAdapter) {
      return this.hlsAdapter.audioTrack;
    }
    if (this.nativeTracks) {
      for (let i = 0; i < this.nativeTracks.length; i += 1) {
        if (this.nativeTracks[i]?.enabled) return i;
      }
    }
    return -1;
  }

  resolveTrackIndex(target: MediaStream | number): number {
    const stream = this.findStream(target);
    if (!stream) return -1;
    return canSwitchAudioInPlace(
      this.getAudioTracks(),
      stream,
      this.audioStreams,
    );
  }

  canSwitchInPlace(target: MediaStream | number): boolean {
    return this.resolveTrackIndex(target) >= 0;
  }

  mapStreams(): Map<number, number> {
    return mapAudioStreamsToHlsTracks(this.audioStreams, this.getAudioTracks());
  }

  /**
   * Attempts to switch to `target` in-place. Returns the `AudioSwitchResult`
   * when switched in-place, or `null` when a full `renegotiate()` is required.
   */
  switchToStream(
    target: MediaStream | number,
    options: Omit<SwitchAudioInPlaceOptions, 'stream'> = {},
  ): AudioSwitchResult | null {
    const stream = this.findStream(target);
    if (!stream) return null;
    const trackIndex = this.resolveTrackIndex(stream);
    if (trackIndex < 0) return null;

    const mergedOptions: SwitchAudioInPlaceOptions = {
      stream,
      currentSelection: options.currentSelection,
      positionSec: options.positionSec,
      onProgress: options.onProgress ?? this.onProgress,
      reporter: options.reporter ?? this.reporter,
    };

    if (this.hlsAdapter) {
      const result = switchAudioInPlace(
        this.hlsAdapter,
        trackIndex,
        mergedOptions,
      );
      return result.switched ? result : null;
    }
    if (this.nativeTracks) {
      const result = switchNativeAudioInPlace(
        this.nativeTracks,
        trackIndex,
        mergedOptions,
      );
      return result.switched ? result : null;
    }
    return null;
  }

  private findStream(target: MediaStream | number): MediaStream | undefined {
    if (typeof target === 'number') {
      return this.audioStreams.find((stream) => stream.Index === target);
    }
    return target.Type === 'Audio' ? target : undefined;
  }
}
