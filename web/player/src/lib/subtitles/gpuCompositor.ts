// Zero-dependency GPU bitmap subtitle compositor for Blu-ray PGS and DVD VobSub.
// Prefers WebGL2 -> WebGL1 with bounded LRU WebGLTexture caching (zero per-frame
// CPU putImageData / re-upload while a cue remains active), premultiplied alpha
// hardware bilinear scaling, and automatic Canvas 2D fallback & context-loss recovery.

import type { VideoContentRect } from './bitmap/renderer.ts';

export type GpuCompositorBackend = 'webgl2' | 'webgl' | 'canvas2d';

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
  /**
   * Stable identity key for GPU texture caching. Reusing the same key across
   * frames reuses the uploaded WebGLTexture with zero CPU copy or re-upload.
   */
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
  /** Lazy bitmap decoder invoked only on GPU texture cache miss or Canvas 2D draw. */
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
  /** NDC vertex rect: [ndcLeft, ndcTop, ndcWidth, ndcHeight] (ndcHeight is negative downward). */
  readonly posRect: readonly [number, number, number, number];
  /** Normalized UV rect: [u0, v0, uSpan, vSpan]. */
  readonly uvRect: readonly [number, number, number, number];
  /** Optional clip rectangle in canvas backing pixels (top-left origin). */
  readonly clipPixels: SubtitleRect | null;
}

export interface GpuSubtitleCompositorOptions {
  readonly canvas: HTMLCanvasElement;
  /** Bounded LRU WebGLTexture cache capacity (default: 16). */
  readonly maxCachedTextures?: number;
  /** Optional hook invoked after a WebGL context loss transitions to fallback. */
  readonly onContextLost?: () => void;
  /** Optional hook invoked after a WebGL context is restored and ready to repaint. */
  readonly onContextRestored?: () => void;
}

interface CachedGlTexture {
  readonly texture: WebGLTexture;
  readonly width: number;
  readonly height: number;
}

const DEFAULT_MAX_CACHED_TEXTURES = 16;

const GL_CONTEXT_ATTRS: WebGLContextAttributes = {
  alpha: true,
  antialias: false,
  depth: false,
  stencil: false,
  premultipliedAlpha: true,
  preserveDrawingBuffer: false,
  powerPreference: 'low-power',
};

// Compatible with both WebGL2 and WebGL1 (GLSL ES 1.00).
const VERTEX_SHADER_SOURCE = `
attribute vec2 a_unit;
uniform vec4 u_posRect;
uniform vec4 u_uvRect;
varying vec2 v_uv;
void main() {
  gl_Position = vec4(u_posRect.xy + a_unit * u_posRect.zw, 0.0, 1.0);
  v_uv = u_uvRect.xy + a_unit * u_uvRect.zw;
}
`;

const FRAGMENT_SHADER_SOURCE = `
precision mediump float;
uniform sampler2D u_tex;
varying vec2 v_uv;
void main() {
  gl_FragColor = texture2D(u_tex, v_uv);
}
`;

function isWebGLContextLike(ctx: unknown): ctx is WebGLRenderingContext {
  if (!ctx || typeof ctx !== 'object') return false;
  const c = ctx as Partial<WebGLRenderingContext>;
  return (
    typeof c.createShader === 'function' &&
    typeof c.createProgram === 'function' &&
    typeof c.createBuffer === 'function' &&
    typeof c.createTexture === 'function' &&
    typeof c.texImage2D === 'function' &&
    typeof c.drawArrays === 'function'
  );
}

/**
 * Pure geometric projection from subtitle logical coordinates through a rendered
 * video content rect into both canvas backing pixels and WebGL NDC/UV coordinates.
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

  const ndcLeft = (dx / canvasWidth) * 2 - 1;
  const ndcRight = ((dx + dw) / canvasWidth) * 2 - 1;
  const ndcTop = 1 - (dy / canvasHeight) * 2;
  const ndcBottom = 1 - ((dy + dh) / canvasHeight) * 2;

  const u0 = sx / item.sourceWidth;
  const v0 = sy / item.sourceHeight;
  const uSpan = sw / item.sourceWidth;
  const vSpan = sh / item.sourceHeight;

  let clipPixels: SubtitleRect | null = null;
  if (item.clipRect && item.clipRect.width > 0 && item.clipRect.height > 0) {
    clipPixels = {
      x: contentRect.x + item.clipRect.x * scaleX,
      y: contentRect.y + item.clipRect.y * scaleY,
      width: item.clipRect.width * scaleX,
      height: item.clipRect.height * scaleY,
    };
  }

  return {
    dx,
    dy,
    dw,
    dh,
    sx,
    sy,
    sw,
    sh,
    posRect: [ndcLeft, ndcTop, ndcRight - ndcLeft, ndcBottom - ndcTop],
    uvRect: [u0, v0, uSpan, vSpan],
    clipPixels,
  };
}

/**
 * Reusable WebGL2 / WebGL1 / Canvas 2D bitmap subtitle compositor.
 */
export class GpuSubtitleCompositor {
  private readonly canvas: HTMLCanvasElement;
  private readonly maxCachedTextures: number;
  private readonly onContextLostCallback?: () => void;
  private readonly onContextRestoredCallback?: () => void;

  private _backend: GpuCompositorBackend = 'canvas2d';
  private preferredGlBackend: 'webgl2' | 'webgl' | null = null;
  private gl: WebGLRenderingContext | null = null;
  private program: WebGLProgram | null = null;
  private quadBuffer: WebGLBuffer | null = null;
  private aUnitLoc = -1;
  private uPosRectLoc: WebGLUniformLocation | null = null;
  private uUvRectLoc: WebGLUniformLocation | null = null;
  private uTexLoc: WebGLUniformLocation | null = null;
  private glContextLost = false;
  private glListenersAttached = false;

  private readonly textureCache = new Map<object | string, CachedGlTexture>();

  // Canvas 2D fallback state (direct on primary canvas or sibling overlay during WebGL loss).
  private ctx2d: CanvasRenderingContext2D | null = null;
  private fallbackCanvas: HTMLCanvasElement | null = null;
  private scratchCanvas: HTMLCanvasElement | null = null;
  private scratchCtx: CanvasRenderingContext2D | null = null;

  private disposed = false;

  constructor(options: GpuSubtitleCompositorOptions) {
    this.canvas = options.canvas;
    this.maxCachedTextures = Math.max(
      1,
      Math.floor(options.maxCachedTextures ?? DEFAULT_MAX_CACHED_TEXTURES),
    );
    this.onContextLostCallback = options.onContextLost;
    this.onContextRestoredCallback = options.onContextRestored;

    if (!this.tryInitWebGL('webgl2') && !this.tryInitWebGL('webgl')) {
      if (!this.activateCanvas2DFallback()) {
        throw new Error('Unable to acquire WebGL or 2D canvas context for bitmap subtitles');
      }
    }
  }

  /** Currently active rendering backend (`'webgl2' | 'webgl' | 'canvas2d'`). */
  get backend(): GpuCompositorBackend {
    return this._backend;
  }

  /** Number of GPU textures currently resident in the bounded LRU cache. */
  get cachedTextureCount(): number {
    return this.textureCache.size;
  }

  /**
   * Ensures the active canvas backing store matches `(width, height)` in pixels
   * and updates the WebGL viewport when using a GPU backend.
   * Returns true if the canvas dimensions changed.
   */
  resize(width: number, height: number): boolean {
    if (this.disposed) return false;
    const w = Math.max(0, Math.round(width));
    const h = Math.max(0, Math.round(height));
    const target = this.activeCanvas();
    const changed = target.width !== w || target.height !== h;
    if (changed) {
      target.width = w;
      target.height = h;
    }
    if (this.isGlReady() && w > 0 && h > 0) {
      this.gl!.viewport(0, 0, w, h);
    }
    return changed;
  }

  /** Clears the active subtitle canvas to fully transparent black. */
  clear(): void {
    if (this.disposed) return;

    if (this.isGlReady()) {
      const gl = this.gl!;
      gl.disable(gl.SCISSOR_TEST);
      gl.clearColor(0, 0, 0, 0);
      gl.clear(gl.COLOR_BUFFER_BIT);
      return;
    }

    const target = this.activeCanvas();
    if (this.ctx2d && target.width > 0 && target.height > 0) {
      this.ctx2d.clearRect(0, 0, target.width, target.height);
    }
  }

  /**
   * Removes a single cached GPU texture (e.g. when a PGS sliding window is evicted)
   * and immediately frees its VRAM handle.
   */
  evict(cacheKey: object | string): void {
    const entry = this.textureCache.get(cacheKey);
    if (!entry) return;
    this.textureCache.delete(cacheKey);
    if (this.gl && !this.glContextLost) {
      this.gl.deleteTexture(entry.texture);
    }
  }

  /** Deletes all cached GPU textures immediately. */
  clearTextureCache(): void {
    if (this.gl && !this.glContextLost) {
      for (const entry of this.textureCache.values()) {
        this.gl.deleteTexture(entry.texture);
      }
    }
    this.textureCache.clear();
  }

  /**
   * Composites one or more subtitle bitmap items onto the canvas using exact
   * video content rectangle projection (`contentRect` in canvas backing pixels).
   */
  render(
    items: readonly SubtitleBitmapItem[],
    contentRect: VideoContentRect,
    canvasWidth: number,
    canvasHeight: number,
  ): void {
    if (this.disposed) return;

    const backingW = Math.max(1, Math.round(canvasWidth));
    const backingH = Math.max(1, Math.round(canvasHeight));
    const resized = this.resize(backingW, backingH);

    if (this.isGlReady()) {
      this.renderWebGL(items, contentRect, backingW, backingH);
      return;
    }

    // If GL was silently lost without the event firing yet, fall back cleanly.
    if (this.gl && typeof this.gl.isContextLost === 'function' && this.gl.isContextLost()) {
      this.handleGlLossTransition();
    }

    if (this.ctx2d) {
      if (!resized) {
        this.ctx2d.clearRect(0, 0, backingW, backingH);
      }
      if (items.length > 0 && contentRect.width > 0 && contentRect.height > 0) {
        this.renderCanvas2D(items, contentRect, backingW, backingH);
      }
    }
  }

  /**
   * Releases all GPU textures, VBOs, shader programs, fallback/scratch canvases,
   * and WebGL context event listeners, and shrinks the canvas backing store to 0x0.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;

    this.detachGlContextListeners();

    if (this.gl && !this.glContextLost) {
      const gl = this.gl;
      if (typeof gl.isContextLost !== 'function' || !gl.isContextLost()) {
        gl.disable(gl.SCISSOR_TEST);
        gl.clearColor(0, 0, 0, 0);
        gl.clear(gl.COLOR_BUFFER_BIT);
        for (const entry of this.textureCache.values()) {
          gl.deleteTexture(entry.texture);
        }
        if (this.quadBuffer) {
          gl.deleteBuffer(this.quadBuffer);
        }
        if (this.program) {
          gl.deleteProgram(this.program);
        }
      }
    } else if (this.ctx2d) {
      const target = this.activeCanvas();
      if (target.width > 0 && target.height > 0) {
        this.ctx2d.clearRect(0, 0, target.width, target.height);
      }
    }

    this.textureCache.clear();
    this.quadBuffer = null;
    this.program = null;
    this.aUnitLoc = -1;
    this.uPosRectLoc = null;
    this.uUvRectLoc = null;
    this.uTexLoc = null;
    this.gl = null;
    this.preferredGlBackend = null;

    this.removeFallbackCanvas();

    if (this.scratchCanvas) {
      this.scratchCanvas.width = 0;
      this.scratchCanvas.height = 0;
      this.scratchCanvas = null;
      this.scratchCtx = null;
    }

    this.ctx2d = null;
    // Shrink backing store to 0x0 to release GPU framebuffer memory.
    this.canvas.width = 0;
    this.canvas.height = 0;
  }

  private activeCanvas(): HTMLCanvasElement {
    return this.fallbackCanvas ?? this.canvas;
  }

  private isGlReady(): boolean {
    if (!this.gl || !this.program || !this.quadBuffer || this.glContextLost) {
      return false;
    }
    if (typeof this.gl.isContextLost === 'function' && this.gl.isContextLost()) {
      return false;
    }
    return true;
  }

  private tryInitWebGL(kind: 'webgl2' | 'webgl'): boolean {
    let rawCtx: unknown = null;
    try {
      rawCtx = this.canvas.getContext(kind, GL_CONTEXT_ATTRS);
    } catch {
      rawCtx = null;
    }
    if (!isWebGLContextLike(rawCtx)) {
      return false;
    }
    if (typeof rawCtx.isContextLost === 'function' && rawCtx.isContextLost()) {
      return false;
    }
    if (!this.initGlResources(rawCtx)) {
      return false;
    }
    this.gl = rawCtx;
    this.preferredGlBackend = kind;
    this._backend = kind;
    this.glContextLost = false;
    this.attachGlContextListeners();
    return true;
  }

  private initGlResources(gl: WebGLRenderingContext): boolean {
    const vs = this.compileShader(gl, gl.VERTEX_SHADER, VERTEX_SHADER_SOURCE);
    if (!vs) return false;

    const fs = this.compileShader(gl, gl.FRAGMENT_SHADER, FRAGMENT_SHADER_SOURCE);
    if (!fs) {
      gl.deleteShader(vs);
      return false;
    }

    const program = gl.createProgram();
    if (!program) {
      gl.deleteShader(vs);
      gl.deleteShader(fs);
      return false;
    }

    gl.attachShader(program, vs);
    gl.attachShader(program, fs);
    gl.linkProgram(program);

    const linked = Boolean(gl.getProgramParameter(program, gl.LINK_STATUS));
    gl.deleteShader(vs);
    gl.deleteShader(fs);

    if (!linked) {
      gl.deleteProgram(program);
      return false;
    }

    const aUnitLoc = gl.getAttribLocation(program, 'a_unit');
    const uPosRectLoc = gl.getUniformLocation(program, 'u_posRect');
    const uUvRectLoc = gl.getUniformLocation(program, 'u_uvRect');
    const uTexLoc = gl.getUniformLocation(program, 'u_tex');

    if (aUnitLoc < 0 || !uPosRectLoc || !uUvRectLoc || !uTexLoc) {
      gl.deleteProgram(program);
      return false;
    }

    const quadBuffer = gl.createBuffer();
    if (!quadBuffer) {
      gl.deleteProgram(program);
      return false;
    }

    // Static unit quad uploaded once: (0,0), (1,0), (0,1), (1,1) as TRIANGLE_STRIP.
    gl.bindBuffer(gl.ARRAY_BUFFER, quadBuffer);
    gl.bufferData(
      gl.ARRAY_BUFFER,
      new Float32Array([0, 0, 1, 0, 0, 1, 1, 1]),
      gl.STATIC_DRAW,
    );

    this.program = program;
    this.quadBuffer = quadBuffer;
    this.aUnitLoc = aUnitLoc;
    this.uPosRectLoc = uPosRectLoc;
    this.uUvRectLoc = uUvRectLoc;
    this.uTexLoc = uTexLoc;
    return true;
  }

  private compileShader(
    gl: WebGLRenderingContext,
    type: number,
    source: string,
  ): WebGLShader | null {
    const shader = gl.createShader(type);
    if (!shader) return null;
    gl.shaderSource(shader, source);
    gl.compileShader(shader);
    if (!gl.getShaderParameter(shader, gl.COMPILE_STATUS)) {
      gl.deleteShader(shader);
      return null;
    }
    return shader;
  }

  private activateCanvas2DFallback(): boolean {
    if (this.ctx2d) {
      this._backend = 'canvas2d';
      return true;
    }

    const direct =
      this.canvas.getContext('2d', { alpha: true, desynchronized: true }) ??
      this.canvas.getContext('2d');
    if (direct && !isWebGLContextLike(direct)) {
      this.ctx2d = direct;
      this._backend = 'canvas2d';
      return true;
    }

    // In real browsers, a <canvas> locked to WebGL returns null from getContext('2d').
    // Mount a temporary sibling overlay canvas if attached to a parent container.
    if (
      typeof document !== 'undefined' &&
      typeof document.createElement === 'function' &&
      this.canvas.parentElement
    ) {
      const sibling = document.createElement('canvas');
      sibling.className = this.canvas.className;
      sibling.style.pointerEvents = 'none';
      sibling.setAttribute('aria-hidden', 'true');
      sibling.dataset.subtitleLayer = 'bitmap-fallback';
      const ctx =
        sibling.getContext('2d', { alpha: true, desynchronized: true }) ?? sibling.getContext('2d');
      if (ctx) {
        this.canvas.parentElement.insertBefore(sibling, this.canvas.nextSibling);
        this.fallbackCanvas = sibling;
        this.ctx2d = ctx;
        this._backend = 'canvas2d';
        return true;
      }
    }

    return false;
  }

  private removeFallbackCanvas(): void {
    if (this.fallbackCanvas) {
      this.fallbackCanvas.width = 0;
      this.fallbackCanvas.height = 0;
      this.fallbackCanvas.remove();
      this.fallbackCanvas = null;
    }
  }

  private readonly onWebGLContextLost = (ev: Event): void => {
    if (typeof ev?.preventDefault === 'function') {
      ev.preventDefault();
    }
    if (this.disposed) return;
    this.handleGlLossTransition();
    this.onContextLostCallback?.();
  };

  private readonly onWebGLContextRestored = (): void => {
    if (this.disposed || !this.gl || !this.preferredGlBackend) return;
    this.glContextLost = false;
    this.textureCache.clear();
    if (this.initGlResources(this.gl)) {
      this.removeFallbackCanvas();
      this.ctx2d = null;
      this._backend = this.preferredGlBackend;
      this.onContextRestoredCallback?.();
    } else {
      this.glContextLost = true;
      this.activateCanvas2DFallback();
    }
  };

  private handleGlLossTransition(): void {
    this.glContextLost = true;
    this.textureCache.clear();
    this.program = null;
    this.quadBuffer = null;
    this.aUnitLoc = -1;
    this.uPosRectLoc = null;
    this.uUvRectLoc = null;
    this.uTexLoc = null;
    this.activateCanvas2DFallback();
  }

  private attachGlContextListeners(): void {
    if (this.glListenersAttached) return;
    if (typeof this.canvas.addEventListener !== 'function') return;
    this.canvas.addEventListener('webglcontextlost', this.onWebGLContextLost);
    this.canvas.addEventListener('webglcontextrestored', this.onWebGLContextRestored);
    this.glListenersAttached = true;
  }

  private detachGlContextListeners(): void {
    if (!this.glListenersAttached) return;
    if (typeof this.canvas.removeEventListener === 'function') {
      this.canvas.removeEventListener('webglcontextlost', this.onWebGLContextLost);
      this.canvas.removeEventListener('webglcontextrestored', this.onWebGLContextRestored);
    }
    this.glListenersAttached = false;
  }

  private getOrUploadTexture(
    gl: WebGLRenderingContext,
    item: SubtitleBitmapItem,
  ): WebGLTexture | null {
    const existing = this.textureCache.get(item.cacheKey);
    if (existing) {
      // Refresh LRU recency in O(1) without touching GPU state.
      this.textureCache.delete(item.cacheKey);
      this.textureCache.set(item.cacheKey, existing);
      return existing.texture;
    }

    const resolved = item.source ?? item.decodeSource?.() ?? null;
    if (!resolved) {
      return null;
    }

    const texture = gl.createTexture();
    if (!texture) {
      return null;
    }

    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, texture);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);
    gl.pixelStorei(gl.UNPACK_FLIP_Y_WEBGL, 0);
    // Premultiply straight RGBA on upload so hardware bilinear filtering never
    // blends transparent RGB into dark edge fringes.
    gl.pixelStorei(gl.UNPACK_PREMULTIPLY_ALPHA_WEBGL, 1);
    gl.pixelStorei(gl.UNPACK_ALIGNMENT, 1);

    let texW = 0;
    let texH = 0;
    if (resolved.kind === 'imageBitmap') {
      texW = resolved.width;
      texH = resolved.height;
      if (texW <= 0 || texH <= 0) {
        gl.deleteTexture(texture);
        return null;
      }
      gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, resolved.bitmap);
    } else if (resolved.kind === 'imageData') {
      const img = resolved.imageData;
      texW = img.width;
      texH = img.height;
      const expectedBytes = texW * texH * 4;
      if (texW <= 0 || texH <= 0 || img.data.length < expectedBytes) {
        gl.deleteTexture(texture);
        return null;
      }
      const bytes = new Uint8Array(img.data.buffer, img.data.byteOffset, expectedBytes);
      gl.texImage2D(
        gl.TEXTURE_2D,
        0,
        gl.RGBA,
        texW,
        texH,
        0,
        gl.RGBA,
        gl.UNSIGNED_BYTE,
        bytes,
      );
    } else {
      texW = resolved.width;
      texH = resolved.height;
      const expectedBytes = texW * texH * 4;
      if (texW <= 0 || texH <= 0 || resolved.data.length < expectedBytes) {
        gl.deleteTexture(texture);
        return null;
      }
      // Always pass a zero-copy Uint8Array view for strict WebGL1 & WebGL2 compatibility.
      const bytes = new Uint8Array(resolved.data.buffer, resolved.data.byteOffset, expectedBytes);
      gl.texImage2D(
        gl.TEXTURE_2D,
        0,
        gl.RGBA,
        texW,
        texH,
        0,
        gl.RGBA,
        gl.UNSIGNED_BYTE,
        bytes,
      );
    }

    // Evict least-recently-used texture(s) if at or above capacity.
    while (this.textureCache.size >= this.maxCachedTextures) {
      const oldestKey = this.textureCache.keys().next().value;
      if (oldestKey === undefined) break;
      const evicted = this.textureCache.get(oldestKey);
      this.textureCache.delete(oldestKey);
      if (evicted) {
        gl.deleteTexture(evicted.texture);
      }
    }

    this.textureCache.set(item.cacheKey, { texture, width: texW, height: texH });
    return texture;
  }

  private renderWebGL(
    items: readonly SubtitleBitmapItem[],
    contentRect: VideoContentRect,
    canvasWidth: number,
    canvasHeight: number,
  ): void {
    const gl = this.gl!;
    gl.viewport(0, 0, canvasWidth, canvasHeight);
    gl.disable(gl.SCISSOR_TEST);
    gl.clearColor(0, 0, 0, 0);
    gl.clear(gl.COLOR_BUFFER_BIT);

    if (items.length === 0 || contentRect.width <= 0 || contentRect.height <= 0) {
      return;
    }

    gl.useProgram(this.program!);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuffer!);
    gl.enableVertexAttribArray(this.aUnitLoc);
    gl.vertexAttribPointer(this.aUnitLoc, 2, gl.FLOAT, false, 0, 0);

    gl.enable(gl.BLEND);
    // Premultiplied source-over blending (paired with UNPACK_PREMULTIPLY_ALPHA_WEBGL = 1).
    gl.blendFunc(gl.ONE, gl.ONE_MINUS_SRC_ALPHA);
    gl.activeTexture(gl.TEXTURE0);
    gl.uniform1i(this.uTexLoc, 0);

    for (const item of items) {
      const quad = computeSubtitleQuadTransform(item, contentRect, canvasWidth, canvasHeight);
      if (!quad) continue;

      const texture = this.getOrUploadTexture(gl, item);
      if (!texture) continue;

      gl.activeTexture(gl.TEXTURE0);
      gl.bindTexture(gl.TEXTURE_2D, texture);
      gl.uniform4f(
        this.uPosRectLoc,
        quad.posRect[0],
        quad.posRect[1],
        quad.posRect[2],
        quad.posRect[3],
      );
      gl.uniform4f(
        this.uUvRectLoc,
        quad.uvRect[0],
        quad.uvRect[1],
        quad.uvRect[2],
        quad.uvRect[3],
      );

      if (quad.clipPixels) {
        const x0 = Math.max(0, Math.floor(quad.clipPixels.x));
        const y0 = Math.max(0, Math.floor(quad.clipPixels.y));
        const x1 = Math.min(canvasWidth, Math.ceil(quad.clipPixels.x + quad.clipPixels.width));
        const y1 = Math.min(canvasHeight, Math.ceil(quad.clipPixels.y + quad.clipPixels.height));
        const sw = Math.max(0, x1 - x0);
        const sh = Math.max(0, y1 - y0);
        if (sw === 0 || sh === 0) {
          continue;
        }
        gl.enable(gl.SCISSOR_TEST);
        // WebGL scissor coordinates use bottom-left origin.
        gl.scissor(x0, canvasHeight - y1, sw, sh);
        gl.drawArrays(gl.TRIANGLE_STRIP, 0, 4);
        gl.disable(gl.SCISSOR_TEST);
      } else {
        gl.drawArrays(gl.TRIANGLE_STRIP, 0, 4);
      }
    }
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

  private renderCanvas2D(
    items: readonly SubtitleBitmapItem[],
    contentRect: VideoContentRect,
    canvasWidth: number,
    canvasHeight: number,
  ): void {
    const ctx = this.ctx2d!;
    ctx.imageSmoothingEnabled = true;
    ctx.imageSmoothingQuality = 'high';

    for (const item of items) {
      const quad = computeSubtitleQuadTransform(item, contentRect, canvasWidth, canvasHeight);
      if (!quad) continue;

      const resolved = item.source ?? item.decodeSource?.() ?? null;
      if (!resolved) continue;

      let drawSource: CanvasImageSource | null = null;
      if (resolved.kind === 'imageBitmap') {
        drawSource = resolved.bitmap;
      } else if (resolved.kind === 'imageData') {
        const scratch = this.ensureScratch2D(resolved.imageData.width, resolved.imageData.height);
        if (!scratch || !this.scratchCanvas) continue;
        scratch.putImageData(resolved.imageData, 0, 0);
        drawSource = this.scratchCanvas;
      } else {
        const expected = resolved.width * resolved.height * 4;
        if (resolved.width <= 0 || resolved.height <= 0 || resolved.data.length < expected) {
          continue;
        }
        const scratch = this.ensureScratch2D(resolved.width, resolved.height);
        if (!scratch || !this.scratchCanvas) continue;
        const rgba =
          resolved.data.length === expected
            ? (resolved.data as Uint8ClampedArray<ArrayBuffer>)
            : new Uint8ClampedArray(
                resolved.data.buffer as ArrayBuffer,
                resolved.data.byteOffset,
                expected,
              );
        const imgData = new ImageData(rgba, resolved.width, resolved.height);
        scratch.putImageData(imgData, 0, 0);
        drawSource = this.scratchCanvas;
      }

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
        ctx.drawImage(
          drawSource,
          quad.sx,
          quad.sy,
          quad.sw,
          quad.sh,
          quad.dx,
          quad.dy,
          quad.dw,
          quad.dh,
        );
        ctx.restore();
      } else {
        ctx.drawImage(
          drawSource,
          quad.sx,
          quad.sy,
          quad.sw,
          quad.sh,
          quad.dx,
          quad.dy,
          quad.dw,
          quad.dh,
        );
      }
    }
  }
}
