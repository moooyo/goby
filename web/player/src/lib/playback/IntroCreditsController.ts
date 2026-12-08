// Framework-agnostic controller for intro skip and playing-time-only credits countdown.

export const DEFAULT_CREDITS_COUNTDOWN_SECONDS = 10;
export const DEFAULT_FALLBACK_NEXT_WINDOW_SECONDS = 15;

export interface TimeInterval {
  readonly from: number;
  readonly to: number;
}

export interface IntroCreditsConfig {
  readonly itemId: string;
  readonly sourceId: string;
  readonly duration: number;
  readonly intro: TimeInterval | null;
  /**
   * Credits intervals in seconds.
   * - `null`: no credits metadata available (falls back to end-of-video window).
   * - `[]`: source explicitly has no credits intervals.
   */
  readonly credits: readonly TimeInterval[] | null;
  readonly hasNextEpisode: boolean;
  readonly autoSkip: boolean;
  readonly autoNext: boolean;
  readonly countdownSeconds: number;
  readonly fallbackNextWindowSeconds: number;
}

export interface PlaybackSample {
  readonly position: number;
  readonly playing: boolean;
  readonly paused: boolean;
  readonly seeking: boolean;
  readonly buffering: boolean;
  readonly error?: boolean;
  readonly ended?: boolean;
  readonly playbackRate?: number;
}

export interface IntroCreditsState {
  readonly inIntro: boolean;
  readonly intro: TimeInterval | null;
  readonly introProgress: number;
  readonly introSkipped: boolean;
  readonly inCredits: boolean;
  readonly activeCredits: TimeInterval | null;
  readonly creditsIntervalKey: string;
  readonly creditsRemaining: number;
  readonly showNext: boolean;
  readonly nextCountdown: number;
  readonly nextProgress: number;
  readonly nextCancelled: boolean;
  readonly nextTriggered: boolean;
}

export interface IntroCreditsTickResult {
  readonly state: IntroCreditsState;
  /** Non-null on the exact transition where auto-skip should seek to intro.to. */
  readonly skipTo: number | null;
  /** True on the exact transition where auto-next should advance to the next episode. */
  readonly triggerAutoNext: boolean;
}

function clamp(value: number, min: number, max: number): number {
  if (!Number.isFinite(value)) return min;
  return Math.max(min, Math.min(max, value));
}

function validInterval(interval: TimeInterval | null | undefined): TimeInterval | null {
  if (!interval) return null;
  if (!Number.isFinite(interval.from) || !Number.isFinite(interval.to)) return null;
  if (interval.from < 0 || interval.to <= interval.from) return null;
  return { from: interval.from, to: interval.to };
}

function normalizeConfig(
  base: IntroCreditsConfig,
  patch?: Partial<IntroCreditsConfig>,
): IntroCreditsConfig {
  const merged = patch ? { ...base, ...patch } : base;
  const countdownSeconds =
    Number.isFinite(merged.countdownSeconds) && merged.countdownSeconds > 0
      ? merged.countdownSeconds
      : DEFAULT_CREDITS_COUNTDOWN_SECONDS;
  const fallbackNextWindowSeconds =
    Number.isFinite(merged.fallbackNextWindowSeconds) && merged.fallbackNextWindowSeconds > 0
      ? merged.fallbackNextWindowSeconds
      : DEFAULT_FALLBACK_NEXT_WINDOW_SECONDS;
  const duration =
    Number.isFinite(merged.duration) && merged.duration > 0 ? merged.duration : 0;
  return {
    itemId: merged.itemId,
    sourceId: merged.sourceId,
    duration,
    intro: validInterval(merged.intro),
    credits: merged.credits === null ? null : merged.credits.map((interval) => ({ from: interval.from, to: interval.to })),
    hasNextEpisode: Boolean(merged.hasNextEpisode),
    autoSkip: Boolean(merged.autoSkip),
    autoNext: Boolean(merged.autoNext),
    countdownSeconds,
    fallbackNextWindowSeconds,
  };
}

const DEFAULT_CONFIG: IntroCreditsConfig = {
  itemId: '',
  sourceId: '',
  duration: 0,
  intro: null,
  credits: null,
  hasNextEpisode: false,
  autoSkip: false,
  autoNext: false,
  countdownSeconds: DEFAULT_CREDITS_COUNTDOWN_SECONDS,
  fallbackNextWindowSeconds: DEFAULT_FALLBACK_NEXT_WINDOW_SECONDS,
};

/**
 * Pure state machine extracted from PlayerPage.tsx for intro window detection,
 * once-per-interval auto-skip (resetting on backward seek), and playing-time-only
 * credits countdown with auto-next trigger & cancel.
 */
export class IntroCreditsController {
  private config: IntroCreditsConfig;
  private introSkipped = false;
  private nextCancelled = false;
  private nextTriggered = false;
  private creditsIntervalKey = '';
  private creditsRemaining: number;
  private lastPosition = 0;
  private lastEnded = false;
  private lastPlaybackRate = 1;

  constructor(config?: Partial<IntroCreditsConfig>) {
    this.config = normalizeConfig(DEFAULT_CONFIG, config);
    this.creditsRemaining = this.config.countdownSeconds;
  }

  /**
   * Resets all per-item state and applies optional configuration.
   */
  reset(config?: Partial<IntroCreditsConfig>): IntroCreditsState {
    this.config = normalizeConfig(DEFAULT_CONFIG, config);
    this.introSkipped = false;
    this.nextCancelled = false;
    this.nextTriggered = false;
    this.creditsIntervalKey = '';
    this.creditsRemaining = this.config.countdownSeconds;
    this.lastPosition = 0;
    this.lastEnded = false;
    this.lastPlaybackRate = 1;
    return this.getState();
  }

  /**
   * Updates configuration (preferences, source metadata, episode availability).
   * If itemId changes, resets all per-item state cleanly.
   */
  updateConfig(patch: Partial<IntroCreditsConfig>): IntroCreditsState {
    if (patch.itemId !== undefined && patch.itemId !== this.config.itemId) {
      return this.reset({ ...this.config, ...patch });
    }
    const prevCountdown = this.config.countdownSeconds;
    this.config = normalizeConfig(this.config, patch);
    if (this.creditsIntervalKey === '' || this.config.countdownSeconds !== prevCountdown) {
      this.creditsRemaining = Math.min(this.creditsRemaining, this.config.countdownSeconds);
      if (this.creditsIntervalKey === '') {
        this.creditsRemaining = this.config.countdownSeconds;
      }
    }
    this.syncCreditsInterval(this.lastPosition, this.lastEnded);
    return this.getState();
  }

  /**
   * Notifies the controller of a seek. Backward seeks re-arm intro auto-skip
   * and re-evaluate active credits interval membership.
   */
  onSeek(targetPosition: number, previousPosition?: number): IntroCreditsState {
    const target = Number.isFinite(targetPosition) ? Math.max(0, targetPosition) : 0;
    const prev =
      previousPosition !== undefined && Number.isFinite(previousPosition)
        ? Math.max(0, previousPosition)
        : this.lastPosition;

    if (target < prev) {
      this.introSkipped = false;
    }
    this.lastPosition = target;
    this.lastEnded = false;
    this.syncCreditsInterval(target, false);
    return this.getState();
  }

  /**
   * Manually triggers skipping the intro and marks the current intro interval
   * as skipped. Returns the target position (intro.to) or null if no intro exists.
   */
  skipIntro(): number | null {
    const intro = this.config.intro;
    if (!intro) return null;
    this.introSkipped = true;
    return intro.to;
  }

  /**
   * Cancels the upcoming episode prompt and suppresses auto-next for this item.
   */
  cancelNext(): IntroCreditsState {
    this.nextCancelled = true;
    return this.getState();
  }

  /**
   * Manually marks next-episode transition as started so auto-next will not
   * double-fire. Returns false if already triggered or no next episode exists.
   */
  markNextTriggered(): boolean {
    if (this.nextTriggered || !this.config.hasNextEpisode) {
      return false;
    }
    this.nextTriggered = true;
    return true;
  }

  /**
   * Advances state given the latest playback sample and elapsed wall-clock delta
   * (in seconds). Credits countdown only advances while actively playing (never
   * while paused, seeking, buffering, errored, or ended).
   */
  update(sample: PlaybackSample, deltaSeconds = 0): IntroCreditsTickResult {
    const position = Number.isFinite(sample.position)
      ? Math.max(0, sample.position)
      : this.lastPosition;
    const ended = Boolean(sample.ended);
    const error = Boolean(sample.error);
    const playbackRate =
      sample.playbackRate !== undefined &&
      Number.isFinite(sample.playbackRate) &&
      sample.playbackRate > 0
        ? sample.playbackRate
        : 1;
    const elapsed =
      Number.isFinite(deltaSeconds) && deltaSeconds > 0 ? deltaSeconds : 0;

    this.lastPosition = position;
    this.lastEnded = ended;
    this.lastPlaybackRate = playbackRate;

    const canPlay =
      sample.playing &&
      !sample.paused &&
      !sample.seeking &&
      !sample.buffering &&
      !error &&
      !ended;

    // 1. Intro detection & once-per-interval auto-skip
    let skipTo: number | null = null;
    const intro = this.config.intro;
    const inIntro = Boolean(intro && position >= intro.from && position < intro.to);
    if (this.config.autoSkip && canPlay && intro && inIntro && !this.introSkipped) {
      this.introSkipped = true;
      skipTo = intro.to;
    }

    // 2. Credits interval membership & playing-time-only countdown
    const activeCredits = this.syncCreditsInterval(position, ended);
    if (
      activeCredits !== null &&
      this.config.hasNextEpisode &&
      !this.nextCancelled &&
      !this.nextTriggered &&
      this.config.autoNext &&
      canPlay &&
      position >= activeCredits.from &&
      position < activeCredits.to
    ) {
      this.creditsRemaining = Math.max(0, this.creditsRemaining - elapsed);
    }

    // 3. Auto-next trigger (credits countdown expiry OR playback ended)
    let triggerAutoNext = false;
    const creditsExpired =
      activeCredits !== null &&
      this.creditsRemaining <= 0 &&
      canPlay &&
      position >= activeCredits.from &&
      position < activeCredits.to;
    const endedTrigger = ended && !error;

    if (
      (creditsExpired || endedTrigger) &&
      this.config.autoNext &&
      this.config.hasNextEpisode &&
      !this.nextCancelled &&
      !this.nextTriggered
    ) {
      this.nextTriggered = true;
      triggerAutoNext = true;
    }

    return {
      state: this.buildState(position, ended, playbackRate, activeCredits),
      skipTo,
      triggerAutoNext,
    };
  }

  getState(): IntroCreditsState {
    const activeCredits = this.findCreditsAt(this.lastPosition, this.lastEnded);
    return this.buildState(
      this.lastPosition,
      this.lastEnded,
      this.lastPlaybackRate,
      activeCredits,
    );
  }

  private findCreditsAt(position: number, ended: boolean): TimeInterval | null {
    const credits = this.config.credits;
    if (!credits || credits.length === 0) return null;
    for (const interval of credits) {
      if (
        position >= interval.from &&
        (position < interval.to ||
          (ended &&
            this.config.duration > 0 &&
            interval.to === this.config.duration &&
            position === this.config.duration))
      ) {
        return interval;
      }
    }
    return null;
  }

  private syncCreditsInterval(position: number, ended: boolean): TimeInterval | null {
    const active = this.findCreditsAt(position, ended);
    const key = active
      ? `${this.config.itemId}:${this.config.sourceId}:${active.from}:${active.to}`
      : '';
    if (key !== this.creditsIntervalKey) {
      this.creditsIntervalKey = key;
      this.creditsRemaining = this.config.countdownSeconds;
    }
    return active;
  }

  private buildState(
    position: number,
    _ended: boolean,
    playbackRate: number,
    activeCredits: TimeInterval | null,
  ): IntroCreditsState {
    const intro = this.config.intro;
    const inIntro = Boolean(intro && position >= intro.from && position < intro.to);
    const introProgress =
      inIntro && intro
        ? clamp((position - intro.from) / (intro.to - intro.from), 0, 1)
        : 0;

    const inCredits = activeCredits !== null;
    const duration = this.config.duration;
    const remaining = Math.max(0, duration - position);
    const fallbackWindow = this.config.fallbackNextWindowSeconds;
    const useFallback = this.config.credits === null;

    const showNext = Boolean(
      this.config.hasNextEpisode &&
        !this.nextCancelled &&
        duration > 0 &&
        (useFallback ? remaining < fallbackWindow : inCredits),
    );
    const nextCountdown = useFallback
      ? remaining / playbackRate
      : this.creditsRemaining;
    const nextProgress = useFallback
      ? clamp(1 - remaining / fallbackWindow, 0, 1)
      : clamp(1 - this.creditsRemaining / this.config.countdownSeconds, 0, 1);

    return {
      inIntro,
      intro,
      introProgress,
      introSkipped: this.introSkipped,
      inCredits,
      activeCredits,
      creditsIntervalKey: this.creditsIntervalKey,
      creditsRemaining: this.creditsRemaining,
      showNext,
      nextCountdown,
      nextProgress,
      nextCancelled: this.nextCancelled,
      nextTriggered: this.nextTriggered,
    };
  }
}
