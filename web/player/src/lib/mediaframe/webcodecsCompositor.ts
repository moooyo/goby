// WebCodecs `VideoDecoder` + `OffscreenCanvas`/Canvas2D single-pass video &
// subtitle compositor with bounded PTS-ordered `VideoFrame` ring and instant
// continuous-scrubbing `flushAndSeek()`.
//
// Guarantees zero GPU VRAM leaks: every `VideoFrame` emitted by `VideoDecoder`
// is strictly closed on drop, overwrite, eviction, seek flush, or dispose.

import type {
  CmafEncodedSample,
  WebCodecsHardwareAcceleration,
  WebCodecsVideoDecoderConfig,
} from './cmafDemux.ts';

export const DEFAULT_MAX_QUEUE_FRAMES = 12;

export interface VideoFrameLike {
  readonly timestamp: number; // microseconds
  readonly duration: number | null; // microseconds
  readonly codedWidth: number;
  readonly codedHeight: number;
  readonly displayWidth: number;
  readonly displayHeight: number;
  close(): void;
}

export interface EncodedVideoChunkInitLike {
  readonly type: 'key' | 'delta';
  readonly timestamp: number; // microseconds
  readonly duration?: number; // microseconds
  readonly data: AllowSharedBufferSource;
}

export interface EncodedVideoChunkLike {
  readonly type: 'key' | 'delta';
  readonly timestamp: number;
  readonly duration: number | null;
  readonly byteLength: number;
}

export type EncodedVideoChunkCtorLike = new (
  init: EncodedVideoChunkInitLike,
) => EncodedVideoChunkLike;

export interface VideoDecoderInitLike {
  readonly output: (frame: VideoFrameLike) => void;
  readonly error: (error: DOMException | Error) => void;
}

export interface VideoDecoderSupportLike {
  readonly supported?: boolean;
  readonly config?: WebCodecsVideoDecoderConfig;
}

export interface VideoDecoderLike {
  readonly state: 'unconfigured' | 'configured' | 'closed';
  readonly decodeQueueSize: number;
  configure(config: WebCodecsVideoDecoderConfig): void;
  decode(chunk: EncodedVideoChunkLike): void;
  flush(): Promise<void>;
  reset(): void;
  close(): void;
}

export interface VideoDecoderCtorLike {
  new (init: VideoDecoderInitLike): VideoDecoderLike;
  isConfigSupported?(
    config: WebCodecsVideoDecoderConfig,
  ): Promise<VideoDecoderSupportLike>;
}

export interface CompositorCanvas2DContext {
  clearRect(x: number, y: number, w: number, h: number): void;
  drawImage(
    image: unknown,
    dx: number,
    dy: number,
    dw: number,
    dh: number,
  ): void;
}

export interface CompositorCanvasLike {
  width: number;
  height: number;
  getContext(contextId: '2d'): CompositorCanvas2DContext | null;
}

export interface CompositorDrawRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
  readonly canvasWidth: number;
  readonly canvasHeight: number;
}

export type SubtitleOverlayCallback = (
  ctx: CompositorCanvas2DContext,
  ptsMs: number,
  drawRect: CompositorDrawRect,
) => void;

export interface WebCodecsCompositorStats {
  readonly decodedFrames: number;
  readonly renderedFrames: number;
  readonly droppedFrames: number;
  readonly closedFrames: number;
  readonly queuedFrames: number;
  readonly decodeQueueSize: number;
}

export interface WebCodecsVideoCompositorOptions {
  /** Target `HTMLCanvasElement` or `OffscreenCanvas` for single-pass compositing. */
  readonly canvas?: HTMLCanvasElement | OffscreenCanvas | CompositorCanvasLike;
  /** Optional custom 2D context factory (primarily for headless Node unit tests). */
  readonly getContext2d?: () => CompositorCanvas2DContext | null;
  /** Optional canvas dimensions accessor (defaults to `canvas.width`/`canvas.height`). */
  readonly getCanvasSize?: () => { readonly width: number; readonly height: number };
  /** Injectable `VideoDecoder` constructor (defaults to `globalThis.VideoDecoder`). */
  readonly videoDecoderCtor?: VideoDecoderCtorLike;
  /** Injectable `EncodedVideoChunk` constructor (defaults to `globalThis.EncodedVideoChunk`). */
  readonly encodedVideoChunkCtor?: EncodedVideoChunkCtorLike;
  /** Maximum decoded `VideoFrame`s retained in the PTS-ordered queue (default 12). */
  readonly maxQueueFrames?: number;
  /** Hardware acceleration preference passed to `VideoDecoder.configure()` (default `'prefer-hardware'`). */
  readonly hardwareAcceleration?: WebCodecsHardwareAcceleration;
  /** Synchronous subtitle renderer invoked in the same canvas pass right after `drawImage`. */
  readonly onDrawSubtitle?: SubtitleOverlayCallback;
  /** Fired once when the first video frame is painted onto the canvas. */
  readonly onFirstFrameRendered?: (ptsSec: number) => void;
  /** Fired on unrecoverable `VideoDecoder` errors. */
  readonly onError?: (err: Error) => void;
}

/**
 * Computes an aspect-preserving letterbox destination rectangle inside a canvas
 * of size `(canvasWidth, canvasHeight)`.
 */
export function computeLetterboxRect(
  sourceWidth: number,
  sourceHeight: number,
  canvasWidth: number,
  canvasHeight: number,
): CompositorDrawRect {
  if (
    canvasWidth <= 0 ||
    canvasHeight <= 0 ||
    sourceWidth <= 0 ||
    sourceHeight <= 0
  ) {
    return {
      x: 0,
      y: 0,
      width: Math.max(0, canvasWidth),
      height: Math.max(0, canvasHeight),
      canvasWidth: Math.max(0, canvasWidth),
      canvasHeight: Math.max(0, canvasHeight),
    };
  }

  const srcAspect = sourceWidth / sourceHeight;
  const dstAspect = canvasWidth / canvasHeight;

  if (srcAspect > dstAspect) {
    const height = canvasWidth / srcAspect;
    const y = (canvasHeight - height) / 2;
    return {
      x: 0,
      y,
      width: canvasWidth,
      height,
      canvasWidth,
      canvasHeight,
    };
  }

  const width = canvasHeight * srcAspect;
  const x = (canvasWidth - width) / 2;
  return {
    x,
    y: 0,
    width,
    height: canvasHeight,
    canvasWidth,
    canvasHeight,
  };
}

function getDefaultVideoDecoderCtor(): VideoDecoderCtorLike | null {
  const ctor = (globalThis as { VideoDecoder?: unknown }).VideoDecoder;
  return typeof ctor === 'function' ? (ctor as VideoDecoderCtorLike) : null;
}

function getDefaultEncodedVideoChunkCtor(): EncodedVideoChunkCtorLike | null {
  const ctor = (globalThis as { EncodedVideoChunk?: unknown }).EncodedVideoChunk;
  return typeof ctor === 'function' ? (ctor as EncodedVideoChunkCtorLike) : null;
}

/**
 * Hardware-accelerated WebCodecs `VideoDecoder` + single-pass Canvas2D /
 * `OffscreenCanvas` video & subtitle compositor.
 */
export class WebCodecsVideoCompositor {
  private readonly canvas: CompositorCanvasLike | null;
  private readonly getContext2dFn: () => CompositorCanvas2DContext | null;
  private readonly getCanvasSizeFn: () => { readonly width: number; readonly height: number };
  private readonly videoDecoderCtor: VideoDecoderCtorLike | null;
  private readonly encodedVideoChunkCtor: EncodedVideoChunkCtorLike | null;
  private readonly maxQueueFrames: number;
  private readonly hardwareAcceleration: WebCodecsHardwareAcceleration;
  private readonly onFirstFrameRendered?: (ptsSec: number) => void;
  private readonly onError?: (err: Error) => void;

  private onDrawSubtitle?: SubtitleOverlayCallback;
  private ctx2d: CompositorCanvas2DContext | null = null;
  private decoder: VideoDecoderLike | null = null;
  private activeConfig: WebCodecsVideoDecoderConfig | null = null;
  private queue: VideoFrameLike[] = [];
  private currentFrame: VideoFrameLike | null = null;

  private waitingForKeyFrame = true;
  private seekDropBeforeUs: number | null = null;
  private pendingSeekPaint = false;
  private firstFramePainted = false;
  private disposed = false;

  private decodedFrames = 0;
  private renderedFrames = 0;
  private droppedFrames = 0;
  private closedFrames = 0;

  private spaceWaiters: Array<() => void> = [];

  constructor(opts: WebCodecsVideoCompositorOptions = {}) {
    this.canvas = (opts.canvas as CompositorCanvasLike | undefined) ?? null;
    this.getContext2dFn =
      opts.getContext2d ??
      (() => {
        if (!this.canvas) return null;
        return this.canvas.getContext('2d');
      });
    this.getCanvasSizeFn =
      opts.getCanvasSize ??
      (() => ({
        width: this.canvas?.width ?? 0,
        height: this.canvas?.height ?? 0,
      }));
    this.videoDecoderCtor = opts.videoDecoderCtor ?? getDefaultVideoDecoderCtor();
    this.encodedVideoChunkCtor =
      opts.encodedVideoChunkCtor ?? getDefaultEncodedVideoChunkCtor();
    this.maxQueueFrames = Math.max(2, Math.floor(opts.maxQueueFrames ?? DEFAULT_MAX_QUEUE_FRAMES));
    this.hardwareAcceleration = opts.hardwareAcceleration ?? 'prefer-hardware';
    this.onDrawSubtitle = opts.onDrawSubtitle;
    this.onFirstFrameRendered = opts.onFirstFrameRendered;
    this.onError = opts.onError;
  }

  /**
   * Updates or clears the synchronous subtitle overlay callback invoked in the
   * same single canvas pass right after each video frame draw.
   */
  setSubtitleOverlay(callback: SubtitleOverlayCallback | undefined): void {
    this.onDrawSubtitle = callback;
  }

  /**
   * Configures (or reconfigures) the underlying WebCodecs `VideoDecoder`.
   */
  configure(config: WebCodecsVideoDecoderConfig): void {
    if (this.disposed) {
      throw new Error('WebCodecsVideoCompositor has been disposed');
    }
    if (!this.videoDecoderCtor) {
      throw new Error('VideoDecoder is not available in this runtime');
    }

    const resolvedConfig: WebCodecsVideoDecoderConfig = {
      ...config,
      hardwareAcceleration: config.hardwareAcceleration ?? this.hardwareAcceleration,
    };
    this.activeConfig = resolvedConfig;

    if (!this.decoder || this.decoder.state === 'closed') {
      let instance: VideoDecoderLike | null = null;
      instance = new this.videoDecoderCtor({
        output: (frame) => {
          this.handleDecodedFrame(frame, instance);
        },
        error: (err) => {
          if (this.disposed || this.decoder !== instance) return;
          const wrapped =
            err instanceof Error ? err : new Error(`VideoDecoder error: ${String(err)}`);
          this.onError?.(wrapped);
        },
      });
      this.decoder = instance;
    }

    this.decoder.configure(resolvedConfig);
    this.waitingForKeyFrame = true;
  }

  /**
   * Submits a demuxed CMAF video sample to `VideoDecoder`. Automatically skips
   * leading delta frames after `configure()` / `flushAndSeek()` until an IDR
   * keyframe arrives.
   */
  decodeSample(sample: CmafEncodedSample): boolean {
    if (this.disposed || !this.decoder || this.decoder.state !== 'configured') {
      return false;
    }
    if (this.waitingForKeyFrame) {
      if (!sample.isKey) {
        return false;
      }
      this.waitingForKeyFrame = false;
    }

    const chunkInit: EncodedVideoChunkInitLike = {
      type: sample.isKey ? 'key' : 'delta',
      timestamp: sample.ptsUs,
      duration: sample.durationUs > 0 ? sample.durationUs : undefined,
      data: sample.data,
    };

    const chunk: EncodedVideoChunkLike = this.encodedVideoChunkCtor
      ? new this.encodedVideoChunkCtor(chunkInit)
      : {
          type: chunkInit.type,
          timestamp: chunkInit.timestamp,
          duration: chunkInit.duration ?? null,
          byteLength: sample.data.byteLength,
        };

    this.decoder.decode(chunk);
    return true;
  }

  /**
   * Flushes any buffered reorder frames (e.g. trailing B-frames at end-of-stream)
   * out of `VideoDecoder` into the PTS queue.
   */
  async flush(): Promise<void> {
    if (this.disposed || !this.decoder || this.decoder.state !== 'configured') {
      return;
    }
    await this.decoder.flush();
    this.waitingForKeyFrame = true;
  }

  /**
   * Backpressure signal returning `true` when the compositor has room for more
   * encoded video samples without overflowing `maxQueueFrames`.
   */
  needsMoreFrames(): boolean {
    if (this.disposed) return false;
    const decodePending = this.decoder?.decodeQueueSize ?? 0;
    return this.queue.length + decodePending < this.maxQueueFrames;
  }

  /**
   * Awaits queue space when `needsMoreFrames()` is false, resolving early on
   * abort, `flushAndSeek()`, or `dispose()`.
   */
  async waitForQueueSpace(signal?: AbortSignal): Promise<void> {
    while (!this.disposed && !this.needsMoreFrames()) {
      if (signal?.aborted) return;
      await new Promise<void>((resolve) => {
        const onAbort = () => resolve();
        signal?.addEventListener('abort', onAbort, { once: true });
        this.spaceWaiters.push(() => {
          signal?.removeEventListener('abort', onAbort);
          resolve();
        });
      });
    }
  }

  /**
   * Selects the exact PTS-ordered `VideoFrame` covering `clockSec`, closes all
   * strictly older frames, draws the video frame letterboxed onto the canvas,
   * and synchronously invokes `onDrawSubtitle` in the exact same single pass.
   *
   * Returns `true` when a frame was rendered onto the canvas in this tick.
   */
  drawFrameAt(clockSec: number): boolean {
    if (this.disposed || !Number.isFinite(clockSec)) return false;
    const clockUs = Math.round(Math.max(0, clockSec) * 1_000_000);

    // Find the best frame in the PTS-sorted queue with timestamp <= clockUs.
    let matchIdx = -1;
    for (let i = 0; i < this.queue.length; i += 1) {
      const f = this.queue[i]!;
      if (f.timestamp > clockUs) {
        break;
      }
      const next = this.queue[i + 1];
      const durUs = f.duration && f.duration > 0 ? f.duration : 0;
      const frameEndUs =
        durUs > 0
          ? f.timestamp + durUs
          : next
            ? next.timestamp
            : Number.POSITIVE_INFINITY;

      if (clockUs < frameEndUs) {
        matchIdx = i;
        break;
      }
      // Frame ended before clockUs, but keep tracking as fallback if no newer frame <= clockUs exists.
      matchIdx = i;
    }

    if (matchIdx < 0) {
      return false;
    }

    // Drop and close every strictly older frame before `matchIdx`.
    if (matchIdx > 0) {
      const stale = this.queue.splice(0, matchIdx);
      for (const old of stale) {
        this.closeFrame(old, true);
      }
    }

    const chosen = this.queue.shift()!;
    this.promoteAndRenderFrame(chosen);
    this.wakeSpaceWaiters();
    return true;
  }

  /**
   * Redraws the currently held `VideoFrame` + synchronous subtitle overlay
   * (useful when subtitle track/style changes while paused).
   */
  redrawCurrentFrame(overridePtsMs?: number): boolean {
    if (this.disposed || !this.currentFrame) return false;
    return this.renderSinglePass(
      this.currentFrame,
      overridePtsMs ?? this.currentFrame.timestamp / 1000,
    );
  }

  /**
   * Instant continuous-scrubbing seek: immediately closes all queued and held
   * `VideoFrame`s, resets and reconfigures `VideoDecoder`, and configures
   * `seekDropBeforeUs` so the exact first frame `>= targetSec` paints immediately
   * even while paused.
   */
  flushAndSeek(targetSec: number): void {
    if (this.disposed) return;
    const clampedSec = Number.isFinite(targetSec) ? Math.max(0, targetSec) : 0;

    this.clearQueuedFrames(true);
    if (this.currentFrame) {
      this.closeFrame(this.currentFrame, false);
      this.currentFrame = null;
    }

    this.seekDropBeforeUs = Math.round(clampedSec * 1_000_000);
    this.pendingSeekPaint = true;
    this.waitingForKeyFrame = true;

    if (this.decoder && this.decoder.state !== 'closed') {
      this.decoder.reset();
      if (this.activeConfig) {
        this.decoder.configure(this.activeConfig);
      }
    }

    this.wakeSpaceWaiters();
  }

  /**
   * Returns the earliest and latest PTS (in seconds) currently buffered in the
   * decoded `VideoFrame` queue, or `null` when empty.
   */
  getQueuedRangeSec(): { readonly startSec: number; readonly endSec: number } | null {
    if (this.queue.length === 0) return null;
    const first = this.queue[0]!;
    const last = this.queue[this.queue.length - 1]!;
    const lastDurUs = last.duration && last.duration > 0 ? last.duration : 0;
    return {
      startSec: first.timestamp / 1_000_000,
      endSec: (last.timestamp + lastDurUs) / 1_000_000,
    };
  }

  getCurrentFramePtsSec(): number | null {
    return this.currentFrame ? this.currentFrame.timestamp / 1_000_000 : null;
  }

  getQueueLength(): number {
    return this.queue.length;
  }

  getDecodeQueueSize(): number {
    return this.decoder?.decodeQueueSize ?? 0;
  }

  getStats(): WebCodecsCompositorStats {
    return {
      decodedFrames: this.decodedFrames,
      renderedFrames: this.renderedFrames,
      droppedFrames: this.droppedFrames,
      closedFrames: this.closedFrames,
      queuedFrames: this.queue.length,
      decodeQueueSize: this.decoder?.decodeQueueSize ?? 0,
    };
  }

  /**
   * Closes `VideoDecoder` and every remaining queued/held `VideoFrame`.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;

    this.clearQueuedFrames(false);
    if (this.currentFrame) {
      this.closeFrame(this.currentFrame, false);
      this.currentFrame = null;
    }

    if (this.decoder) {
      try {
        if (this.decoder.state !== 'closed') {
          this.decoder.close();
        }
      } catch {
        // Ignore teardown errors on already-closed decoders.
      }
      this.decoder = null;
    }
    this.ctx2d = null;
    this.activeConfig = null;
    this.seekDropBeforeUs = null;
    this.pendingSeekPaint = false;
    this.wakeSpaceWaiters();
  }

  private handleDecodedFrame(
    frame: VideoFrameLike,
    sourceDecoder: VideoDecoderLike | null,
  ): void {
    if (this.disposed || (sourceDecoder !== null && this.decoder !== sourceDecoder)) {
      this.closeFrame(frame, true);
      return;
    }
    this.decodedFrames += 1;

    // During seek preroll (IDR -> targetSec), drop and close every frame strictly before target.
    if (this.seekDropBeforeUs !== null) {
      if (frame.timestamp < this.seekDropBeforeUs) {
        this.closeFrame(frame, true);
        this.wakeSpaceWaiters();
        return;
      }
      // First frame >= targetSec reached!
      this.seekDropBeforeUs = null;
      if (this.pendingSeekPaint) {
        this.pendingSeekPaint = false;
        this.promoteAndRenderFrame(frame);
        this.wakeSpaceWaiters();
        return;
      }
    }

    this.insertFrameSorted(frame);
  }

  private insertFrameSorted(frame: VideoFrameLike): void {
    // Insert ascending by PTS (handles out-of-order B-frame emission cleanly).
    let insertAt = this.queue.length;
    for (let i = this.queue.length - 1; i >= 0; i -= 1) {
      const existing = this.queue[i]!;
      if (existing.timestamp === frame.timestamp) {
        // Replace duplicate timestamp frame and close the older one immediately.
        this.closeFrame(existing, true);
        this.queue[i] = frame;
        return;
      }
      if (existing.timestamp < frame.timestamp) {
        insertAt = i + 1;
        break;
      }
      insertAt = i;
    }

    this.queue.splice(insertAt, 0, frame);

    // Enforce bounded ring capacity: evict and close oldest frames first.
    while (this.queue.length > this.maxQueueFrames) {
      const evicted = this.queue.shift()!;
      this.closeFrame(evicted, true);
    }
  }

  private promoteAndRenderFrame(frame: VideoFrameLike): void {
    const prev = this.currentFrame;
    this.currentFrame = frame;
    if (prev && prev !== frame) {
      this.closeFrame(prev, false);
    }
    this.renderSinglePass(frame, frame.timestamp / 1000);
  }

  private renderSinglePass(frame: VideoFrameLike, ptsMs: number): boolean {
    if (!this.ctx2d) {
      this.ctx2d = this.getContext2dFn();
    }
    const ctx = this.ctx2d;
    if (!ctx) return false;

    const { width: canvasW, height: canvasH } = this.getCanvasSizeFn();
    const srcW = frame.displayWidth > 0 ? frame.displayWidth : frame.codedWidth;
    const srcH = frame.displayHeight > 0 ? frame.displayHeight : frame.codedHeight;
    const rect = computeLetterboxRect(srcW, srcH, canvasW, canvasH);

    // Single atomic canvas pass: clear -> draw video frame -> synchronous subtitle overlay.
    ctx.clearRect(0, 0, rect.canvasWidth, rect.canvasHeight);
    ctx.drawImage(frame, rect.x, rect.y, rect.width, rect.height);
    if (this.onDrawSubtitle) {
      this.onDrawSubtitle(ctx, ptsMs, rect);
    }

    this.renderedFrames += 1;
    if (!this.firstFramePainted) {
      this.firstFramePainted = true;
      this.onFirstFrameRendered?.(ptsMs / 1000);
    }
    return true;
  }

  private clearQueuedFrames(countAsDropped: boolean): void {
    if (this.queue.length === 0) return;
    const pending = this.queue.splice(0, this.queue.length);
    for (const frame of pending) {
      this.closeFrame(frame, countAsDropped);
    }
  }

  private closeFrame(frame: VideoFrameLike, countAsDropped: boolean): void {
    if (countAsDropped) {
      this.droppedFrames += 1;
    }
    this.closedFrames += 1;
    try {
      frame.close();
    } catch {
      // Ignore double-close errors from mock/browser frames.
    }
  }

  private wakeSpaceWaiters(): void {
    if (this.spaceWaiters.length === 0) return;
    const cbs = this.spaceWaiters.splice(0, this.spaceWaiters.length);
    for (const cb of cbs) cb();
  }
}
