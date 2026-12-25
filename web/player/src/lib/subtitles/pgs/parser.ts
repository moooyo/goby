// Pure-TypeScript Blu-ray PGS (.sup) binary parser and timestamp cue index.

import { decodePgsRle, MAX_PGS_DIM, MAX_PGS_PIXELS, ycbcrToRgba } from './rle.ts';

export const PGS_CLOCK_HZ = 90_000;

export const PGS_SEG_PDS = 0x14;
export const PGS_SEG_ODS = 0x15;
export const PGS_SEG_PCS = 0x16;
export const PGS_SEG_WDS = 0x17;
export const PGS_SEG_END = 0x80;

const PGS_MAGIC_0 = 0x50; // 'P'
const PGS_MAGIC_1 = 0x47; // 'G'
const PGS_HEADER_BYTES = 13;

export interface PgsCropRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export interface PgsWindow {
  readonly id: number;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export interface PgsRenderedObject {
  readonly objectId: number;
  readonly windowId: number;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
  readonly crop?: PgsCropRect;
  readonly window?: PgsWindow;
  readonly rle: Uint8Array;
  readonly paletteRgba: Uint8ClampedArray;
}

export interface PgsCue {
  readonly startSec: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly objects: readonly PgsRenderedObject[];
}

export interface PgsTrack {
  readonly cues: readonly PgsCue[];
}

interface CompositionObjectRef {
  readonly objectId: number;
  readonly windowId: number;
  readonly x: number;
  readonly y: number;
  readonly crop?: PgsCropRect;
}

interface PendingPcs {
  readonly pts: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly paletteId: number;
  readonly objects: readonly CompositionObjectRef[];
}

interface DecodedOds {
  readonly width: number;
  readonly height: number;
  readonly rle: Uint8Array;
}

interface PendingOds {
  readonly width: number;
  readonly height: number;
  readonly expectedRleLen: number;
  readonly chunks: Uint8Array[];
  totalLen: number;
}

const EMPTY_PALETTE = new Uint8ClampedArray(256 * 4);

function concatChunks(chunks: readonly Uint8Array[], totalLen: number, expectedLen: number): Uint8Array {
  const targetLen = expectedLen > 0 && expectedLen < totalLen ? expectedLen : totalLen;
  const out = new Uint8Array(targetLen);
  let pos = 0;
  for (const chunk of chunks) {
    if (pos >= targetLen) break;
    const copyLen = Math.min(chunk.length, targetLen - pos);
    out.set(copyLen === chunk.length ? chunk : chunk.subarray(0, copyLen), pos);
    pos += copyLen;
  }
  return out;
}

/**
 * Decodes a single PGS rendered object into an RGBA pixel buffer using its
 * associated RLE data and palette snapshot.
 */
export function decodePgsObjectRgba(obj: PgsRenderedObject): Uint8ClampedArray<ArrayBuffer> {
  return decodePgsRle(obj.rle, obj.width, obj.height, obj.paletteRgba);
}

/**
 * Parses a Blu-ray PGS `.sup` binary buffer into a time-sorted `PgsTrack`.
 *
 * Throws on non-empty input whose initial header does not carry `"PG"` magic.
 * Gracefully stops if a trailing segment is truncated.
 */
export function parsePgsSup(input: ArrayBuffer | Uint8Array): PgsTrack {
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  if (bytes.length === 0) {
    return { cues: [] };
  }

  if (bytes.length < PGS_HEADER_BYTES || bytes[0] !== PGS_MAGIC_0 || bytes[1] !== PGS_MAGIC_1) {
    throw new Error('Invalid PGS .sup header magic');
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);

  const palettes = new Map<number, Uint8ClampedArray>();
  const objects = new Map<number, DecodedOds>();
  const pendingOds = new Map<number, PendingOds>();
  const windows = new Map<number, PgsWindow>();

  let pendingPcs: PendingPcs | null = null;
  let activeCompositionObjects: readonly CompositionObjectRef[] = [];

  const cues: PgsCue[] = [];
  let offset = 0;

  while (offset + PGS_HEADER_BYTES <= bytes.length) {
    if (bytes[offset] !== PGS_MAGIC_0 || bytes[offset + 1] !== PGS_MAGIC_1) {
      break;
    }

    const pts = view.getUint32(offset + 2, false);
    // DTS at offset + 6 (4 bytes BE) is validated as part of the 13-byte header.
    const segType = bytes[offset + 10]!;
    const segSize = view.getUint16(offset + 11, false);
    const payloadStart = offset + PGS_HEADER_BYTES;
    const payloadEnd = payloadStart + segSize;

    if (payloadEnd > bytes.length) {
      break;
    }

    switch (segType) {
      case PGS_SEG_PCS: {
        if (segSize < 11) break;
        const videoWidth = view.getUint16(payloadStart, false);
        const videoHeight = view.getUint16(payloadStart + 2, false);
        // payloadStart + 4: frameRate (1B), +5..+6: compositionNumber (2B)
        const compositionState = bytes[payloadStart + 7]!;
        const paletteUpdateFlag = bytes[payloadStart + 8]!;
        const paletteId = bytes[payloadStart + 9]!;
        const numObjects = bytes[payloadStart + 10]!;

        // Epoch Start (0x80) resets all epoch-scoped decoder state.
        if (compositionState === 0x80) {
          palettes.clear();
          objects.clear();
          pendingOds.clear();
          windows.clear();
          activeCompositionObjects = [];
        }

        const parsedObjects: CompositionObjectRef[] = [];
        let cursor = payloadStart + 11;
        for (let idx = 0; idx < numObjects; idx += 1) {
          if (cursor + 8 > payloadEnd) break;
          const objectId = view.getUint16(cursor, false);
          const windowId = bytes[cursor + 2]!;
          const croppedFlag = bytes[cursor + 3]!;
          const x = view.getUint16(cursor + 4, false);
          const y = view.getUint16(cursor + 6, false);
          cursor += 8;

          let crop: PgsCropRect | undefined;
          if ((croppedFlag & 0x40) !== 0) {
            if (cursor + 8 > payloadEnd) break;
            crop = {
              x: view.getUint16(cursor, false),
              y: view.getUint16(cursor + 2, false),
              width: view.getUint16(cursor + 4, false),
              height: view.getUint16(cursor + 6, false),
            };
            cursor += 8;
          }

          parsedObjects.push(
            crop
              ? { objectId, windowId, x, y, crop }
              : { objectId, windowId, x, y },
          );
        }

        // Palette-only updates (0x80) retain the active composition objects while
        // re-rendering them with an updated palette (e.g. fade-in/fade-out).
        const effectiveObjects =
          paletteUpdateFlag === 0x80 && parsedObjects.length === 0
            ? activeCompositionObjects
            : parsedObjects;
        activeCompositionObjects = effectiveObjects;

        pendingPcs = {
          pts,
          videoWidth,
          videoHeight,
          paletteId,
          objects: effectiveObjects,
        };
        break;
      }

      case PGS_SEG_WDS: {
        if (segSize < 1) break;
        const numWindows = bytes[payloadStart]!;
        let cursor = payloadStart + 1;
        for (let idx = 0; idx < numWindows; idx += 1) {
          if (cursor + 9 > payloadEnd) break;
          const id = bytes[cursor]!;
          const x = view.getUint16(cursor + 1, false);
          const y = view.getUint16(cursor + 3, false);
          const width = view.getUint16(cursor + 5, false);
          const height = view.getUint16(cursor + 7, false);
          windows.set(id, { id, x, y, width, height });
          cursor += 9;
        }
        break;
      }

      case PGS_SEG_PDS: {
        if (segSize < 2) break;
        const paletteId = bytes[payloadStart]!;
        // payloadStart + 1: paletteVersion (1B)
        // Copy-on-write so earlier cues holding previous palette snapshots stay immutable.
        const existing = palettes.get(paletteId);
        const palette = existing ? existing.slice() : new Uint8ClampedArray(256 * 4);

        let cursor = payloadStart + 2;
        while (cursor + 5 <= payloadEnd) {
          const entryId = bytes[cursor]!;
          const y = bytes[cursor + 1]!;
          const cr = bytes[cursor + 2]!;
          const cb = bytes[cursor + 3]!;
          const alpha = bytes[cursor + 4]!;
          const [r, g, b, a] = ycbcrToRgba(y, cr, cb, alpha);
          const pOff = entryId * 4;
          palette[pOff] = r;
          palette[pOff + 1] = g;
          palette[pOff + 2] = b;
          palette[pOff + 3] = a;
          cursor += 5;
        }
        palettes.set(paletteId, palette);
        break;
      }

      case PGS_SEG_ODS: {
        if (segSize < 4) break;
        const objectId = view.getUint16(payloadStart, false);
        // payloadStart + 2: objectVersion (1B)
        const seqFlag = bytes[payloadStart + 3]!;
        const isFirst = (seqFlag & 0x80) !== 0;
        const isLast = (seqFlag & 0x40) !== 0;

        if (isFirst) {
          if (segSize < 11) break;
          const dataLen =
            (bytes[payloadStart + 4]! << 16) |
            (bytes[payloadStart + 5]! << 8) |
            bytes[payloadStart + 6]!;
          const width = view.getUint16(payloadStart + 7, false);
          const height = view.getUint16(payloadStart + 9, false);
          if (
            width <= 0 ||
            height <= 0 ||
            width > MAX_PGS_DIM ||
            height > MAX_PGS_DIM ||
            width * height > MAX_PGS_PIXELS
          ) {
            pendingOds.delete(objectId);
            objects.delete(objectId);
            break;
          }
          const expectedRleLen = Math.max(0, dataLen - 4);
          const fragment = bytes.subarray(payloadStart + 11, payloadEnd);

          if (isLast) {
            const rle =
              expectedRleLen > 0 && expectedRleLen < fragment.length
                ? fragment.subarray(0, expectedRleLen)
                : fragment;
            objects.set(objectId, { width, height, rle });
            pendingOds.delete(objectId);
          } else {
            pendingOds.set(objectId, {
              width,
              height,
              expectedRleLen,
              chunks: [fragment],
              totalLen: fragment.length,
            });
          }
        } else {
          const pending = pendingOds.get(objectId);
          if (!pending) break;
          const fragment = bytes.subarray(payloadStart + 4, payloadEnd);
          pending.chunks.push(fragment);
          pending.totalLen += fragment.length;

          if (isLast) {
            const rle = concatChunks(pending.chunks, pending.totalLen, pending.expectedRleLen);
            objects.set(objectId, {
              width: pending.width,
              height: pending.height,
              rle,
            });
            pendingOds.delete(objectId);
          }
        }
        break;
      }

      case PGS_SEG_END: {
        if (!pendingPcs) break;
        const paletteRgba = palettes.get(pendingPcs.paletteId) ?? EMPTY_PALETTE;
        const renderedObjects: PgsRenderedObject[] = [];

        for (const ref of pendingPcs.objects) {
          const decoded = objects.get(ref.objectId);
          if (
            !decoded ||
            decoded.width <= 0 ||
            decoded.height <= 0 ||
            decoded.width > MAX_PGS_DIM ||
            decoded.height > MAX_PGS_DIM ||
            decoded.width * decoded.height > MAX_PGS_PIXELS
          ) {
            continue;
          }
          const win = windows.get(ref.windowId);
          renderedObjects.push({
            objectId: ref.objectId,
            windowId: ref.windowId,
            x: ref.x,
            y: ref.y,
            width: decoded.width,
            height: decoded.height,
            ...(ref.crop ? { crop: ref.crop } : {}),
            ...(win ? { window: win } : {}),
            rle: decoded.rle,
            paletteRgba,
          });
        }

        cues.push({
          startSec: pendingPcs.pts / PGS_CLOCK_HZ,
          videoWidth: pendingPcs.videoWidth,
          videoHeight: pendingPcs.videoHeight,
          objects: renderedObjects,
        });
        pendingPcs = null;
        break;
      }

      default:
        // Ignore unknown segment types per forward-compatibility.
        break;
    }

    offset = payloadEnd;
  }

  // Ensure cues are sorted monotonically by startSec (preserve decode order for ties).
  let needsSort = false;
  for (let i = 1; i < cues.length; i += 1) {
    if (cues[i]!.startSec < cues[i - 1]!.startSec) {
      needsSort = true;
      break;
    }
  }
  if (needsSort) {
    cues.sort((a, b) => a.startSec - b.startSec);
  }

  return { cues };
}

/**
 * Returns the index of the latest cue whose `startSec <= timeSec`, or -1 before the first cue.
 */
export function findPgsCueIndexAtTime(track: PgsTrack, timeSec: number): number {
  const { cues } = track;
  if (cues.length === 0 || !Number.isFinite(timeSec) || timeSec < cues[0]!.startSec) {
    return -1;
  }

  let lo = 0;
  let hi = cues.length - 1;
  let result = -1;

  while (lo <= hi) {
    const mid = (lo + hi) >>> 1;
    if (cues[mid]!.startSec <= timeSec) {
      result = mid;
      lo = mid + 1;
    } else {
      hi = mid - 1;
    }
  }

  return result;
}

/**
 * Binary searches `track.cues` for the latest cue with `cue.startSec <= timeSec`,
 * or `null` before the first cue.
 */
export function findPgsCueAtTime(track: PgsTrack, timeSec: number): PgsCue | null {
  const idx = findPgsCueIndexAtTime(track, timeSec);
  return idx >= 0 ? track.cues[idx]! : null;
}
