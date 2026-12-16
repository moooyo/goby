// Hardware-accelerated Canvas 2D ImageBitmap subtitle compositor for Blu-ray PGS
// and DVD VobSub. Renders Worker-decoded ImageBitmaps (or RGBA/ImageData fallback)
// onto a HiDPI-scaled 2D canvas with high-quality bilinear scaling and window clipping.

import type { VideoContentRect } from './bitmap/renderer.ts';

export type GpuCompositorBackend = 'canvas2d';

export interface SubtitleRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export type BitmapTextureSource =
  | {
      readonly kind: 'rgba';
      readonly data: Uint8ClampedArray;
      readonly width: number;
      readonly height: number;
    }
  | {
      readonly kind: 'imageData';
      readonly imageData: ImageData;
    }
  | {
      readonly kind: 'imageBitmap';
      readonly bitmap: ImageBitmap;
      readonly width: number;
      readonly height: number;
    };

export interface SubtitleBitmapItem {
  /** Stable identity key retained by bitmap subtitle track sources. */
  readonly cacheKey: object | string;
  /** Natural bitmap width in subtitle pixels. */
  readonly sourceWidth: number;
  /** Natural bitmap height in subtitle pixels. */
  readonly sourceHeight: number;
  /** Placement X in subtitle logical coordinate space. */
  readonly x: number;
  /** Placement Y in subtitle logical coordinate space. */
  readonly y: number;
  /** Logical subtitle coordinate space width (e.g. 1920 for PGS, 720 for VobSub). */
  readonly subtitleSpaceWidth: number;
  /** Logical subtitle coordinate space height (e.g. 1080 for PGS, 480 for VobSub). */
  readonly subtitleSpaceHeight: number;
  /** Optional source crop rectangle in bitmap pixel coordinates (PGS PCS crop). */
  readonly crop?: SubtitleRect | null;
  /** Optional clip rectangle in subtitle logical coordinate space (PGS WDS window). */
  readonly clipRect?: SubtitleRect | null;
  /** Eager bitmap source when already decoded. */
  readonly source?: BitmapTextureSource | null;
  /** Lazy bitmap decoder invoked on draw. */
  readonly decodeSource?: () => BitmapTextureSource | null;
}

export interface SubtitleQuadTransform {
  /** Destination rectangle in canvas backing pixels (top-left origin). */
  readonly dx: number;
  readonly dy: number;
  readonly dw: number;
  readonly dh: number;
  /** Source crop rectangle in bitmap pixels. */
  readonly sx: number;
  readonly sy: number;
  readonly sw: number;
  readonly sh: number;
  /** Optional clip rectangle in canvas backing pixels (top-left origin). */
  readonly clipPixels: SubtitleRect | null;
}

export interface GpuSubtitleCompositorOptions {
  readonly canvas: HTMLCanvasElement;
}

/**
 * Pure geometric projection from subtitle logical coordinates through a rendered
 * video content rect into canvas backing pixels.
 */
export function computeSubtitleQuadTransform(
  item: Pick<
    SubtitleBitmapItem,
    | 'sourceWidth'
    | 'sourceHeight'
    | 'x'
    | 'y'
    | 'subtitleSpaceWidth'
    | 'subtitleSpaceHeight'
    | 'crop'
    | 'clipRect'
  >,
  contentRect: VideoContentRect,
  canvasWidth: number,
  canvasHeight: number,
): SubtitleQuadTransform | null {
  if (
    item.sourceWidth <= 0 ||
    item.sourceHeight <= 0 ||
    item.subtitleSpaceWidth <= 0 ||
    item.subtitleSpaceHeight <= 0 ||
    contentRect.width <= 0 ||
    contentRect.height <= 0 ||
    canvasWidth <= 0 ||
    canvasHeight <= 0
  ) {
    return null;
  }

  let sx = 0;
  let sy = 0;
  let sw = item.sourceWidth;
  let sh = item.sourceHeight;
  if (item.crop) {
    sx = Math.max(0, Math.min(item.sourceWidth, item.crop.x));
    sy = Math.max(0, Math.min(item.sourceHeight, item.crop.y));
    sw = Math.max(0, Math.min(item.sourceWidth - sx, item.crop.width));
    sh = Math.max(0, Math.min(item.sourceHeight - sy, item.crop.height));
  }
  if (sw <= 0 || sh <= 0) {
    return null;
  }

  const scaleX = contentRect.width / item.subtitleSpaceWidth;
  const scaleY = contentRect.height / item.subtitleSpaceHeight;
  const dx = contentRect.x + item.x * scaleX;
  const dy = contentRect.y + item.y * scaleY;
  const dw = sw * scaleX;
  const dh = sh * scaleY;

  let clipPixels: SubtitleRect | null = null;
  if (item.clipRect && item.clipRect.width > 0 && item.clipRect.height > 0) {
    clipPixels = {
      x: contentRect.x + item.clipRect.x * scaleX,
      y: contentRect.y + item.clipRect.y * scaleY,
      width: item.clipRect.width * scaleX,
      height: item.clipRect.height * scaleY,
    };
  }

  return { dx, dy, dw, dh, sx, sy, sw, sh, clipPixels };
}

/**
 * Hardware-accelerated Canvas 2D ImageBitmap subtitle compositor.
 */
export class GpuSubtitleCompositor {
  readonly backend: GpuCompositorBackend = 'canvas2d';

  private readonly canvas: HTMLCanvasElement;
  private ctx2d: CanvasRenderingContext2D | null;
  private scratchCanvas: HTMLCanvasElement | null = null;
  private scratchCtx: CanvasRenderingContext2D | null = null;
  private disposed = false;

  constructor(options: GpuSubtitleCompositorOptions) {
    this.canvas = options.canvas;
    this.ctx2d = this.canvas.getContext('2d', { alpha: true });
  }

  resize(width: number, height: number): void {
    if (this.disposed) return;
    const nextW = Math.max(1, Math.round(width));
    const nextH = Math.max(1, Math.round(height));
    if (this.canvas.width !== nextW || this.canvas.height !== nextH) {
      this.canvas.width = nextW;
      this.canvas.height = nextH;
    }
  }

  clear(): void {
    if (this.disposed || !this.ctx2d) return;
    if (this.canvas.width > 0 && this.canvas.height > 0) {
      this.ctx2d.clearRect(0, 0, this.canvas.width, this.canvas.height);
    }
  }

  render(
    items: readonly SubtitleBitmapItem[],
    contentRect: VideoContentRect,
    canvasWidth: number,
    canvasHeight: number,
  ): void {
    if (this.disposed || !this.ctx2d || canvasWidth <= 0 || canvasHeight <= 0) return;

    this.resize(canvasWidth, canvasHeight);
    const ctx = this.ctx2d;
    ctx.clearRect(0, 0, this.canvas.width, this.canvas.height);
    if (items.length === 0) return;

    ctx.imageSmoothingEnabled = true;
    ctx.imageSmoothingQuality = 'high';

    for (const item of items) {
      const quad = computeSubtitleQuadTransform(item, contentRect, canvasWidth, canvasHeight);
      if (!quad) continue;

      const drawSource = this.resolveDrawSource(item.source ?? item.decodeSource?.() ?? null);
      if (!drawSource) continue;

      if (quad.clipPixels) {
        ctx.save();
        ctx.beginPath();
        ctx.rect(
          quad.clipPixels.x,
          quad.clipPixels.y,
          quad.clipPixels.width,
          quad.clipPixels.height,
        );
        ctx.clip();
        ctx.drawImage(drawSource, quad.sx, quad.sy, quad.sw, quad.sh, quad.dx, quad.dy, quad.dw, quad.dh);
        ctx.restore();
      } else {
        ctx.drawImage(drawSource, quad.sx, quad.sy, quad.sw, quad.sh, quad.dx, quad.dy, quad.dw, quad.dh);
      }
    }
  }

  evict(_cacheKey?: object | string): void {
    // No GPU texture cache to evict; ImageBitmap lifetime is managed by track sources.
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    if (this.ctx2d && this.canvas.width > 0 && this.canvas.height > 0) {
      this.ctx2d.clearRect(0, 0, this.canvas.width, this.canvas.height);
    }
    this.canvas.width = 0;
    this.canvas.height = 0;
    this.ctx2d = null;
    if (this.scratchCanvas) {
      this.scratchCanvas.width = 0;
      this.scratchCanvas.height = 0;
    }
    this.scratchCanvas = null;
    this.scratchCtx = null;
  }

  private resolveDrawSource(source: BitmapTextureSource | null): CanvasImageSource | null {
    if (!source) return null;
    if (source.kind === 'imageBitmap') {
      return source.bitmap;
    }
    if (source.kind === 'imageData') {
      const scratch = this.ensureScratch2D(source.imageData.width, source.imageData.height);
      if (!scratch || !this.scratchCanvas) return null;
      scratch.putImageData(source.imageData, 0, 0);
      return this.scratchCanvas;
    }
    const expected = source.width * source.height * 4;
    if (source.width <= 0 || source.height <= 0 || source.data.length < expected) {
      return null;
    }
    const scratch = this.ensureScratch2D(source.width, source.height);
    if (!scratch || !this.scratchCanvas) return null;
    const rgba =
      source.data.length === expected
        ? (source.data as Uint8ClampedArray<ArrayBuffer>)
        : new Uint8ClampedArray(source.data.buffer as ArrayBuffer, source.data.byteOffset, expected);
    scratch.putImageData(new ImageData(rgba, source.width, source.height), 0, 0);
    return this.scratchCanvas;
  }

  private ensureScratch2D(width: number, height: number): CanvasRenderingContext2D | null {
    if (!this.scratchCanvas) {
      if (typeof document === 'undefined' || typeof document.createElement !== 'function') {
        return null;
      }
      this.scratchCanvas = document.createElement('canvas');
      this.scratchCtx = this.scratchCanvas.getContext('2d');
    }
    if (!this.scratchCanvas || !this.scratchCtx) {
      return null;
    }
    if (this.scratchCanvas.width !== width || this.scratchCanvas.height !== height) {
      this.scratchCanvas.width = width;
      this.scratchCanvas.height = height;
    }
    return this.scratchCtx;
  }
}
