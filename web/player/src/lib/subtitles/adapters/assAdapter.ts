// JASSUB ASS/SSA subtitle adapter: manages fresh OffscreenCanvas mounting,
// embedded font URLs, frame-accurate rVFC mediaTime tracking & paused-seek sync,
// crisp DPR / videoFit sizing, live time offset, and permanent circuit-breaker fallback.

import type { JassubInstanceLike, JassubRuntimeBundle } from '../ass/jassubRuntime.ts';
import { VideoFrameSync, type VideoFrameSyncEvent } from '../frameSync.ts';
import {
  computeVideoContentRect,
  type SubtitleVideoFitMode,
  type VideoContentRect,
} from '../pgs/renderer.ts';
import { disableClientASS } from '../subtitleCapabilities.ts';
import {
  isTransientSubtitleFetchError,
  type AssSubtitleSource,
  type SubtitleAdapter,
  type SubtitleAdapterMountContext,
  type SubtitleAdapterUpdateState,
} from './types.ts';

const MAX_ASS_RENDER_HEIGHT = 2160;

export interface AssSubtitleAdapterDeps {
  readonly loadRuntime: () => Promise<JassubRuntimeBundle>;
  readonly fetchImpl?: typeof fetch;
  readonly mountCanvas?: (host: HTMLDivElement | null) => HTMLCanvasElement | undefined;
  readonly disableAss?: () => void;
}

/**
 * Mounts a fresh <canvas> inside the ASS host container for each JASSUB instance.
 * JASSUB calls transferControlToOffscreen() in its constructor and removes its
 * canvas in destroy(), so reusing a single React-managed <canvas> across track or
 * episode switches throws InvalidStateError on the second instance.
 */
export function mountFreshAssCanvas(host: HTMLDivElement | null): HTMLCanvasElement | undefined {
  if (!host) return undefined;
  host.replaceChildren();
  const canvas = document.createElement('canvas');
  canvas.className = 'player-ass-canvas';
  canvas.dataset.subtitleLayer = 'ass';
  canvas.setAttribute('aria-hidden', 'true');
  host.appendChild(canvas);
  return canvas;
}

export class AssSubtitleAdapter implements SubtitleAdapter {
  readonly kind = 'ass' as const;

  private readonly source: AssSubtitleSource;
  private readonly loadRuntime: () => Promise<JassubRuntimeBundle>;
  private readonly fetchImpl: typeof fetch;
  private readonly mountCanvas: (host: HTMLDivElement | null) => HTMLCanvasElement | undefined;
  private readonly disableAss: () => void;
  private readonly abortController = new AbortController();

  private instance: JassubInstanceLike | null = null;
  private mountedCanvas: HTMLCanvasElement | undefined;
  private video: HTMLVideoElement | null = null;
  private frameSync: VideoFrameSync | null = null;
  private offsetMs = 0;
  private videoFit: SubtitleVideoFitMode = 'contain';
  private lastPresentedMediaTimeSec: number | null = null;
  private lastFrameWidth = 0;
  private lastFrameHeight = 0;
  private destroyed = false;

  constructor(source: AssSubtitleSource, deps: AssSubtitleAdapterDeps) {
    this.source = source;
    this.loadRuntime = deps.loadRuntime;
    this.fetchImpl = deps.fetchImpl ?? ((input, init) => fetch(input, init));
    this.mountCanvas = deps.mountCanvas ?? mountFreshAssCanvas;
    this.disableAss = deps.disableAss ?? disableClientASS;
  }

  mount(ctx: SubtitleAdapterMountContext): void {
    if (this.destroyed) return;
    this.video = ctx.video;
    this.offsetMs = ctx.offsetMs;
    this.videoFit = ctx.videoFit;
    ctx.onVttBlobUrlChange('');

    void (async () => {
      try {
        let scriptText: string;
        if (this.source.origin === 'server') {
          const resp = await this.fetchImpl(this.source.url, {
            signal: this.abortController.signal,
            credentials: 'omit',
          });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          scriptText = await resp.text();
          if (this.isAborted()) return;
        } else {
          scriptText = this.source.content;
        }

        const bundle = await this.loadRuntime();
        if (this.isAborted()) return;

        const mountedCanvas = this.mountCanvas(ctx.assHost);
        this.mountedCanvas = mountedCanvas;

        const instance = bundle.createInstance({
          video: ctx.video,
          canvas: mountedCanvas,
          subContent: scriptText,
          timeOffset: -(this.offsetMs / 1000),
          prescaleFactor: 1.0,
          maxRenderHeight: MAX_ASS_RENDER_HEIGHT,
          workerUrl: bundle.assets.workerUrl,
          wasmUrl: bundle.assets.modernWasmUrl,
          modernWasmUrl: bundle.assets.modernWasmUrl,
          wasmWorkerUrl: bundle.assets.modernWasmWorkerUrl,
          modernWasmWorkerUrl: bundle.assets.modernWasmWorkerUrl,
          ...(this.source.fontUrls.length > 0 ? { fonts: [...this.source.fontUrls] } : {}),
          availableFonts: { 'liberation sans': bundle.assets.defaultFontUrl },
          defaultFont: 'liberation sans',
          queryFonts: false,
          libassMemoryLimit: 64,
          libassGlyphLimit: 2048,
        });
        this.instance = instance;
        await instance.ready;
        if (this.isAborted() || this.instance !== instance) return;

        // Track exact presented frame PTS via VideoFrameSync without duplicating
        // JASSUB's internal playback rVFC loop; snap immediately on paused scrubs
        // and seeks where JASSUB's own loop may hold a stale _lastDemandTime.
        this.frameSync = new VideoFrameSync({
          video: ctx.video,
          listenWindowResize: false,
          onFrame: this.handleFrameSync,
        });
        this.frameSync.start();

        if (this.videoFit !== 'contain') {
          this.resize(true);
        }
      } catch (err) {
        if (this.isAborted()) return;
        if (this.source.origin === 'local') {
          ctx.onNotify(
            err instanceof Error
              ? `Local ASS render error: ${err.message}`
              : 'Unable to render local ASS subtitle.',
          );
          return;
        }
        if (isTransientSubtitleFetchError(err)) {
          ctx.onNotify(
            err instanceof Error
              ? `Temporary subtitle network error (${err.message}); please retry.`
              : 'Temporary subtitle network error; please retry.',
          );
          return;
        }
        this.disableAss();
        ctx.onNotify(
          err instanceof Error
            ? `Client ASS subtitle fallback: ${err.message}`
            : 'Client ASS subtitle failed; switching to server fallback.',
        );
        ctx.onFallbackRenegotiate();
      }
    })();
  }

  update(state: SubtitleAdapterUpdateState): void {
    if (this.destroyed) return;
    if (state.offsetMs !== undefined) {
      this.setOffset(state.offsetMs);
    }
    if (state.videoFit !== undefined) {
      this.videoFit = state.videoFit;
      this.resize(true);
    }
  }

  setOffset(offsetMs: number): void {
    if (this.destroyed) return;
    this.offsetMs = offsetMs;
    const inst = this.instance;
    if (!inst) return;
    inst.timeOffset = -(offsetMs / 1000);
    this.resize(true);
    const mediaTime = this.resolveCurrentMediaTimeSec();
    if (mediaTime !== null) {
      this.triggerManualRender(inst, mediaTime, true);
    }
  }

  resize(forceRepaint = true): void {
    if (this.destroyed) return;
    const inst = this.instance;
    if (!inst) return;
    const geom = this.computeDprRenderGeometry();
    void inst.ready
      .then(() => {
        if (this.destroyed || this.instance !== inst) {
          return undefined;
        }
        if (geom) {
          return inst.resize(forceRepaint, geom.renderWidth, geom.renderHeight).then(() => {
            if (!this.destroyed && this.instance === inst && this.videoFit !== 'contain') {
              this.applyCanvasBoxStyle(geom.contentRect);
            }
          });
        }
        return inst.resize(forceRepaint);
      })
      .catch(() => undefined);
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.abortController.abort();
    this.frameSync?.stop();
    this.frameSync = null;
    this.video = null;
    this.lastPresentedMediaTimeSec = null;
    this.lastFrameWidth = 0;
    this.lastFrameHeight = 0;
    const inst = this.instance;
    this.instance = null;
    if (inst) {
      void inst.destroy().catch(() => undefined);
    }
    this.mountedCanvas?.remove();
    this.mountedCanvas = undefined;
  }

  private readonly handleFrameSync = (event: VideoFrameSyncEvent): void => {
    if (this.destroyed || !this.instance || !this.video) return;

    if (event.frameWidth && event.frameHeight) {
      this.lastFrameWidth = event.frameWidth;
      this.lastFrameHeight = event.frameHeight;
    }

    if (event.frameAccurate) {
      this.lastPresentedMediaTimeSec = event.mediaTimeSec;
    }

    if (event.layoutChanged) {
      this.resize(true);
      return;
    }

    // While actively playing without a seek/force event, JASSUB's internal rVFC
    // loop already drives per-frame rendering; avoid redundant worker draws.
    if (!this.video.paused && !this.video.ended && !event.force) {
      return;
    }

    // Snap immediately on paused scrubs, seeked events, or post-seek rVFC frames.
    this.triggerManualRender(
      this.instance,
      event.mediaTimeSec,
      true,
      event.expectedDisplayTime,
    );
  };

  private resolveCurrentMediaTimeSec(): number | null {
    if (
      this.lastPresentedMediaTimeSec !== null &&
      Number.isFinite(this.lastPresentedMediaTimeSec)
    ) {
      return this.lastPresentedMediaTimeSec;
    }
    const t = this.video?.currentTime;
    return typeof t === 'number' && Number.isFinite(t) ? t : null;
  }

  private triggerManualRender(
    inst: JassubInstanceLike,
    mediaTimeSec: number,
    repaint: boolean,
    expectedDisplayTime?: number,
  ): void {
    if (typeof inst.manualRender !== 'function') return;
    const width = this.video?.videoWidth || this.lastFrameWidth || 0;
    const height = this.video?.videoHeight || this.lastFrameHeight || 0;
    if (width <= 0 || height <= 0) return;

    const displayTime =
      expectedDisplayTime ??
      (typeof performance !== 'undefined' && typeof performance.now === 'function'
        ? performance.now()
        : Date.now());

    void inst.ready
      .then(() => {
        if (!this.destroyed && this.instance === inst && typeof inst.manualRender === 'function') {
          return inst.manualRender(
            {
              mediaTime: mediaTimeSec,
              expectedDisplayTime: displayTime,
              width,
              height,
            },
            repaint,
          );
        }
        return undefined;
      })
      .catch(() => undefined);
  }

  private computeDprRenderGeometry(): {
    readonly renderWidth: number;
    readonly renderHeight: number;
    readonly contentRect: VideoContentRect;
  } | null {
    const video = this.video;
    if (
      !video ||
      typeof video.getBoundingClientRect !== 'function' ||
      !video.videoWidth ||
      !video.videoHeight
    ) {
      return null;
    }
    const videoRect = video.getBoundingClientRect();
    const boxW = videoRect.width || video.clientWidth || 0;
    const boxH = videoRect.height || video.clientHeight || 0;
    if (boxW <= 0 || boxH <= 0) {
      return null;
    }

    const contentRect = computeVideoContentRect({
      videoBoxWidth: boxW,
      videoBoxHeight: boxH,
      intrinsicWidth: video.videoWidth,
      intrinsicHeight: video.videoHeight,
      offsetX: video.offsetLeft || 0,
      offsetY: video.offsetTop || 0,
      videoFit: this.videoFit,
    });
    if (contentRect.width <= 0 || contentRect.height <= 0) {
      return null;
    }

    const rawDpr = typeof window !== 'undefined' ? window.devicePixelRatio : 1;
    const dpr = Number.isFinite(rawDpr) && rawDpr > 0 ? Math.min(rawDpr, 2) : 1;
    let renderW = contentRect.width * dpr;
    let renderH = contentRect.height * dpr;
    if (renderH > MAX_ASS_RENDER_HEIGHT) {
      const scale = MAX_ASS_RENDER_HEIGHT / renderH;
      renderW *= scale;
      renderH = MAX_ASS_RENDER_HEIGHT;
    }

    return {
      renderWidth: Math.max(1, Math.round(renderW)),
      renderHeight: Math.max(1, Math.round(renderH)),
      contentRect,
    };
  }

  private applyCanvasBoxStyle(contentRect: VideoContentRect): void {
    const canvas = this.mountedCanvas;
    if (!canvas || !canvas.style) return;
    canvas.style.width = `${Math.round(contentRect.width)}px`;
    canvas.style.height = `${Math.round(contentRect.height)}px`;
    canvas.style.left = `${contentRect.x}px`;
    canvas.style.top = `${contentRect.y}px`;
  }

  private isAborted(): boolean {
    return this.destroyed || this.abortController.signal.aborted;
  }
}
