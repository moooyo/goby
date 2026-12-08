// Dedicated module Web Worker for streaming, decoding, and rendering HDMV PGS (.sup) subtitles.

import { findDisplaySetAt, PgsStreamParser } from './pgsParser.ts';
import { decodePgsRleToRgba } from './pgsRle.ts';
import type { PgsClippedRect, PgsDisplaySet, PgsObjectData } from './pgsTypes.ts';

export interface PgsOverlayItem {
  readonly bitmap: ImageBitmap;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export type PgsWorkerInMessage =
  | { readonly type: 'init'; readonly url: string; readonly canvas?: OffscreenCanvas }
  | { readonly type: 'sync'; readonly time: number }
  | { readonly type: 'stop' };

export type PgsWorkerOutMessage =
  | { readonly type: 'status'; readonly status: 'preparing' | 'ready' }
  | { readonly type: 'dimensions'; readonly videoWidth: number; readonly videoHeight: number }
  | { readonly type: 'frame'; readonly videoWidth: number; readonly videoHeight: number; readonly items: PgsOverlayItem[] }
  | { readonly type: 'clear' }
  | { readonly type: 'error'; readonly message: string };

interface PgsWorkerScope {
  onmessage: ((event: MessageEvent<PgsWorkerInMessage>) => void) | null;
  postMessage(message: PgsWorkerOutMessage, transfer?: Transferable[]): void;
}

const workerSelf = globalThis as unknown as PgsWorkerScope;

// Match the server's three-minute extraction budget plus one polling interval.
const PREPARATION_BUDGET_MS = 185_000;
const BITMAP_LRU_CAPACITY = 8;

function retryDelayMs(response: Response): number | undefined {
  if (
    (response.status !== 429 && response.status !== 503) ||
    response.headers.get('X-Goby-Subtitle-Preparing') !== '1'
  ) {
    return undefined;
  }
  const seconds = response.headers.get('Retry-After') ?? '';
  return /^\d+$/.test(seconds)
    ? Math.min(5_000, Math.max(1_000, Number(seconds) * 1_000))
    : 2_000;
}

function waitAbortable(delayMs: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) {
      resolve();
      return;
    }
    const finish = () => {
      clearTimeout(timer);
      signal.removeEventListener('abort', finish);
      resolve();
    };
    const timer = setTimeout(finish, delayMs);
    signal.addEventListener('abort', finish, { once: true });
  });
}

function extractCroppedRgba(
  fullRgba: Uint8ClampedArray,
  fullWidth: number,
  clip: PgsClippedRect,
): Uint8ClampedArray<ArrayBuffer> {
  const rowBytes = clip.width * 4;
  const out = new Uint8ClampedArray(rowBytes * clip.height);
  if (clip.srcX === 0 && clip.srcY === 0 && clip.width === fullWidth) {
    out.set(fullRgba.subarray(0, out.byteLength));
    return out;
  }
  const srcStride = fullWidth * 4;
  const srcXBytes = clip.srcX * 4;
  for (let row = 0; row < clip.height; row += 1) {
    const srcOffset = (clip.srcY + row) * srcStride + srcXBytes;
    out.set(fullRgba.subarray(srcOffset, srcOffset + rowBytes), row * rowBytes);
  }
  return out;
}

class BitmapLruCache {
  private readonly capacity: number;
  private readonly entries = new Map<string, ImageBitmap>();

  constructor(capacity: number) {
    this.capacity = capacity;
  }

  get(key: string): ImageBitmap | undefined {
    const existing = this.entries.get(key);
    if (!existing) return undefined;
    // Refresh recency order.
    this.entries.delete(key);
    this.entries.set(key, existing);
    return existing;
  }

  set(key: string, bitmap: ImageBitmap): void {
    const existing = this.entries.get(key);
    if (existing) {
      if (existing !== bitmap) existing.close();
      this.entries.delete(key);
    }
    this.entries.set(key, bitmap);
    while (this.entries.size > this.capacity) {
      const oldestKey = this.entries.keys().next().value;
      if (oldestKey === undefined) break;
      const oldest = this.entries.get(oldestKey);
      this.entries.delete(oldestKey);
      oldest?.close();
    }
  }

  clear(): void {
    for (const bitmap of this.entries.values()) {
      bitmap.close();
    }
    this.entries.clear();
  }
}

let parser = new PgsStreamParser();
const bitmapCache = new BitmapLruCache(BITMAP_LRU_CAPACITY);
const objectIds = new WeakMap<PgsObjectData, number>();
const paletteIds = new WeakMap<Uint8ClampedArray, number>();
let nextUid = 1;

let fetchController: AbortController | null = null;
let offscreenCanvas: OffscreenCanvas | null = null;
let offscreenCtx: OffscreenCanvasRenderingContext2D | null = null;
let announcedWidth = 0;
let announcedHeight = 0;
let readyPosted = false;
let failed = false;

let lastSyncTime: number | null = null;
let currentTargetSet: PgsDisplaySet | null = null;
let renderToken = 0;

function getObjectUid(obj: PgsObjectData): number {
  let id = objectIds.get(obj);
  if (id === undefined) {
    id = nextUid++;
    objectIds.set(obj, id);
  }
  return id;
}

function getPaletteUid(palette: Uint8ClampedArray): number {
  let id = paletteIds.get(palette);
  if (id === undefined) {
    id = nextUid++;
    paletteIds.set(palette, id);
  }
  return id;
}

function postError(message: string): void {
  if (failed) return;
  failed = true;
  clearOutput();
  workerSelf.postMessage({ type: 'error', message });
}

function announceDimensions(width: number, height: number): void {
  if (width <= 0 || height <= 0) return;
  if (width === announcedWidth && height === announcedHeight) return;
  announcedWidth = width;
  announcedHeight = height;
  workerSelf.postMessage({ type: 'dimensions', videoWidth: width, videoHeight: height });
}

function clearOutput(): void {
  if (offscreenCanvas && offscreenCtx) {
    offscreenCtx.clearRect(0, 0, offscreenCanvas.width, offscreenCanvas.height);
  } else {
    workerSelf.postMessage({ type: 'clear' });
  }
}

async function decodeCroppedBitmap(
  objectData: PgsObjectData,
  palette: Uint8ClampedArray,
  clip: PgsClippedRect,
): Promise<ImageBitmap> {
  const key = `${getObjectUid(objectData)}:${getPaletteUid(palette)}:${clip.srcX},${clip.srcY},${clip.width},${clip.height}`;
  const cached = bitmapCache.get(key);
  if (cached) return cached;

  const fullRgba = decodePgsRleToRgba(
    objectData.rle,
    objectData.width,
    objectData.height,
    palette,
  );
  const croppedRgba = extractCroppedRgba(fullRgba, objectData.width, clip);
  const imageData = new ImageData(croppedRgba, clip.width, clip.height);
  const bitmap = await createImageBitmap(imageData);
  bitmapCache.set(key, bitmap);
  return bitmap;
}

async function renderDisplaySet(displaySet: PgsDisplaySet, token: number): Promise<void> {
  try {
    const drawList: Array<{ bitmap: ImageBitmap; clip: PgsClippedRect }> = [];
    for (const comp of displaySet.compositionObjects) {
      if (!comp.clippedRect) continue;
      const obj = displaySet.objects.get(comp.objectId);
      if (!obj) continue;
      const bitmap = await decodeCroppedBitmap(obj, displaySet.palette, comp.clippedRect);
      if (token !== renderToken || failed) return;
      drawList.push({ bitmap, clip: comp.clippedRect });
    }

    if (token !== renderToken || failed) return;

    announceDimensions(displaySet.videoWidth, displaySet.videoHeight);

    if (offscreenCanvas && offscreenCtx) {
      if (
        offscreenCanvas.width !== displaySet.videoWidth ||
        offscreenCanvas.height !== displaySet.videoHeight
      ) {
        offscreenCanvas.width = displaySet.videoWidth;
        offscreenCanvas.height = displaySet.videoHeight;
      } else {
        offscreenCtx.clearRect(0, 0, offscreenCanvas.width, offscreenCanvas.height);
      }
      for (const { bitmap, clip } of drawList) {
        offscreenCtx.drawImage(bitmap, clip.destX, clip.destY, clip.width, clip.height);
      }
      return;
    }

    // Fallback when OffscreenCanvas is not transferred: clone cached bitmaps so
    // the 8-entry LRU stays intact after zero-copy transfer to the main thread.
    const items: PgsOverlayItem[] = [];
    const transferables: Transferable[] = [];
    try {
      for (const { bitmap, clip } of drawList) {
        const clone = await createImageBitmap(bitmap);
        if (token !== renderToken || failed) {
          clone.close();
          for (const created of items) created.bitmap.close();
          return;
        }
        items.push({
          bitmap: clone,
          x: clip.destX,
          y: clip.destY,
          width: clip.width,
          height: clip.height,
        });
        transferables.push(clone);
      }
    } catch (err) {
      for (const created of items) created.bitmap.close();
      throw err;
    }

    workerSelf.postMessage(
      {
        type: 'frame',
        videoWidth: displaySet.videoWidth,
        videoHeight: displaySet.videoHeight,
        items,
      },
      transferables,
    );
  } catch (err) {
    if (token !== renderToken || failed) return;
    postError(err instanceof Error ? err.message : 'Failed to decode PGS display set');
  }
}

function syncAt(timeSec: number): void {
  if (failed) return;
  lastSyncTime = timeSec;
  const next = findDisplaySetAt(parser.getDisplaySets(), timeSec);

  if (next === currentTargetSet) {
    return;
  }

  currentTargetSet = next;
  const token = ++renderToken;

  if (next === null) {
    clearOutput();
    return;
  }

  void renderDisplaySet(next, token);
}

function resetState(clearCanvas: boolean): void {
  fetchController?.abort();
  fetchController = null;
  renderToken += 1;
  currentTargetSet = null;
  lastSyncTime = null;
  announcedWidth = 0;
  announcedHeight = 0;
  readyPosted = false;
  failed = false;
  bitmapCache.clear();
  parser = new PgsStreamParser();
  if (clearCanvas) {
    clearOutput();
  }
}

async function fetchAndParseSup(url: string, signal: AbortSignal): Promise<void> {
  const origin = globalThis.location?.origin;
  const baseHref = globalThis.location?.href;
  let parsedUrl: URL;
  try {
    parsedUrl = new URL(url, baseHref);
  } catch {
    postError('Invalid PGS subtitle URL');
    return;
  }
  if (origin && parsedUrl.origin !== origin) {
    postError('PGS subtitle URL must be same-origin');
    return;
  }

  workerSelf.postMessage({ type: 'status', status: 'preparing' });

  const deadline = performance.now() + PREPARATION_BUDGET_MS;
  const timeoutController = new AbortController();
  const requestSignal = AbortSignal.any([signal, timeoutController.signal]);
  const deadlineTimer = setTimeout(() => timeoutController.abort(), PREPARATION_BUDGET_MS);

  const headers = new Headers({
    Accept: 'application/x-pgs, application/octet-stream',
    Prefer: 'respond-async',
  });

  try {
    let response: Response | null = null;
    while (!requestSignal.aborted && performance.now() < deadline) {
      const candidate = await fetch(parsedUrl.href, {
        signal: requestSignal,
        mode: 'same-origin',
        redirect: 'error',
        cache: 'no-store',
        credentials: 'omit',
        headers,
      });

      if (requestSignal.aborted) {
        void candidate.body?.cancel().catch(() => undefined);
        return;
      }

      if (candidate.status === 200 || candidate.status === 206) {
        const contentType = (candidate.headers.get('Content-Type') ?? '').toLowerCase();
        if (contentType.startsWith('text/html') || contentType.startsWith('application/json')) {
          void candidate.body?.cancel().catch(() => undefined);
          postError(`Unexpected PGS content type: ${contentType}`);
          return;
        }
        response = candidate;
        break;
      }

      void candidate.body?.cancel().catch(() => undefined);
      const delay = retryDelayMs(candidate);
      if (delay === undefined) {
        postError(`Failed to fetch PGS stream (HTTP ${candidate.status})`);
        return;
      }
      if (performance.now() + delay >= deadline) {
        postError('Timed out waiting for PGS subtitle preparation');
        return;
      }
      await waitAbortable(delay, requestSignal);
    }

    if (signal.aborted) return;
    if (!response) {
      postError('Timed out waiting for PGS subtitle stream');
      return;
    }

    if (response.body) {
      const reader = response.body.getReader();
      try {
        while (true) {
          const { done, value } = await reader.read();
          if (signal.aborted) {
            void reader.cancel().catch(() => undefined);
            return;
          }
          if (done) break;
          if (value && value.byteLength > 0) {
            const emitted = parser.push(value);
            if (!readyPosted && emitted.length > 0) {
              readyPosted = true;
              announceDimensions(emitted[0].videoWidth, emitted[0].videoHeight);
              workerSelf.postMessage({ type: 'status', status: 'ready' });
            }
            if (lastSyncTime !== null) {
              syncAt(lastSyncTime);
            }
          }
        }
      } finally {
        reader.releaseLock();
      }
    } else {
      const buffer = await response.arrayBuffer();
      if (signal.aborted) return;
      const emitted = parser.push(new Uint8Array(buffer));
      if (!readyPosted && emitted.length > 0) {
        readyPosted = true;
        announceDimensions(emitted[0].videoWidth, emitted[0].videoHeight);
        workerSelf.postMessage({ type: 'status', status: 'ready' });
      }
    }

    if (signal.aborted) return;
    const index = parser.finish();
    if (index.videoWidth > 0 && index.videoHeight > 0) {
      announceDimensions(index.videoWidth, index.videoHeight);
    }
    if (!readyPosted) {
      readyPosted = true;
      workerSelf.postMessage({ type: 'status', status: 'ready' });
    }
    if (lastSyncTime !== null) {
      syncAt(lastSyncTime);
    }
  } catch (err) {
    if (signal.aborted) return;
    if (timeoutController.signal.aborted) {
      postError('Timed out waiting for PGS subtitle stream');
      return;
    }
    postError(err instanceof Error ? err.message : 'Failed to load PGS subtitles');
  } finally {
    clearTimeout(deadlineTimer);
  }
}

workerSelf.onmessage = (event: MessageEvent<PgsWorkerInMessage>) => {
  const message = event.data;
  if (!message) return;

  switch (message.type) {
    case 'init': {
      resetState(false);
      if (message.canvas) {
        offscreenCanvas = message.canvas;
        offscreenCtx = message.canvas.getContext('2d');
        if (!offscreenCtx) {
          offscreenCanvas = null;
          postError('Failed to acquire OffscreenCanvas 2D context');
          return;
        }
      }
      const controller = new AbortController();
      fetchController = controller;
      void fetchAndParseSup(message.url, controller.signal);
      break;
    }
    case 'sync': {
      syncAt(message.time);
      break;
    }
    case 'stop': {
      resetState(true);
      break;
    }
  }
};
