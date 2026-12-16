// Unified dedicated Web Worker entrypoint for off-main-thread bitmap subtitle
// parsing and lazy per-cue RLE -> RGBA / ImageBitmap decoding for Blu-ray PGS
// (.sup) and DVD VobSub (GVOB). Pure decode helpers live in `./decodeCore.ts`
// so main-thread non-Worker fallback imports never trigger a duplicate worker bundle.

import {
  createBitmapWorkerMessageHandler,
  type BitmapWorkerDecodeRequest,
  type BitmapWorkerDecodeResponse,
} from './decodeCore.ts';

export * from './decodeCore.ts';

// Worker runtime message loop (only active inside a dedicated Worker global).
const workerSelf =
  typeof self !== 'undefined' &&
  typeof (self as unknown as { postMessage?: unknown }).postMessage === 'function'
    ? (self as unknown as {
        onmessage: ((ev: MessageEvent<BitmapWorkerDecodeRequest>) => void) | null;
        postMessage(msg: BitmapWorkerDecodeResponse, transfer: Transferable[]): void;
      })
    : null;

if (workerSelf && typeof window === 'undefined') {
  workerSelf.onmessage = createBitmapWorkerMessageHandler((msg, transfer) => {
    workerSelf.postMessage(msg, transfer);
  });
}
