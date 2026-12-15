// Pure-TypeScript GVOB (goby.vobsub.v1) binary wire format and DVD SPU parser.

import { decodeVobSubRle, MAX_VOBSUB_DIM } from './rle.ts';

export const GVOB_VERSION = 1;
export const GVOB_HEADER_BYTES = 61;
export const VOBSUB_DEFAULT_WIDTH = 720;
export const VOBSUB_DEFAULT_HEIGHT = 480;
export const VOBSUB_FALLBACK_DURATION_MS = 3000;

export const SPU_CMD_FSTA_DSP = 0x00;
export const SPU_CMD_STA_DSP = 0x01;
export const SPU_CMD_STP_DSP = 0x02;
export const SPU_CMD_SET_COLOR = 0x03;
export const SPU_CMD_SET_CONTR = 0x04;
export const SPU_CMD_SET_DAREA = 0x05;
export const SPU_CMD_SET_DSPXA = 0x06;
export const SPU_CMD_CHG_COLCON = 0x07;
export const SPU_CMD_END = 0xff;

const GVOB_MAGIC_0 = 0x47; // 'G'
const GVOB_MAGIC_1 = 0x56; // 'V'
const GVOB_MAGIC_2 = 0x4f; // 'O'
const GVOB_MAGIC_3 = 0x42; // 'B'

const GVOB_CUE_HEADER_BYTES = 16;
const MAX_DCSQ_ITERATIONS = 16;
const PALETTE_BYTES = 16 * 3;

export interface VobSubCue {
  readonly startMs: number;
  readonly endMs: number;
  readonly startSec: number;
  readonly endSec: number;
  readonly forced: boolean;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
  readonly colorIdx: readonly [number, number, number, number];
  readonly alpha: readonly [number, number, number, number];
  readonly evenOffset: number;
  readonly oddOffset: number;
  readonly ctrlOffset: number;
  readonly spuData: Uint8Array;
}

export interface VobSubTrack {
  readonly canvasWidth: number;
  readonly canvasHeight: number;
  readonly paletteRgb: Uint8Array;
  readonly cues: readonly VobSubCue[];
}

/**
 * Decodes a single parsed VobSub cue into an RGBA pixel buffer using the track's
 * 16-entry RGB palette.
 */
export function decodeVobSubCueRgba(
  cue: VobSubCue,
  paletteRgb: Uint8Array,
): Uint8ClampedArray<ArrayBuffer> {
  return decodeVobSubRle({
    spuData: cue.spuData,
    evenOffset: cue.evenOffset,
    oddOffset: cue.oddOffset,
    endOffset: cue.ctrlOffset,
    width: cue.width,
    height: cue.height,
    colorIdx: cue.colorIdx,
    alpha: cue.alpha,
    paletteRgb,
  });
}

/**
 * Parses a single raw DVD Sub-Picture Unit (SPU) packet and combines it with the
 * container PTS and duration (in milliseconds). Returns `null` if the SPU is
 * malformed, truncated, or lacks valid display area / field offsets.
 */
export function parseVobSubSpu(
  spuData: Uint8Array,
  ptsMs: number,
  durationMs: number,
): VobSubCue | null {
  if (spuData.length < 4 || !Number.isFinite(ptsMs)) {
    return null;
  }

  const view = new DataView(spuData.buffer, spuData.byteOffset, spuData.byteLength);
  const declaredSize = view.getUint16(0, false);
  const effectiveEnd =
    declaredSize >= 4 && declaredSize <= spuData.length ? declaredSize : spuData.length;

  const ctrlOffset = view.getUint16(2, false);
  if (ctrlOffset < 4 || ctrlOffset + 4 > effectiveEnd) {
    return null;
  }

  let forced = false;
  let startDelayMs: number | null = null;
  let stopDelayMs: number | null = null;

  let colorIdx: [number, number, number, number] = [0, 1, 2, 3];
  let alpha: [number, number, number, number] = [0, 255, 255, 255];
  let hasNonZeroAlpha = false;
  let hasAlphaCmd = false;

  let hasDarea = false;
  let x = 0;
  let y = 0;
  let width = 0;
  let height = 0;

  let hasDspxa = false;
  let evenOffset = 0;
  let oddOffset = 0;

  let dcsqOffset = ctrlOffset;
  const visitedOffsets = new Set<number>();

  for (let iter = 0; iter < MAX_DCSQ_ITERATIONS; iter += 1) {
    if (dcsqOffset < 4 || dcsqOffset + 4 > effectiveEnd || visitedOffsets.has(dcsqOffset)) {
      break;
    }
    visitedOffsets.add(dcsqOffset);

    const stm = view.getUint16(dcsqOffset, false);
    const delayMs = Math.round((stm * 1024) / 90);
    const nextOffset = view.getUint16(dcsqOffset + 2, false);

    let cmdCursor = dcsqOffset + 4;
    while (cmdCursor < effectiveEnd) {
      const cmd = spuData[cmdCursor++]!;
      if (cmd === SPU_CMD_END) {
        break;
      }

      switch (cmd) {
        case SPU_CMD_FSTA_DSP:
          forced = true;
          if (startDelayMs === null) {
            startDelayMs = delayMs;
          }
          break;

        case SPU_CMD_STA_DSP:
          if (startDelayMs === null) {
            startDelayMs = delayMs;
          }
          break;

        case SPU_CMD_STP_DSP:
          if (stopDelayMs === null) {
            stopDelayMs = delayMs;
          }
          break;

        case SPU_CMD_SET_COLOR: {
          if (cmdCursor + 2 > effectiveEnd) {
            cmdCursor = effectiveEnd;
            break;
          }
          const b0 = spuData[cmdCursor]!;
          const b1 = spuData[cmdCursor + 1]!;
          cmdCursor += 2;
          // DVD order: [e2 (pix 3), e1 (pix 2), p (pix 1), b (pix 0)]
          colorIdx = [b1 & 0x0f, (b1 >>> 4) & 0x0f, b0 & 0x0f, (b0 >>> 4) & 0x0f];
          break;
        }

        case SPU_CMD_SET_CONTR: {
          if (cmdCursor + 2 > effectiveEnd) {
            cmdCursor = effectiveEnd;
            break;
          }
          const b0 = spuData[cmdCursor]!;
          const b1 = spuData[cmdCursor + 1]!;
          cmdCursor += 2;
          // DVD order: [e2 (pix 3), e1 (pix 2), p (pix 1), b (pix 0)], scaled 0..15 -> 0..255
          const nextAlpha: [number, number, number, number] = [
            (b1 & 0x0f) * 17,
            ((b1 >>> 4) & 0x0f) * 17,
            (b0 & 0x0f) * 17,
            ((b0 >>> 4) & 0x0f) * 17,
          ];
          const isNonZero =
            nextAlpha[0] !== 0 || nextAlpha[1] !== 0 || nextAlpha[2] !== 0 || nextAlpha[3] !== 0;
          // Avoid letting a trailing fade-out/blank DCSQ zero out a visible cue's contrast.
          if (!hasAlphaCmd || isNonZero || !hasNonZeroAlpha) {
            alpha = nextAlpha;
            hasAlphaCmd = true;
            if (isNonZero) {
              hasNonZeroAlpha = true;
            }
          }
          break;
        }

        case SPU_CMD_SET_DAREA: {
          if (cmdCursor + 6 > effectiveEnd) {
            cmdCursor = effectiveEnd;
            break;
          }
          const b0 = spuData[cmdCursor]!;
          const b1 = spuData[cmdCursor + 1]!;
          const b2 = spuData[cmdCursor + 2]!;
          const b3 = spuData[cmdCursor + 3]!;
          const b4 = spuData[cmdCursor + 4]!;
          const b5 = spuData[cmdCursor + 5]!;
          cmdCursor += 6;

          const x1 = (b0 << 4) | (b1 >>> 4);
          const x2 = ((b1 & 0x0f) << 8) | b2;
          const y1 = (b3 << 4) | (b4 >>> 4);
          const y2 = ((b4 & 0x0f) << 8) | b5;
          x = x1;
          y = y1;
          width = x2 - x1 + 1;
          height = y2 - y1 + 1;
          hasDarea = true;
          break;
        }

        case SPU_CMD_SET_DSPXA: {
          if (cmdCursor + 4 > effectiveEnd) {
            cmdCursor = effectiveEnd;
            break;
          }
          evenOffset = view.getUint16(cmdCursor, false);
          oddOffset = view.getUint16(cmdCursor + 2, false);
          cmdCursor += 4;
          hasDspxa = true;
          break;
        }

        case SPU_CMD_CHG_COLCON: {
          if (cmdCursor + 2 > effectiveEnd) {
            cmdCursor = effectiveEnd;
            break;
          }
          const colconLen = view.getUint16(cmdCursor, false);
          if (colconLen < 2 || cmdCursor + colconLen > effectiveEnd) {
            cmdCursor = effectiveEnd;
            break;
          }
          cmdCursor += colconLen;
          break;
        }

        default:
          // Unknown command length: stop scanning this DCSQ block safely.
          cmdCursor = effectiveEnd;
          break;
      }
    }

    if (nextOffset === dcsqOffset || nextOffset < 4 || nextOffset + 4 > effectiveEnd) {
      break;
    }
    dcsqOffset = nextOffset;
  }

  if (
    !hasDarea ||
    !hasDspxa ||
    width <= 0 ||
    height <= 0 ||
    width > MAX_VOBSUB_DIM ||
    height > MAX_VOBSUB_DIM ||
    evenOffset < 4 ||
    evenOffset > effectiveEnd ||
    oddOffset < 4 ||
    oddOffset > effectiveEnd
  ) {
    return null;
  }

  const startMs = ptsMs + (startDelayMs ?? 0);
  let endMs: number;
  if (durationMs > 0) {
    endMs = ptsMs + durationMs > startMs ? ptsMs + durationMs : startMs + durationMs;
  } else if (stopDelayMs !== null && ptsMs + stopDelayMs > startMs) {
    endMs = ptsMs + stopDelayMs;
  } else {
    endMs = startMs + VOBSUB_FALLBACK_DURATION_MS;
  }

  return {
    startMs,
    endMs,
    startSec: startMs / 1000,
    endSec: endMs / 1000,
    forced,
    x,
    y,
    width,
    height,
    colorIdx,
    alpha,
    evenOffset,
    oddOffset,
    ctrlOffset,
    spuData: effectiveEnd === spuData.length ? spuData : spuData.subarray(0, effectiveEnd),
  };
}

/**
 * Parses a Goby `GVOB` (`goby.vobsub.v1`) binary stream into a time-sorted `VobSubTrack`.
 *
 * Throws on non-empty input with invalid magic, truncated header, or unsupported version.
 * Gracefully stops if trailing cue packets are truncated.
 */
export function parseGvob(input: ArrayBuffer | Uint8Array): VobSubTrack {
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  if (bytes.length === 0) {
    return {
      canvasWidth: VOBSUB_DEFAULT_WIDTH,
      canvasHeight: VOBSUB_DEFAULT_HEIGHT,
      paletteRgb: new Uint8Array(PALETTE_BYTES),
      cues: [],
    };
  }

  if (
    bytes.length < GVOB_HEADER_BYTES ||
    bytes[0] !== GVOB_MAGIC_0 ||
    bytes[1] !== GVOB_MAGIC_1 ||
    bytes[2] !== GVOB_MAGIC_2 ||
    bytes[3] !== GVOB_MAGIC_3
  ) {
    throw new Error('Invalid GVOB header magic');
  }

  const version = bytes[4]!;
  if (version !== GVOB_VERSION) {
    throw new Error(`Unsupported GVOB version: ${version}`);
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const rawCanvasW = view.getUint16(5, false);
  const rawCanvasH = view.getUint16(7, false);
  const canvasWidth = Math.min(rawCanvasW > 0 ? rawCanvasW : VOBSUB_DEFAULT_WIDTH, MAX_VOBSUB_DIM);
  const canvasHeight = Math.min(rawCanvasH > 0 ? rawCanvasH : VOBSUB_DEFAULT_HEIGHT, MAX_VOBSUB_DIM);
  const paletteRgb = bytes.slice(9, 9 + PALETTE_BYTES);
  const cueCount = view.getUint32(57, false);

  const cues: VobSubCue[] = [];
  let offset = GVOB_HEADER_BYTES;

  for (let i = 0; i < cueCount; i += 1) {
    if (offset + GVOB_CUE_HEADER_BYTES > bytes.length) {
      break;
    }

    const ptsMs = Number(view.getBigInt64(offset, false));
    const durationMs = view.getUint32(offset + 8, false);
    const spuLen = view.getUint32(offset + 12, false);
    const spuStart = offset + GVOB_CUE_HEADER_BYTES;
    const spuEnd = spuStart + spuLen;

    if (spuEnd > bytes.length) {
      break;
    }

    if (spuLen >= 4) {
      const spuData = bytes.subarray(spuStart, spuEnd);
      const cue = parseVobSubSpu(spuData, ptsMs, durationMs);
      if (cue) {
        cues.push(cue);
      }
    }

    offset = spuEnd;
  }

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

  return {
    canvasWidth,
    canvasHeight,
    paletteRgb,
    cues,
  };
}

/**
 * Binary searches `track.cues` for the active cue at `timeSec` (`startSec <= timeSec < endSec`).
 * Returns the cue index, or `-1` when no subtitle is active.
 */
export function findVobSubCueIndexAtTime(
  track: { readonly cues: readonly Pick<VobSubCue, 'startSec' | 'endSec'>[] },
  timeSec: number,
): number {
  const { cues } = track;
  if (cues.length === 0 || !Number.isFinite(timeSec) || timeSec < cues[0]!.startSec) {
    return -1;
  }

  let lo = 0;
  let hi = cues.length - 1;
  let candidate = -1;

  while (lo <= hi) {
    const mid = (lo + hi) >>> 1;
    if (cues[mid]!.startSec <= timeSec) {
      candidate = mid;
      lo = mid + 1;
    } else {
      hi = mid - 1;
    }
  }

  if (candidate < 0) {
    return -1;
  }

  if (timeSec < cues[candidate]!.endSec) {
    return candidate;
  }

  // Handle overlapping cues where an earlier longer cue still covers `timeSec`
  // after a shorter nested cue has ended.
  for (let i = candidate - 1; i >= 0 && candidate - i <= 16; i -= 1) {
    if (timeSec < cues[i]!.endSec) {
      return i;
    }
  }
  return -1;
}

/**
 * Returns the active `VobSubCue` at `timeSec`, or `null` if none is visible.
 */
export function findVobSubCueAtTime(track: VobSubTrack, timeSec: number): VobSubCue | null {
  const idx = findVobSubCueIndexAtTime(track, timeSec);
  return idx >= 0 ? track.cues[idx]! : null;
}
