// Framework-agnostic playback finite state machine compatible with useSyncExternalStore.

import type {
  MediaItem,
  PlaybackOptions,
  PlaybackSession,
} from '../../types.ts';
import {
  SubtitleController,
  type ResolvedSubtitleTrack,
} from '../subtitles/SubtitleController.ts';
import {
  DEFAULT_CREDITS_COUNTDOWN_SECONDS,
  IntroCreditsController,
  type IntroCreditsConfig,
  type IntroCreditsState,
  type IntroCreditsTickResult,
} from './IntroCreditsController.ts';
import {
  ProgressReporter,
  TICKS_PER_SECOND,
  type ProgressMediaSnapshot,
  type StopNowOptions,
} from './ProgressReporter.ts';
import type {
  PlaybackEngineDeps,
  PlaybackEngineListener,
  PlaybackEngineSnapshot,
  PlaybackError,
  PlaybackPhase,
  PlaybackStartOptions,
  StreamSelectionResult,
} from './types.ts';

const NO_SUBTITLE: ResolvedSubtitleTrack = { mode: 'none', streamIndex: -1 };

function clampPosition(positionSec: number, durationSec: number): number {
  if (!Number.isFinite(positionSec)) return 0;
  const nonNegative = Math.max(0, positionSec);
  if (Number.isFinite(durationSec) && durationSec > 0) {
    return Math.min(nonNegative, durationSec);
  }
  return nonNegative;
}

function toPlaybackError(failure: unknown): PlaybackError {
  if (failure && typeof failure === 'object') {
    const record = failure as { code?: unknown; message?: unknown };
    const code =
      typeof record.code === 'string' && record.code.length > 0
        ? record.code
        : 'playback_error';
    const message =
      typeof record.message === 'string' && record.message.length > 0
        ? record.message
        : 'Playback failed.';
    return { code, message };
  }
  return { code: 'playback_error', message: 'Playback failed.' };
}

/**
 * Framework-agnostic playback engine orchestrating negotiation, monotonic
 * generation fencing, serialized progress reporting, intro/credits state,
 * and subtitle delivery/switching decisions.
 */
export class PlaybackEngine {
  private readonly deps: PlaybackEngineDeps;
  private readonly listeners = new Set<PlaybackEngineListener>();
  private readonly introCredits: IntroCreditsController;

  private phase: PlaybackPhase = 'idle';
  private generation = 0;
  private item: MediaItem | null = null;
  private session: PlaybackSession | null = null;
  private selection: PlaybackOptions = {};
  private positionSec = 0;
  private requestedPositionSec = 0;
  private durationSec = 0;
  private paused = true;
  private pauseIntent = false;
  private buffering = false;
  private ended = false;
  private error: PlaybackError | null = null;
  private activeSubtitle: ResolvedSubtitleTrack = NO_SUBTITLE;
  private disposed = false;

  private negotiationController: AbortController | null = null;
  private reporter: ProgressReporter | null = null;
  private subtitleController: SubtitleController | null = null;
  private disposePromise: Promise<void> | null = null;
  private snapshot: PlaybackEngineSnapshot;

  constructor(deps: PlaybackEngineDeps) {
    this.deps = deps;
    this.introCredits = new IntroCreditsController({
      countdownSeconds:
        deps.countdownSeconds ?? DEFAULT_CREDITS_COUNTDOWN_SECONDS,
    });
    this.snapshot = this.buildSnapshot();
  }

  /**
   * Subscribes to state snapshot updates (compatible with React useSyncExternalStore).
   */
  subscribe = (listener: PlaybackEngineListener): (() => void) => {
    if (this.disposed) {
      return () => undefined;
    }
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  /**
   * Returns the current immutable state snapshot (referentially stable between updates).
   */
  getSnapshot = (): PlaybackEngineSnapshot => {
    return this.snapshot;
  };

  get activeReporter(): ProgressReporter | null {
    return this.reporter;
  }

  get activeSubtitleController(): SubtitleController | null {
    return this.subtitleController;
  }

  /**
   * Starts or renegotiates playback for `item` under a fresh monotonic generation.
   * Any previous in-flight negotiation is aborted and any previous active session
   * is retired cleanly before negotiating the new stream.
   */
  async start(
    item: MediaItem,
    options: PlaybackOptions = {},
    startOptions: PlaybackStartOptions = {},
  ): Promise<boolean> {
    if (this.disposed) return false;

    const generation = ++this.generation;
    this.negotiationController?.abort();
    const controller = new AbortController();
    this.negotiationController = controller;

    const owner = this.deps.getAuthSession();
    const at = Math.max(
      0,
      Number.isFinite(startOptions.positionSec ?? 0)
        ? (startOptions.positionSec ?? 0)
        : 0,
    );
    const keepPaused = Boolean(startOptions.keepPaused);

    const previousReporter = this.reporter;
    this.reporter = null;
    this.subtitleController = null;
    this.session = null;

    if (this.item?.Id !== item.Id) {
      this.introCredits.reset({
        itemId: item.Id,
        countdownSeconds:
          this.deps.countdownSeconds ?? DEFAULT_CREDITS_COUNTDOWN_SECONDS,
      });
    }

    this.item = item;
    this.selection = { ...options };
    this.positionSec = at;
    this.requestedPositionSec = at;
    this.durationSec =
      (item.RunTimeTicks ?? 0) > 0
        ? (item.RunTimeTicks ?? 0) / TICKS_PER_SECOND
        : this.durationSec;
    this.paused = true;
    this.pauseIntent = keepPaused;
    this.buffering = true;
    this.ended = false;
    this.error = null;
    this.activeSubtitle = NO_SUBTITLE;

    if (!owner) {
      this.phase = 'error';
      this.buffering = false;
      this.error = {
        code: 'unauthorized',
        message: 'An authenticated session is required to start playback.',
      };
      this.commit();
      if (previousReporter) {
        await previousReporter.stopNow();
      }
      if (this.negotiationController === controller) {
        this.negotiationController = null;
      }
      return false;
    }

    this.phase = 'negotiating';
    this.commit();

    const isCurrent = (): boolean =>
      !this.disposed &&
      !controller.signal.aborted &&
      generation === this.generation &&
      this.deps.progressApi.matchesSession(owner);

    try {
      if (previousReporter) {
        await previousReporter.stopNow();
      }
      if (!isCurrent()) return false;

      const result = await this.deps.negotiate({
        item,
        options: {
          ...options,
          startTimeTicks: Math.round(at * TICKS_PER_SECOND),
        },
        positionSec: at,
        signal: controller.signal,
      });

      // Stale or aborted negotiation: never overwrite active session and never
      // emit a Stopped event for an unmounted negotiation.
      if (!isCurrent()) return false;

      const resolvedSelection: PlaybackOptions = result.resolvedSelection ?? {
        ...options,
        audioStreamIndex:
          options.audioStreamIndex ??
          result.session.source.DefaultAudioStreamIndex,
        subtitleStreamIndex:
          options.subtitleStreamIndex ??
          result.session.source.DefaultSubtitleStreamIndex ??
          -1,
      };
      const durationSec =
        (result.session.source.RunTimeTicks ?? item.RunTimeTicks ?? 0) /
        TICKS_PER_SECOND;

      const subtitleController = new SubtitleController(
        result.session,
        result.subtitleContext,
      );
      const activeSubtitle = subtitleController.resolve(
        resolvedSelection.subtitleStreamIndex,
      );

      const reporter = new ProgressReporter(
        {
          itemId: item.Id,
          session: result.session,
          owner,
          selection: resolvedSelection,
          generation,
          initialPositionSec: at,
        },
        {
          api: this.deps.progressApi,
          readMediaSnapshot: () => this.readMediaSnapshot(),
          heartbeatIntervalMs: this.deps.heartbeatIntervalMs,
          autoHeartbeat: this.deps.autoHeartbeat,
          now: this.deps.now,
          onReportError: this.deps.onReportError,
          onReportRecovered: this.deps.onReportRecovered,
        },
      );

      this.session = result.session;
      this.selection = resolvedSelection;
      this.durationSec = Number.isFinite(durationSec) && durationSec > 0 ? durationSec : 0;
      this.subtitleController = subtitleController;
      this.activeSubtitle = activeSubtitle;
      this.reporter = reporter;
      this.phase = 'opening';
      this.buffering = true;
      this.error = null;

      this.introCredits.updateConfig({
        itemId: item.Id,
        sourceId: result.session.source.Id,
        duration: this.durationSec,
        ...(result.intro !== undefined ? { intro: result.intro } : {}),
        ...(result.credits !== undefined ? { credits: result.credits } : {}),
        ...(result.hasNextEpisode !== undefined
          ? { hasNextEpisode: result.hasNextEpisode }
          : {}),
        ...(result.autoSkip !== undefined ? { autoSkip: result.autoSkip } : {}),
        ...(result.autoNext !== undefined ? { autoNext: result.autoNext } : {}),
      });

      this.commit();
      this.deps.onSubtitleTrackAttached?.(
        activeSubtitle,
        result.session,
        generation,
      );
      return true;
    } catch (failure) {
      if (!isCurrent()) return false;
      this.phase = 'error';
      this.buffering = false;
      this.paused = true;
      this.error = toPlaybackError(failure);
      this.commit();
      return false;
    } finally {
      if (this.negotiationController === controller) {
        this.negotiationController = null;
      }
    }
  }

  /**
   * Transitions from opening/buffering into native HLS startup recovery.
   */
  beginNativeRecovery(generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    if (this.phase !== 'opening' && this.phase !== 'buffering') return false;
    this.phase = 'recovering_native';
    this.buffering = true;
    this.paused = true;
    this.error = null;
    this.commit();
    return true;
  }

  /**
   * Leaves native HLS startup recovery back to opening while awaiting readiness.
   */
  completeNativeRecovery(generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    if (this.phase !== 'recovering_native') return false;
    this.phase = 'opening';
    this.commit();
    return true;
  }

  /**
   * Sets pause intent while opening or recovering native playback.
   */
  setPauseIntent(paused: boolean): void {
    if (this.disposed || this.pauseIntent === paused) return;
    this.pauseIntent = paused;
    this.commit();
  }

  /**
   * Marks media ready in a paused state (e.g. paused seek / remote pause during open).
   */
  onMediaReadyPaused(positionSec: number, generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    const reporter = this.reporter;
    if (!reporter || reporter.isStarted || reporter.isStopped || !this.pauseIntent) {
      return false;
    }
    const pos = clampPosition(positionSec, this.durationSec);
    this.positionSec = pos;
    this.phase = 'paused';
    this.paused = true;
    this.buffering = false;
    this.ended = false;
    this.error = null;
    this.commit();
    void reporter.reportStarted(pos);
    return true;
  }

  /**
   * Records active playback (`playing` event), reporting `Started` on first play
   * or `Unpause` on subsequent resumes.
   */
  onMediaPlaying(positionSec?: number, generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    const reporter = this.reporter;
    if (!reporter || reporter.isStopped) return false;
    if (positionSec !== undefined && Number.isFinite(positionSec)) {
      this.positionSec = clampPosition(positionSec, this.durationSec);
    }
    this.pauseIntent = false;
    this.phase = 'playing';
    this.paused = false;
    this.buffering = false;
    this.ended = false;
    this.error = null;
    this.commit();
    if (!reporter.isStarted) {
      void reporter.reportStarted(this.positionSec);
    } else {
      void reporter.reportProgress('Unpause', { positionSec: this.positionSec });
    }
    return true;
  }

  /**
   * Records media pause (`pause` event) and reports `Pause` once started.
   */
  onMediaPaused(positionSec?: number, generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    const reporter = this.reporter;
    if (!reporter || reporter.isStopped) return false;
    if (positionSec !== undefined && Number.isFinite(positionSec)) {
      this.positionSec = clampPosition(positionSec, this.durationSec);
    }
    this.pauseIntent = true;
    this.phase = 'paused';
    this.paused = true;
    this.buffering = false;
    this.commit();
    if (reporter.isStarted) {
      void reporter.reportProgress('Pause', { positionSec: this.positionSec });
    }
    return true;
  }

  /**
   * Records media stalling/waiting (`waiting` event).
   */
  onMediaBuffering(generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    if (
      this.phase === 'negotiating' ||
      this.phase === 'recovering_native' ||
      this.phase === 'ended' ||
      this.phase === 'error'
    ) {
      return false;
    }
    this.phase = 'buffering';
    this.buffering = true;
    this.commit();
    return true;
  }

  /**
   * Updates current playback position, checks 4s heartbeat throttling, and
   * advances IntroCreditsController (firing onAutoSkip/onAutoNext when triggered).
   */
  onTimeUpdate(
    positionSec: number,
    deltaSec = 0,
    generation?: number,
  ): IntroCreditsTickResult | null {
    if (!this.isActiveGeneration(generation)) return null;
    const reporter = this.reporter;
    if (!reporter || reporter.isStopped) return null;
    if (
      this.phase === 'negotiating' ||
      this.phase === 'opening' ||
      this.phase === 'recovering_native' ||
      this.phase === 'ended' ||
      this.phase === 'error'
    ) {
      return null;
    }

    const pos = clampPosition(positionSec, this.durationSec);
    this.positionSec = pos;
    reporter.updatePosition(pos);
    void reporter.maybeReportHeartbeat(pos);

    const media = this.readMediaSnapshot();
    const tick = this.introCredits.update(
      {
        position: pos,
        playing: this.phase === 'playing',
        paused: this.paused,
        seeking: false,
        buffering: this.buffering,
        error: false,
        ended: false,
        playbackRate: media.playbackRate,
      },
      deltaSec,
    );
    this.commit();

    if (tick.skipTo !== null) {
      this.deps.onAutoSkip?.(tick.skipTo);
    }
    if (tick.triggerAutoNext && this.item) {
      this.deps.onAutoNext?.(this.item);
    }
    return tick;
  }

  /**
   * Records a completed seek, updates IntroCreditsController (re-arming intro
   * auto-skip on backward seeks), and reports `Seek` progress when started.
   */
  onSeeked(positionSec: number, generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    const reporter = this.reporter;
    if (!reporter || reporter.isStopped) return false;

    const previous = this.positionSec;
    const pos = clampPosition(positionSec, this.durationSec);
    this.positionSec = pos;
    this.requestedPositionSec = pos;
    this.ended = false;
    this.introCredits.onSeek(pos, previous);
    reporter.updatePosition(pos);
    this.commit();

    if (reporter.isStarted) {
      void reporter.reportProgress('Seek', { positionSec: pos });
    }
    return true;
  }

  /**
   * Records playback end (`ended` event), stops the session reporter once, and
   * evaluates end-of-item auto-next.
   */
  onMediaEnded(positionSec?: number, generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    const reporter = this.reporter;
    if (!reporter || reporter.isStopped) return false;

    const finalPos =
      positionSec !== undefined && Number.isFinite(positionSec)
        ? Math.max(0, positionSec)
        : this.durationSec > 0
          ? this.durationSec
          : this.positionSec;
    this.positionSec = finalPos;
    this.phase = 'ended';
    this.paused = true;
    this.buffering = false;
    this.ended = true;
    this.error = null;

    const tick = this.introCredits.update(
      {
        position: finalPos,
        playing: false,
        paused: true,
        seeking: false,
        buffering: false,
        error: false,
        ended: true,
      },
      0,
    );
    this.commit();
    void reporter.stopNow(finalPos);

    if (tick.triggerAutoNext && this.item) {
      this.deps.onAutoNext?.(this.item);
    }
    return true;
  }

  /**
   * Transitions the engine into the `error` phase and optionally stops the
   * active session reporter.
   */
  onMediaError(
    error: PlaybackError,
    options: { readonly stopSession?: boolean; readonly generation?: number } = {},
  ): boolean {
    if (!this.isActiveGeneration(options.generation)) return false;
    this.phase = 'error';
    this.paused = true;
    this.buffering = false;
    this.error = { code: error.code, message: error.message };
    this.commit();
    if (options.stopSession !== false && this.reporter) {
      void this.reporter.stopNow(this.positionSec);
    }
    return true;
  }

  /**
   * Applies a stream selection patch (subtitle, audio, quality, or mediaSourceId).
   * Subtitle-only changes that SubtitleController plans as `in-place` switch
   * immediately without renegotiation; burn-in, manifest-bound, unavailable
   * subtitles, audio, or quality changes trigger full renegotiation.
   */
  async selectStreams(patch: PlaybackOptions): Promise<StreamSelectionResult> {
    if (this.disposed || !this.item) {
      return {
        action: 'noop',
        selection: { ...this.selection },
        generation: this.generation,
      };
    }

    const nextSelection: PlaybackOptions = { ...this.selection, ...patch };
    const definedKeys = (Object.keys(patch) as Array<keyof PlaybackOptions>).filter(
      (key) => patch[key] !== undefined,
    );
    const isSubtitleOnly =
      definedKeys.length === 1 && definedKeys[0] === 'subtitleStreamIndex';

    if (
      isSubtitleOnly &&
      this.session &&
      this.subtitleController &&
      this.reporter &&
      !this.reporter.isStopped &&
      this.phase !== 'error' &&
      this.phase !== 'negotiating'
    ) {
      const decision = this.subtitleController.planSwitch(
        this.selection.subtitleStreamIndex ?? -1,
        patch.subtitleStreamIndex,
      );
      if (decision.canSwitchInPlace) {
        this.selection = nextSelection;
        this.reporter.updateSelection(nextSelection);

        if (decision.reason === 'same-track') {
          this.commit();
          return {
            action: 'noop',
            selection: { ...this.selection },
            subtitleDecision: decision,
            activeSubtitle: decision.to,
            generation: this.generation,
          };
        }

        this.activeSubtitle = decision.to;
        this.commit();
        this.deps.onSubtitleTrackAttached?.(
          decision.to,
          this.session,
          this.generation,
        );
        if (
          this.reporter.isStarted &&
          this.phase !== 'opening' &&
          this.phase !== 'recovering_native'
        ) {
          void this.reporter.reportProgress('SubtitleTrackChange', {
            positionSec: this.positionSec,
          });
        }
        return {
          action: 'in-place-subtitle',
          selection: { ...this.selection },
          subtitleDecision: decision,
          activeSubtitle: decision.to,
          generation: this.generation,
        };
      }

      const resumeAt = this.reporter.isStarted
        ? this.positionSec
        : this.requestedPositionSec;
      await this.start(this.item, nextSelection, {
        positionSec: resumeAt,
        keepPaused: this.pauseIntent,
      });
      return {
        action: 'renegotiated',
        selection: { ...this.selection },
        subtitleDecision: decision,
        activeSubtitle: this.activeSubtitle,
        generation: this.generation,
      };
    }

    const resumeAt = this.reporter?.isStarted
      ? this.positionSec
      : this.requestedPositionSec;
    await this.start(this.item, nextSelection, {
      positionSec: resumeAt,
      keepPaused: this.pauseIntent,
    });
    return {
      action: 'renegotiated',
      selection: { ...this.selection },
      activeSubtitle: this.activeSubtitle,
      generation: this.generation,
    };
  }

  /**
   * Trips the session-scoped ASS circuit breaker on client WASM failure and
   * renegotiates playback once so the backend falls back to VTT or burn-in.
   */
  tripAssCircuitBreaker(generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    if (!this.subtitleController || !this.item) return false;
    const item = this.item;
    const selection = { ...this.selection };
    const resumeAt = this.reporter?.isStarted
      ? this.positionSec
      : this.requestedPositionSec;
    const keepPaused = this.pauseIntent;

    return this.subtitleController.tripAssCircuitBreaker(() => {
      this.activeSubtitle = NO_SUBTITLE;
      this.commit();
      void this.start(item, selection, {
        positionSec: resumeAt,
        keepPaused,
      });
    });
  }

  /**
   * Trips the session-scoped PGS circuit breaker on client decoder failure and
   * renegotiates playback once so the backend falls back to server burn-in.
   */
  tripPgsCircuitBreaker(generation?: number): boolean {
    if (!this.isActiveGeneration(generation)) return false;
    if (!this.subtitleController || !this.item) return false;
    const item = this.item;
    const selection = { ...this.selection };
    const resumeAt = this.reporter?.isStarted
      ? this.positionSec
      : this.requestedPositionSec;
    const keepPaused = this.pauseIntent;

    return this.subtitleController.tripPgsCircuitBreaker(() => {
      this.activeSubtitle = NO_SUBTITLE;
      this.commit();
      void this.start(item, selection, {
        positionSec: resumeAt,
        keepPaused,
      });
    });
  }

  updateIntroCreditsConfig(patch: Partial<IntroCreditsConfig>): IntroCreditsState {
    const state = this.introCredits.updateConfig(patch);
    this.commit();
    return state;
  }

  skipIntro(): number | null {
    const target = this.introCredits.skipIntro();
    if (target !== null) {
      this.commit();
    }
    return target;
  }

  cancelNext(): IntroCreditsState {
    const state = this.introCredits.cancelNext();
    this.commit();
    return state;
  }

  markNextTriggered(): boolean {
    const triggered = this.introCredits.markNextTriggered();
    if (triggered) {
      this.commit();
    }
    return triggered;
  }

  /**
   * Stops playback, cancels any in-flight negotiation, and retires the active
   * session reporter cleanly without disposing the engine instance.
   */
  async stop(options?: StopNowOptions): Promise<void> {
    this.generation += 1;
    this.negotiationController?.abort();
    this.negotiationController = null;
    const reporter = this.reporter;
    this.reporter = null;
    this.subtitleController = null;
    this.session = null;
    this.activeSubtitle = NO_SUBTITLE;
    this.paused = true;
    this.buffering = false;
    if (!this.disposed) {
      this.phase = 'idle';
      this.commit();
    }
    if (reporter) {
      await reporter.stopNow(this.positionSec, options);
    }
  }

  /**
   * Permanently disposes the engine: aborts any in-flight negotiation, retires
   * any active session at most once, and clears all subscribers.
   */
  dispose(options?: StopNowOptions): Promise<void> {
    if (this.disposePromise) {
      return this.disposePromise;
    }
    this.disposed = true;
    this.generation += 1;
    this.negotiationController?.abort();
    this.negotiationController = null;

    const reporter = this.reporter;
    this.reporter = null;
    this.subtitleController = null;
    this.session = null;
    this.activeSubtitle = NO_SUBTITLE;
    this.phase = 'idle';
    this.paused = true;
    this.buffering = false;
    this.commit();
    this.listeners.clear();

    this.disposePromise = reporter
      ? reporter.stopNow(this.positionSec, options)
      : Promise.resolve();
    return this.disposePromise;
  }

  private isActiveGeneration(generation?: number): boolean {
    if (this.disposed || !this.session) return false;
    if (generation !== undefined && generation !== this.generation) return false;
    return true;
  }

  private readMediaSnapshot(): ProgressMediaSnapshot {
    if (this.deps.readMediaSnapshot) {
      return this.deps.readMediaSnapshot();
    }
    return {
      positionSec: this.positionSec,
      isPaused: this.paused,
      isMuted: false,
      volume: 0.8,
      playbackRate: 1,
      canSeek: true,
    };
  }

  private buildSnapshot(): PlaybackEngineSnapshot {
    return {
      phase: this.phase,
      generation: this.generation,
      item: this.item,
      session: this.session,
      selection: { ...this.selection },
      positionSec: this.positionSec,
      requestedPositionSec: this.requestedPositionSec,
      durationSec: this.durationSec,
      paused: this.paused,
      pauseIntent: this.pauseIntent,
      buffering: this.buffering,
      ended: this.ended,
      error: this.error,
      activeSubtitle: this.activeSubtitle,
      introCredits: this.introCredits.getState(),
      disposed: this.disposed,
    };
  }

  private commit(): void {
    this.snapshot = this.buildSnapshot();
    for (const listener of this.listeners) {
      listener();
    }
  }
}
