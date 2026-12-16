import assert from 'node:assert/strict';
import test from 'node:test';
import { computeVideoContentRect } from './bitmap/renderer.ts';
import {
  computeSubtitleQuadTransform,
  GpuSubtitleCompositor,
  type SubtitleBitmapItem,
} from './gpuCompositor.ts';

interface DrawCall {
  readonly src: unknown;
  readonly sx: number;
  readonly sy: number;
  readonly sw: number;
  readonly sh: number;
  readonly dx: number;
  readonly dy: number;
  readonly dw: number;
  readonly dh: number;
}

function makeMock2DContext() {
  let clearCount = 0;
  let saveCount = 0;
  let restoreCount = 0;
  let clipCount = 0;
  const clipRects: Array<[number, number, number, number]> = [];
  const drawCalls: DrawCall[] = [];
  const putImageDataCalls: Array<{ width: number; height: number }> = [];

  const ctx = {
    imageSmoothingEnabled: false,
    imageSmoothingQuality: 'low' as ImageSmoothingQuality,
    clearRect: () => {
      clearCount += 1;
    },
    putImageData: (imgData: ImageData) => {
      putImageDataCalls.push({ width: imgData.width, height: imgData.height });
    },
    save: () => {
      saveCount += 1;
    },
    restore: () => {
      restoreCount += 1;
    },
    beginPath: () => {},
    rect: (x: number, y: number, w: number, h: number) => {
      clipRects.push([x, y, w, h]);
    },
    clip: () => {
      clipCount += 1;
    },
    drawImage: (
      src: unknown,
      sx: number,
      sy: number,
      sw: number,
      sh: number,
      dx: number,
      dy: number,
      dw: number,
      dh: number,
    ) => {
      drawCalls.push({ src, sx, sy, sw, sh, dx, dy, dw, dh });
    },
  } as unknown as CanvasRenderingContext2D;

  return {
    ctx,
    drawCalls,
    clipRects,
    putImageDataCalls,
    get clearCount() {
      return clearCount;
    },
    get saveCount() {
      return saveCount;
    },
    get restoreCount() {
      return restoreCount;
    },
    get clipCount() {
      return clipCount;
    },
  };
}

function makeMockCanvas(ctx2d: CanvasRenderingContext2D | null): HTMLCanvasElement {
  return {
    width: 0,
    height: 0,
    getContext: (kind: string) => (kind === '2d' ? ctx2d : null),
  } as unknown as HTMLCanvasElement;
}

test('computeSubtitleQuadTransform projects letterboxed, pillarboxed, cropped, and clipped items to canvas pixels', () => {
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
  assert.equal(q1.dx, 0);
  assert.ok(Math.abs(q1.dy - 218.75) < 1e-6);
  assert.ok(Math.abs(q1.dw - 1000) < 1e-6);
  assert.ok(Math.abs(q1.dh - 562.5) < 1e-6);
  assert.equal(q1.sx, 0);
  assert.equal(q1.sy, 0);
  assert.equal(q1.sw, 1920);
  assert.equal(q1.sh, 1080);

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
  assert.equal(q2.dx, 960);
  assert.equal(q2.dy, 540);
  assert.equal(q2.dw, 100);
  assert.equal(q2.dh, 50);
  assert.equal(q2.sx, 50);
  assert.equal(q2.sy, 25);
  assert.equal(q2.sw, 100);
  assert.equal(q2.sh, 50);
  assert.deepEqual(q2.clipPixels, { x: 340, y: 500, width: 1240, height: 200 });
});

test('GpuSubtitleCompositor draws ImageBitmap directly with HiDPI resize, clip rect, and clean dispose', () => {
  const mock2d = makeMock2DContext();
  const canvas = makeMockCanvas(mock2d.ctx);
  const compositor = new GpuSubtitleCompositor({ canvas });

  assert.equal(compositor.backend, 'canvas2d');

  const fakeBitmap = { width: 320, height: 80, close() {} } as unknown as ImageBitmap;
  const item: SubtitleBitmapItem = {
    cacheKey: 'cue-1',
    sourceWidth: 320,
    sourceHeight: 80,
    x: 800,
    y: 900,
    subtitleSpaceWidth: 1920,
    subtitleSpaceHeight: 1080,
    clipRect: { x: 100, y: 800, width: 1720, height: 200 },
    source: { kind: 'imageBitmap', bitmap: fakeBitmap, width: 320, height: 80 },
  };

  // HiDPI 2x canvas backing size (3840x2160)
  compositor.render([item], { x: 0, y: 0, width: 3840, height: 2160 }, 3840, 2160);
  assert.equal(canvas.width, 3840);
  assert.equal(canvas.height, 2160);
  assert.equal(mock2d.clearCount, 1);
  assert.equal(mock2d.ctx.imageSmoothingEnabled, true);
  assert.equal(mock2d.ctx.imageSmoothingQuality, 'high');
  assert.equal(mock2d.saveCount, 1);
  assert.equal(mock2d.clipCount, 1);
  assert.equal(mock2d.restoreCount, 1);
  assert.deepEqual(mock2d.clipRects[0], [200, 1600, 3440, 400]);
  assert.equal(mock2d.drawCalls.length, 1);
  assert.equal(mock2d.drawCalls[0]!.src, fakeBitmap);
  assert.deepEqual(
    {
      dx: mock2d.drawCalls[0]!.dx,
      dy: mock2d.drawCalls[0]!.dy,
      dw: mock2d.drawCalls[0]!.dw,
      dh: mock2d.drawCalls[0]!.dh,
    },
    { dx: 1600, dy: 1800, dw: 640, dh: 160 },
  );

  // Clearing with empty items clears the canvas without drawing.
  compositor.render([], { x: 0, y: 0, width: 3840, height: 2160 }, 3840, 2160);
  assert.equal(mock2d.clearCount, 2);
  assert.equal(mock2d.drawCalls.length, 1);

  // Dispose clears and resets backing dimensions to 0x0 idempotently.
  compositor.dispose();
  compositor.dispose();
  assert.equal(canvas.width, 0);
  assert.equal(canvas.height, 0);
});

test('GpuSubtitleCompositor draws RGBA fallback via scratch 2D canvas', () => {
  const mock2d = makeMock2DContext();
  const scratch2d = makeMock2DContext();
  const canvas = makeMockCanvas(mock2d.ctx);

  const prevDoc = (globalThis as Record<string, unknown>).document;
  const prevImageData = (globalThis as Record<string, unknown>).ImageData;
  const scratchCanvas = { width: 0, height: 0, getContext: () => scratch2d.ctx };
  (globalThis as Record<string, unknown>).document = {
    createElement: () => scratchCanvas,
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
    const compositor = new GpuSubtitleCompositor({ canvas });
    const rgba = new Uint8ClampedArray(4 * 2 * 4);
    rgba.fill(255);
    const item: SubtitleBitmapItem = {
      cacheKey: 'rgba-1',
      sourceWidth: 4,
      sourceHeight: 2,
      x: 10,
      y: 20,
      subtitleSpaceWidth: 1280,
      subtitleSpaceHeight: 720,
      decodeSource: () => ({ kind: 'rgba', data: rgba, width: 4, height: 2 }),
    };

    compositor.render([item], { x: 0, y: 0, width: 1280, height: 720 }, 1280, 720);
    assert.equal(scratch2d.putImageDataCalls.length, 1);
    assert.deepEqual(scratch2d.putImageDataCalls[0], { width: 4, height: 2 });
    assert.equal(mock2d.drawCalls.length, 1);
    assert.equal(mock2d.drawCalls[0]!.src, scratchCanvas);
    compositor.dispose();
    assert.equal(scratchCanvas.width, 0);
    assert.equal(scratchCanvas.height, 0);
  } finally {
    if (prevDoc === undefined) delete (globalThis as Record<string, unknown>).document;
    else (globalThis as Record<string, unknown>).document = prevDoc;
    if (prevImageData === undefined) delete (globalThis as Record<string, unknown>).ImageData;
    else (globalThis as Record<string, unknown>).ImageData = prevImageData;
  }
});
