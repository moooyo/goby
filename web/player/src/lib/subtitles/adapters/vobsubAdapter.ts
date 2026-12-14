// DVD VobSub (GVOB) bitmap subtitle adapter: drives VobSubCanvasRenderer
// lifecycle, live timing offset, videoFit alignment, and circuit-breaker fallback.

import type { SubtitleVideoFitMode } from '../pgs/renderer.ts';
import {
  VobSubCanvasRenderer,
  type VobSubCanvasRendererOptions,
} from '../vobsub/renderer.ts';
import { disableClientVobSub } from '../subtitleCapabilities.ts';
import {
  isTransientSubtitleFetchError,
  type SubtitleAdapter,
  type SubtitleAdapterMountContext,
  type SubtitleAdapterUpdateState,
  type VobSubSubtitleSource,
} from './types.ts';

export interface VobSubRendererLike {
  load(): Promise<void>;
  setTimeOffsetMs(offsetMs: number): void;
  setVideoFit(fit: SubtitleVideoFitMode): void;
  dispose(): void;
}

export interface VobSubSubtitleAdapterDeps {
  readonly createRenderer?: (options: VobSubCanvasRendererOptions) => VobSubRendererLike;
  readonly disableVobSub?: () => void;
}

export class VobSubSubtitleAdapter implements SubtitleAdapter {
  readonly kind = 'vobsub' as const;

  private readonly source: VobSubSubtitleSource;
  private readonly createRenderer: (options: VobSubCanvasRendererOptions) => VobSubRendererLike;
  private readonly disableVobSub: () => void;
  private readonly abortController = new AbortController();

  private renderer: VobSubRendererLike | null = null;
  private destroyed = false;

  constructor(source: VobSubSubtitleSource, deps: VobSubSubtitleAdapterDeps = {}) {
    this.source = source;
    this.createRenderer = deps.createRenderer ?? ((opts) => new VobSubCanvasRenderer(opts));
    this.disableVobSub = deps.disableVobSub ?? disableClientVobSub;
  }

  mount(ctx: SubtitleAdapterMountContext): void {
    if (this.destroyed) return;
    ctx.assHost?.replaceChildren();
    ctx.onVttBlobUrlChange('');

    if (!ctx.bitmapCanvas) {
      return;
    }

    const renderer = this.createRenderer({
      video: ctx.video,
      canvas: ctx.bitmapCanvas,
      url: this.source.url,
      timeOffsetMs: ctx.offsetMs,
      videoFit: ctx.videoFit,
    });
    this.renderer = renderer;

    void renderer.load().catch((err) => {
      if (this.destroyed || this.abortController.signal.aborted) return;
      if (isTransientSubtitleFetchError(err)) {
        ctx.onNotify(
          err instanceof Error
            ? `Temporary VobSub network error (${err.message}).`
            : 'Temporary VobSub network error.',
        );
        return;
      }
      this.disableVobSub();
      ctx.onNotify(
        err instanceof Error
          ? `Client VobSub subtitle fallback: ${err.message}`
          : 'Client VobSub subtitle failed; switching to server fallback.',
      );
      ctx.onFallbackRenegotiate();
    });
  }

  update(state: SubtitleAdapterUpdateState): void {
    if (this.destroyed) return;
    if (state.offsetMs !== undefined) {
      this.setOffset(state.offsetMs);
    }
    if (state.videoFit !== undefined) {
      this.renderer?.setVideoFit(state.videoFit);
    }
  }

  setOffset(offsetMs: number): void {
    if (this.destroyed) return;
    this.renderer?.setTimeOffsetMs(offsetMs);
  }

  resize(): void {
    // VobSubCanvasRenderer manages its own ResizeObserver and window resize listener.
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.abortController.abort();
    const renderer = this.renderer;
    this.renderer = null;
    renderer?.dispose();
  }
}
