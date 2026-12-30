// JASSUB ASS/SSA subtitle adapter: manages fresh OffscreenCanvas mounting,
// embedded font URLs, lightweight paused-seek / resize listeners (letting
// JASSUB's internal rVFC loop drive steady-state playback without waking up
// every presented frame), crisp DPR / videoFit sizing, live time offset,
// and permanent circuit-breaker fallback.

import type { JassubInstanceLike, JassubRuntimeBundle } from '../ass/jassubRuntime.ts';
import type { VideoElementWithFrameCallback, VideoFrameMetadataLike } from '../frameSync.ts';
import {
  computeVideoContentRect,
  type SubtitleVideoFitMode,
  type VideoContentRect,
} from '../bitmap/renderer.ts';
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
  private instanceReady = false;
  private mountedCanvas: HTMLCanvasElement | undefined;
  private video: VideoElementWithFrameCallback | null = null;
  private resizeObserver: ResizeObserver | null = null;
  private listenersAttached = false;
  private pendingSeekRvfcId: number | null = null;
  private offsetMs = 0;
  private videoFit: SubtitleVideoFitMode = 'contain';
  private lastFrameWidth = 0;
  private lastFrameHeight = 0;
  private resizeSeq = 0;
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
    this.video = ctx.video as VideoElementWithFrameCallback;
    this.offsetMs = ctx.offsetMs;
    this.videoFit = ctx.videoFit;
    ctx.onVttBlobUrlChange('');
    ctx.onVttLinesChange?.([]);

    void (async () => {
      try {
        // Fetch the .ass script and load the JASSUB runtime bundle in parallel.
        const source = this.source;
        const scriptPromise: Promise<string> =
          source.origin === 'server'
            ? (async () => {
                const resp = await this.fetchImpl(source.url, {
                  signal: this.abortController.signal,
                  credentials: 'omit',
                });
                if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
                return resp.text();
              })()
            : Promise.resolve(source.content);

        const runtimePromise = this.loadRuntime();
        scriptPromise.catch(() => undefined);
        runtimePromise.catch(() => undefined);

        const [scriptText, bundle] = await Promise.all([scriptPromise, runtimePromise]);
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
        this.instanceReady = false;
        await instance.ready;
        if (this.isAborted() || this.instance !== instance) return;
        this.instanceReady = true;

        // Disconnect JASSUB's internal ResizeObserver so AssSubtitleAdapter owns
        // a single resize path (preventing duplicate libass frame renders and
        // stopping JASSUB from overwriting cover/fill canvas geometry back to contain).
        (
          instance as JassubInstanceLike & {
            _ro?: { disconnect?: () => void };
          }
        )._ro?.disconnect?.();

        // Attach lightweight seek/pause/resize listeners only; JASSUB's own
        // internal rVFC loop handles steady-state per-frame playback.
        this.attachLightweightListeners(ctx.video, ctx.assHost);

        if (this.videoFit !== 'contain') {
          this.resize(true);
        }
      } catch (err) {
        if (this.isAborted()) return;
        if (this.source.origin === 'local') {
          ctx.onNotify(
            err instanceof Error
              ? `本地 ASS 字幕渲染失败：${err.message}`
              : '无法渲染本地 ASS 字幕。',
          );
          return;
        }
        if (isTransientSubtitleFetchError(err)) {
          ctx.onNotify(
            err instanceof Error
              ? `字幕网络暂时异常（${err.message}），请重试。`
              : '字幕网络暂时异常，请重试。',
          );
          return;
        }
        this.disableAss();
        ctx.onNotify(
          err instanceof Error
            ? `客户端 ASS 字幕加载失败，已切换服务端回退：${err.message}`
            : '客户端 ASS 字幕加载失败，正在切换服务端回退。',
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
    const mediaTime = this.resolveCurrentMediaTimeSec();
    if (mediaTime !== null) {
      this.triggerManualRender(inst, mediaTime, true);
    }
  }

  resize(forceRepaint = true): void {
    if (this.destroyed) return;
    const inst = this.instance;
    if (!inst) return;
    const seq = ++this.resizeSeq;
    const geom = this.computeDprRenderGeometry();
    void inst.ready
      .then(() => {
        if (this.destroyed || this.instance !== inst || this.resizeSeq !== seq) {
          return undefined;
        }
        if (geom) {
          const resizePromise = inst.resize(forceRepaint, geom.renderWidth, geom.renderHeight);
          // JASSUB synchronously writes contain box styles before awaiting worker resize;
          // apply our contentRect immediately to avoid a 1-frame snap and again on settle.
          this.applyCanvasBoxStyle(geom.contentRect);
          return resizePromise.then(() => {
            if (!this.destroyed && this.instance === inst && this.resizeSeq === seq) {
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
    this.cancelPendingSeekRvfc();
    this.detachLightweightListeners();
    this.video = null;
    this.lastFrameWidth = 0;
    this.lastFrameHeight = 0;
    const inst = this.instance;
    const wasReady = this.instanceReady;
    this.instance = null;
    this.instanceReady = false;
    if (inst) {
      void inst.destroy().catch(() => undefined);
      // JASSUB's destroy() awaits `this.ready` before terminating its Worker,
      // which leaves abandoned CJK font fetches running to completion unless
      // we terminate `_worker` directly while initialization is still in flight.
      if (!wasReady) {
        try {
          inst._worker?.terminate();
        } catch {
          // Ignore worker teardown errors.
        }
      }
    }
    this.mountedCanvas?.remove();
    this.mountedCanvas = undefined;
  }

  private attachLightweightListeners(video: HTMLVideoElement, assHost: HTMLDivElement | null): void {
    if (this.listenersAttached) return;
    this.listenersAttached = true;

    if (typeof video.addEventListener === 'function') {
      video.addEventListener('seeked', this.onSeeked);
      video.addEventListener('pause', this.onPauseOrEnded);
      video.addEventListener('ended', this.onPauseOrEnded);
      video.addEventListener('play', this.onPlay);
      video.addEventListener('loadedmetadata', this.onLayoutChange);
      video.addEventListener('resize', this.onLayoutChange);
    }

    if (typeof ResizeObserver === 'function') {
      this.resizeObserver = new ResizeObserver(() => {
        this.onLayoutChange();
      });
      if (video && typeof (video as unknown as Element) === 'object') {
        try {
          this.resizeObserver.observe(video);
          if (assHost && assHost !== (video as unknown)) {
            this.resizeObserver.observe(assHost);
          }
        } catch {
          // Ignore non-Element mocks in unit tests.
        }
      }
    }
  }

  private detachLightweightListeners(): void {
    if (this.listenersAttached && this.video && typeof this.video.removeEventListener === 'function') {
      this.video.removeEventListener('seeked', this.onSeeked);
      this.video.removeEventListener('pause', this.onPauseOrEnded);
      this.video.removeEventListener('ended', this.onPauseOrEnded);
      this.video.removeEventListener('play', this.onPlay);
      this.video.removeEventListener('loadedmetadata', this.onLayoutChange);
      this.video.removeEventListener('resize', this.onLayoutChange);
    }
    this.listenersAttached = false;
    if (this.resizeObserver) {
      this.resizeObserver.disconnect();
      this.resizeObserver = null;
    }
  }

  private cancelPendingSeekRvfc(): void {
    if (
      this.pendingSeekRvfcId !== null &&
      this.video &&
      typeof this.video.cancelVideoFrameCallback === 'function'
    ) {
      this.video.cancelVideoFrameCallback(this.pendingSeekRvfcId);
    }
    this.pendingSeekRvfcId = null;
  }

  private readonly onPlay = (): void => {
    this.cancelPendingSeekRvfc();
  };

  private readonly onPauseOrEnded = (): void => {
    if (this.destroyed || !this.instance) return;
    const mediaTime = this.resolveCurrentMediaTimeSec();
    if (mediaTime !== null) {
      this.triggerManualRender(this.instance, mediaTime, true);
    }
  };

  private readonly onSeeked = (): void => {
    if (this.destroyed || !this.instance || !this.video) return;
    const mediaTime = this.resolveCurrentMediaTimeSec();
    if (mediaTime !== null) {
      this.triggerManualRender(this.instance, mediaTime, true);
    }
    // When paused on browsers with rVFC, arm a single one-shot callback so once
    // the decoder presents the seeked frame we snap to its exact metadata.mediaTime
    // without running a continuous playback rVFC loop.
    if (
      this.video.paused &&
      typeof this.video.requestVideoFrameCallback === 'function'
    ) {
      this.cancelPendingSeekRvfc();
      this.pendingSeekRvfcId = this.video.requestVideoFrameCallback(this.onPausedSeekFrame);
    }
  };

  private readonly onPausedSeekFrame = (
    _now: DOMHighResTimeStamp,
    metadata: VideoFrameMetadataLike,
  ): void => {
    this.pendingSeekRvfcId = null;
    if (this.destroyed || !this.instance || !this.video) return;
    if (typeof metadata?.width === 'number' && metadata.width > 0) {
      this.lastFrameWidth = metadata.width;
    }
    if (typeof metadata?.height === 'number' && metadata.height > 0) {
      this.lastFrameHeight = metadata.height;
    }
    const mediaTime =
      typeof metadata?.mediaTime === 'number' && Number.isFinite(metadata.mediaTime)
        ? metadata.mediaTime
        : this.resolveCurrentMediaTimeSec();
    if (mediaTime !== null) {
      this.triggerManualRender(
        this.instance,
        mediaTime,
        true,
        typeof metadata?.expectedDisplayTime === 'number'
          ? metadata.expectedDisplayTime
          : undefined,
      );
    }
  };

  private readonly onLayoutChange = (): void => {
    if (this.destroyed || !this.instance) return;
    this.resize(true);
  };

  private resolveCurrentMediaTimeSec(): number | null {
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
