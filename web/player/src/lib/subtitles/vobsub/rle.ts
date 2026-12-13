// DVD VobSub (SPU) 2-bit interlaced nibble RLE bitmap decoder.

export const MAX_VOBSUB_DIM = 4096;

/**
 * Decodes one interlaced field (even rows `0, 2, 4...` when `startRow === 0`,
 * or odd rows `1, 3, 5...` when `startRow === 1`) of a DVD SPU 2-bit nibble RLE
 * stream into a `width * height` indexed pixel buffer (values `0..3`).
 *
 * DVD SPU nibble RLE forms:
 * - 1 nibble  (`0x4..0xF`):   `run = v >> 2` (1..3),   `color = v & 3`
 * - 2 nibbles (`0x10..0x3F`): `run = c >> 2` (4..15),  `color = c & 3`
 * - 3 nibbles (`0x040..0x0FF`): `run = c >> 2` (16..63), `color = c & 3`
 * - 4 nibbles (`0x0000..0x03FF`): `run = c >> 2` (64..255), `color = c & 3`;
 *   when `run === 0` (`0x0000..0x0003`), fills the remainder of the current row with `color`.
 *
 * At the end of each row (`x >= width`), aligns the nibble cursor to the next byte
 * boundary (discarding an odd trailing nibble) and advances `y += 2`.
 *
 * Bounds-safe: never throws or writes out of bounds on truncated or corrupt streams.
 */
export function decodeVobSubField(
  spuData: Uint8Array,
  fieldOffset: number,
  fieldEnd: number,
  width: number,
  height: number,
  startRow: 0 | 1,
  outIndices: Uint8Array,
): void {
  const safeEnd = Math.min(spuData.length, Math.max(0, Math.floor(fieldEnd)));
  const safeStart = Math.floor(fieldOffset);
  if (
    safeStart < 0 ||
    safeStart >= safeEnd ||
    width <= 0 ||
    height <= 0 ||
    width > MAX_VOBSUB_DIM ||
    height > MAX_VOBSUB_DIM ||
    outIndices.length < width * height
  ) {
    return;
  }

  let nibblePos = safeStart * 2;
  const maxNibble = safeEnd * 2;

  const readNibble = (): number => {
    const byte = spuData[nibblePos >>> 1]!;
    const val = (nibblePos & 1) === 0 ? (byte >>> 4) & 0x0f : byte & 0x0f;
    nibblePos += 1;
    return val;
  };

  let x = 0;
  let y: number = startRow;

  while (y < height && nibblePos < maxNibble) {
    let run: number;
    let color: number;

    const v1 = readNibble();
    if (v1 >= 4) {
      run = v1 >>> 2;
      color = v1 & 3;
    } else {
      if (nibblePos >= maxNibble) break;
      const c2 = (v1 << 4) | readNibble();
      if (c2 >= 16) {
        run = c2 >>> 2;
        color = c2 & 3;
      } else {
        if (nibblePos >= maxNibble) break;
        const c3 = (c2 << 4) | readNibble();
        if (c3 >= 64) {
          run = c3 >>> 2;
          color = c3 & 3;
        } else {
          if (nibblePos >= maxNibble) break;
          const c4 = (c3 << 4) | readNibble();
          color = c4 & 3;
          run = c4 >>> 2;
          if (run === 0) {
            run = width - x;
          }
        }
      }
    }

    const writable = Math.min(run, width - x);
    if (writable > 0) {
      const rowOffset = y * width + x;
      if (color !== 0) {
        outIndices.fill(color, rowOffset, rowOffset + writable);
      }
      x += writable;
    }

    if (x >= width) {
      if ((nibblePos & 1) !== 0) {
        nibblePos += 1;
      }
      x = 0;
      y += 2;
    }
  }
}

export interface DecodeVobSubRleParams {
  readonly spuData: Uint8Array;
  readonly evenOffset: number;
  readonly oddOffset: number;
  readonly endOffset?: number;
  readonly width: number;
  readonly height: number;
  readonly colorIdx: readonly [number, number, number, number];
  readonly alpha: readonly [number, number, number, number];
  readonly paletteRgb: Uint8Array;
}

/**
 * Decodes both interlaced fields of a DVD VobSub SPU bitmap and maps 2-bit pixel
 * values `0..3` through `[colorIdx[pix], alpha[pix]]` and the 16-entry RGB palette
 * into an 8-bit RGBA buffer suitable for `ImageData`.
 *
 * Bounds-safe: caps dimensions at `MAX_VOBSUB_DIM` (4096) and never throws on
 * truncated or out-of-range inputs.
 */
export function decodeVobSubRle(params: DecodeVobSubRleParams): Uint8ClampedArray<ArrayBuffer> {
  const { spuData, evenOffset, oddOffset, width, height, colorIdx, alpha, paletteRgb } = params;

  if (
    !Number.isFinite(width) ||
    !Number.isFinite(height) ||
    width <= 0 ||
    height <= 0 ||
    width > MAX_VOBSUB_DIM ||
    height > MAX_VOBSUB_DIM
  ) {
    return new Uint8ClampedArray(0);
  }

  const w = Math.floor(width);
  const h = Math.floor(height);
  const pixelCount = w * h;
  const indices = new Uint8Array(pixelCount);

  const requestedEnd =
    params.endOffset !== undefined && Number.isFinite(params.endOffset)
      ? Math.min(spuData.length, Math.max(0, Math.floor(params.endOffset)))
      : spuData.length;

  const evenEnd = evenOffset < requestedEnd ? requestedEnd : spuData.length;
  const oddEnd = oddOffset < requestedEnd ? requestedEnd : spuData.length;

  decodeVobSubField(spuData, evenOffset, evenEnd, w, h, 0, indices);
  if (h > 1) {
    decodeVobSubField(spuData, oddOffset, oddEnd, w, h, 1, indices);
  }

  // Precompute 4-entry RGBA lookup table for 2-bit pixel values 0..3.
  const rgbaLut = new Uint8ClampedArray(16);
  const paletteLen = paletteRgb.length;
  for (let pix = 0; pix < 4; pix += 1) {
    const palOff = (colorIdx[pix]! & 0x0f) * 3;
    const lutOff = pix * 4;
    if (palOff + 2 < paletteLen) {
      rgbaLut[lutOff] = paletteRgb[palOff]!;
      rgbaLut[lutOff + 1] = paletteRgb[palOff + 1]!;
      rgbaLut[lutOff + 2] = paletteRgb[palOff + 2]!;
    }
    rgbaLut[lutOff + 3] = alpha[pix]!;
  }

  const out = new Uint8ClampedArray(pixelCount * 4);
  for (let p = 0; p < pixelCount; p += 1) {
    const lutOff = (indices[p]! & 3) * 4;
    const a = rgbaLut[lutOff + 3]!;
    const r = rgbaLut[lutOff]!;
    const g = rgbaLut[lutOff + 1]!;
    const b = rgbaLut[lutOff + 2]!;
    if (r !== 0 || g !== 0 || b !== 0 || a !== 0) {
      const dst = p * 4;
      out[dst] = r;
      out[dst + 1] = g;
      out[dst + 2] = b;
      out[dst + 3] = a;
    }
  }

  return out;
}
