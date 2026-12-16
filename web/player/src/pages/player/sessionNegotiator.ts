import type { PlaybackSessionRequest, PlaybackSessionResponse } from '../../lib/api.ts';
import { secondsToMs } from '../../lib/format.ts';
import {
  resolveNativeFallbackAction,
  shouldRefreshExpiredPlaybackSession,
  type VideoMediaErrorLike,
} from '../../lib/playbackHelpers.ts';
import type { UserPlaybackPrefs } from '../../lib/preferences.ts';
import {
  formatAssetKey,
  type MutableStatePatch,
  type NativeFallbackOutcome,
  type PlayerControllerDeps,
  type PlayerMediaTarget,
  type PlayerState,
} from './playerState.ts';

export interface FallbackDecision {
  readonly outcome: NativeFallbackOutcome;
  readonly patch?: MutableStatePatch;
  readonly errorMessage?: string;
}

export interface NativeErrorDecision {
  readonly outcome: 'renegotiating' | 'error';
  readonly patch?: MutableStatePatch;
  readonly errorMessage?: string;
}

export type EndedTransition =
  | { readonly kind: 'premature_end'; readonly positionMs: number; readonly message: string }
  | { readonly kind: 'next_part'; readonly nextOffsetMs: number }
  | { readonly kind: 'completed' };

export type TimelineOffsetSession = Pick<
  PlaybackSessionResponse,
  'native_stream' | 'part_offset_ms' | 'source_start_ms'
>;

export interface TimelineOffsets {
  readonly prerollMs: number;
  readonly partOffsetMs: number;
  readonly sourceStartMs: number;
  readonly mediaSessionPrerollMs: number;
}

/**
 * Single source of truth for session preroll, multi-part offset, and source
 * start coordinates shared by primary/secondary subtitles and MediaSession.
 */
export function computeTimelineOffsets(
  session: TimelineOffsetSession | null | undefined,
): TimelineOffsets {
  const prerollMs = session?.native_stream?.preroll_ms ?? 0;
  const partOffsetMs = session?.part_offset_ms ?? 0;
  const sourceStartMs = session?.source_start_ms ?? 0;
  return {
    prerollMs,
    partOffsetMs,
    sourceStartMs,
    mediaSessionPrerollMs: prerollMs - partOffsetMs,
  };
}

/**
 * Computes the effective subtitle timing offset (in milliseconds) aligning a
 * subtitle track with the active playback clock / video element timeline.
 */
export function computeSubtitleOffsetMs(
  session: TimelineOffsetSession | null | undefined,
  userOffsetMs: number,
  options: { readonly isLocal?: boolean; readonly isSecondary?: boolean } = {},
): number {
  const offsets = computeTimelineOffsets(session);
  if (options.isSecondary) {
    // Secondary subtitles track the presentation clock (already preroll-adjusted).
    return userOffsetMs - offsets.sourceStartMs;
  }
  return (
    userOffsetMs +
    offsets.prerollMs -
    (options.isLocal ? offsets.partOffsetMs : offsets.sourceStartMs)
  );
}

/**
 * Bounded per-playback recovery budget grouping one-shot fallback flags so
 * fallback rules are easy to inspect and reset atomically on media load or part switch.
 */
export class RecoveryBudget {
  private directFailed = false;
  private planRefreshUsed = false;
  private readonly rejectedWasmCodecs = new Set<string>();
  private refreshedGrantTicket: string | null = null;

  resetForMediaLoad(): void {
    this.directFailed = false;
    this.planRefreshUsed = false;
    this.rejectedWasmCodecs.clear();
    this.refreshedGrantTicket = null;
  }

  resetForPartSwitch(): void {
    this.directFailed = false;
  }

  get directPlayFailed(): boolean {
    return this.directFailed;
  }

  consumeDirectPlayFallback(): boolean {
    if (this.directFailed) return false;
    this.directFailed = true;
    return true;
  }

  consumePlanRefresh(): boolean {
    if (this.planRefreshUsed) return false;
    this.planRefreshUsed = true;
    return true;
  }

  rejectWasmCodec(codec: string | undefined): boolean {
    const normalized = codec?.toLowerCase();
    if (!normalized || this.rejectedWasmCodecs.has(normalized)) return false;
    this.rejectedWasmCodecs.add(normalized);
    return true;
  }

  filterWasmCodecs(codecs: string[] | undefined): string[] | undefined {
    if (!codecs || this.rejectedWasmCodecs.size === 0) return codecs;
    return codecs.filter((name) => !this.rejectedWasmCodecs.has(name));
  }

  hasRefreshedGrant(ticket: string): boolean {
    return this.refreshedGrantTicket === ticket;
  }

  markGrantRefreshed(ticket: string): void {
    this.refreshedGrantTicket = ticket;
  }
}

/**
 * Manages playback session negotiation requests, multi-part coordinate
 * conversion, WASM/direct-play fallback state, and expired-grant/plan recovery.
 */
export class SessionNegotiator {
  private readonly deps: PlayerControllerDeps;
  private readonly recovery = new RecoveryBudget();

  private sessionAbort: AbortController | null = null;
  private activeSession: PlaybackSessionResponse | null = null;
  private resumeTargetMs: number | undefined = undefined;
  private createOp = '';
  private intentRevision = 0;
  private observedDurationMs = 0;

  constructor(deps: PlayerControllerDeps) {
    this.deps = deps;
  }

  getActiveSession(): PlaybackSessionResponse | null {
    return this.activeSession;
  }

  clearActiveSession(): void {
    this.activeSession = null;
  }

  getResumeTargetMs(): number | undefined {
    return this.resumeTargetMs;
  }

  setResumeTargetMs(ms: number | undefined): void {
    this.resumeTargetMs = ms;
  }

  getObservedDurationMs(): number {
    return this.observedDurationMs;
  }

  resetObservedDuration(): void {
    this.observedDurationMs = 0;
  }

  recordObservedDuration(durationMs: number): number {
    this.observedDurationMs = Math.max(
      0,
      Math.round(durationMs) - (this.activeSession?.native_stream?.preroll_ms ?? 0),
    );
    return this.observedDurationMs;
  }

  abort(): void {
    this.sessionAbort?.abort();
    this.sessionAbort = null;
  }

  resetForMediaLoad(restart: boolean): void {
    this.abort();
    this.resumeTargetMs = restart ? 0 : undefined;
    this.activeSession = null;
    this.recovery.resetForMediaLoad();
    this.createOp = '';
    this.observedDurationMs = 0;
  }

  preparePartSwitch(positionMs: number): void {
    this.resumeTargetMs = positionMs;
    this.recovery.resetForPartSwitch();
  }

  toPresentationMs(elementSec: number, latestDurMs: number): number {
    const local = Math.max(
      0,
      secondsToMs(elementSec) - (this.activeSession?.native_stream?.preroll_ms ?? 0),
    );
    const length = this.activeSession?.part_duration_ms ?? (latestDurMs || Number.MAX_SAFE_INTEGER);
    return (this.activeSession?.part_offset_ms ?? 0) + Math.min(local, length);
  }

  toElementSec(logicalMs: number, latestDurMs: number): number {
    const length = this.activeSession?.part_duration_ms ?? (latestDurMs || Number.MAX_SAFE_INTEGER);
    const position = Math.min(
      length,
      Math.max(0, logicalMs - (this.activeSession?.part_offset_ms ?? 0)),
    );
    return (position + (this.activeSession?.native_stream?.preroll_ms ?? 0)) / 1000;
  }

  toSourceMs(logicalMs: number): number {
    return (
      logicalMs -
      (this.activeSession?.part_offset_ms ?? 0) +
      (this.activeSession?.source_start_ms ?? 0)
    );
  }

  isCurrentPart(logicalMs: number): boolean {
    const session = this.activeSession;
    if (!session?.part_duration_ms) return true;
    const offset = session.part_offset_ms ?? 0;
    return (
      logicalMs >= offset &&
      (logicalMs < offset + session.part_duration_ms ||
        (logicalMs === session.duration_ms && offset + session.part_duration_ms === session.duration_ms))
    );
  }

  beginRequest(params: {
    target: PlayerMediaTarget;
    state: PlayerState;
    prefs: UserPlaybackPrefs;
    isStopped: boolean;
    supportsNativeHls: boolean;
    forceTranscode: boolean;
    preferredSubIdx: number | undefined;
    preferredAudioLang?: string;
    preferredSubLang?: string;
    preferredSubDisabled?: boolean;
    requireSubtitle: boolean;
    onNewPlayback: () => void;
    onSuccess: (resp: PlaybackSessionResponse) => void;
    onError: (err: unknown) => void;
    isStillCurrent: () => boolean;
  }): void {
    this.abort();

    const controller = new AbortController();
    this.sessionAbort = controller;

    if (params.isStopped || !this.createOp) {
      this.activeSession = null;
      this.createOp = Array.from(crypto.getRandomValues(new Uint32Array(4)), (v) =>
        v.toString(16).padStart(8, '0'),
      ).join('');
      this.intentRevision = 0;
      params.onNewPlayback();
    }
    const intent = ++this.intentRevision;

    const dispatch = (): void => {
      if (controller.signal.aborted || !params.isStillCurrent()) return;

      const capability = this.deps.buildCapability({
        supportsMseHls: this.deps.supportsMseHls(),
        supportsNativeHls: params.supportsNativeHls,
        maxWidth: params.state.qualityCap?.width,
        maxHeight: params.state.qualityCap?.height,
        maxBitrateBps: params.state.qualityCap?.bitrateBps,
      });

      if (this.recovery.directPlayFailed) capability.prefer_cmaf_hls = true;
      if (params.prefs.parallel_downloads > 1 && this.deps.supportsMseHls()) {
        capability.prefer_parallel_buffering = true;
      }
      capability.client_wasm_audio_codecs = this.recovery.filterWasmCodecs(
        capability.client_wasm_audio_codecs,
      );

      const versionId = this.activeSession?.part_version_id ?? params.target.versionId;
      const crossing =
        this.activeSession?.part_version_id &&
        this.resumeTargetMs !== undefined &&
        !this.isCurrentPart(this.resumeTargetMs);

      const request: PlaybackSessionRequest = {
        item_id: params.target.itemId,
        selection: params.target.assetId ? 'asset' : versionId ? 'version' : 'auto',
        version_id: versionId,
        require_subtitle: params.requireSubtitle,
        create_op_id: this.activeSession ? undefined : this.createOp,
        playback_id: this.activeSession?.playback_id,
        intent_revision: intent,
        asset_id: params.target.assetId,
        track_source_asset_id: crossing ? this.activeSession?.asset_id : undefined,
        preferred_audio_idx: crossing
          ? params.state.selectedAudioIdx
          : params.state.negotiatedAudioIdx,
        preferred_sub_idx: params.preferredSubIdx,
        preferred_audio_lang: crossing ? undefined : params.preferredAudioLang,
        preferred_sub_lang: params.preferredSubLang,
        preferred_sub_disabled: params.preferredSubDisabled || undefined,
        start_position_ms: this.resumeTargetMs,
        force_transcode: params.forceTranscode || undefined,
        client: capability,
      };

      void this.deps.api
        .startPlaybackSession(request, controller.signal)
        .then((resp) => {
          if (controller.signal.aborted || !params.isStillCurrent()) return;
          params.onSuccess(resp);
        })
        .catch((err) => {
          if (controller.signal.aborted || !params.isStillCurrent()) return;
          params.onError(err);
        });
    };

    if (!this.activeSession) {
      const warm = this.deps.ensureCapabilitiesWarmed?.(50);
      if (warm && typeof warm.then === 'function') {
        void warm.then(dispatch, dispatch);
        return;
      }
    }
    dispatch();
  }

  acceptSession(resp: PlaybackSessionResponse): { switchedPartAsset: boolean } {
    const switchedPartAsset = Boolean(
      resp.part_version_id && this.activeSession && this.activeSession.asset_id !== resp.asset_id,
    );
    this.activeSession = resp;
    this.intentRevision = Math.max(this.intentRevision, resp.intent_revision);
    return { switchedPartAsset };
  }

  decideNativeFallback(params: {
    session: PlaybackSessionResponse;
    target: PlayerMediaTarget | null;
    selectedAudioIdx: number | undefined;
    latestPosMs: number;
    reason: string;
    detail: { readonly httpStatus?: number; readonly code?: string } | undefined;
    forceTranscodeActive: boolean;
    supportsNativeHls: boolean;
  }): FallbackDecision {
    const recovery = this.tryRecoverPlan(
      params.session,
      params.selectedAudioIdx,
      params.latestPosMs,
      params.detail,
    );
    if (recovery) {
      return { outcome: 'renegotiating', patch: recovery.patch };
    }

    if (this.tryRefreshExpiredGrant(params.session, params.latestPosMs, params.detail?.httpStatus)) {
      return { outcome: 'renegotiating' };
    }

    const action = resolveNativeFallbackAction({
      reason: params.reason,
      httpStatus: params.detail?.httpStatus,
      tier: params.session.tier,
      forceTranscode: params.forceTranscodeActive,
      supportsNativeHls: params.supportsNativeHls,
    });

    if (action.kind === 'force_transcode') {
      this.resumeTargetMs =
        params.latestPosMs > 0 ? params.latestPosMs : params.session.position_ms;
      return {
        outcome: 'renegotiating',
        patch: { forceTranscodeAssetKey: formatAssetKey(params.target) },
      };
    }

    if (action.kind === 'safari_hls') {
      return { outcome: 'safari_hls' };
    }

    return { outcome: 'error', errorMessage: action.message };
  }

  decideNativeError(params: {
    session: PlaybackSessionResponse;
    selectedAudioIdx: number | undefined;
    latestPosMs: number;
    message: string;
    detail?: { readonly httpStatus?: number; readonly code?: string };
  }): NativeErrorDecision {
    const recovery = this.tryRecoverPlan(
      params.session,
      params.selectedAudioIdx,
      params.latestPosMs,
      params.detail,
    );
    if (recovery) {
      return { outcome: 'renegotiating', patch: recovery.patch };
    }

    if (this.tryRefreshExpiredGrant(params.session, params.latestPosMs, params.detail?.httpStatus)) {
      return { outcome: 'renegotiating' };
    }

    return { outcome: 'error', errorMessage: `Playback error (${params.message}).` };
  }

  tryFallbackDirectPlay(
    session: PlaybackSessionResponse,
    mediaError: VideoMediaErrorLike | null | undefined,
  ): boolean {
    return (
      session.tier === 'direct_play' &&
      (mediaError?.code === 3 || mediaError?.code === 4) &&
      this.deps.supportsMseHls() &&
      this.recovery.consumeDirectPlayFallback()
    );
  }

  evaluateVideoEnded(params: {
    latestPosMs: number;
    latestDurMs: number;
    currentError: string;
    elementTimeSec?: number;
  }): EndedTransition | null {
    const active = this.activeSession;
    if (!active) return null;
    const duration = active.duration_ms;
    const length = active.part_duration_ms ?? duration;
    const end = (active.part_offset_ms ?? 0) + length;
    const last =
      params.elementTimeSec === undefined
        ? params.latestPosMs
        : this.toPresentationMs(params.elementTimeSec, params.latestDurMs);
    const tolerance = Math.min(500, Math.ceil(length * 0.02));
    if (
      params.currentError ||
      !length ||
      last + tolerance < end ||
      (this.observedDurationMs > 0 && this.observedDurationMs + tolerance < length)
    ) {
      return {
        kind: 'premature_end',
        positionMs: last,
        message: params.currentError || 'Playback ended before the expected end of this item.',
      };
    }
    if (end < duration) {
      return { kind: 'next_part', nextOffsetMs: end };
    }
    return { kind: 'completed' };
  }

  private tryRecoverPlan(
    session: PlaybackSessionResponse,
    selectedAudioIdx: number | undefined,
    latestPosMs: number,
    detail?: { readonly httpStatus?: number; readonly code?: string },
  ): { patch?: MutableStatePatch } | null {
    if (detail?.code === 'wasm_decode_failed') {
      const idx = selectedAudioIdx ?? session.selected_audio_idx;
      const codec = session.audio_tracks.find((track) => track.index === idx)?.codec;
      if (!this.recovery.rejectWasmCodec(codec)) return null;
      this.resumeTargetMs = latestPosMs;
      return { patch: { negotiatedAudioIdx: idx } };
    }
    if (
      (detail?.httpStatus === 409 || detail?.httpStatus === 404) &&
      this.recovery.consumePlanRefresh()
    ) {
      this.resumeTargetMs = latestPosMs;
      return {};
    }
    return null;
  }

  private tryRefreshExpiredGrant(
    session: PlaybackSessionResponse,
    latestPosMs: number,
    httpStatus: number | undefined,
  ): boolean {
    if (
      !shouldRefreshExpiredPlaybackSession({
        httpStatus,
        expiresAtUnixMs: session.expires_at_unix_ms,
        alreadyRefreshed: this.recovery.hasRefreshedGrant(session.ticket),
        nowMs: this.deps.now(),
      })
    ) {
      return false;
    }
    this.recovery.markGrantRefreshed(session.ticket);
    this.resumeTargetMs = latestPosMs > 0 ? latestPosMs : session.position_ms;
    return true;
  }
}
