// Pure helpers mapping Phase 3 single-RTT /api/v1/playback/session requests
// and responses into framework-agnostic player playback startup state.

import type {
  Chapter,
  GobyCreditsInterval,
  MediaSource,
  MediaStream,
  NativePlaybackAudioTrack,
  NativePlaybackMarker,
  NativePlaybackMode,
  NativePlaybackSessionRequest,
  NativePlaybackSessionResponse,
  NativePlaybackSubtitleTrack,
  PlaybackInfo,
  PlaybackOptions,
  PlaybackSession,
  Quality,
  SignedMediaTicket,
} from '../../types.ts';
import { isBundledAssRendererAvailable } from '../subtitles/ass/AssRendererAdapter.ts';
import {
  detectSubtitleCapabilities,
  type SubtitleCapabilities,
} from '../subtitles/subtitleCapabilities.ts';
import type { TimeInterval } from './IntroCreditsController.ts';

export const NATIVE_TICKS_PER_SECOND = 10_000_000;

const QUALITY_MAX_BITRATE: Record<Exclude<Quality, 'original'>, number> = {
  '1080p': 20_000_000,
  '720p': 8_000_000,
  '480p': 3_000_000,
};

const TEXT_SUBTITLE_CODECS = new Set([
  'srt',
  'subrip',
  'ass',
  'ssa',
  'webvtt',
  'vtt',
  'mov_text',
  'ttml',
]);

export interface NativeSessionRequestOptions {
  readonly options?: PlaybackOptions;
  readonly supportsNativeFMP4?: boolean;
  readonly subtitles?: Partial<SubtitleCapabilities>;
  readonly ticketTtlSeconds?: number;
}

export interface MapNativeSessionOptions {
  readonly requestedStartTimeTicks?: number;
  readonly requestedSubtitleStreamIndex?: number;
}

export interface ExtractedNativeMarkers {
  readonly intro: TimeInterval | null;
  readonly credits: TimeInterval[] | null;
  readonly chapters?: Chapter[];
  readonly creditsIntervals?: GobyCreditsInterval[];
}

export interface NativePlaybackStartupState {
  readonly session: PlaybackSession;
  readonly playbackMode: NativePlaybackMode;
  readonly streamUrl: string;
  readonly ticket: SignedMediaTicket;
  readonly ticketPathPrefix: string;
  readonly ticketExpiresAtMs: number;
  readonly resumePositionTicks: number;
  readonly resumePositionSeconds: number;
  readonly startTimeTicks: number;
  readonly startTimeSeconds: number;
  readonly durationTicks: number;
  readonly durationSeconds: number;
  readonly selectedAudioStreamIndex?: number;
  readonly selectedSubtitleStreamIndex?: number;
  readonly audioTracks: readonly NativePlaybackAudioTrack[];
  readonly subtitleTracks: readonly NativePlaybackSubtitleTrack[];
  readonly externalAssSubtitles: Readonly<Record<number, string>>;
  readonly externalPgsSubtitles: Readonly<Record<number, string>>;
  readonly externalVttSubtitles: Readonly<Record<number, string>>;
  readonly intro: TimeInterval | null;
  readonly credits: readonly TimeInterval[] | null;
  readonly markers: readonly NativePlaybackMarker[];
}

function isAssPath(rawUrl: string): boolean {
  return /\/Stream\.(?:ass|ssa)(?:[?#]|$)/i.test(rawUrl.trim());
}

function isPgsPath(rawUrl: string): boolean {
  return /\/Stream\.sup(?:[?#]|$)/i.test(rawUrl.trim());
}

function isTextSubtitleCodec(codec: string | undefined): boolean {
  return Boolean(codec && TEXT_SUBTITLE_CODECS.has(codec.toLowerCase()));
}

/**
 * Builds a POST /api/v1/playback/session request payload from player options
 * and detected client capabilities.
 */
export function buildNativePlaybackSessionRequest(
  itemId: string,
  config: NativeSessionRequestOptions = {},
): NativePlaybackSessionRequest {
  const options = config.options ?? {};
  const subtitles = config.subtitles ?? detectSubtitleCapabilities();
  const bitrate =
    options.quality && options.quality !== 'original'
      ? QUALITY_MAX_BITRATE[options.quality]
      : undefined;

  const supportsClientAss = Boolean(subtitles.ass) && isBundledAssRendererAvailable();
  const supportsClientPgs = Boolean(subtitles.pgs);

  const req: NativePlaybackSessionRequest = {
    ItemId: itemId,
    ...(options.mediaSourceId ? { MediaSourceId: options.mediaSourceId } : {}),
    ...(options.audioStreamIndex !== undefined ? { AudioStreamIndex: options.audioStreamIndex } : {}),
    ...(options.subtitleStreamIndex !== undefined ? { SubtitleStreamIndex: options.subtitleStreamIndex } : {}),
    ...(bitrate !== undefined ? { MaxStreamingBitrate: bitrate } : {}),
    SupportsNativeFMP4: config.supportsNativeFMP4 ?? true,
    ...(supportsClientAss ? { SupportsClientASS: true } : {}),
    ...(supportsClientPgs ? { SupportsClientPGS: true } : {}),
    ...(config.ticketTtlSeconds !== undefined ? { TicketTtlSeconds: config.ticketTtlSeconds } : {}),
  };
  return req;
}

/**
 * Maps a native /api/v1/playback/session PlaybackMode into the player's
 * PlaybackSession delivery method.
 */
export function mapNativePlaybackMethod(mode: NativePlaybackMode): PlaybackSession['method'] {
  switch (mode) {
    case 'direct_play':
      return 'DirectPlay';
    case 'native_fmp4_hls':
      return 'DirectStream';
    case 'transcode_hls':
      return 'Transcode';
  }
}

/**
 * Projects server-provided native intro and credits markers into both
 * IntroCreditsController TimeIntervals and Emby-compatible Chapter /
 * GobyCreditsInterval arrays for seamless PlayerPage integration.
 */
export function extractNativeMarkers(
  markers: readonly NativePlaybackMarker[] | undefined,
  durationTicks: number,
): ExtractedNativeMarkers {
  if (!markers || markers.length === 0) {
    return { intro: null, credits: null };
  }

  const validDuration = Number.isFinite(durationTicks) && durationTicks > 0 ? durationTicks : 0;
  let intro: TimeInterval | null = null;
  let introTicks: { start: number; end: number } | null = null;
  const rawCredits: Array<{ start: number; end: number }> = [];

  for (const marker of markers) {
    if (
      !Number.isFinite(marker.StartTicks) ||
      !Number.isFinite(marker.EndTicks) ||
      marker.StartTicks < 0 ||
      marker.EndTicks <= marker.StartTicks
    ) {
      continue;
    }
    const clampedEnd = validDuration > 0 ? Math.min(marker.EndTicks, validDuration) : marker.EndTicks;
    if (clampedEnd <= marker.StartTicks) continue;

    if (marker.Type === 'intro' && !intro) {
      intro = {
        from: marker.StartTicks / NATIVE_TICKS_PER_SECOND,
        to: clampedEnd / NATIVE_TICKS_PER_SECOND,
      };
      introTicks = { start: marker.StartTicks, end: clampedEnd };
    } else if (marker.Type === 'credits') {
      rawCredits.push({ start: marker.StartTicks, end: clampedEnd });
    }
  }

  rawCredits.sort((a, b) => a.start - b.start);
  const mergedCredits: Array<{ start: number; end: number }> = [];
  for (const seg of rawCredits) {
    const prev = mergedCredits[mergedCredits.length - 1];
    if (prev && seg.start <= prev.end) {
      if (seg.end > prev.end) prev.end = seg.end;
    } else {
      mergedCredits.push({ ...seg });
    }
  }

  const chapters: Chapter[] | undefined = introTicks
    ? [
        { StartPositionTicks: introTicks.start, Name: 'Intro', MarkerType: 'IntroStart' },
        { StartPositionTicks: introTicks.end, Name: 'Intro End', MarkerType: 'IntroEnd' },
      ]
    : undefined;

  const credits: TimeInterval[] | null =
    mergedCredits.length > 0
      ? mergedCredits.map((seg) => ({
          from: seg.start / NATIVE_TICKS_PER_SECOND,
          to: seg.end / NATIVE_TICKS_PER_SECOND,
        }))
      : null;

  const creditsIntervals: GobyCreditsInterval[] | undefined =
    mergedCredits.length > 0
      ? mergedCredits.map((seg) => ({
          StartPositionTicks: seg.start,
          EndPositionTicks: seg.end,
          Source: 'native',
        }))
      : undefined;

  return {
    intro,
    credits,
    ...(chapters ? { chapters } : {}),
    ...(creditsIntervals ? { creditsIntervals } : {}),
  };
}

function toAudioMediaStream(track: NativePlaybackAudioTrack): MediaStream {
  return {
    Index: track.Index,
    Type: 'Audio',
    ...(track.Language !== undefined ? { Language: track.Language } : {}),
    DisplayTitle: track.DisplayTitle,
    ...(track.Codec !== undefined ? { Codec: track.Codec } : {}),
    ...(track.Channels !== undefined ? { Channels: track.Channels } : {}),
    IsDefault: track.IsDefault,
  };
}

function toSubtitleMediaStream(track: NativePlaybackSubtitleTrack): MediaStream {
  return {
    Index: track.Index,
    Type: 'Subtitle',
    ...(track.Language !== undefined ? { Language: track.Language } : {}),
    DisplayTitle: track.DisplayTitle,
    ...(track.Codec !== undefined ? { Codec: track.Codec } : {}),
    IsDefault: track.IsDefault,
    IsForced: track.IsForced,
    IsExternal: track.IsExternal,
    IsTextSubtitleStream: isTextSubtitleCodec(track.Codec),
    DeliveryMethod: track.DeliveryMethod,
    ...(track.ExternalUrl ? { DeliveryUrl: track.ExternalUrl, SupportsExternalStream: true } : {}),
  };
}

/**
 * Maps a validated NativePlaybackSessionResponse into the player's playback
 * startup state (PlaybackSession, ticket metadata for background renewal,
 * audio/subtitle selections, external ASS/PGS/VTT maps, intro/credits markers,
 * and resume position).
 */
export function buildNativePlaybackStartupState(
  response: NativePlaybackSessionResponse,
  opts: MapNativeSessionOptions = {},
): NativePlaybackStartupState {
  const method = mapNativePlaybackMethod(response.PlaybackMode);
  const ticket: SignedMediaTicket = {
    Ticket: response.Ticket.Ticket,
    ItemId: response.ItemId,
    PathPrefix: response.Ticket.PathPrefix,
    ExpiresUnix: response.Ticket.ExpiresUnix,
    TtlSeconds: response.Ticket.TtlSeconds,
  };

  const selectedAudio =
    response.AudioTracks.find((track) => track.IsSelected) ??
    response.AudioTracks.find((track) => track.IsDefault) ??
    response.AudioTracks[0];
  const selectedAudioStreamIndex = selectedAudio?.Index;

  const externalAssSubtitles: Record<number, string> = {};
  const externalPgsSubtitles: Record<number, string> = {};
  const externalVttSubtitles: Record<number, string> = {};

  for (const track of response.SubtitleTracks) {
    if (track.DeliveryMethod !== 'External' || !track.ExternalUrl) continue;
    const codec = track.Codec?.toLowerCase();
    if ((codec === 'ass' || codec === 'ssa') && isAssPath(track.ExternalUrl)) {
      externalAssSubtitles[track.Index] = track.ExternalUrl;
    } else if (codec === 'hdmv_pgs_subtitle' && isPgsPath(track.ExternalUrl)) {
      externalPgsSubtitles[track.Index] = track.ExternalUrl;
    } else {
      externalVttSubtitles[track.Index] = track.ExternalUrl;
    }
  }

  let selectedSubtitleStreamIndex: number | undefined;
  if (opts.requestedSubtitleStreamIndex !== undefined) {
    if (opts.requestedSubtitleStreamIndex < 0) {
      selectedSubtitleStreamIndex = -1;
    } else if (response.SubtitleTracks.some((track) => track.Index === opts.requestedSubtitleStreamIndex)) {
      selectedSubtitleStreamIndex = opts.requestedSubtitleStreamIndex;
    }
  }
  if (selectedSubtitleStreamIndex === undefined) {
    const defaultSub =
      response.SubtitleTracks.find((track) => track.IsDefault) ??
      response.SubtitleTracks.find((track) => track.IsForced);
    selectedSubtitleStreamIndex = defaultSub?.Index;
  }

  const subtitleUrl =
    selectedSubtitleStreamIndex !== undefined &&
    selectedSubtitleStreamIndex >= 0 &&
    method !== 'Transcode'
      ? externalVttSubtitles[selectedSubtitleStreamIndex]
      : undefined;

  const durationTicks = Math.max(0, response.RunTimeTicks);
  const resumePositionTicks = Math.max(0, response.ResumePositionTicks);
  const startTimeTicks =
    opts.requestedStartTimeTicks !== undefined
      ? Math.max(0, opts.requestedStartTimeTicks)
      : resumePositionTicks;

  const extractedMarkers = extractNativeMarkers(response.Markers, durationTicks);

  const mediaStreams: MediaStream[] = [
    ...response.AudioTracks.map(toAudioMediaStream),
    ...response.SubtitleTracks.map(toSubtitleMediaStream),
  ];

  const source: MediaSource = {
    Id: response.MediaSourceId,
    ItemId: response.ItemId,
    Container: response.Container,
    RunTimeTicks: durationTicks,
    MediaStreams: mediaStreams,
    SupportsDirectPlay: response.PlaybackMode === 'direct_play',
    SupportsDirectStream: response.PlaybackMode === 'native_fmp4_hls',
    SupportsTranscoding: response.PlaybackMode === 'transcode_hls',
    ...(response.PlaybackMode === 'direct_play' || response.PlaybackMode === 'native_fmp4_hls'
      ? { DirectStreamUrl: response.StreamUrl }
      : { TranscodingUrl: response.StreamUrl }),
    ...(response.PlaybackMode === 'native_fmp4_hls'
      ? { TranscodingSubProtocol: 'hls', TranscodingContainer: 'fmp4' }
      : response.PlaybackMode === 'transcode_hls'
        ? { TranscodingSubProtocol: 'hls' }
        : {}),
    ...(selectedAudioStreamIndex !== undefined ? { DefaultAudioStreamIndex: selectedAudioStreamIndex } : {}),
    ...(selectedSubtitleStreamIndex !== undefined && selectedSubtitleStreamIndex >= 0
      ? { DefaultSubtitleStreamIndex: selectedSubtitleStreamIndex }
      : {}),
    ...(extractedMarkers.chapters ? { Chapters: extractedMarkers.chapters } : {}),
    ...(extractedMarkers.creditsIntervals
      ? { GobyCreditsIntervals: extractedMarkers.creditsIntervals }
      : {}),
  };

  const info: PlaybackInfo = {
    PlaySessionId: response.PlaySessionId,
    MediaSources: [source],
  };

  const session: PlaybackSession = {
    info,
    source,
    url: response.StreamUrl,
    method,
    startTimeTicks,
    timelineOffsetSeconds: 0,
    ...(subtitleUrl ? { subtitleUrl } : {}),
    ...(Object.keys(externalAssSubtitles).length > 0 ? { externalAssSubtitles } : {}),
    ...(Object.keys(externalPgsSubtitles).length > 0 ? { externalPgsSubtitles } : {}),
    mediaTicket: ticket,
    mediaTicketPathPrefix: ticket.PathPrefix,
  };

  return {
    session,
    playbackMode: response.PlaybackMode,
    streamUrl: response.StreamUrl,
    ticket,
    ticketPathPrefix: ticket.PathPrefix,
    ticketExpiresAtMs: ticket.ExpiresUnix * 1000,
    resumePositionTicks,
    resumePositionSeconds: resumePositionTicks / NATIVE_TICKS_PER_SECOND,
    startTimeTicks,
    startTimeSeconds: startTimeTicks / NATIVE_TICKS_PER_SECOND,
    durationTicks,
    durationSeconds: durationTicks / NATIVE_TICKS_PER_SECOND,
    ...(selectedAudioStreamIndex !== undefined ? { selectedAudioStreamIndex } : {}),
    ...(selectedSubtitleStreamIndex !== undefined ? { selectedSubtitleStreamIndex } : {}),
    audioTracks: response.AudioTracks,
    subtitleTracks: response.SubtitleTracks,
    externalAssSubtitles,
    externalPgsSubtitles,
    externalVttSubtitles,
    intro: extractedMarkers.intro,
    credits: extractedMarkers.credits,
    markers: response.Markers ?? [],
  };
}
