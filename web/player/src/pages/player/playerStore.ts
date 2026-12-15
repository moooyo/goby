import type { PlaybackSessionResponse } from '../../lib/api.ts';
import type { BifThumbnailCache } from '../../lib/bif.ts';
import { secondsToMs } from '../../lib/format.ts';
import {
  computeRetryResumeTargetMs,
  formatVideoMediaError,
  type VideoMediaErrorLike,
} from '../../lib/playbackHelpers.ts';
import { ScrubCommitTracker } from '../../lib/playbackTuning.ts';
import { DEFAULT_USER_PREFS, type UserPlaybackPrefs } from '../../lib/preferences.ts';
import type { QualityCap, QualityOption } from '../../lib/quality.ts';
import { ItemMetadataLoader } from './itemMetadataLoader.ts';
import { PlaybackClock } from './playbackClock.ts';
import {
  computeToggleMute,
  computeVolumeChange,
  createAttachReadyPatch,
  createAttachingPatch,
  createDefaultDeps,
  createDisposePatch,
  createInitialState,
  createMediaResetPatch,
  createNegotiatingPatch,
  formatAssetKey,
  initialPartPositionMs,
  type AudioTrackSwitchResult,
  type MutableStatePatch,
  type NativeFallbackOutcome,
  type NativePlayerHandle,
  type PlaybackPhase,
  type PlayerApiLike,
  type PlayerControllerCallbacks,
  type PlayerControllerDeps,
  type PlayerControllerOptions,
  type PlayerMediaTarget,
  type PlayerState,
  type QualitySwitchResult,
  type SubtitleTrackSwitchResult,
  type TimerHandle,
} from './playerState.ts';
import { ProgressReporter } from './progressReporter.ts';
import { SessionNegotiator } from './sessionNegotiator.ts';
import { TrackSelector } from './trackSelector.ts';

export { initialPartPositionMs };
export type {
  AudioTrackSwitchResult,
  NativeFallbackOutcome,
  NativePlayerHandle,
  PlaybackPhase,
  PlayerApiLike,
  PlayerControllerCallbacks,
  PlayerControllerDeps,
  PlayerControllerOptions,
  PlayerMediaTarget,
  PlayerState,
  QualitySwitchResult,
  SubtitleTrackSwitchResult,
  TimerHandle,
};

/**
 * Framework-agnostic playback state machine and orchestration coordinator.
 *
 * Delegates session negotiation, track/quality memory, item/episode loading,
 * and progress/BIF reporting to focused sibling modules while exposing a single
 * `useSyncExternalStore`-compatible snapshot API.
 */
export class PlayerController {
  readonly playbackClock = new PlaybackClock();
  readonly scrubTracker = new ScrubCommitTracker();

  private readonly deps: PlayerControllerDeps;
  private readonly metadata: ItemMetadataLoader;
  private readonly negotiator: SessionNegotiator;
  private readonly tracks: TrackSelector;
  private readonly progress: ProgressReporter;
  private readonly listeners = new Set<() => void>();

  private state: PlayerState;
  private prefs: UserPlaybackPrefs;
  private callbacks: PlayerControllerCallbacks;
  private nativePlayer: NativePlayerHandle | null = null;
  private nativePlayerEpoch = -1;
  private latestPosMs = 0;
  private latestDurMs = 0;

  constructor(options: PlayerControllerOptions = {}) {
    this.deps = createDefaultDeps(options.deps);
    this.metadata = new ItemMetadataLoader(this.deps);
    this.negotiator = new SessionNegotiator(this.deps);
    this.tracks = new TrackSelector(this.deps);
    this.progress = new ProgressReporter(this.deps);
    this.prefs = options.prefs ?? DEFAULT_USER_PREFS;
    this.callbacks = options.callbacks ?? {};
    this.state = createInitialState(this.deps.loadLocalPrefs());
  }

  readonly subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  readonly getSnapshot = (): PlayerState => this.state;
  readonly getLatestPositionMs = (): number => this.latestPosMs;
  readonly getLatestDurationMs = (): number => this.latestDurMs;

  setPrefs(prefs: UserPlaybackPrefs): void {
    this.prefs = prefs;
  }

  setCallbacks(callbacks: PlayerControllerCallbacks): void {
    this.callbacks = callbacks;
  }

  toPresentationMs(elementSec: number): number {
    return this.negotiator.toPresentationMs(elementSec, this.latestDurMs);
  }

  toElementSec(logicalMs: number): number {
    return this.negotiator.toElementSec(logicalMs, this.latestDurMs);
  }

  isCurrentPart(logicalMs: number): boolean {
    return this.negotiator.isCurrentPart(logicalMs);
  }

  toSourceMs(logicalMs: number): number {
    return this.negotiator.toSourceMs(logicalMs);
  }

  getResumeTargetMs(): number | undefined {
    return this.negotiator.getResumeTargetMs();
  }

  getBifCache(): BifThumbnailCache | null {
    return this.progress.getBifCache();
  }

  isForceTranscodeActive(): boolean {
    const key = formatAssetKey(this.state.target);
    return key !== '' && this.state.forceTranscodeAssetKey === key;
  }

  seekPresentation(video: Pick<HTMLVideoElement, 'currentTime'>, targetMs: number): void {
    if (!Number.isFinite(targetMs)) return;
    const position = Math.min(
      this.latestDurMs || Number.MAX_SAFE_INTEGER,
      Math.max(0, Math.round(targetMs)),
    );
    if (
      !this.isCurrentPart(position) ||
      (this.state.phase === 'negotiating' && this.negotiator.getActiveSession()?.part_version_id)
    ) {
      this.switchPart(position);
      return;
    }
    video.currentTime = this.toElementSec(position);
    this.recordPositionMs(position);
  }

  loadCapabilities(): void {
    this.metadata.loadCapabilities((renditionLadder) => this.patchState({ renditionLadder }));
  }

  loadMedia(target: PlayerMediaTarget): void {
    if (this.negotiator.getActiveSession()) this.sendStopOnce();
    this.metadata.abortMedia();
    this.progress.resetForMediaLoad();
    this.negotiator.resetForMediaLoad(target.restart);
    this.tracks.resetForMediaLoad();
    this.scrubTracker.reset();
    this.playbackClock.reset(0);

    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;
    this.latestPosMs = 0;
    this.latestDurMs = 0;

    const nextMediaEpoch = this.state.mediaEpoch + 1;
    this.patchState(createMediaResetPatch(target, nextMediaEpoch));

    this.metadata.loadItem({
      itemId: target.itemId,
      mediaEpoch: nextMediaEpoch,
      isCurrentMediaEpoch: (epoch) => this.state.mediaEpoch === epoch,
      onItem: (item) => {
        this.patchState({ item });
        this.applySeriesTrackMemoryIfNeeded();
      },
      onEpisodes: (episodes) => this.patchState(episodes),
    });
    this.startNegotiation(false);
  }

  readonly requestRenegotiate = (): void => {
    if (!this.state.target) return;
    this.clearBuffering();
    this.captureRetryResumeTarget();
    this.startNegotiation(true);
  };

  readonly retry = (): void => {
    this.requestRenegotiate();
  };

  selectAudioTrack(nextIdx: number): AudioTrackSwitchResult {
    const outcome = this.tracks.selectAudioTrack({
      nextIdx,
      state: this.state,
      activeNative: this.getActiveNativePlayer(),
    });
    if (outcome.needsRenegotiate) this.captureRetryResumeTarget();
    this.patchState(outcome.patch);
    if (outcome.needsRenegotiate && this.state.target) this.startNegotiation(true);
    return outcome.result;
  }

  selectSubtitleTrack(nextIdx: number): SubtitleTrackSwitchResult {
    const outcome = this.tracks.selectSubtitleTrack({ nextIdx, state: this.state });
    this.patchState(outcome.patch);
    if (outcome.needsRenegotiate && this.state.target) {
      this.captureRetryResumeTarget();
      this.startNegotiation(true);
    }
    return outcome.result;
  }

  readonly setSecondarySubtitleTrack = (nextIdx: number): void => {
    this.patchState({ secondarySubIdx: nextIdx });
  };

  setSubtitleOffsetMs(nextMs: number): number {
    const clamped = Math.max(-30_000, Math.min(30_000, Math.round(nextMs)));
    this.patchState({ subtitleOffsetMs: clamped });
    return clamped;
  }

  readonly adjustSubtitleOffsetMs = (deltaMs: number): number =>
    this.setSubtitleOffsetMs(this.state.subtitleOffsetMs + deltaMs);

  readonly resetSubtitleOffsetMs = (): void => {
    this.patchState({ subtitleOffsetMs: 0 });
  };

  selectQualityCap(cap: QualityCap | null): void {
    const { patch } = this.tracks.selectQualityCap(cap);
    this.captureRetryResumeTarget();
    this.patchState(patch);
    if (this.state.target) this.startNegotiation(true);
  }

  selectQualityOption(opt: QualityOption): QualitySwitchResult {
    const outcome = this.tracks.selectQualityOption({
      opt,
      state: this.state,
      activeNative: this.getActiveNativePlayer(),
    });
    if (outcome.needsRenegotiate) this.captureRetryResumeTarget();
    this.patchState(outcome.patch);
    if (outcome.needsRenegotiate && this.state.target) this.startNegotiation(true);
    return outcome.result;
  }

  setVolume(nextVol: number): { volume: number; muted: boolean } {
    const next = computeVolumeChange(nextVol);
    this.deps.saveLocalPrefs(next);
    this.patchState(next);
    return next;
  }

  setMuted(muted: boolean): void {
    this.deps.saveLocalPrefs({ muted });
    this.patchState({ muted });
  }

  toggleMute(
    currentMuted = this.state.muted,
    currentVolume = this.state.volume,
  ): { volume: number; muted: boolean } {
    const next = computeToggleMute(currentMuted, currentVolume);
    this.deps.saveLocalPrefs(
      next.volumeChanged ? { volume: next.volume, muted: false } : { muted: next.muted },
    );
    this.patchState({ volume: next.volume, muted: next.muted });
    return { volume: next.volume, muted: next.muted };
  }

  updatePlaybackRate(nextRate: number): void {
    this.deps.saveLocalPrefs({ playbackRate: nextRate });
    this.patchState({ playbackRate: nextRate });
  }

  readonly setPip = (isPip: boolean): void => {
    this.patchState({ isPip });
  };

  setActiveHlsLevelIdx(idx: number): void {
    this.patchState({ activeHlsLevelIdx: idx });
  }

  setVideoHeightPx(heightPx: number): void {
    if (heightPx > 0) this.patchState({ videoHeightPx: heightPx });
  }

  setError(message: string): void {
    this.clearBuffering();
    this.progress.stopHeartbeat();
    this.patchState({
      phase: message ? 'error' : this.state.phase,
      loading: false,
      error: message,
    });
  }

  recordPositionMs(positionMs: number): void {
    const safeMs = Number.isFinite(positionMs) ? Math.max(0, Math.round(positionMs)) : 0;
    this.latestPosMs = safeMs;
    this.playbackClock.emit(safeMs);
  }

  registerNativePlayer(epoch: number, player: NativePlayerHandle): boolean {
    if (epoch !== this.state.sessionEpoch) return false;
    this.nativePlayer = player;
    this.nativePlayerEpoch = epoch;
    return true;
  }

  unregisterNativePlayer(player: NativePlayerHandle): void {
    if (this.nativePlayer === player) {
      this.nativePlayer = null;
      this.nativePlayerEpoch = -1;
    }
  }

  consumePendingInitialAudioTrackIdx(epoch: number): number | undefined {
    return this.tracks.consumePendingInitialAudioTrackIdx(epoch, this.state.sessionEpoch);
  }

  handleAttachReady(
    epoch: number,
    variants?: readonly { width: number; height: number; bitrate_bps: number }[],
  ): void {
    if (epoch !== this.state.sessionEpoch) return;
    this.patchState(createAttachReadyPatch(variants));
  }

  handleNativeVideoLoadedMetadata(epoch: number, durationSec: number, videoHeight: number): void {
    if (epoch !== this.state.sessionEpoch) return;
    const patch: MutableStatePatch = {};
    if (Number.isFinite(durationSec) && durationSec > 0) {
      this.onVideoDurationChange(secondsToMs(durationSec));
    }
    if (videoHeight > 0) patch.videoHeightPx = videoHeight;
    if (this.state.phase === 'attaching') {
      patch.phase = 'ready';
      patch.loading = false;
    }
    if (Object.keys(patch).length > 0) this.patchState(patch);
  }

  handleVideoVariantChanged(
    epoch: number,
    variant: { readonly height: number },
    index: number,
  ): void {
    if (epoch !== this.state.sessionEpoch) return;
    const patch: MutableStatePatch = { activeHlsLevelIdx: index };
    if (variant.height > 0) patch.videoHeightPx = variant.height;
    this.patchState(patch);
  }

  handleNativeFallback(
    epoch: number,
    reason: string,
    detail: { readonly httpStatus?: number; readonly code?: string } | undefined,
    supportsNativeHls: boolean,
  ): NativeFallbackOutcome {
    if (epoch !== this.state.sessionEpoch || !this.state.session) return 'ignored';
    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;
    return this.applyRecoveryDecision(
      this.negotiator.decideNativeFallback({
        session: this.state.session,
        target: this.state.target,
        selectedAudioIdx: this.state.selectedAudioIdx,
        latestPosMs: this.latestPosMs,
        reason,
        detail,
        forceTranscodeActive: this.isForceTranscodeActive(),
        supportsNativeHls,
      }),
    );
  }

  handleNativeError(
    epoch: number,
    message: string,
    detail?: { readonly httpStatus?: number; readonly code?: string },
  ): 'renegotiating' | 'error' | 'ignored' {
    if (epoch !== this.state.sessionEpoch || !this.state.session) return 'ignored';
    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;
    return this.applyRecoveryDecision(
      this.negotiator.decideNativeError({
        session: this.state.session,
        selectedAudioIdx: this.state.selectedAudioIdx,
        latestPosMs: this.latestPosMs,
        message,
        detail,
      }),
    );
  }

  handleVideoElementError(epoch: number, mediaError: VideoMediaErrorLike | null | undefined): void {
    this.clearBuffering();
    if (epoch !== this.state.sessionEpoch || !this.state.session) return;
    if (this.negotiator.tryFallbackDirectPlay(this.state.session, mediaError)) {
      this.requestRenegotiate();
      return;
    }
    this.setError(formatVideoMediaError(mediaError));
  }

  clearBuffering(): void {
    this.progress.clearBufferingTimer();
    if (this.state.buffering) this.patchState({ buffering: false });
  }

  scheduleBuffering(): void {
    this.progress.scheduleBuffering(() => this.patchState({ buffering: true }));
  }

  confirmPresentation(epoch: number): void {
    const isActiveValid =
      this.state.sessionEpoch === epoch &&
      this.state.sessionAttachedEpoch === epoch &&
      !this.state.error;
    this.progress.confirmPresentation(
      this.negotiator.getActiveSession(),
      epoch,
      this.latestPosMs,
      isActiveValid,
    );
  }

  onVideoPlay(): void {
    if (this.progress.isStopped() && this.state.ended) {
      this.negotiator.setResumeTargetMs(0);
      this.startNegotiation(true);
      return;
    }
    const patch: MutableStatePatch = { paused: false, ended: false };
    if (this.state.phase === 'attaching') {
      patch.phase = 'ready';
      patch.loading = false;
    }
    this.patchState(patch);
  }

  onVideoPause(): void {
    if (this.progress.isStopped()) return;
    this.clearBuffering();
    this.patchState({ paused: true });
    if (this.state.session) this.progress.reportPaused(this.state.session, this.latestPosMs);
  }

  onVideoWaiting(): void {
    this.scheduleBuffering();
  }

  onVideoPlaying(): void {
    this.clearBuffering();
    if (this.state.phase === 'attaching') this.patchState({ phase: 'ready', loading: false });
  }

  onVideoCanPlay(): void {
    this.clearBuffering();
    if (this.state.phase === 'attaching') this.patchState({ phase: 'ready', loading: false });
  }

  onVideoTimeUpdate(positionMs: number): void {
    if (this.state.phase !== 'negotiating' && !this.scrubTracker.isDragging()) {
      this.recordPositionMs(positionMs);
    }
  }

  onVideoDurationChange(durationMs: number): void {
    if (Number.isFinite(durationMs) && durationMs > 0) {
      const observed = this.negotiator.recordObservedDuration(durationMs);
      if (!this.negotiator.getActiveSession()?.duration_ms) {
        this.latestDurMs = observed;
        this.patchState({ durationMs: this.latestDurMs });
      }
    }
  }

  onVideoResize(videoHeight: number): void {
    if (videoHeight > 0) this.patchState({ videoHeightPx: videoHeight });
  }

  onVideoSeeked(
    positionMs: number,
    isEnded: boolean,
    isPaused: boolean,
    getPaused?: () => boolean,
  ): void {
    this.clearBuffering();
    this.recordPositionMs(positionMs);
    if (!isEnded && this.state.ended) this.patchState({ ended: false });
    const targetSession = this.state.session;
    if (!targetSession || this.progress.isStopped() || isEnded) return;
    this.progress.scheduleSeekedProgress(
      targetSession,
      this.state.sessionEpoch,
      () => this.state.sessionEpoch,
      () => this.latestPosMs,
      isPaused,
      getPaused,
    );
  }

  onVideoEnded(elementTimeSec?: number): void {
    if (this.progress.isStopped() || this.state.sessionAttachedEpoch !== this.state.sessionEpoch) {
      return;
    }
    const transition = this.negotiator.evaluateVideoEnded({
      latestPosMs: this.latestPosMs,
      latestDurMs: this.latestDurMs,
      currentError: this.state.error,
      elementTimeSec,
    });
    if (!transition) return;
    this.clearBuffering();
    if (transition.kind === 'premature_end') {
      this.recordPositionMs(transition.positionMs);
      this.setError(transition.message);
      this.sendStopOnce();
      return;
    }
    if (transition.kind === 'next_part') {
      this.switchPart(transition.nextOffsetMs);
      return;
    }
    this.patchState({ paused: true, ended: true });
    this.recordPositionMs(this.latestDurMs);
    this.sendStopOnce();
  }

  toggleWatched(): Promise<{ watched: boolean } | null> {
    return this.metadata.toggleWatched({
      item: this.state.item,
      mediaEpoch: this.state.mediaEpoch,
      getCurrentItem: () => this.state.item,
      isCurrentMediaEpoch: (epoch) => this.state.mediaEpoch === epoch,
      onItemUpdated: (item) => this.patchState({ item }),
      onStateChanged: this.callbacks.onStateChanged,
    });
  }

  toggleFavorite(): Promise<{ favorite: boolean } | null> {
    return this.metadata.toggleFavorite({
      item: this.state.item,
      mediaEpoch: this.state.mediaEpoch,
      getCurrentItem: () => this.state.item,
      isCurrentMediaEpoch: (epoch) => this.state.mediaEpoch === epoch,
      onItemUpdated: (item) => this.patchState({ item }),
      onStateChanged: this.callbacks.onStateChanged,
    });
  }

  readonly ensureBifLoaded = (): void => {
    this.progress.ensureBifLoaded(
      this.state.session,
      this.state.mediaEpoch,
      () => this.state.mediaEpoch,
      () => this.patchState({ bifReadyNonce: this.state.bifReadyNonce + 1 }),
    );
  };

  readonly scheduleBifPrefetch = (): void => {
    this.progress.scheduleBifPrefetch(this.state.session !== null, this.ensureBifLoaded);
  };

  readonly sendStopOnce = (): void => {
    this.progress.sendStopOnce(
      this.negotiator.getActiveSession(),
      this.latestPosMs,
      Boolean(this.state.error),
      this.state.ended,
      this.callbacks.onStateChanged,
    );
  };

  readonly flushProgressOnUnload = (): void => {
    this.progress.flushOnUnload(this.negotiator.getActiveSession(), this.latestPosMs);
  };

  dispose(): void {
    this.sendStopOnce();
    this.metadata.dispose();
    this.negotiator.abort();
    this.progress.clearTimers();
    this.progress.disposeBifCache();
    this.scrubTracker.reset();
    this.nativePlayer = null;
    this.nativePlayerEpoch = -1;
    this.negotiator.clearActiveSession();
    this.patchState(createDisposePatch(this.state.mediaEpoch, this.state.sessionEpoch));
  }

  private applyRecoveryDecision<T extends NativeFallbackOutcome>(decision: {
    readonly outcome: T;
    readonly patch?: MutableStatePatch;
    readonly errorMessage?: string;
  }): T {
    if (decision.patch) this.patchState(decision.patch);
    if (decision.outcome === 'renegotiating') this.startNegotiation(true);
    else if (decision.outcome === 'error' && decision.errorMessage) {
      this.setError(decision.errorMessage);
    }
    return decision.outcome;
  }

  private switchPart(position: number): void {
    this.negotiator.preparePartSwitch(position);
    this.recordPositionMs(position);
    this.startNegotiation(true);
  }

  private getActiveNativePlayer(): NativePlayerHandle | null {
    return this.nativePlayer && this.nativePlayerEpoch === this.state.sessionEpoch
      ? this.nativePlayer
      : null;
  }

  private captureRetryResumeTarget(): void {
    this.negotiator.setResumeTargetMs(
      computeRetryResumeTargetMs({
        hasSession: this.state.session !== null,
        latestPosMs: this.latestPosMs,
        currentResumeTargetMs: this.negotiator.getResumeTargetMs(),
      }),
    );
  }

  private startNegotiation(isRenegotiate: boolean): void {
    const target = this.state.target;
    if (!target) return;

    const wasStopped = this.progress.isStopped();
    this.progress.prepareForNegotiation();
    this.clearBuffering();

    const nextSessionEpoch = this.state.sessionEpoch + 1;
    this.patchState(
      createNegotiatingPatch(nextSessionEpoch, this.state.renegotiateCount, isRenegotiate),
    );

    const { preferredSubIdx, requireSubtitle } = this.tracks.resolveNegotiationSubtitleParams(
      this.state.selectedSubIdx,
      this.prefs.preferred_sub_lang,
    );

    this.negotiator.beginRequest({
      target,
      state: this.state,
      prefs: this.prefs,
      isStopped: wasStopped,
      supportsNativeHls: this.callbacks.getSupportsNativeHls?.() ?? false,
      forceTranscode: this.isForceTranscodeActive(),
      preferredSubIdx,
      requireSubtitle,
      onNewPlayback: () => this.progress.resetForNewPlayback(),
      isStillCurrent: () => this.state.sessionEpoch === nextSessionEpoch,
      onSuccess: (resp) => this.handleSessionNegotiated(resp, target, nextSessionEpoch),
      onError: (err) => {
        this.progress.stopHeartbeat();
        this.patchState({
          phase: 'error',
          loading: false,
          error: err instanceof Error ? err.message : 'Unable to start playback session.',
        });
      },
    });
  }

  private handleSessionNegotiated(
    resp: PlaybackSessionResponse,
    target: PlayerMediaTarget,
    sessionEpoch: number,
  ): void {
    const { switchedPartAsset } = this.negotiator.acceptSession(resp);
    if (switchedPartAsset) {
      this.patchState({
        selectedAudioIdx: resp.selected_audio_idx,
        negotiatedAudioIdx: resp.selected_audio_idx,
        selectedSubIdx: resp.selected_sub_idx,
        secondarySubIdx: -1,
      });
    }

    const resolved = this.tracks.resolveInitialTracksForSession({
      resp,
      target,
      state: this.state,
      prefs: this.prefs,
    });
    if (resolved.needsRenegotiation) {
      this.negotiator.setResumeTargetMs(resp.position_ms);
      this.patchState({
        selectedAudioIdx: resolved.resolvedAudioIdx,
        negotiatedAudioIdx: resolved.negotiatedAudioIdx,
        selectedSubIdx: resolved.nextSubIdx,
      });
      this.startNegotiation(true);
      return;
    }

    this.negotiator.resetObservedDuration();
    this.latestPosMs = resp.position_ms;
    this.latestDurMs = resp.duration_ms;
    this.playbackClock.emit(resp.position_ms);
    this.progress.syncBifForSession(resp, () => {
      this.scrubTracker.reset();
      this.callbacks.onAssetReset?.();
    });

    this.patchState(
      createAttachingPatch(resp, sessionEpoch, resolved.resolvedAudioIdx, resolved.nextSubIdx),
    );

    this.progress.startHeartbeat(
      resp,
      this.state.sessionEpoch,
      () => this.state.sessionEpoch,
      () => this.latestPosMs,
      () =>
        this.callbacks.isVideoPlaying
          ? this.callbacks.isVideoPlaying()
          : !this.state.paused && this.state.phase === 'ready',
    );
    this.applySeriesTrackMemoryIfNeeded();
  }

  private applySeriesTrackMemoryIfNeeded(): void {
    const outcome = this.tracks.resolveSeriesTrackMemory({
      state: this.state,
      activeNative: this.getActiveNativePlayer(),
    });
    if (Object.keys(outcome.patch).length > 0) this.patchState(outcome.patch);
    if (outcome.needsRenegotiate) {
      this.negotiator.setResumeTargetMs(this.latestPosMs);
      this.startNegotiation(true);
    }
  }

  private patchState(patch: Partial<PlayerState>): void {
    let changed = false;
    for (const key of Object.keys(patch) as (keyof PlayerState)[]) {
      if (!Object.is(this.state[key], patch[key])) {
        changed = true;
        break;
      }
    }
    if (!changed) return;
    this.state = { ...this.state, ...patch };
    for (const listener of this.listeners) {
      listener();
    }
  }
}
