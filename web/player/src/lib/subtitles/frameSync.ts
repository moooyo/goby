// Unified frame-accurate video presentation clock for client-side subtitle renderers.
// Drives rendering via HTMLVideoElement.requestVideoFrameCallback (exact presented
// frame PTS via metadata.mediaTime) with automatic requestAnimationFrame fallback
// and immediate repaint hooks for paused seeks, metadata, and layout resizes.

export interface VideoFrameMetadataLike {
  readonly mediaTime?: number;
  readonly expectedDisplayTime?: number;
  readonly width?: number;
  readonly height?: number;
}

export type VideoElementWithFrameCallback = HTMLVideoElement & {
  requestVideoFrameCallback?: (
    callback: (now: DOMHighResTimeStamp, metadata: VideoFrameMetadataLike) => void,
  ) => number;
  cancelVideoFrameCallback?: (handle: number) => void;
};

export interface VideoFrameSyncEvent {
  /** Exact presented frame PTS in seconds when rVFC is active, otherwise video.currentTime. */
  readonly mediaTimeSec: number;
  /** True when mediaTimeSec came from requestVideoFrameCallback metadata.mediaTime. */
  readonly frameAccurate: boolean;
  /** True when container/video layout geometry may have changed. */
  readonly layoutChanged: boolean;
  /** True when callers/events require bypassing steady-state deduplication. */
  readonly force: boolean;
  /** Optional decoded video frame width from rVFC metadata. */
  readonly frameWidth?: number;
  /** Optional decoded video frame height from rVFC metadata. */
  readonly frameHeight?: number;
  /** Optional expected display timestamp from rVFC metadata. */
  readonly expectedDisplayTime?: number;
}

export interface VideoFrameSyncImmediateOptions {
  readonly force?: boolean;
  readonly layoutChanged?: boolean;
  readonly mediaTimeSec?: number;
}

export interface VideoFrameSyncOptions {
  readonly video: HTMLVideoElement;
  readonly onFrame: (event: VideoFrameSyncEvent) => void;
  /** Optional DOM elements to observe via ResizeObserver (video is observed automatically if provided here or via observeVideo). */
  readonly observeElements?: ReadonlyArray<Element | null | undefined>;
  /** Whether to attach a window resize listener (default: true). */
  readonly listenWindowResize?: boolean;
}

export type VideoFrameSyncMode = 'rvfc' | 'raf' | 'idle';

/**
 * Coordinates frame-accurate subtitle synchronization against an HTMLVideoElement.
 *
 * - During playback, prefers `requestVideoFrameCallback` to lock subtitle updates to
 *   each presented video frame's `metadata.mediaTime` (avoiding `currentTime` polling jitter).
 * - Falls back cleanly to `requestAnimationFrame` + `video.currentTime` when rVFC is absent.
 * - Immediately snaps paused scrubs on `seeked` and `timeupdate` (while paused), and
 *   refreshes geometry on `loadedmetadata`, `resize`, and `ResizeObserver` events.
 * - Deduplicates repeated steady-state ticks with identical `(mediaTimeSec, videoWidth, videoHeight)`.
 */
export class VideoFrameSync {
  private readonly video: VideoElementWithFrameCallback;
  private readonly onFrame: (event: VideoFrameSyncEvent) => void;
  private readonly observeElements: readonly Element[];
  private readonly listenWindowResize: boolean;

  private running = false;
  private rvfcId: number | null = null;
  private rafId: number | null = null;
  private resizeObserver: ResizeObserver | null = null;

  private hasEmitted = false;
  private lastEmittedTimeSec = Number.NaN;
  private lastEmittedVideoW = -1;
  private lastEmittedVideoH = -1;

  constructor(options: VideoFrameSyncOptions) {
    this.video = options.video as VideoElementWithFrameCallback;
    this.onFrame = options.onFrame;
    this.listenWindowResize = options.listenWindowResize ?? true;

    const unique: Element[] = [];
    if (options.observeElements) {
      for (const el of options.observeElements) {
        if (el && !unique.includes(el)) {
          unique.push(el);
        }
      }
    }
    this.observeElements = unique;
  }

  /** True when the underlying video element exposes `requestVideoFrameCallback`. */
  get supportsVideoFrameCallback(): boolean {
    return typeof this.video.requestVideoFrameCallback === 'function';
  }

  /** Active frame loop mode while running. */
  get mode(): VideoFrameSyncMode {
    if (this.rvfcId !== null) return 'rvfc';
    if (this.rafId !== null) return 'raf';
    return 'idle';
  }

  /** True while event listeners and frame scheduling are active. */
  get isRunning(): boolean {
    return this.running;
  }

  /**
   * Attaches media/layout listeners and starts the frame loop immediately if the
   * video is already playing. Safe to call multiple times (idempotent).
   */
  start(): void {
    if (this.running) return;
    this.running = true;
    this.attachListeners();
    if (!this.video.paused && !this.video.ended) {
      this.startLoop();
    }
  }

  /**
   * Cancels any scheduled rVFC/rAF callback and detaches all media and layout
   * observers. Safe to call multiple times (idempotent).
   */
  stop(): void {
    if (!this.running) return;
    this.running = false;
    this.stopLoop();
    this.detachListeners();
    this.hasEmitted = false;
    this.lastEmittedTimeSec = Number.NaN;
    this.lastEmittedVideoW = -1;
    this.lastEmittedVideoH = -1;
  }

  /**
   * Triggers an immediate synchronous render pass (e.g. after offset change,
   * videoFit change, newly decoded chunk, or WebGL context recovery).
   */
  requestImmediateRender(options: VideoFrameSyncImmediateOptions = {}): void {
    const force = options.force ?? true;
    const layoutChanged = options.layoutChanged ?? false;
    const mediaTimeSec =
      options.mediaTimeSec !== undefined && Number.isFinite(options.mediaTimeSec)
        ? options.mediaTimeSec
        : this.safeCurrentTime();
    this.emit({
      mediaTimeSec,
      frameAccurate: false,
      layoutChanged,
      force,
    });
  }

  private safeCurrentTime(): number {
    const t = this.video.currentTime;
    return typeof t === 'number' && Number.isFinite(t) ? t : 0;
  }

  private emit(event: VideoFrameSyncEvent): void {
    const videoW = this.video.videoWidth || 0;
    const videoH = this.video.videoHeight || 0;

    if (
      !event.force &&
      !event.layoutChanged &&
      this.hasEmitted &&
      event.mediaTimeSec === this.lastEmittedTimeSec &&
      videoW === this.lastEmittedVideoW &&
      videoH === this.lastEmittedVideoH
    ) {
      return;
    }

    this.hasEmitted = true;
    this.lastEmittedTimeSec = event.mediaTimeSec;
    this.lastEmittedVideoW = videoW;
    this.lastEmittedVideoH = videoH;
    this.onFrame(event);
  }

  private readonly onPlay = (): void => {
    if (!this.running) return;
    this.emit({
      mediaTimeSec: this.safeCurrentTime(),
      frameAccurate: false,
      layoutChanged: false,
      force: false,
    });
    this.startLoop();
  };

  private readonly onPauseOrEnded = (): void => {
    if (!this.running) return;
    this.stopLoop();
    this.emit({
      mediaTimeSec: this.safeCurrentTime(),
      frameAccurate: false,
      layoutChanged: false,
      force: false,
    });
  };

  private readonly onSeeked = (): void => {
    if (!this.running) return;
    this.emit({
      mediaTimeSec: this.safeCurrentTime(),
      frameAccurate: false,
      layoutChanged: false,
      force: true,
    });
    // When paused on browsers with rVFC, arm a one-shot callback so once the
    // decoder presents the seeked frame we snap to its exact metadata.mediaTime.
    if (
      this.video.paused &&
      this.rvfcId === null &&
      typeof this.video.requestVideoFrameCallback === 'function'
    ) {
      this.rvfcId = this.video.requestVideoFrameCallback(this.handleVideoFrame);
    }
  };

  private readonly onTimeUpdate = (): void => {
    if (!this.running) return;
    // While playing with an active rVFC loop, skip coarse timeupdate polls so
    // video.currentTime jitter does not fight exact presented-frame mediaTime.
    if (this.rvfcId !== null && !this.video.paused && !this.video.ended) {
      return;
    }
    this.emit({
      mediaTimeSec: this.safeCurrentTime(),
      frameAccurate: false,
      layoutChanged: false,
      force: false,
    });
  };

  private readonly onLayoutChange = (): void => {
    if (!this.running) return;
    this.emit({
      mediaTimeSec: this.safeCurrentTime(),
      frameAccurate: false,
      layoutChanged: true,
      force: true,
    });
  };

  private readonly handleVideoFrame = (
    _now: DOMHighResTimeStamp,
    metadata: VideoFrameMetadataLike,
  ): void => {
    this.rvfcId = null;
    if (!this.running) return;

    const hasMediaTime =
      typeof metadata?.mediaTime === 'number' && Number.isFinite(metadata.mediaTime);
    const mediaTimeSec = hasMediaTime ? metadata.mediaTime! : this.safeCurrentTime();

    this.emit({
      mediaTimeSec,
      frameAccurate: hasMediaTime,
      layoutChanged: false,
      force: false,
      frameWidth:
        typeof metadata?.width === 'number' && metadata.width > 0 ? metadata.width : undefined,
      frameHeight:
        typeof metadata?.height === 'number' && metadata.height > 0 ? metadata.height : undefined,
      expectedDisplayTime:
        typeof metadata?.expectedDisplayTime === 'number'
          ? metadata.expectedDisplayTime
          : undefined,
    });

    if (
      this.running &&
      !this.video.paused &&
      !this.video.ended &&
      typeof this.video.requestVideoFrameCallback === 'function'
    ) {
      this.rvfcId = this.video.requestVideoFrameCallback(this.handleVideoFrame);
    }
  };

  private readonly handleAnimationFrame = (): void => {
    this.rafId = null;
    if (!this.running || this.video.paused || this.video.ended) {
      return;
    }

    this.emit({
      mediaTimeSec: this.safeCurrentTime(),
      frameAccurate: false,
      layoutChanged: false,
      force: false,
    });

    if (
      this.running &&
      !this.video.paused &&
      !this.video.ended &&
      typeof requestAnimationFrame === 'function'
    ) {
      this.rafId = requestAnimationFrame(this.handleAnimationFrame);
    }
  };

  private startLoop(): void {
    if (!this.running) return;

    if (typeof this.video.requestVideoFrameCallback === 'function') {
      if (this.rvfcId !== null) return;
      this.rvfcId = this.video.requestVideoFrameCallback(this.handleVideoFrame);
      return;
    }

    if (this.rafId !== null || typeof requestAnimationFrame !== 'function') {
      return;
    }
    this.rafId = requestAnimationFrame(this.handleAnimationFrame);
  }

  private stopLoop(): void {
    if (this.rvfcId !== null && typeof this.video.cancelVideoFrameCallback === 'function') {
      this.video.cancelVideoFrameCallback(this.rvfcId);
    }
    this.rvfcId = null;

    if (this.rafId !== null && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.rafId);
    }
    this.rafId = null;
  }

  private attachListeners(): void {
    if (typeof this.video.addEventListener === 'function') {
      this.video.addEventListener('timeupdate', this.onTimeUpdate);
      this.video.addEventListener('seeked', this.onSeeked);
      this.video.addEventListener('loadedmetadata', this.onLayoutChange);
      this.video.addEventListener('resize', this.onLayoutChange);
      this.video.addEventListener('play', this.onPlay);
      this.video.addEventListener('pause', this.onPauseOrEnded);
      this.video.addEventListener('ended', this.onPauseOrEnded);
    }

    if (this.listenWindowResize && typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
      window.addEventListener('resize', this.onLayoutChange);
    }

    if (this.observeElements.length > 0 && typeof ResizeObserver === 'function') {
      this.resizeObserver = new ResizeObserver(() => {
        this.onLayoutChange();
      });
      for (const el of this.observeElements) {
        this.resizeObserver.observe(el);
      }
    }
  }

  private detachListeners(): void {
    if (typeof this.video.removeEventListener === 'function') {
      this.video.removeEventListener('timeupdate', this.onTimeUpdate);
      this.video.removeEventListener('seeked', this.onSeeked);
      this.video.removeEventListener('loadedmetadata', this.onLayoutChange);
      this.video.removeEventListener('resize', this.onLayoutChange);
      this.video.removeEventListener('play', this.onPlay);
      this.video.removeEventListener('pause', this.onPauseOrEnded);
      this.video.removeEventListener('ended', this.onPauseOrEnded);
    }

    if (this.listenWindowResize && typeof window !== 'undefined' && typeof window.removeEventListener === 'function') {
      window.removeEventListener('resize', this.onLayoutChange);
    }

    if (this.resizeObserver) {
      this.resizeObserver.disconnect();
      this.resizeObserver = null;
    }
  }
}
