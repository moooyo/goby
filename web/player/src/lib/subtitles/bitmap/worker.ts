// Unified dedicated Web Worker for off-main-thread bitmap subtitle parsing and
// lazy per-cue RLE -> RGBA / ImageBitmap decoding for both Blu-ray PGS (.sup)
// and DVD VobSub (GVOB).

import {
  decodePgsObjectRgba,
  parsePgsSup,
  type PgsCropRect,
  type PgsTrack,
  type PgsWindow,
} from '../pgs/parser.ts';
import { decodeVobSubCueRgba, parseGvob, type VobSubTrack } from '../vobsub/parser.ts';

export { parseGvob, parsePgsSup };

export interface ParsedPgsCueMeta {
  readonly startSec: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly objectCount: number;
}

export interface ParsedPgsTrack {
  readonly trackId: number;
  readonly cues: readonly ParsedPgsCueMeta[];
}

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
  readonly cueIndex: number;
  readonly startSec: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly objects: readonly DecodedPgsObject[];
}

export interface ParsedVobSubCueMeta {
  readonly startMs: number;
  readonly endMs: number;
  readonly startSec: number;
  readonly endSec: number;
  readonly forced: boolean;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export interface ParsedVobSubTrack {
  readonly trackId: number;
  readonly canvasWidth: number;
  readonly canvasHeight: number;
  readonly cues: readonly ParsedVobSubCueMeta[];
}

export interface DecodedVobSubCueBitmap {
  readonly cueIndex: number;
  readonly width: number;
  readonly height: number;
  readonly bitmap: ImageBitmap | null;
  readonly rgba: Uint8ClampedArray<ArrayBuffer> | null;
}

export type BitmapWorkerDecodeRequest =
  | {
      readonly id: number;
      readonly type: 'pgs-load';
      readonly trackId: number;
      readonly buffer: ArrayBuffer;
    }
  | {
      readonly id: number;
      readonly type: 'pgs-decode-cue';
      readonly trackId: number;
      readonly cueIndex: number;
    }
  | {
      readonly type: 'pgs-release';
      readonly trackId: number;
    }
  | {
      readonly id: number;
      readonly type: 'vobsub-load';
      readonly trackId: number;
      readonly buffer: ArrayBuffer;
    }
  | {
      readonly id: number;
      readonly type: 'vobsub-decode-cue';
      readonly trackId: number;
      readonly cueIndex: number;
    }
  | {
      readonly type: 'vobsub-release';
      readonly trackId: number;
    };

export type BitmapWorkerDecodeResponse =
  | {
      readonly id: number;
      readonly type: 'pgs-load';
      readonly track?: ParsedPgsTrack;
      readonly error?: string;
    }
  | {
      readonly id: number;
      readonly type: 'pgs-decode-cue';
      readonly decoded?: DecodedPgsCue;
      readonly error?: string;
    }
  | {
      readonly id: number;
      readonly type: 'vobsub-load';
      readonly track?: ParsedVobSubTrack;
      readonly error?: string;
    }
  | {
      readonly id: number;
      readonly type: 'vobsub-decode-cue';
      readonly decoded?: DecodedVobSubCueBitmap;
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

export function toParsedPgsTrack(trackId: number, parsed: PgsTrack): ParsedPgsTrack {
  const cues: ParsedPgsCueMeta[] = new Array(parsed.cues.length);
  for (let i = 0; i < parsed.cues.length; i += 1) {
    const cue = parsed.cues[i]!;
    cues[i] = {
      startSec: cue.startSec,
      videoWidth: cue.videoWidth,
      videoHeight: cue.videoHeight,
      objectCount: cue.objects.length,
    };
  }
  return { trackId, cues };
}

export function decodePgsCueFromTrackSync(parsed: PgsTrack, cueIndex: number): DecodedPgsCue {
  const cue = parsed.cues[cueIndex];
  if (!cue) {
    throw new Error(`PGS cue index ${cueIndex} out of range (0..${parsed.cues.length})`);
  }
  const objects: DecodedPgsObject[] = new Array(cue.objects.length);
  for (let i = 0; i < cue.objects.length; i += 1) {
    const obj = cue.objects[i]!;
    objects[i] = {
      objectId: obj.objectId,
      x: obj.x,
      y: obj.y,
      width: obj.width,
      height: obj.height,
      crop: obj.crop ?? null,
      window: obj.window ?? null,
      bitmap: null,
      rgba: decodePgsObjectRgba(obj),
    };
  }
  return {
    cueIndex,
    startSec: cue.startSec,
    videoWidth: cue.videoWidth,
    videoHeight: cue.videoHeight,
    objects,
  };
}

export async function decodePgsCueFromTrack(
  parsed: PgsTrack,
  cueIndex: number,
): Promise<DecodedPgsCue> {
  const cue = parsed.cues[cueIndex];
  if (!cue) {
    throw new Error(`PGS cue index ${cueIndex} out of range (0..${parsed.cues.length})`);
  }
  const canImageBitmap = typeof createImageBitmap === 'function' && typeof ImageData === 'function';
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
  return {
    cueIndex,
    startSec: cue.startSec,
    videoWidth: cue.videoWidth,
    videoHeight: cue.videoHeight,
    objects,
  };
}

export function toParsedVobSubTrack(trackId: number, parsed: VobSubTrack): ParsedVobSubTrack {
  const cues: ParsedVobSubCueMeta[] = new Array(parsed.cues.length);
  for (let i = 0; i < parsed.cues.length; i += 1) {
    const cue = parsed.cues[i]!;
    cues[i] = {
      startMs: cue.startMs,
      endMs: cue.endMs,
      startSec: cue.startSec,
      endSec: cue.endSec,
      forced: cue.forced,
      x: cue.x,
      y: cue.y,
      width: cue.width,
      height: cue.height,
    };
  }
  return {
    trackId,
    canvasWidth: parsed.canvasWidth,
    canvasHeight: parsed.canvasHeight,
    cues,
  };
}

export function decodeVobSubCueFromTrackSync(
  parsed: VobSubTrack,
  cueIndex: number,
): DecodedVobSubCueBitmap {
  const cue = parsed.cues[cueIndex];
  if (!cue) {
    throw new Error(`VobSub cue index ${cueIndex} out of range (0..${parsed.cues.length})`);
  }
  const rgba = decodeVobSubCueRgba(cue, parsed.paletteRgb);
  return {
    cueIndex,
    width: cue.width,
    height: cue.height,
    bitmap: null,
    rgba,
  };
}

export async function decodeVobSubCueFromTrack(
  parsed: VobSubTrack,
  cueIndex: number,
): Promise<DecodedVobSubCueBitmap> {
  const cue = parsed.cues[cueIndex];
  if (!cue) {
    throw new Error(`VobSub cue index ${cueIndex} out of range (0..${parsed.cues.length})`);
  }
  const canImageBitmap = typeof createImageBitmap === 'function' && typeof ImageData === 'function';
  const rgba = decodeVobSubCueRgba(cue, parsed.paletteRgb);
  const encoded = await encodeRgbaForTransfer(rgba, cue.width, cue.height, canImageBitmap);
  return {
    cueIndex,
    width: cue.width,
    height: cue.height,
    bitmap: encoded.bitmap,
    rgba: encoded.rgba,
  };
}

export function createBitmapWorkerMessageHandler(
  postMessage: (msg: BitmapWorkerDecodeResponse, transfer: Transferable[]) => void,
): (ev: MessageEvent<BitmapWorkerDecodeRequest>) => void {
  const pgsTracks = new Map<number, PgsTrack>();
  const vobSubTracks = new Map<number, VobSubTrack>();

  return (ev: MessageEvent<BitmapWorkerDecodeRequest>) => {
    const req = ev.data;
    switch (req.type) {
      case 'pgs-release': {
        pgsTracks.delete(req.trackId);
        return;
      }

      case 'pgs-load': {
        try {
          const parsed = parsePgsSup(req.buffer);
          pgsTracks.set(req.trackId, parsed);
          postMessage(
            {
              id: req.id,
              type: 'pgs-load',
              track: toParsedPgsTrack(req.trackId, parsed),
            },
            [],
          );
        } catch (err: unknown) {
          postMessage(
            {
              id: req.id,
              type: 'pgs-load',
              error: err instanceof Error ? err.message : 'PGS worker parse failed',
            },
            [],
          );
        }
        return;
      }

      case 'pgs-decode-cue': {
        const parsed = pgsTracks.get(req.trackId);
        if (!parsed) {
          postMessage(
            {
              id: req.id,
              type: 'pgs-decode-cue',
              error: `PGS track ${req.trackId} is not loaded`,
            },
            [],
          );
          return;
        }
        void decodePgsCueFromTrack(parsed, req.cueIndex)
          .then((decoded) => {
            const transfer: Transferable[] = [];
            for (const obj of decoded.objects) {
              if (obj.bitmap) {
                transfer.push(obj.bitmap);
              } else if (obj.rgba) {
                transfer.push(obj.rgba.buffer);
              }
            }
            postMessage({ id: req.id, type: 'pgs-decode-cue', decoded }, transfer);
          })
          .catch((err: unknown) => {
            postMessage(
              {
                id: req.id,
                type: 'pgs-decode-cue',
                error: err instanceof Error ? err.message : 'PGS worker cue decode failed',
              },
              [],
            );
          });
        return;
      }

      case 'vobsub-release': {
        vobSubTracks.delete(req.trackId);
        return;
      }

      case 'vobsub-load': {
        try {
          const parsed = parseGvob(req.buffer);
          vobSubTracks.set(req.trackId, parsed);
          postMessage(
            {
              id: req.id,
              type: 'vobsub-load',
              track: toParsedVobSubTrack(req.trackId, parsed),
            },
            [],
          );
        } catch (err: unknown) {
          postMessage(
            {
              id: req.id,
              type: 'vobsub-load',
              error: err instanceof Error ? err.message : 'VobSub worker parse failed',
            },
            [],
          );
        }
        return;
      }

      case 'vobsub-decode-cue': {
        const parsed = vobSubTracks.get(req.trackId);
        if (!parsed) {
          postMessage(
            {
              id: req.id,
              type: 'vobsub-decode-cue',
              error: `VobSub track ${req.trackId} is not loaded`,
            },
            [],
          );
          return;
        }

        void decodeVobSubCueFromTrack(parsed, req.cueIndex)
          .then((decoded) => {
            const transfer: Transferable[] = [];
            if (decoded.bitmap) {
              transfer.push(decoded.bitmap);
            } else if (decoded.rgba) {
              transfer.push(decoded.rgba.buffer);
            }
            postMessage({ id: req.id, type: 'vobsub-decode-cue', decoded }, transfer);
          })
          .catch((err: unknown) => {
            postMessage(
              {
                id: req.id,
                type: 'vobsub-decode-cue',
                error: err instanceof Error ? err.message : 'VobSub worker cue decode failed',
              },
              [],
            );
          });
        return;
      }
    }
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
  workerSelf.onmessage = createBitmapWorkerMessageHandler((msg, transfer) => {
    workerSelf.postMessage(msg, transfer);
  });
}
