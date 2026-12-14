// Blu-ray PGS (.sup) bitmap subtitle adapter: drives chunked manifest/window
// or full-file PgsCanvasRenderer lifecycle, offset, videoFit, and fallback.

import {
  PgsCanvasRenderer,
  type PgsCanvasRendererOptions,
  type SubtitleVideoFitMode,
} from '../pgs/renderer.ts';
import { disableClientPGS } from '../subtitleCapabilities.ts';
import {
  isTransientSubtitleFetchError,
  type PgsSubtitleSource,
  type SubtitleAdapter,
  type SubtitleAdapterMountContext,
  type SubtitleAdapterUpdateState,
} from './types.ts';

export interface PgsRendererLike {
  load(): Promise<void>;
  setTimeOffsetMs(offsetMs: number): void;
  setVideoFit(fit: SubtitleVideoFitMode): void;
  dispose(): void;
}

export interface PgsSubtitleAdapterDeps {
  readonly createRenderer?: (options: PgsCanvasRendererOptions) => PgsRendererLike;
  readonly resolveWindowUrl?: (rawUrl: string) => string;
  readonly disablePgs?: () => void;
}

export class PgsSubtitleAdapter implements SubtitleAdapter {
  readonly kind = 'pgs' as const;

  private readonly source: PgsSubtitleSource;
  private readonly createRenderer: (options: PgsCanvasRendererOptions) => PgsRendererLike;
  private readonly resolveWindowUrl?: (rawUrl: string) => string;
  private readonly disablePgs: () => void;
  private readonly abortController = new AbortController();

  private renderer: PgsRendererLike | null = null;
  private destroyed = false;

  constructor(source: PgsSubtitleSource, deps: PgsSubtitleAdapterDeps = {}) {
    this.source = source;
    this.createRenderer = deps.createRenderer ?? ((opts) => new PgsCanvasRenderer(opts));
    this.resolveWindowUrl = deps.resolveWindowUrl;
    this.disablePgs = deps.disablePgs ?? disableClientPGS;
  }

  mount(ctx: SubtitleAdapterMountContext): void {
    if (this.destroyed) return;
    ctx.assHost?.replaceChildren();
    ctx.onVttBlobUrlChange('');

    if (!ctx.bitmapCanvas) {
      return;
    }

    const options: PgsCanvasRendererOptions =
      this.source.origin === 'local'
        ? {
            video: ctx.video,
            canvas: ctx.bitmapCanvas,
            url: this.source.url,
            timeOffsetMs: ctx.offsetMs,
            videoFit: ctx.videoFit,
          }
        : {
            video: ctx.video,
            canvas: ctx.bitmapCanvas,
            url: this.source.url,
            manifestUrl: this.source.manifestUrl,
            resolveWindowUrl: this.resolveWindowUrl,
            timeOffsetMs: ctx.offsetMs,
            videoFit: ctx.videoFit,
          };

    const renderer = this.createRenderer(options);
    this.renderer = renderer;

    void renderer.load().catch((err) => {
      if (this.destroyed || this.abortController.signal.aborted) return;
      if (this.source.origin === 'local') {
        ctx.onNotify(
          err instanceof Error
            ? `Local PGS render error: ${err.message}`
            : 'Unable to render local PGS subtitle.',
        );
        return;
      }
      if (isTransientSubtitleFetchError(err)) {
        ctx.onNotify(
          err instanceof Error
            ? `Temporary PGS subtitle network error (${err.message}).`
            : 'Temporary PGS subtitle network error.',
        );
        return;
      }
      this.disablePgs();
      ctx.onNotify(
        err instanceof Error
          ? `Client PGS subtitle fallback: ${err.message}`
          : 'Client PGS subtitle failed; switching to server fallback.',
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
    // PgsCanvasRenderer manages its own ResizeObserver and window resize listener.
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
