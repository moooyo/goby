// Dedicated Web Worker for off-main-thread Blu-ray PGS (.sup) parsing and
// RLE -> RGBA bitmap decoding (emitting transferable ImageBitmaps when supported).

import { decodePgsObjectRgba, parsePgsSup, type PgsCropRect, type PgsWindow } from './parser.ts';

export interface DecodedPgsObject {
  readonly objectId: number;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
  readonly crop: PgsCropRect | null;
  readonly window: PgsWindow | null;
  readonly bitmap: ImageBitmap | null;
  readonly rgba: Uint8ClampedArray<ArrayBuffer> | null;
}

export interface DecodedPgsCue {
  readonly startSec: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly objects: readonly DecodedPgsObject[];
}

export interface DecodedPgsTrack {
  readonly cues: readonly DecodedPgsCue[];
}

export interface PgsWorkerDecodeRequest {
  readonly id: number;
  readonly buffer: ArrayBuffer;
}

export interface PgsWorkerDecodeResponse {
  readonly id: number;
  readonly track?: DecodedPgsTrack;
  readonly error?: string;
}

export async function decodePgsBufferToTrack(buffer: ArrayBuffer): Promise<DecodedPgsTrack> {
  const parsed = parsePgsSup(buffer);
  const canImageBitmap = typeof createImageBitmap === 'function' && typeof ImageData === 'function';
  const cues: DecodedPgsCue[] = [];

  for (const cue of parsed.cues) {
    const objects: DecodedPgsObject[] = [];
    for (const obj of cue.objects) {
      const rgba = decodePgsObjectRgba(obj);
      let bitmap: ImageBitmap | null = null;
      let fallbackRgba: Uint8ClampedArray<ArrayBuffer> | null = rgba;
      if (canImageBitmap) {
        try {
          const imgData = new ImageData(rgba, obj.width, obj.height);
          bitmap = await createImageBitmap(imgData);
          fallbackRgba = null;
        } catch {
          bitmap = null;
          fallbackRgba = rgba;
        }
      }
      objects.push({
        objectId: obj.objectId,
        x: obj.x,
        y: obj.y,
        width: obj.width,
        height: obj.height,
        crop: obj.crop ?? null,
        window: obj.window ?? null,
        bitmap,
        rgba: fallbackRgba,
      });
    }
    cues.push({
      startSec: cue.startSec,
      videoWidth: cue.videoWidth,
      videoHeight: cue.videoHeight,
      objects,
    });
  }

  return { cues };
}

// Worker runtime message loop (only active inside a dedicated Worker global).
const workerSelf =
  typeof self !== 'undefined' && typeof (self as unknown as { postMessage?: unknown }).postMessage === 'function'
    ? (self as unknown as {
        onmessage: ((ev: MessageEvent<PgsWorkerDecodeRequest>) => void) | null;
        postMessage(msg: PgsWorkerDecodeResponse, transfer: Transferable[]): void;
      })
    : null;

if (workerSelf && typeof window === 'undefined') {
  workerSelf.onmessage = (ev: MessageEvent<PgsWorkerDecodeRequest>) => {
    const { id, buffer } = ev.data;
    void decodePgsBufferToTrack(buffer)
      .then((track) => {
        const transfer: Transferable[] = [];
        for (const cue of track.cues) {
          for (const obj of cue.objects) {
            if (obj.bitmap) {
              transfer.push(obj.bitmap);
            } else if (obj.rgba) {
              transfer.push(obj.rgba.buffer);
            }
          }
        }
        workerSelf.postMessage({ id, track }, transfer);
      })
      .catch((err: unknown) => {
        workerSelf.postMessage(
          {
            id,
            error: err instanceof Error ? err.message : 'PGS worker decode failed',
          },
          [],
        );
      });
  };
}
