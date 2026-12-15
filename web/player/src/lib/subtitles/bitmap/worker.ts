// Unified dedicated Web Worker for off-main-thread bitmap subtitle parsing and
// RLE -> RGBA / ImageBitmap decoding for both Blu-ray PGS (.sup) and DVD VobSub (GVOB).

import { decodePgsObjectRgba, parsePgsSup, type PgsCropRect, type PgsWindow } from '../pgs/parser.ts';
import { decodeVobSubCueRgba, parseGvob } from '../vobsub/parser.ts';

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

export interface DecodedVobSubCue {
  readonly startMs: number;
  readonly endMs: number;
  readonly startSec: number;
  readonly endSec: number;
  readonly forced: boolean;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
  readonly bitmap: ImageBitmap | null;
  readonly rgba: Uint8ClampedArray<ArrayBuffer> | null;
}

export interface DecodedVobSubTrack {
  readonly canvasWidth: number;
  readonly canvasHeight: number;
  readonly cues: readonly DecodedVobSubCue[];
}

export type BitmapWorkerDecodeRequest =
  | {
      readonly id: number;
      readonly format: 'pgs';
      readonly buffer: ArrayBuffer;
    }
  | {
      readonly id: number;
      readonly format: 'vobsub';
      readonly buffer: ArrayBuffer;
    };

export type BitmapWorkerDecodeResponse =
  | {
      readonly id: number;
      readonly format: 'pgs';
      readonly track?: DecodedPgsTrack;
      readonly error?: string;
    }
  | {
      readonly id: number;
      readonly format: 'vobsub';
      readonly track?: DecodedVobSubTrack;
      readonly error?: string;
    };

async function encodeRgbaForTransfer(
  rgba: Uint8ClampedArray<ArrayBuffer>,
  width: number,
  height: number,
  canImageBitmap: boolean,
): Promise<{
  readonly bitmap: ImageBitmap | null;
  readonly rgba: Uint8ClampedArray<ArrayBuffer> | null;
}> {
  if (canImageBitmap && rgba.length === width * height * 4) {
    try {
      const imgData = new ImageData(rgba, width, height);
      const bitmap = await createImageBitmap(imgData);
      return { bitmap, rgba: null };
    } catch {
      return { bitmap: null, rgba };
    }
  }
  return { bitmap: null, rgba };
}

export async function decodePgsBufferToTrack(buffer: ArrayBuffer): Promise<DecodedPgsTrack> {
  const parsed = parsePgsSup(buffer);
  const canImageBitmap = typeof createImageBitmap === 'function' && typeof ImageData === 'function';
  const cues: DecodedPgsCue[] = [];

  for (const cue of parsed.cues) {
    const objects: DecodedPgsObject[] = [];
    for (const obj of cue.objects) {
      const rgba = decodePgsObjectRgba(obj);
      const encoded = await encodeRgbaForTransfer(rgba, obj.width, obj.height, canImageBitmap);
      objects.push({
        objectId: obj.objectId,
        x: obj.x,
        y: obj.y,
        width: obj.width,
        height: obj.height,
        crop: obj.crop ?? null,
        window: obj.window ?? null,
        bitmap: encoded.bitmap,
        rgba: encoded.rgba,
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

export async function decodeVobSubBufferToTrack(buffer: ArrayBuffer): Promise<DecodedVobSubTrack> {
  const parsed = parseGvob(buffer);
  const canImageBitmap = typeof createImageBitmap === 'function' && typeof ImageData === 'function';
  const cues: DecodedVobSubCue[] = [];

  for (const cue of parsed.cues) {
    const rgba = decodeVobSubCueRgba(cue, parsed.paletteRgb);
    const encoded = await encodeRgbaForTransfer(rgba, cue.width, cue.height, canImageBitmap);
    cues.push({
      startMs: cue.startMs,
      endMs: cue.endMs,
      startSec: cue.startSec,
      endSec: cue.endSec,
      forced: cue.forced,
      x: cue.x,
      y: cue.y,
      width: cue.width,
      height: cue.height,
      bitmap: encoded.bitmap,
      rgba: encoded.rgba,
    });
  }

  return {
    canvasWidth: parsed.canvasWidth,
    canvasHeight: parsed.canvasHeight,
    cues,
  };
}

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
  workerSelf.onmessage = (ev: MessageEvent<BitmapWorkerDecodeRequest>) => {
    const req = ev.data;
    if (req.format === 'vobsub') {
      void decodeVobSubBufferToTrack(req.buffer)
        .then((track) => {
          const transfer: Transferable[] = [];
          for (const cue of track.cues) {
            if (cue.bitmap) {
              transfer.push(cue.bitmap);
            } else if (cue.rgba) {
              transfer.push(cue.rgba.buffer);
            }
          }
          workerSelf.postMessage({ id: req.id, format: 'vobsub', track }, transfer);
        })
        .catch((err: unknown) => {
          workerSelf.postMessage(
            {
              id: req.id,
              format: 'vobsub',
              error: err instanceof Error ? err.message : 'VobSub worker decode failed',
            },
            [],
          );
        });
      return;
    }

    void decodePgsBufferToTrack(req.buffer)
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
        workerSelf.postMessage({ id: req.id, format: 'pgs', track }, transfer);
      })
      .catch((err: unknown) => {
        workerSelf.postMessage(
          {
            id: req.id,
            format: 'pgs',
            error: err instanceof Error ? err.message : 'PGS worker decode failed',
          },
          [],
        );
      });
  };
}
