import type { PlaybackSessionResponse } from '../../lib/api.ts';
import type { BifThumbnailCache } from '../../lib/bif.ts';
import { warmHardwareDecodeCapabilities } from '../../lib/capabilities.ts';
import { DownloadMeter, effectiveDownloads } from '../../lib/downloadMeter.ts';
import { msToSeconds, secondsToMs } from '../../lib/format.ts';
import { computeBufferAheadSec } from '../../lib/playerStats.ts';
import {
  computeRetryResumeTargetMs,
  formatVideoMediaError,
  type VideoMediaErrorLike,
} from '../../lib/playbackHelpers.ts';
import { ScrubCommitTracker } from '../../lib/playbackTuning.ts';
import { DEFAULT_USER_PREFS, type UserPlaybackPrefs } from '../../lib/preferences.ts';
import type { QualityCap, QualityOption } from '../../lib/quality.ts';
import { ItemMetadataLoader } from './itemMetadataLoader.ts';
import {
  preloadMsePlayer,
  type PlaybackAdapter,
  type PlaybackAdapterContext,
  type PlaybackAdapterFactory,
} from './playbackAdapter.ts';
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
  type VideoAudioEnhancerLike,
} from './playerState.ts';
import { ProgressReporter } from './progressReporter.ts';
import { SessionNegotiator } from './sessionNegotiator.ts';
import { TrackSelector } from './trackSelector.ts';
import { resolveStoredQualityCap } from './types.ts';

export { initialPartPositionMs };
export type {
  AudioTrackSwitchResult,
  NativeFallbackOutcome,
  NativePlayerHandle,
  PlaybackAdapter,
  PlaybackAdapterContext,
  PlaybackAdapterFactory,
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
  private videoElement: HTMLVideoElement | null = null;
  private videoListenersCleanup: (() => void) | null = null;
  private activeAdapter: PlaybackAdapter | null = null;
  private activeAdapterEpoch = -1;
  private downloadMeter = new DownloadMeter();
  private latestPosMs = 0;
  private latestDurMs = 0;
  private nightMode = false;
  private audioEnhancer: VideoAudioEnhancerLike | null = null;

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
  readonly getDownloadMeter = (): DownloadMeter => this.downloadMeter;

  setPrefs(prefs: UserPlaybackPrefs): void {
    this.prefs = prefs;
  }

  setParallelDownloads(parallelDownloads: number): void {
    this.prefs = { ...this.prefs, parallel_downloads: parallelDownloads };
  }

  setCallbacks(callbacks: PlayerControllerCallbacks): void {
    this.callbacks = callbacks;
  }

  mountVideo(
    video: HTMLVideoElement | null,
    options?: { readonly pipSupported?: boolean },
  ): void {
    if (video === this.videoElement) return;
    this.detachVideoListeners();
    this.disposeAdapter();
    this.destroyAudioEnhancer();
    this.videoElement = video;
    if (!video) return;

    this.videoListenersCleanup = this.bindVideoEvents(video, options);

    video.playbackRate = this.state.playbackRate;
    if (this.isSessionAttached(this.state.sessionEpoch)) {
      this.attachActiveSession();
    }
  }

  private bindVideoEvents(
    video: HTMLVideoElement,
    options?: { readonly pipSupported?: boolean },
  ): (() => void) | null {
    if (typeof video.addEventListener !== 'function') {
      return null;
    }

    const onPlay = () => {
      this.onVideoPlay();
      video.playbackRate = this.state.playbackRate;
    };
    const onWaiting = () => this.onVideoWaiting();
    const onPlaying = () => this.onVideoPlaying();
    const onCanPlay = () => this.onVideoCanPlay();
    const onPause = () => this.onVideoPause();
    const onError = () => {
      const hasSrc =
        (typeof video.getAttribute === 'function' ? video.getAttribute('src') : video.src) ||
        video.srcObject;
      if (!hasSrc) {
        this.clearBuffering();
        return;
      }
      this.handleVideoElementError(this.state.sessionEpoch, video.error);
    };
    const onLoadedData = () => this.scheduleBifPrefetch();
    const onProgress = () => this.scheduleBifPrefetch();
    const onTimeUpdate = () => this.onVideoTimeUpdate(this.toPresentationMs(video.currentTime));
    const onDurationChange = () => {
      if (Number.isFinite(video.duration) && video.duration > 0) {
        this.onVideoDurationChange(secondsToMs(video.duration));
      }
    };
    const onResize = () => {
      if (video.videoHeight > 0) {
        this.onVideoResize(video.videoHeight);
      }
    };
    const onSeeked = () => {
      const isPaused = video.paused;
      this.onVideoSeeked(
        this.toPresentationMs(video.currentTime),
        video.ended,
        isPaused,
        () => this.videoElement?.paused ?? isPaused,
      );
    };
    const onEnded = () => this.onVideoEnded(video.currentTime);

    const bindings: Array<readonly [string, () => void]> = [
      ['play', onPlay],
      ['waiting', onWaiting],
      ['playing', onPlaying],
      ['canplay', onCanPlay],
      ['pause', onPause],
      ['error', onError],
      ['loadeddata', onLoadedData],
      ['progress', onProgress],
      ['timeupdate', onTimeUpdate],
      ['durationchange', onDurationChange],
      ['resize', onResize],
      ['seeked', onSeeked],
      ['ended', onEnded],
    ];

    if (options?.pipSupported !== false) {
      bindings.push(['enterpictureinpicture', () => this.setPip(true)]);
      bindings.push(['leavepictureinpicture', () => this.setPip(false)]);
    }

    for (const [ev, fn] of bindings) {
      video.addEventListener(ev, fn);
    }

    return () => {
      for (const [ev, fn] of bindings) {
        video.removeEventListener(ev, fn);
      }
    };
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
    void warmHardwareDecodeCapabilities();
    this.metadata.loadCapabilities((renditionLadder) => this.patchState({ renditionLadder }));
  }

  loadMedia(target: PlayerMediaTarget): void {
    if (this.negotiator.getActiveSession()) this.sendStopOnce();
    this.disposeAdapter();
    this.metadata.abortMedia();
    this.progress.resetForMediaLoad();
    this.negotiator.resetForMediaLoad(target.restart);
    this.tracks.resetForMediaLoad(target.initialPlayback);
    this.scrubTracker.reset();
    this.playbackClock.reset(0);

    this.downloadMeter = new DownloadMeter();
    this.latestPosMs = 0;
    this.latestDurMs = 0;

    const nextMediaEpoch = this.state.mediaEpoch + 1;
    const detailQuality = target.initialPlayback?.qualityCap;
    const previousDetailQuality = this.state.target?.initialPlayback?.qualityCap;
    const startingCap = detailQuality === undefined && previousDetailQuality !== undefined
      ? resolveStoredQualityCap(this.deps.loadLocalPrefs().qualityCap, this.state.renditionLadder)
      : detailQuality;
    this.patchState({
      ...createMediaResetPatch(target, nextMediaEpoch),
      ...(startingCap !== undefined ? { qualityCap: startingCap, selectedQualityId: startingCap?.id ?? 'auto' } : {}),
    });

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
      activeNative: this.getActiveAdapter(),
    });
    if (outcome.needsRenegotiate) this.captureRetryResumeTarget();
    this.patchState(outcome.patch);
    if (outcome.needsRenegotiate && this.state.target) {
      this.startNegotiation(true);
    } else if (outcome.result.mode === 'hot_switch') {
      this.syncNightModeWithFallback();
    }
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
      activeNative: this.getActiveAdapter(),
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
    if (this.videoElement) {
      this.videoElement.playbackRate = nextRate;
    }
    this.patchState({ playbackRate: nextRate });
  }

  setNightMode(enabled: boolean): boolean {
    const next = Boolean(enabled);
    this.nightMode = next;
    const ok = this.syncNightMode();
    if (!ok && next) {
      this.nightMode = false;
      this.syncNightMode();
      this.patchState({ nightMode: false });
      return false;
    }
    this.patchState({ nightMode: this.nightMode });
    return ok;
  }

  isDirectPcmActive(): boolean {
    return this.getActiveAdapter()?.isDirectPcmActive?.() ?? false;
  }

  getNightMode(): boolean {
    return this.nightMode;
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
    if (message) {
      this.disposeAdapter();
    }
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

  handleAttachReady(
    epoch: number,
    variants?: readonly { width: number; height: number; bitrate_bps: number }[],
  ): void {
    if (epoch !== this.state.sessionEpoch) return;
    this.patchState(createAttachReadyPatch(variants));
    this.syncNightModeWithFallback();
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
    this.syncNightModeWithFallback();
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
    if (!this.isSessionAttached(epoch) || !this.state.session) return 'ignored';
    this.disposeAdapter();
    const outcome = this.applyRecoveryDecision(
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
    if (outcome === 'safari_hls') {
      this.attachActiveSession({ forceSafariHls: true });
    }
    return outcome;
  }

  handleNativeError(
    epoch: number,
    message: string,
    detail?: { readonly httpStatus?: number; readonly code?: string },
  ): 'renegotiating' | 'error' | 'ignored' {
    if (!this.isSessionAttached(epoch) || !this.state.session) return 'ignored';
    this.disposeAdapter();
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
    if (!this.isSessionAttached(epoch) || !this.state.session) return;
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
    const isActiveValid = this.isSessionAttached(epoch) && !this.state.error;
    this.progress.confirmPresentation(
      this.negotiator.getActiveSession(),
      epoch,
      this.latestPosMs,
      isActiveValid,
    );
  }

  onVideoPlay(): void {
    this.progress.resetUnloadFlushed();
    // Seeking away from the end clears the UI flag, not the terminal session.
    if (this.progress.isStoppedAfterEnd() && this.isSessionAttached(this.state.sessionEpoch)) {
      this.negotiator.setResumeTargetMs(this.state.ended ? 0 : this.latestPosMs);
      this.startNegotiation(true);
      return;
    }
    const patch: MutableStatePatch = { paused: false, ended: false, autoplayBlocked: false };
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
    this.progress.resetUnloadFlushed();
    this.clearBuffering();
    if (this.state.phase === 'attaching') this.patchState({ phase: 'ready', loading: false });
  }

  onVideoCanPlay(): void {
    this.clearBuffering();
    if (this.state.phase === 'attaching') this.patchState({ phase: 'ready', loading: false });
  }

  onVideoTimeUpdate(positionMs: number): void {
    if (
      this.state.phase !== 'negotiating' &&
      this.state.phase !== 'attaching' &&
      !this.scrubTracker.isDragging()
    ) {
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
    if (this.progress.isStopped() || !this.isSessionAttached(this.state.sessionEpoch)) {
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
    this.progress.scheduleBifPrefetch(
      this.state.session !== null,
      this.ensureBifLoaded,
      this.videoElement
        ? () => {
            const v = this.videoElement;
            if (!v || !v.buffered) return null;
            const nowSec = Number.isFinite(v.currentTime) ? v.currentTime : 0;
            const aheadSec = computeBufferAheadSec(v.buffered, nowSec);
            const totalSec =
              Number.isFinite(v.duration) && v.duration > 0
                ? v.duration
                : this.latestDurMs > 0
                  ? this.latestDurMs / 1000
                  : 0;
            const remainingSec = totalSec > 0 ? Math.max(0, totalSec - nowSec) : 0;
            return { aheadSec, remainingSec };
          }
        : undefined,
    );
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

  readonly onPageShow = (): void => {
    this.progress.resetUnloadFlushed();
  };

  dispose(): void {
    this.sendStopOnce();
    this.disposeAdapter();
    this.nightMode = false;
    this.destroyAudioEnhancer();
    this.detachVideoListeners();
    this.videoElement = null;
    this.metadata.dispose();
    this.negotiator.abort();
    this.progress.clearTimers();
    this.progress.disposeBifCache();
    this.scrubTracker.reset();
    this.downloadMeter = new DownloadMeter();
    this.negotiator.clearActiveSession();
    this.patchState(createDisposePatch(this.state.mediaEpoch, this.state.sessionEpoch));
  }

  private isSessionAttached(epoch: number): boolean {
    return (
      this.state.session !== null &&
      this.state.sessionEpoch === epoch &&
      (this.state.phase === 'attaching' || this.state.phase === 'ready')
    );
  }

  private detachVideoListeners(): void {
    this.videoListenersCleanup?.();
    this.videoListenersCleanup = null;
  }

  private destroyAudioEnhancer(): void {
    if (this.audioEnhancer) {
      this.audioEnhancer.destroy();
      this.audioEnhancer = null;
    }
  }

  private syncNightMode(): boolean {
    const enabled = this.nightMode;
    const adapter = this.getActiveAdapter();

    if (!enabled) {
      adapter?.setNightMode?.(false);
      if (this.audioEnhancer) {
        this.audioEnhancer.apply(this.videoElement, 'off');
      }
      return true;
    }

    // Direct-PCM owns audio output: apply DSP inside PcmAudioEngine and bypass VideoAudioEnhancer.
    if (adapter?.isDirectPcmActive?.()) {
      if (this.audioEnhancer) {
        this.audioEnhancer.apply(this.videoElement, 'off');
      }
      return adapter.setNightMode?.(true) !== false;
    }

    // Defer VideoAudioEnhancer creation while negotiating or while Direct-PCM is attaching
    // so we never allocate an idle AudioContext on a video-only <video> element.
    if (
      this.state.phase === 'idle' ||
      this.state.phase === 'loading_item' ||
      this.state.phase === 'negotiating' ||
      (this.state.phase === 'attaching' && adapter?.isDirectPcmPending?.())
    ) {
      if (this.audioEnhancer) {
        this.audioEnhancer.apply(this.videoElement, 'off');
      }
      adapter?.setNightMode?.(true);
      return true;
    }

    // DirectPlay / CMAF / Safari HLS / FLAC-in-MSE fallback: audio plays via <video>.
    if (!this.videoElement) {
      return true;
    }
    if (!this.audioEnhancer) {
      this.audioEnhancer = this.deps.createAudioEnhancer();
    }
    const ok = this.audioEnhancer.apply(this.videoElement, 'night');
    adapter?.setNightMode?.(false);
    return ok;
  }

  private syncNightModeWithFallback(): void {
    if (!this.nightMode) {
      if (this.audioEnhancer) {
        this.audioEnhancer.apply(this.videoElement, 'off');
      }
      return;
    }
    if (!this.syncNightMode()) {
      this.nightMode = false;
      this.syncNightMode();
      this.patchState({ nightMode: false });
    }
  }

  private disposeAdapter(): void {
    const adapter = this.activeAdapter;
    this.activeAdapter = null;
    this.activeAdapterEpoch = -1;
    adapter?.dispose();
  }

  private attachActiveSession(options?: { readonly forceSafariHls?: boolean }): void {
    const video = this.videoElement;
    const session = this.state.session;
    const epoch = this.state.sessionEpoch;
    if (!video || !session || !this.isSessionAttached(epoch)) return;

    this.disposeAdapter();

    let resolvedUrl: string;
    try {
      resolvedUrl = this.deps.api.resolveMediaUrl(session.stream_url);
    } catch (err) {
      this.setError(err instanceof Error ? err.message : '不受信任的播放地址。');
      return;
    }

    const startSec = msToSeconds(initialPartPositionMs(session));
    const parallelDownloads = effectiveDownloads(
      this.prefs.parallel_downloads,
      session.parallel_limit,
    );
    const initialAudioTrackIdx = this.tracks.consumePendingInitialAudioTrackIdx(
      epoch,
      this.state.sessionEpoch,
    );

    const adapter = this.deps.createAdapter(
      {
        video,
        session,
        resolvedUrl,
        startSec,
        parallelDownloads,
        initialAudioTrackIdx,
        resolveUrl: (raw) => this.deps.api.resolveMediaUrl(raw),
        getPlaybackPrefs: () => ({
          volume: this.state.volume,
          muted: this.state.muted,
          playbackRate: this.state.playbackRate,
          nightMode: this.nightMode,
        }),
        isStillCurrent: () => this.state.sessionEpoch === epoch,
        onBytes: this.downloadMeter.record,
        onPresentationConfirmed: () => this.confirmPresentation(epoch),
        onLoadedMetadata: (durationSec, videoHeight) =>
          this.handleNativeVideoLoadedMetadata(epoch, durationSec, videoHeight),
        onReady: (variants) => this.handleAttachReady(epoch, variants),
        onAutoplayBlocked: () => {
          if (this.state.sessionEpoch === epoch) {
            this.patchState({ autoplayBlocked: true, paused: true });
          }
        },
        onVideoVariantChanged: (variant, index) =>
          this.handleVideoVariantChanged(epoch, variant, index),
        onFallback: (reason, detail, supportsNativeHls) =>
          this.handleNativeFallback(epoch, reason, detail, supportsNativeHls),
        onError: (msg, detail) => this.handleNativeError(epoch, msg, detail),
        onUnsupported: (msg) => {
          if (this.state.sessionEpoch !== epoch) return;
          this.setError(msg);
        },
      },
      options,
    );

    this.activeAdapter = adapter;
    this.activeAdapterEpoch = epoch;
    adapter.attach();
    this.syncNightModeWithFallback();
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

  private getActiveAdapter(): PlaybackAdapter | null {
    return this.activeAdapter && this.activeAdapterEpoch === this.state.sessionEpoch
      ? this.activeAdapter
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

    this.disposeAdapter();
    const wasStopped = this.progress.isStopped();
    this.progress.prepareForNegotiation();
    this.clearBuffering();

    const nextSessionEpoch = this.state.sessionEpoch + 1;
    this.patchState(
      createNegotiatingPatch(nextSessionEpoch, this.state.renegotiateCount, isRenegotiate),
    );

    const {
      preferredSubIdx,
      requireSubtitle,
      preferredAudioLang,
      preferredSubLang,
      preferredSubDisabled,
    } = this.tracks.resolveNegotiationTrackHints({
      target,
      state: this.state,
      prefs: this.prefs,
    });

    const supportsNativeHls = this.callbacks.getSupportsNativeHls
      ? this.callbacks.getSupportsNativeHls()
      : Boolean(this.videoElement?.canPlayType?.('application/vnd.apple.mpegurl'));

    // Warm the msePlayer chunk in parallel with POST /api/v1/playback/sessions so
    // attachment does not wait on a sequential dynamic import after negotiation.
    void preloadMsePlayer().catch(() => undefined);

    this.negotiator.beginRequest({
      target,
      state: this.state,
      prefs: this.prefs,
      isStopped: wasStopped,
      supportsNativeHls,
      forceTranscode: this.isForceTranscodeActive(),
      preferredSubIdx,
      preferredAudioLang,
      preferredSubLang,
      preferredSubDisabled,
      requireSubtitle,
      onNewPlayback: () => this.progress.resetForNewPlayback(),
      isStillCurrent: () => this.state.sessionEpoch === nextSessionEpoch,
      onSuccess: (resp) => this.handleSessionNegotiated(resp, target),
      onError: (err) => {
        this.progress.stopHeartbeat();
        this.patchState({
          phase: 'error',
          loading: false,
          error: err instanceof Error ? err.message : '无法建立播放会话。',
        });
      },
    });
  }

  private handleSessionNegotiated(
    resp: PlaybackSessionResponse,
    target: PlayerMediaTarget,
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

    this.downloadMeter = new DownloadMeter();
    this.patchState(
      createAttachingPatch(resp, resolved.resolvedAudioIdx, resolved.nextSubIdx),
    );
    this.attachActiveSession();

    this.progress.startHeartbeat(
      resp,
      this.state.sessionEpoch,
      () => this.state.sessionEpoch,
      () => this.latestPosMs,
      () =>
        this.callbacks.isVideoPlaying
          ? this.callbacks.isVideoPlaying()
          : this.videoElement
            ? !this.videoElement.paused
            : !this.state.paused && this.state.phase === 'ready',
    );
    this.applySeriesTrackMemoryIfNeeded();
  }

  private applySeriesTrackMemoryIfNeeded(): void {
    const outcome = this.tracks.resolveSeriesTrackMemory({
      state: this.state,
      activeNative: this.getActiveAdapter(),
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
