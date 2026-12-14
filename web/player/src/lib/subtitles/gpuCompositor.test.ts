import assert from 'node:assert/strict';
import test from 'node:test';
import {
  computeSubtitleQuadTransform,
  GpuSubtitleCompositor,
  type SubtitleBitmapItem,
} from './gpuCompositor.ts';
import { computeVideoContentRect } from './pgs/renderer.ts';

interface MockGlStats {
  readonly createdTextures: object[];
  readonly deletedTextures: object[];
  readonly deletedBuffers: object[];
  readonly deletedPrograms: object[];
  readonly texUploads: Array<{ width: number; height: number; byteLength: number }>;
  readonly uniform4fCalls: Array<{ loc: string; values: [number, number, number, number] }>;
  readonly scissorCalls: Array<[number, number, number, number]>;
  readonly blendFuncCalls: Array<[number, number]>;
  readonly pixelStoreCalls: Array<[number, number]>;
  bufferDataCount: number;
  drawCount: number;
  clearCount: number;
  viewportCalls: Array<[number, number, number, number]>;
}

function makeMockWebGLContext(opts: { failShaderCompile?: boolean } = {}): {
  gl: WebGLRenderingContext;
  stats: MockGlStats;
  setContextLost(lost: boolean): void;
} {
  let contextLost = false;
  let nextTexId = 1;
  const stats: MockGlStats = {
    createdTextures: [],
    deletedTextures: [],
    deletedBuffers: [],
    deletedPrograms: [],
    texUploads: [],
    uniform4fCalls: [],
    scissorCalls: [],
    blendFuncCalls: [],
    pixelStoreCalls: [],
    bufferDataCount: 0,
    drawCount: 0,
    clearCount: 0,
    viewportCalls: [],
  };

  const gl = {
    VERTEX_SHADER: 0x8b31,
    FRAGMENT_SHADER: 0x8b30,
    COMPILE_STATUS: 0x8b81,
    LINK_STATUS: 0x8b82,
    ARRAY_BUFFER: 0x8892,
    STATIC_DRAW: 0x88e4,
    FLOAT: 0x1406,
    TEXTURE_2D: 0x0de1,
    TEXTURE0: 0x84c0,
    TEXTURE_WRAP_S: 0x2802,
    TEXTURE_WRAP_T: 0x2803,
    TEXTURE_MIN_FILTER: 0x2801,
    TEXTURE_MAG_FILTER: 0x2800,
    CLAMP_TO_EDGE: 0x812f,
    LINEAR: 0x2601,
    RGBA: 0x1908,
    UNSIGNED_BYTE: 0x1401,
    UNPACK_FLIP_Y_WEBGL: 0x9240,
    UNPACK_PREMULTIPLY_ALPHA_WEBGL: 0x9241,
    UNPACK_ALIGNMENT: 0x0cf5,
    BLEND: 0x0be2,
    ONE: 1,
    ONE_MINUS_SRC_ALPHA: 0x0303,
    SCISSOR_TEST: 0x0c11,
    COLOR_BUFFER_BIT: 0x4000,
    TRIANGLE_STRIP: 0x0005,

    isContextLost: () => contextLost,
    createShader: (type: number) => ({ kind: 'shader', type }),
    shaderSource: () => {},
    compileShader: () => {},
    getShaderParameter: (_s: unknown, pname: number) => {
      if (pname === 0x8b81) return !opts.failShaderCompile;
      return true;
    },
    deleteShader: () => {},
    createProgram: () => ({ kind: 'program' }),
    attachShader: () => {},
    linkProgram: () => {},
    getProgramParameter: () => true,
    deleteProgram: (p: object) => {
      stats.deletedPrograms.push(p);
    },
    getAttribLocation: (_p: unknown, name: string) => (name === 'a_unit' ? 0 : -1),
    getUniformLocation: (_p: unknown, name: string) => ({ name }),
    createBuffer: () => ({ kind: 'buffer' }),
    bindBuffer: () => {},
    bufferData: () => {
      stats.bufferDataCount += 1;
    },
    deleteBuffer: (b: object) => {
      stats.deletedBuffers.push(b);
    },
    createTexture: () => {
      const t = { kind: 'texture', id: nextTexId++ };
      stats.createdTextures.push(t);
      return t;
    },
    deleteTexture: (t: object) => {
      stats.deletedTextures.push(t);
    },
    activeTexture: () => {},
    bindTexture: () => {},
    texParameteri: () => {},
    pixelStorei: (pname: number, param: number) => {
      stats.pixelStoreCalls.push([pname, param]);
    },
    texImage2D: (...args: unknown[]) => {
      if (args.length >= 9) {
        const w = args[3] as number;
        const h = args[4] as number;
        const data = args[8] as ArrayBufferView;
        stats.texUploads.push({ width: w, height: h, byteLength: data.byteLength });
      } else {
        const src = args[5] as { width: number; height: number };
        stats.texUploads.push({ width: src.width, height: src.height, byteLength: 0 });
      }
    },
    viewport: (x: number, y: number, w: number, h: number) => {
      stats.viewportCalls.push([x, y, w, h]);
    },
    clearColor: () => {},
    clear: () => {
      stats.clearCount += 1;
    },
    useProgram: () => {},
    enableVertexAttribArray: () => {},
    vertexAttribPointer: () => {},
    enable: () => {},
    disable: () => {},
    blendFunc: (s: number, d: number) => {
      stats.blendFuncCalls.push([s, d]);
    },
    uniform1i: () => {},
    uniform4f: (loc: { name: string }, a: number, b: number, c: number, d: number) => {
      stats.uniform4fCalls.push({ loc: loc.name, values: [a, b, c, d] });
    },
    scissor: (x: number, y: number, w: number, h: number) => {
      stats.scissorCalls.push([x, y, w, h]);
    },
    drawArrays: () => {
      stats.drawCount += 1;
    },
  } as unknown as WebGLRenderingContext;

  return {
    gl,
    stats,
    setContextLost(lost: boolean) {
      contextLost = lost;
    },
  };
}

function makeMock2DContext(): {
  ctx: CanvasRenderingContext2D;
  drawCalls: Array<{ dx: number; dy: number; dw: number; dh: number }>;
  get clearCount(): number;
} {
  let clearCount = 0;
  const drawCalls: Array<{ dx: number; dy: number; dw: number; dh: number }> = [];
  const ctx = {
    imageSmoothingEnabled: false,
    imageSmoothingQuality: 'low',
    clearRect: () => {
      clearCount += 1;
    },
    putImageData: () => {},
    save: () => {},
    restore: () => {},
    beginPath: () => {},
    rect: () => {},
    clip: () => {},
    drawImage: (
      _src: unknown,
      _sx: number,
      _sy: number,
      _sw: number,
      _sh: number,
      dx: number,
      dy: number,
      dw: number,
      dh: number,
    ) => {
      drawCalls.push({ dx, dy, dw, dh });
    },
  } as unknown as CanvasRenderingContext2D;

  return {
    ctx,
    drawCalls,
    get clearCount() {
      return clearCount;
    },
  };
}

function makeMockCanvas(contexts: {
  webgl2?: WebGLRenderingContext | null;
  webgl?: WebGLRenderingContext | null;
  '2d'?: CanvasRenderingContext2D | null;
}): {
  canvas: HTMLCanvasElement;
  listeners: Map<string, Set<(ev: Event) => void>>;
  dispatch(name: string, ev?: Event): void;
} {
  const listeners = new Map<string, Set<(ev: Event) => void>>();
  const canvas = {
    width: 0,
    height: 0,
    className: 'player-ass-canvas',
    style: { pointerEvents: '' },
    getContext: (kind: string) => {
      if (kind === 'webgl2') return contexts.webgl2 ?? null;
      if (kind === 'webgl') return contexts.webgl ?? null;
      if (kind === '2d') return contexts['2d'] ?? null;
      return null;
    },
    addEventListener: (name: string, fn: (ev: Event) => void) => {
      if (!listeners.has(name)) listeners.set(name, new Set());
      listeners.get(name)!.add(fn);
    },
    removeEventListener: (name: string, fn: (ev: Event) => void) => {
      listeners.get(name)?.delete(fn);
    },
  } as unknown as HTMLCanvasElement;

  return {
    canvas,
    listeners,
    dispatch(name: string, ev: Event = { preventDefault() {} } as unknown as Event) {
      for (const fn of [...(listeners.get(name) ?? [])]) {
        fn(ev);
      }
    },
  };
}

function makeRgbaItem(
  key: object | string,
  opts: Partial<SubtitleBitmapItem> & { onDecode?: () => void } = {},
): SubtitleBitmapItem {
  const w = opts.sourceWidth ?? 4;
  const h = opts.sourceHeight ?? 2;
  const rgba = new Uint8ClampedArray(w * h * 4);
  rgba.fill(255);
  return {
    cacheKey: key,
    sourceWidth: w,
    sourceHeight: h,
    x: opts.x ?? 100,
    y: opts.y ?? 200,
    subtitleSpaceWidth: opts.subtitleSpaceWidth ?? 1920,
    subtitleSpaceHeight: opts.subtitleSpaceHeight ?? 1080,
    crop: opts.crop ?? null,
    clipRect: opts.clipRect ?? null,
    decodeSource: () => {
      opts.onDecode?.();
      return { kind: 'rgba', data: rgba, width: w, height: h };
    },
  };
}

test('computeSubtitleQuadTransform projects letterboxed, pillarboxed, cropped, and clipped items to exact NDC/UV', () => {
  // 16:9 video in 1000x1000 square canvas -> letterboxed contentRect (0, 218.75, 1000, 562.5)
  const letterbox = computeVideoContentRect({
    videoBoxWidth: 1000,
    videoBoxHeight: 1000,
    intrinsicWidth: 1920,
    intrinsicHeight: 1080,
  });
  const q1 = computeSubtitleQuadTransform(
    {
      sourceWidth: 1920,
      sourceHeight: 1080,
      x: 0,
      y: 0,
      subtitleSpaceWidth: 1920,
      subtitleSpaceHeight: 1080,
    },
    letterbox,
    1000,
    1000,
  );
  assert.ok(q1);
  assert.ok(Math.abs(q1.posRect[0] - -1) < 1e-6); // ndcLeft
  assert.ok(Math.abs(q1.posRect[1] - 0.5625) < 1e-6); // ndcTop
  assert.ok(Math.abs(q1.posRect[2] - 2) < 1e-6); // ndcWidth
  assert.ok(Math.abs(q1.posRect[3] - -1.125) < 1e-6); // ndcHeight (downward)
  assert.deepEqual(q1.uvRect, [0, 0, 1, 1]);

  // 4:3 video in 1920x1080 canvas -> pillarboxed contentRect (240, 0, 1440, 1080)
  const pillarbox = computeVideoContentRect({
    videoBoxWidth: 1920,
    videoBoxHeight: 1080,
    intrinsicWidth: 1440,
    intrinsicHeight: 1080,
  });
  const q2 = computeSubtitleQuadTransform(
    {
      sourceWidth: 200,
      sourceHeight: 100,
      x: 720,
      y: 540,
      subtitleSpaceWidth: 1440,
      subtitleSpaceHeight: 1080,
      crop: { x: 50, y: 25, width: 100, height: 50 },
      clipRect: { x: 100, y: 500, width: 1240, height: 200 },
    },
    pillarbox,
    1920,
    1080,
  );
  assert.ok(q2);
  // dx = 240 + 720 = 960 -> ndcLeft = 0.0; dw = 100 -> ndcWidth = 200/1920
  assert.ok(Math.abs(q2.posRect[0] - 0) < 1e-6);
  assert.ok(Math.abs(q2.posRect[1] - 0) < 1e-6); // dy = 540 -> ndcTop = 0.0
  assert.deepEqual(q2.uvRect, [0.25, 0.25, 0.5, 0.5]);
  assert.deepEqual(q2.clipPixels, { x: 340, y: 500, width: 1240, height: 200 });
});

test('GpuSubtitleCompositor caches immutable WebGL2 textures across frames, enforces LRU eviction, and cleans up on dispose', () => {
  const mockGl = makeMockWebGLContext();
  const mockCanvas = makeMockCanvas({ webgl2: mockGl.gl });

  const compositor = new GpuSubtitleCompositor({
    canvas: mockCanvas.canvas,
    maxCachedTextures: 3,
  });

  assert.equal(compositor.backend, 'webgl2');
  assert.equal(mockGl.stats.bufferDataCount, 1); // static unit quad VBO uploaded once

  const cueA = { id: 'A' };
  const cueB = { id: 'B' };
  const cueC = { id: 'C' };
  const cueD = { id: 'D' };
  let decodeCountA = 0;

  const contentRect = { x: 0, y: 0, width: 1920, height: 1080 };
  const itemA = makeRgbaItem(cueA, {
    onDecode: () => {
      decodeCountA += 1;
    },
    clipRect: { x: 100, y: 800, width: 1720, height: 200 },
  });

  // Render same cue 50 times -> texture uploaded ONCE and decoded ONCE!
  for (let i = 0; i < 50; i += 1) {
    compositor.render([itemA], contentRect, 1920, 1080);
  }
  assert.equal(decodeCountA, 1);
  assert.equal(mockGl.stats.texUploads.length, 1);
  assert.equal(mockGl.stats.createdTextures.length, 1);
  assert.equal(mockGl.stats.drawCount, 50);
  assert.equal(compositor.cachedTextureCount, 1);

  // Verify premultiplied alpha upload + ONE / ONE_MINUS_SRC_ALPHA blendFunc.
  assert.ok(
    mockGl.stats.pixelStoreCalls.some(
      ([pname, val]) => pname === mockGl.gl.UNPACK_PREMULTIPLY_ALPHA_WEBGL && val === 1,
    ),
  );
  assert.deepEqual(mockGl.stats.blendFuncCalls[0], [
    mockGl.gl.ONE,
    mockGl.gl.ONE_MINUS_SRC_ALPHA,
  ]);
  // Verify WebGL bottom-left scissor Y = 1080 - (800 + 200) = 80.
  assert.deepEqual(mockGl.stats.scissorCalls[0], [100, 80, 1720, 200]);

  // Fill LRU cache to capacity (3): [A, B, C]
  compositor.render([makeRgbaItem(cueB)], contentRect, 1920, 1080);
  compositor.render([makeRgbaItem(cueC)], contentRect, 1920, 1080);
  assert.equal(compositor.cachedTextureCount, 3);
  assert.equal(mockGl.stats.deletedTextures.length, 0);

  // Touch A so B becomes least-recently-used: [B, C, A]
  compositor.render([itemA], contentRect, 1920, 1080);
  assert.equal(mockGl.stats.texUploads.length, 3); // zero re-upload for A

  // Inserting D evicts B (index 1 in createdTextures) via gl.deleteTexture!
  compositor.render([makeRgbaItem(cueD)], contentRect, 1920, 1080);
  assert.equal(compositor.cachedTextureCount, 3);
  assert.equal(mockGl.stats.deletedTextures.length, 1);
  assert.equal(mockGl.stats.deletedTextures[0], mockGl.stats.createdTextures[1]);

  // Explicit eviction frees C immediately.
  compositor.evict(cueC);
  assert.equal(compositor.cachedTextureCount, 2);
  assert.equal(mockGl.stats.deletedTextures.length, 2);

  // Dispose releases remaining textures, VBO, program, listeners, and shrinks canvas to 0x0.
  compositor.dispose();
  compositor.dispose(); // idempotent
  assert.equal(compositor.cachedTextureCount, 0);
  assert.equal(mockGl.stats.deletedTextures.length, 4); // all 4 created textures freed
  assert.equal(mockGl.stats.deletedBuffers.length, 1);
  assert.equal(mockGl.stats.deletedPrograms.length, 1);
  assert.equal(mockCanvas.canvas.width, 0);
  assert.equal(mockCanvas.canvas.height, 0);
  for (const set of mockCanvas.listeners.values()) {
    assert.equal(set.size, 0);
  }
});

test('GpuSubtitleCompositor falls back WebGL2 -> WebGL1 -> Canvas 2D and recovers from webglcontextlost', () => {
  // 1. WebGL2 unavailable -> uses WebGL1 cleanly.
  const gl1 = makeMockWebGLContext();
  const c1 = makeMockCanvas({ webgl2: null, webgl: gl1.gl });
  const comp1 = new GpuSubtitleCompositor({ canvas: c1.canvas });
  assert.equal(comp1.backend, 'webgl');
  comp1.dispose();

  // 2. WebGL2 shader compile fails -> automatic Canvas 2D fallback.
  const brokenGl = makeMockWebGLContext({ failShaderCompile: true });
  const ctx2dA = makeMock2DContext();
  const c2 = makeMockCanvas({ webgl2: brokenGl.gl, webgl: null, '2d': ctx2dA.ctx });
  const comp2 = new GpuSubtitleCompositor({ canvas: c2.canvas });
  assert.equal(comp2.backend, 'canvas2d');
  comp2.dispose();

  // 3. Runtime webglcontextlost -> Canvas 2D fallback -> webglcontextrestored -> WebGL2!
  const gl2 = makeMockWebGLContext();
  const ctx2dB = makeMock2DContext();
  const c3 = makeMockCanvas({ webgl2: gl2.gl, '2d': ctx2dB.ctx });

  const prevDoc = (globalThis as Record<string, unknown>).document;
  const prevImageData = (globalThis as Record<string, unknown>).ImageData;
  (globalThis as Record<string, unknown>).document = {
    createElement: () => ({ width: 0, height: 0, getContext: () => ctx2dB.ctx }),
  };
  (globalThis as Record<string, unknown>).ImageData = class MockImageData {
    readonly data: Uint8ClampedArray;
    readonly width: number;
    readonly height: number;
    constructor(data: Uint8ClampedArray, width: number, height: number) {
      this.data = data;
      this.width = width;
      this.height = height;
    }
  };

  try {
    let lostCalls = 0;
    let restoredCalls = 0;
    const comp3 = new GpuSubtitleCompositor({
      canvas: c3.canvas,
      onContextLost: () => {
        lostCalls += 1;
      },
      onContextRestored: () => {
        restoredCalls += 1;
      },
    });
    assert.equal(comp3.backend, 'webgl2');

    const contentRect = { x: 0, y: 0, width: 1280, height: 720 };
    const cue = { id: 'cue-1' };
    comp3.render([makeRgbaItem(cue)], contentRect, 1280, 720);
    assert.equal(gl2.stats.drawCount, 1);
    assert.equal(comp3.cachedTextureCount, 1);

    // Simulate GPU driver reset / context loss.
    let prevented = false;
    gl2.setContextLost(true);
    c3.dispatch('webglcontextlost', {
      preventDefault() {
        prevented = true;
      },
    } as unknown as Event);

    assert.equal(prevented, true);
    assert.equal(lostCalls, 1);
    assert.equal(comp3.backend, 'canvas2d');
    assert.equal(comp3.cachedTextureCount, 0);

    // Rendering while context is lost paints via Canvas 2D fallback seamlessly!
    comp3.render([makeRgbaItem(cue)], contentRect, 1280, 720);
    assert.equal(ctx2dB.drawCalls.length, 1);
    assert.equal(gl2.stats.drawCount, 1);

    // Simulate context restoration -> re-creates shaders/VBO and resumes WebGL2!
    gl2.setContextLost(false);
    c3.dispatch('webglcontextrestored');
    assert.equal(restoredCalls, 1);
    assert.equal(comp3.backend, 'webgl2');
    assert.equal(gl2.stats.bufferDataCount, 2); // re-initialized VBO

    comp3.render([makeRgbaItem(cue)], contentRect, 1280, 720);
    assert.equal(gl2.stats.drawCount, 2);
    assert.equal(comp3.cachedTextureCount, 1);

    comp3.dispose();
  } finally {
    if (prevDoc === undefined) {
      delete (globalThis as Record<string, unknown>).document;
    } else {
      (globalThis as Record<string, unknown>).document = prevDoc;
    }
    if (prevImageData === undefined) {
      delete (globalThis as Record<string, unknown>).ImageData;
    } else {
      (globalThis as Record<string, unknown>).ImageData = prevImageData;
    }
  }
});
