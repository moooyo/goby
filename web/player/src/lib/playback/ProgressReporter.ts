// Framework-agnostic, serialized playback lifecycle & progress reporter.

import type {
  AuthSession,
  PlaybackEvent,
  PlaybackOptions,
  PlaybackSession,
} from '../../types.ts';

export const TICKS_PER_SECOND = 10_000_000;
export const DEFAULT_HEARTBEAT_INTERVAL_MS = 4_000;

export type ProgressEventType = 'Started' | 'Progress' | 'Stopped';

export type ProgressEventName =
  | 'TimeUpdate'
  | 'Pause'
  | 'Unpause'
  | 'Seek'
  | 'SubtitleTrackChange'
  | 'AudioTrackChange'
  | 'VolumeChange'
  | 'PlaybackRateChange'
  | string;

export interface ProgressApi {
  matchesSession(owner: AuthSession): boolean;
  reportPlayback(event: ProgressEventType, payload: PlaybackEvent): Promise<void>;
  stopActiveEncoding(playSessionId: string): Promise<void>;
  trackPlaybackRetirement(
    itemId: string,
    owner: AuthSession,
    done: Promise<void>,
  ): void;
}

export interface ProgressMediaSnapshot {
  readonly positionSec?: number;
  readonly isPaused: boolean;
  readonly isMuted: boolean;
  readonly volume: number;
  readonly playbackRate: number;
  readonly canSeek?: boolean;
}

export interface ProgressSessionContext {
  readonly itemId: string;
  readonly session: PlaybackSession;
  readonly owner: AuthSession;
  readonly selection: PlaybackOptions;
  readonly generation?: number;
  readonly initialPositionSec?: number;
}

export interface ProgressReporterOptions {
  readonly api: ProgressApi;
  readonly readMediaSnapshot: () => ProgressMediaSnapshot;
  readonly heartbeatIntervalMs?: number;
  readonly autoHeartbeat?: boolean;
  readonly now?: () => number;
  readonly onReportError?: (error: unknown) => void;
  readonly onReportRecovered?: () => void;
}

export interface ReportProgressOptions {
  readonly positionSec?: number;
  readonly immediate?: boolean;
}

export interface StopNowOptions {
  readonly immediate?: boolean;
  readonly beforeStop?: () => void;
}

function clampPosition(value: number): number {
  if (!Number.isFinite(value)) return 0;
  return Math.max(0, value);
}

function clampVolumeLevel(volume: number): number {
  if (!Number.isFinite(volume)) return 80;
  return Math.round(Math.max(0, Math.min(1, volume)) * 100);
}

/**
 * Serializes playback lifecycle reporting (`Started` -> throttled `Progress` ->
 * `Stopped` + `ActiveEncodings` delete) for a single playback session generation.
 */
export class ProgressReporter {
  private readonly context: ProgressSessionContext;
  private readonly api: ProgressApi;
  private readonly readMediaSnapshot: () => ProgressMediaSnapshot;
  private readonly heartbeatIntervalMs: number;
  private readonly autoHeartbeat: boolean;
  private readonly now: () => number;
  private readonly onReportError?: (error: unknown) => void;
  private readonly onReportRecovered?: () => void;

  private readonly generation: number;
  private selection: PlaybackOptions;
  private positionSec: number;
  private started = false;
  private stopped = false;
  private queue: Promise<void> = Promise.resolve();
  private lastHeartbeatAt: number | null = null;
  private reportFailure = false;
  private heartbeatTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(
    context: ProgressSessionContext,
    options: ProgressReporterOptions,
  ) {
    this.context = context;
    this.api = options.api;
    this.readMediaSnapshot = options.readMediaSnapshot;
    this.heartbeatIntervalMs =
      options.heartbeatIntervalMs !== undefined &&
      Number.isFinite(options.heartbeatIntervalMs) &&
      options.heartbeatIntervalMs > 0
        ? options.heartbeatIntervalMs
        : DEFAULT_HEARTBEAT_INTERVAL_MS;
    this.autoHeartbeat = Boolean(options.autoHeartbeat);
    this.now = options.now ?? (() => Date.now());
    this.onReportError = options.onReportError;
    this.onReportRecovered = options.onReportRecovered;
    this.generation = context.generation ?? 1;
    this.selection = { ...context.selection };
    this.positionSec = clampPosition(context.initialPositionSec ?? 0);
  }

  get isStarted(): boolean {
    return this.started;
  }

  get isStopped(): boolean {
    return this.stopped;
  }

  get position(): number {
    return this.positionSec;
  }

  get currentGeneration(): number {
    return this.generation;
  }

  get currentSelection(): PlaybackOptions {
    return { ...this.selection };
  }

  get pendingQueue(): Promise<void> {
    return this.queue;
  }

  updatePosition(positionSec: number): void {
    if (!Number.isFinite(positionSec)) return;
    this.positionSec = Math.max(0, positionSec);
  }

  updateSelection(selection: PlaybackOptions): void {
    this.selection = { ...selection };
  }

  /**
   * Appends an async task to the per-session serialized queue so playback
   * lifecycle requests never reorder or race even across failures.
   */
  enqueue(task: () => Promise<void>): Promise<void> {
    this.queue = this.queue.then(task, task);
    return this.queue;
  }

  /**
   * Reports `Started` at most once for this session generation.
   */
  reportStarted(positionSec?: number): Promise<void> {
    if (this.started || this.stopped) {
      return Promise.resolve();
    }
    if (positionSec !== undefined && Number.isFinite(positionSec)) {
      this.positionSec = Math.max(0, positionSec);
    }
    this.started = true;
    this.lastHeartbeatAt = this.now();
    if (this.autoHeartbeat) {
      this.startHeartbeat();
    }
    return this.dispatch('Started', false);
  }

  /**
   * Reports a `Progress` event (with optional Emby EventName such as Pause,
   * Unpause, Seek, SubtitleTrackChange, or TimeUpdate). Ignored before
   * `Started` or after `Stopped`.
   */
  reportProgress(
    eventName?: ProgressEventName,
    options: ReportProgressOptions = {},
  ): Promise<void> {
    if (!this.started || this.stopped) {
      return Promise.resolve();
    }
    if (options.positionSec !== undefined && Number.isFinite(options.positionSec)) {
      this.positionSec = Math.max(0, options.positionSec);
    }
    if (eventName === 'TimeUpdate') {
      this.lastHeartbeatAt = this.now();
    }
    return this.dispatch('Progress', Boolean(options.immediate), eventName);
  }

  /**
   * Sends a `TimeUpdate` progress heartbeat if playback is active (started,
   * not stopped, not paused) and at least `heartbeatIntervalMs` (4s default)
   * has elapsed since `Started` or the previous heartbeat.
   */
  maybeReportHeartbeat(positionSec?: number): Promise<void> {
    if (!this.started || this.stopped) {
      return Promise.resolve();
    }
    const snapshot = this.readMediaSnapshot();
    if (snapshot.isPaused) {
      return Promise.resolve();
    }
    const now = this.now();
    if (
      this.lastHeartbeatAt !== null &&
      now - this.lastHeartbeatAt < this.heartbeatIntervalMs
    ) {
      return Promise.resolve();
    }
    if (positionSec !== undefined && Number.isFinite(positionSec)) {
      this.positionSec = Math.max(0, positionSec);
    } else if (
      snapshot.positionSec !== undefined &&
      Number.isFinite(snapshot.positionSec)
    ) {
      this.positionSec = Math.max(0, snapshot.positionSec);
    }
    this.lastHeartbeatAt = now;
    return this.dispatch('Progress', false, 'TimeUpdate');
  }

  /**
   * Starts the periodic 4s heartbeat timer while this session is active.
   */
  startHeartbeat(): void {
    if (this.stopped || this.heartbeatTimer !== null) return;
    this.scheduleNextHeartbeat(this.heartbeatIntervalMs);
  }

  /**
   * Stops any active periodic heartbeat timer.
   */
  stopHeartbeat(): void {
    if (this.heartbeatTimer !== null) {
      clearTimeout(this.heartbeatTimer);
      this.heartbeatTimer = null;
    }
  }

  /**
   * Idempotently stops the playback session: runs `beforeStop` synchronously,
   * sends `Stopped`, then deletes `ActiveEncodings`, and registers the
   * retirement promise via `ProgressApi.trackPlaybackRetirement`.
   */
  stopNow(positionSec?: number, options: StopNowOptions = {}): Promise<void> {
    if (this.stopped) {
      return this.queue;
    }
    this.stopped = true;
    this.stopHeartbeat();
    if (positionSec !== undefined && Number.isFinite(positionSec)) {
      this.positionSec = Math.max(0, positionSec);
    }
    options.beforeStop?.();

    const stopReport = this.dispatch('Stopped', Boolean(options.immediate));
    this.queue = stopReport.then(async () => {
      if (!this.api.matchesSession(this.context.owner)) return;
      try {
        await this.api.stopActiveEncoding(
          this.context.session.info.PlaySessionId,
        );
      } catch {
        // The backend also expires abandoned encodings; isolate transport errors.
      }
    });
    this.api.trackPlaybackRetirement(
      this.context.itemId,
      this.context.owner,
      this.queue,
    );
    return this.queue;
  }

  private scheduleNextHeartbeat(delayMs: number): void {
    if (this.stopped) return;
    const boundedDelay = Math.max(1, Math.round(delayMs));
    this.heartbeatTimer = setTimeout(() => {
      this.heartbeatTimer = null;
      if (this.stopped) return;
      if (this.started) {
        const snapshot = this.readMediaSnapshot();
        if (!snapshot.isPaused) {
          const now = this.now();
          const elapsed =
            this.lastHeartbeatAt === null
              ? this.heartbeatIntervalMs
              : now - this.lastHeartbeatAt;
          if (elapsed < this.heartbeatIntervalMs) {
            this.scheduleNextHeartbeat(this.heartbeatIntervalMs - elapsed);
            return;
          }
          if (
            snapshot.positionSec !== undefined &&
            Number.isFinite(snapshot.positionSec)
          ) {
            this.positionSec = Math.max(0, snapshot.positionSec);
          }
          this.lastHeartbeatAt = now;
          void this.dispatch('Progress', false, 'TimeUpdate');
        }
      }
      this.scheduleNextHeartbeat(this.heartbeatIntervalMs);
    }, boundedDelay);
  }

  private buildPayload(eventName?: ProgressEventName): PlaybackEvent {
    const snapshot = this.readMediaSnapshot();
    const playbackRate =
      Number.isFinite(snapshot.playbackRate) && snapshot.playbackRate > 0
        ? snapshot.playbackRate
        : 1;
    return {
      ItemId: this.context.itemId,
      MediaSourceId: this.context.session.source.Id,
      PlaySessionId: this.context.session.info.PlaySessionId,
      PositionTicks: this.started
        ? Math.round(Math.max(0, this.positionSec) * TICKS_PER_SECOND)
        : undefined,
      IsPaused: snapshot.isPaused,
      PlayMethod: this.context.session.method,
      AudioStreamIndex: this.selection.audioStreamIndex,
      SubtitleStreamIndex: this.selection.subtitleStreamIndex,
      CanSeek: snapshot.canSeek ?? true,
      IsMuted: snapshot.isMuted,
      VolumeLevel: clampVolumeLevel(snapshot.volume),
      PlaybackRate: playbackRate,
      ...(eventName ? { EventName: eventName } : {}),
    };
  }

  private dispatch(
    event: ProgressEventType,
    immediate: boolean,
    eventName?: ProgressEventName,
  ): Promise<void> {
    const payload = this.buildPayload(eventName);
    const send = async (): Promise<void> => {
      if (!this.api.matchesSession(this.context.owner)) return;
      try {
        await this.api.reportPlayback(event, payload);
        if (this.reportFailure) {
          this.reportFailure = false;
          this.onReportRecovered?.();
        }
      } catch (error) {
        if (!this.api.matchesSession(this.context.owner)) return;
        if (!this.reportFailure) {
          this.reportFailure = true;
          this.onReportError?.(error);
        }
      }
    };
    if (immediate) {
      return send();
    }
    return this.enqueue(send);
  }
}
