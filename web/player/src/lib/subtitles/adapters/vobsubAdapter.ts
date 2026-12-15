// DVD VobSub (GVOB) bitmap subtitle adapter: drives VobSubCanvasRenderer
// lifecycle, live timing offset, videoFit alignment, and circuit-breaker fallback.

import { VobSubCanvasRenderer, type VobSubCanvasRendererOptions } from '../vobsub/renderer.ts';
import { disableClientVobSub } from '../subtitleCapabilities.ts';
import { BitmapSubtitleAdapterBase, type BitmapRendererLike } from './bitmapAdapter.ts';
import type { SubtitleAdapterMountContext, VobSubSubtitleSource } from './types.ts';

export type VobSubRendererLike = BitmapRendererLike;

export interface VobSubSubtitleAdapterDeps {
  readonly createRenderer?: (options: VobSubCanvasRendererOptions) => VobSubRendererLike;
  readonly disableVobSub?: () => void;
}

export class VobSubSubtitleAdapter extends BitmapSubtitleAdapterBase {
  readonly kind = 'vobsub' as const;

  private readonly source: VobSubSubtitleSource;
  private readonly createRenderer: (options: VobSubCanvasRendererOptions) => VobSubRendererLike;

  constructor(source: VobSubSubtitleSource, deps: VobSubSubtitleAdapterDeps = {}) {
    super({
      label: 'VobSub',
      transientErrorPrefix: 'Temporary VobSub network error',
      origin: source.origin,
      disableClient: deps.disableVobSub ?? disableClientVobSub,
    });
    this.source = source;
    this.createRenderer = deps.createRenderer ?? ((opts) => new VobSubCanvasRenderer(opts));
  }

  protected createRendererForMount(
    ctx: SubtitleAdapterMountContext & { readonly bitmapCanvas: HTMLCanvasElement },
  ): VobSubRendererLike {
    return this.createRenderer({
      video: ctx.video,
      canvas: ctx.bitmapCanvas,
      url: this.source.url,
      timeOffsetMs: ctx.offsetMs,
      videoFit: ctx.videoFit,
    });
  }
}
