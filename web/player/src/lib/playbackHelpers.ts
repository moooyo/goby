// Pure playback error formatting, MSE fallback routing, retry resume preservation,
// and initial subtitle preference negotiation helpers.

import type { PlaybackSessionResponse } from '../../../shared/nativeSdk.ts';
import { matchPreferredTrackIndex } from './preferences.ts';
import { canRenderSubtitleOnClient, resolveSubtitleSwitchAction } from './quality.ts';

export type PlaybackSessionTier = PlaybackSessionResponse['tier'];

export interface VideoMediaErrorLike {
  readonly code?: number;
  readonly message?: string;
}

const MEDIA_ERR_ABORTED = 1;
const MEDIA_ERR_NETWORK = 2;
const MEDIA_ERR_DECODE = 3;
const MEDIA_ERR_SRC_NOT_SUPPORTED = 4;

/**
 * Maps HTMLMediaElement.error codes into user-facing playback error messages.
 */
export function formatVideoMediaError(error: VideoMediaErrorLike | null | undefined): string {
  let base: string;
  switch (error?.code) {
    case MEDIA_ERR_ABORTED:
      base = 'Playback was aborted.';
      break;
    case MEDIA_ERR_NETWORK:
      base = 'A network error interrupted video playback.';
      break;
    case MEDIA_ERR_DECODE:
      base = 'The browser could not decode this video stream.';
      break;
    case MEDIA_ERR_SRC_NOT_SUPPORTED:
      base = 'This media format or stream URL is not supported.';
      break;
    default:
      base = 'Video playback failed.';
      break;
  }
  const detail = error?.message?.trim();
  return detail ? `${base} (${detail})` : base;
}

export type NativeFallbackAction =
  | { readonly kind: 'force_transcode' }
  | { readonly kind: 'safari_hls' }
  | { readonly kind: 'error'; readonly message: string };

/**
 * Decides how to handle a pre-first-frame fallback from NativeMediaFramePlayer.
 * Only triggers Tier 3 force_transcode on HTTP 422 for Tier 1/2 remux tiers,
 * or Safari native HLS when the browser actually supports application/vnd.apple.mpegurl;
 * otherwise surfaces the real failure reason truthfully.
 */
export function resolveNativeFallbackAction(params: {
  readonly reason: string;
  readonly httpStatus?: number;
  readonly tier: PlaybackSessionTier;
  readonly forceTranscode: boolean;
  readonly supportsNativeHls: boolean;
}): NativeFallbackAction {
  if (
    params.httpStatus === 422 &&
    !params.forceTranscode &&
    (params.tier === 'cmaf_remux' || params.tier === 'demuxed_hybrid')
  ) {
    return { kind: 'force_transcode' };
  }
  if (params.supportsNativeHls) {
    return { kind: 'safari_hls' };
  }
  const trimmed = params.reason.trim();
  return {
    kind: 'error',
    message: trimmed ? `Playback error (${trimmed}).` : 'Playback failed.',
  };
}

export function shouldRefreshExpiredPlaybackSession(params: {
  readonly httpStatus?: number;
  readonly expiresAtUnixMs?: number;
  readonly alreadyRefreshed: boolean;
  readonly nowMs?: number;
}): boolean {
  if (params.alreadyRefreshed) return false;
  if (params.httpStatus !== 401 && params.httpStatus !== 403) return false;
  if (
    typeof params.expiresAtUnixMs !== 'number' ||
    !Number.isFinite(params.expiresAtUnixMs) ||
    params.expiresAtUnixMs <= 0
  ) {
    return false;
  }
  const now = params.nowMs ?? Date.now();
  // Refresh transparently when the signed media ticket has expired (with 5s clock skew margin).
  return now >= params.expiresAtUnixMs - 5_000;
}

/**
 * Computes the next resume target when retrying or renegotiating a playback session.
 * Retrying a failed initial session start preserves `currentResumeTargetMs` (typically
 * `undefined` so the server's saved resume position is not overwritten with 0).
 */
export function computeRetryResumeTargetMs(params: {
  readonly hasSession: boolean;
  readonly latestPosMs: number;
  readonly currentResumeTargetMs: number | undefined;
}): number | undefined {
  if (params.hasSession || params.latestPosMs > 0) {
    return params.latestPosMs;
  }
  return params.currentResumeTargetMs;
}

/**
 * Resolves the `preferred_sub_idx` value sent in POST /api/v1/playback/sessions.
 * Sends `-1` up front whenever the user preference is Always Off (`'off'`) so the
 * server does not auto-select a burn-in subtitle track on the initial request.
 */
export function resolveRequestedSubIdx(params: {
  readonly selectedSubIdx: number;
  readonly subPreferenceTouched: boolean;
  readonly preferredSubLang: string;
}): number | undefined {
  if (params.selectedSubIdx >= 0) {
    return params.selectedSubIdx;
  }
  if (params.subPreferenceTouched || params.preferredSubLang.trim().toLowerCase() === 'off') {
    return -1;
  }
  return undefined;
}

export interface InitialSubtitlePreferenceDecision {
  readonly nextSubIdx: number;
  readonly markTouched: boolean;
  readonly shouldRenegotiate: boolean;
}

/**
 * Applies user subtitle preferences once on the initial playback session response,
 * determining whether the selected subtitle track can be rendered client-side or
 * requires server renegotiation (e.g., disabling an unwanted burn-in track or enabling
 * a burn-in / server-extracted track for the preferred language).
 */
export function resolveInitialSubtitlePreference(params: {
  readonly session: PlaybackSessionResponse;
  readonly preferredSubLang: string;
  readonly currentSelectedSubIdx: number;
  readonly clientAssEnabled: boolean;
  readonly clientPgsEnabled: boolean;
  readonly clientVobSubEnabled: boolean;
}): InitialSubtitlePreferenceDecision {
  const {
    session,
    preferredSubLang,
    currentSelectedSubIdx,
    clientAssEnabled,
    clientPgsEnabled,
    clientVobSubEnabled,
  } = params;
  const prefLang = preferredSubLang.trim().toLowerCase();

  if (prefLang === 'off') {
    const switchDecision = resolveSubtitleSwitchAction({
      nextIdx: -1,
      session,
      clientAssEnabled,
      clientPgsEnabled,
      clientVobSubEnabled,
    });
    return {
      nextSubIdx: -1,
      markTouched: true,
      shouldRenegotiate: switchDecision.mode === 'renegotiate',
    };
  }

  if (prefLang !== '') {
    const prefSub = matchPreferredTrackIndex(session.subtitle_tracks, prefLang);
    if (prefSub !== undefined) {
      const matchedTrack = session.subtitle_tracks.find((t) => t.index === prefSub);
      const clientRenderable = canRenderSubtitleOnClient(matchedTrack, {
        clientAssEnabled,
        clientPgsEnabled,
        clientVobSubEnabled,
      });
      // If the server is already burning in this exact non-client-renderable track,
      // no additional renegotiation is needed.
      if (
        session.subtitle_delivery === 'burn_in' &&
        session.selected_sub_idx === prefSub &&
        !clientRenderable
      ) {
        return {
          nextSubIdx: prefSub,
          markTouched: true,
          shouldRenegotiate: false,
        };
      }
      const switchDecision = resolveSubtitleSwitchAction({
        nextIdx: prefSub,
        session,
        clientAssEnabled,
        clientPgsEnabled,
        clientVobSubEnabled,
      });
      return {
        nextSubIdx: prefSub,
        markTouched: true,
        shouldRenegotiate: switchDecision.mode === 'renegotiate',
      };
    }
  }

  if (session.selected_sub_idx >= 0 && currentSelectedSubIdx < 0) {
    return {
      nextSubIdx: session.selected_sub_idx,
      markTouched: false,
      shouldRenegotiate: false,
    };
  }

  return {
    nextSubIdx: currentSelectedSubIdx,
    markTouched: false,
    shouldRenegotiate: false,
  };
}
