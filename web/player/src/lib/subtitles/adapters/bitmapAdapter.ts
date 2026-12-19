// Shared lifecycle, timing offset, videoFit, and circuit-breaker fallback base
// for bitmap subtitle adapters (Blu-ray PGS and DVD VobSub).

import type { SubtitleVideoFitMode } from '../bitmap/renderer.ts';
import {
  isTransientSubtitleFetchError,
  type SubtitleAdapter,
  type SubtitleAdapterMountContext,
  type SubtitleAdapterUpdateState,
} from './types.ts';

export interface BitmapRendererLike {
  load(): Promise<void>;
  setTimeOffsetMs(offsetMs: number): void;
  setVideoFit(fit: SubtitleVideoFitMode): void;
  dispose(): void;
}

export interface BitmapSubtitleAdapterConfig {
  readonly label: string;
  readonly transientErrorPrefix: string;
  readonly origin: 'server' | 'local';
  readonly disableClient: () => void;
}

export abstract class BitmapSubtitleAdapterBase implements SubtitleAdapter {
  abstract readonly kind: 'pgs' | 'vobsub';

  private readonly config: BitmapSubtitleAdapterConfig;
  private readonly abortController = new AbortController();
  private renderer: BitmapRendererLike | null = null;
  private destroyed = false;

  protected constructor(config: BitmapSubtitleAdapterConfig) {
    this.config = config;
  }

  protected getRenderer(): BitmapRendererLike | null {
    return this.renderer;
  }

  protected isDestroyed(): boolean {
    return this.destroyed;
  }

  protected abstract createRendererForMount(
    ctx: SubtitleAdapterMountContext & { readonly bitmapCanvas: HTMLCanvasElement },
  ): BitmapRendererLike;

  mount(ctx: SubtitleAdapterMountContext): void {
    if (this.destroyed) return;
    ctx.assHost?.replaceChildren();
    ctx.onVttBlobUrlChange('');
    ctx.onVttLinesChange?.([]);

    if (!ctx.bitmapCanvas) {
      return;
    }

    const renderer = this.createRendererForMount({
      ...ctx,
      bitmapCanvas: ctx.bitmapCanvas,
    });
    this.renderer = renderer;

    void renderer.load().catch((err) => {
      if (this.destroyed || this.abortController.signal.aborted) return;
      const { label, transientErrorPrefix, origin, disableClient } = this.config;
      if (origin === 'local') {
        ctx.onNotify(
          err instanceof Error
            ? `本地 ${label} 字幕渲染失败：${err.message}`
            : `无法渲染本地 ${label} 字幕。`,
        );
        return;
      }
      if (isTransientSubtitleFetchError(err)) {
        ctx.onNotify(
          err instanceof Error
            ? `${transientErrorPrefix}（${err.message}）。`
            : `${transientErrorPrefix}。`,
        );
        return;
      }
      disableClient();
      ctx.onNotify(
        err instanceof Error
          ? `客户端 ${label} 字幕加载失败，已切换服务端回退：${err.message}`
          : `客户端 ${label} 字幕加载失败，正在切换服务端回退。`,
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
    // BitmapSubtitleOverlayRenderer manages its own ResizeObserver and window resize listener.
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
