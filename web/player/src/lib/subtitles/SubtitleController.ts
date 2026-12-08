// Framework-agnostic subtitle delivery strategy, in-place switching rules, and PGS fallback circuit breaker.

import type { MediaStream, PlaybackSession } from '../../types.ts';
import {
  disableClientASS,
  disableClientPGS,
  isClientASSDisabled,
  isClientPGSDisabled,
} from './subtitleCapabilities.ts';

export type SubtitleDeliveryMode = 'none' | 'vtt' | 'ass' | 'pgs' | 'burn';

export interface ResolvedSubtitleTrack {
  readonly mode: SubtitleDeliveryMode;
  readonly streamIndex: number;
  readonly url?: string;
  readonly isHlsManifestBound?: boolean;
}

export interface SubtitleResolutionContext {
  /** Independent external HLS text track map (GobyNativeHLSExternalText / GobyMSEHLSExternalText). */
  readonly hlsExternalTextTracks?: ReadonlyMap<number, string>;
  /** True when the active HLS session owns independent external text tracks (no manifest subtitle renditions). */
  readonly ownsHlsExternalText?: boolean;
  /** Optional resolver converting relative server DeliveryUrl paths to same-origin absolute URLs. */
  readonly resolveMediaUrl?: (path: string) => string;
}

export type SubtitleSwitchReason =
  | 'same-track'
  | 'in-place'
  | 'burn-in'
  | 'manifest-bound'
  | 'unavailable';

export interface SubtitleSwitchDecision {
  readonly from: ResolvedSubtitleTrack;
  readonly to: ResolvedSubtitleTrack;
  readonly canSwitchInPlace: boolean;
  readonly requiresRenegotiation: boolean;
  readonly reason: SubtitleSwitchReason;
}

const BITMAP_SUBTITLE_CODECS = new Set([
  'hdmv_pgs_subtitle',
  'dvd_subtitle',
  'dvb_subtitle',
  'xsub',
]);

export function isAssSubtitleStream(stream: MediaStream | undefined): boolean {
  const codec = stream?.Codec?.toLowerCase();
  return Boolean(stream && stream.Type === 'Subtitle' && (codec === 'ass' || codec === 'ssa'));
}

function isAssDeliveryPath(rawUrl: string | undefined): boolean {
  if (!rawUrl) return false;
  return /\/Stream\.(?:ass|ssa)(?:[?#]|$)/i.test(rawUrl.trim());
}

export function isPgsSubtitleStream(stream: MediaStream | undefined): boolean {
  return Boolean(
    stream &&
      stream.Type === 'Subtitle' &&
      stream.Codec?.toLowerCase() === 'hdmv_pgs_subtitle',
  );
}

function isBitmapCodec(codec: string | undefined): boolean {
  return Boolean(codec && BITMAP_SUBTITLE_CODECS.has(codec.toLowerCase()));
}

function resolveDeliveryUrl(
  raw: string | undefined,
  context?: SubtitleResolutionContext,
): string | undefined {
  if (!raw) return undefined;
  if (!context?.resolveMediaUrl) return raw;
  try {
    return context.resolveMediaUrl(raw);
  } catch {
    return undefined;
  }
}

/**
 * Resolves how a subtitle stream index will be delivered within the given PlaybackSession.
 */
export function resolveSubtitleDeliveryMode(
  session: PlaybackSession,
  streamIndex: number | undefined,
  context?: SubtitleResolutionContext,
): ResolvedSubtitleTrack {
  if (streamIndex === undefined || streamIndex < 0) {
    return { mode: 'none', streamIndex: -1 };
  }

  const stream = session.source.MediaStreams?.find(
    (candidate) => candidate.Type === 'Subtitle' && candidate.Index === streamIndex,
  );

  // Explicit server burn-in takes precedence over all client overlays.
  if (stream?.DeliveryMethod === 'Encode') {
    return { mode: 'burn', streamIndex };
  }

  // Client-side External ASS/SSA when available and circuit breaker is intact.
  const externalAssUrl =
    session.externalAssSubtitles?.[streamIndex] ??
    (isAssSubtitleStream(stream) &&
    stream?.DeliveryMethod === 'External' &&
    isAssDeliveryPath(stream.DeliveryUrl)
      ? resolveDeliveryUrl(stream.DeliveryUrl, context)
      : undefined);

  if (externalAssUrl && !isClientASSDisabled()) {
    return { mode: 'ass', streamIndex, url: externalAssUrl, isHlsManifestBound: false };
  }

  // Client-side External PGS (.sup) when available and circuit breaker is intact.
  const externalPgsUrl =
    session.externalPgsSubtitles?.[streamIndex] ??
    (isPgsSubtitleStream(stream) && stream?.DeliveryMethod === 'External' && stream.DeliveryUrl
      ? resolveDeliveryUrl(stream.DeliveryUrl, context)
      : undefined);

  if (externalPgsUrl && !isClientPGSDisabled()) {
    return { mode: 'pgs', streamIndex, url: externalPgsUrl, isHlsManifestBound: false };
  }

  // Bitmap subtitles without an active External PGS delivery require server burn-in.
  if (
    stream &&
    (stream.IsTextSubtitleStream === false ||
      isPgsSubtitleStream(stream) ||
      isBitmapCodec(stream.Codec))
  ) {
    return { mode: 'burn', streamIndex };
  }

  // Independent HLS external VTT tracks (GobyNativeHLSExternalText / GobyMSEHLSExternalText).
  if (context?.hlsExternalTextTracks?.has(streamIndex)) {
    return {
      mode: 'vtt',
      streamIndex,
      url: context.hlsExternalTextTracks.get(streamIndex),
      isHlsManifestBound: false,
    };
  }

  // DirectPlay / DirectStream external VTT tracks.
  if (session.method !== 'Transcode') {
    if (stream?.DeliveryMethod === 'External' && stream.DeliveryUrl) {
      return {
        mode: 'vtt',
        streamIndex,
        url: resolveDeliveryUrl(stream.DeliveryUrl, context),
        isHlsManifestBound: false,
      };
    }
    if (session.subtitleUrl && streamIndex === session.source.DefaultSubtitleStreamIndex) {
      return {
        mode: 'vtt',
        streamIndex,
        url: session.subtitleUrl,
        isHlsManifestBound: false,
      };
    }
    return stream
      ? { mode: 'vtt', streamIndex, isHlsManifestBound: false }
      : { mode: 'none', streamIndex: -1 };
  }

  // Transcode HLS: if the session owns independent external text tracks, there
  // are no manifest-bound subtitle renditions, though missing indices still lack a URL.
  if (context?.ownsHlsExternalText) {
    return stream
      ? { mode: 'vtt', streamIndex, isHlsManifestBound: false }
      : { mode: 'none', streamIndex: -1 };
  }

  // Legacy HLS manifest-bound text track.
  if (stream) {
    return {
      mode: 'vtt',
      streamIndex,
      url: resolveDeliveryUrl(stream.DeliveryUrl, context),
      isHlsManifestBound: true,
    };
  }

  return { mode: 'none', streamIndex: -1 };
}

/**
 * Determines whether switching from `fromIndex` to `toIndex` can happen in-place
 * without video stream renegotiation.
 *
 * Off <-> External VTT <-> External PGS transitions require zero renegotiation.
 * Any transition involving server burn-in (`burn`), legacy HLS manifest-bound
 * tracks, or an unavailable external track requires renegotiation.
 */
export function planSubtitleSwitch(
  session: PlaybackSession,
  fromIndex: number | undefined,
  toIndex: number | undefined,
  context?: SubtitleResolutionContext,
): SubtitleSwitchDecision {
  const from = resolveSubtitleDeliveryMode(session, fromIndex, context);
  const to = resolveSubtitleDeliveryMode(session, toIndex, context);

  if (from.streamIndex === to.streamIndex && from.mode === to.mode) {
    return {
      from,
      to,
      canSwitchInPlace: true,
      requiresRenegotiation: false,
      reason: 'same-track',
    };
  }

  if (from.mode === 'burn' || to.mode === 'burn') {
    return {
      from,
      to,
      canSwitchInPlace: false,
      requiresRenegotiation: true,
      reason: 'burn-in',
    };
  }

  if (from.isHlsManifestBound || to.isHlsManifestBound) {
    return {
      from,
      to,
      canSwitchInPlace: false,
      requiresRenegotiation: true,
      reason: 'manifest-bound',
    };
  }

  if ((to.mode === 'vtt' || to.mode === 'ass' || to.mode === 'pgs') && !to.url) {
    return {
      from,
      to,
      canSwitchInPlace: false,
      requiresRenegotiation: true,
      reason: 'unavailable',
    };
  }

  return {
    from,
    to,
    canSwitchInPlace: true,
    requiresRenegotiation: false,
    reason: 'in-place',
  };
}

/**
 * Per-session controller combining subtitle delivery resolution, in-place
 * switching checks, and single-shot PGS failure circuit breaking.
 */
export class SubtitleController {
  private readonly session: PlaybackSession;
  private readonly context: SubtitleResolutionContext;
  private assFallbackTriggered = false;
  private pgsFallbackTriggered = false;

  constructor(session: PlaybackSession, context: SubtitleResolutionContext = {}) {
    this.session = session;
    this.context = context;
  }

  resolve(streamIndex: number | undefined): ResolvedSubtitleTrack {
    return resolveSubtitleDeliveryMode(this.session, streamIndex, this.context);
  }

  planSwitch(
    fromIndex: number | undefined,
    toIndex: number | undefined,
  ): SubtitleSwitchDecision {
    return planSubtitleSwitch(this.session, fromIndex, toIndex, this.context);
  }

  /**
   * Trips the session-scoped ASS circuit breaker and triggers fallback
   * renegotiation at most once for this playback session.
   */
  tripAssCircuitBreaker(onRenegotiate: () => void): boolean {
    disableClientASS();
    if (this.assFallbackTriggered) {
      return false;
    }
    this.assFallbackTriggered = true;
    onRenegotiate();
    return true;
  }

  /**
   * Trips the session-scoped PGS circuit breaker and triggers server burn-in
   * renegotiation at most once for this playback session.
   */
  tripPgsCircuitBreaker(onRenegotiate: () => void): boolean {
    disableClientPGS();
    if (this.pgsFallbackTriggered) {
      return false;
    }
    this.pgsFallbackTriggered = true;
    onRenegotiate();
    return true;
  }
}
