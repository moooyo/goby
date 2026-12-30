// Blu-ray PGS (.sup) bitmap subtitle adapter: drives chunked manifest/window
// or full-file PgsCanvasRenderer lifecycle, offset, videoFit, and fallback.

import {
  PgsCanvasRenderer,
  type PgsCanvasRendererOptions,
  type PgsTrackSourceUpdate,
} from '../pgs/renderer.ts';
import { disableClientPGS } from '../subtitleCapabilities.ts';
import { BitmapSubtitleAdapterBase, type BitmapRendererLike } from './bitmapAdapter.ts';
import type {
  PgsSubtitleSource,
  SubtitleAdapterMountContext,
  SubtitleAdapterUpdateState,
} from './types.ts';

export interface PgsRendererLike extends BitmapRendererLike {
  updateSource?(next: PgsTrackSourceUpdate): void;
  updateWindowTemplate?(template: string): void;
}

export interface PgsSubtitleAdapterDeps {
  readonly createRenderer?: (options: PgsCanvasRendererOptions) => PgsRendererLike;
  readonly resolveWindowUrl?: (rawUrl: string) => string;
  readonly disablePgs?: () => void;
}

export class PgsSubtitleAdapter extends BitmapSubtitleAdapterBase {
  readonly kind = 'pgs' as const;

  private source: PgsSubtitleSource;
  private readonly createRenderer: (options: PgsCanvasRendererOptions) => PgsRendererLike;
  private readonly resolveWindowUrl?: (rawUrl: string) => string;

  constructor(source: PgsSubtitleSource, deps: PgsSubtitleAdapterDeps = {}) {
    super({
      label: 'PGS',
      transientErrorPrefix: 'PGS 字幕网络暂时异常',
      origin: source.origin,
      disableClient: deps.disablePgs ?? disableClientPGS,
    });
    this.source = source;
    this.createRenderer = deps.createRenderer ?? ((opts) => new PgsCanvasRenderer(opts));
    this.resolveWindowUrl = deps.resolveWindowUrl;
  }

  override update(state: SubtitleAdapterUpdateState): void {
    if (this.isDestroyed()) return;
    if (state.source && state.source.kind === 'pgs') {
      this.source = state.source;
      if (state.source.origin === 'server') {
        const renderer = this.getRenderer() as PgsRendererLike | null;
        renderer?.updateSource?.({
          url: state.source.url,
          manifestUrl: state.source.manifestUrl,
        });
      }
    }
    super.update(state);
  }

  protected createRendererForMount(
    ctx: SubtitleAdapterMountContext & { readonly bitmapCanvas: HTMLCanvasElement },
  ): PgsRendererLike {
    const options: PgsCanvasRendererOptions =
      this.source.origin === 'local'
        ? {
            video: ctx.video,
            canvas: ctx.bitmapCanvas,
            url: this.source.url,
            initialTimeSec: ctx.initialTimeSec,
            timeOffsetMs: ctx.offsetMs,
            videoFit: ctx.videoFit,
          }
        : {
            video: ctx.video,
            canvas: ctx.bitmapCanvas,
            url: this.source.url,
            manifestUrl: this.source.manifestUrl,
            resolveWindowUrl: this.resolveWindowUrl,
            initialTimeSec: ctx.initialTimeSec,
            timeOffsetMs: ctx.offsetMs,
            videoFit: ctx.videoFit,
          };
    return this.createRenderer(options);
  }
}
