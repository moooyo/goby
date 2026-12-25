// Blu-ray PGS (Presentation Graphic Stream) YCbCrA -> RGBA conversion and RLE bitmap decoder.

export const MAX_PGS_DIM = 4096;
export const MAX_PGS_PIXELS = 4096 * 2160;

function clampByte(value: number): number {
  if (value <= 0) return 0;
  if (value >= 255) return 255;
  return Math.round(value);
}

/**
 * Converts a Blu-ray PGS palette entry (limited-range ITU-R BT.709 YCbCr + Alpha)
 * to 8-bit RGBA. Note that PGS PDS entries store Cr before Cb: [entryId, Y, Cr, Cb, Alpha].
 */
export function ycbcrToRgba(
  y: number,
  cr: number,
  cb: number,
  alpha: number,
): readonly [number, number, number, number] {
  const yPrime = y - 16;
  const crPrime = cr - 128;
  const cbPrime = cb - 128;

  const r = clampByte(1.1643835616438356 * yPrime + 1.7927410714285714 * crPrime);
  const g = clampByte(
    1.1643835616438356 * yPrime -
      0.21324861427372963 * cbPrime -
      0.532909328559444 * crPrime,
  );
  const b = clampByte(1.1643835616438356 * yPrime + 2.1124017857142854 * cbPrime);
  const a = clampByte(alpha);

  return [r, g, b, a];
}

/**
 * Decodes Blu-ray PGS RLE-compressed indexed pixel data into an RGBA buffer.
 *
 * PGS RLE forms:
 * - `byte != 0`: 1 pixel of color `byte`
 * - `0x00 0x00`: end of line (advance to next row)
 * - `0x00 0b00xxxxxx`: `L = b & 0x3F` pixels of color 0
 * - `0x00 0b01xxxxxx nextByte`: `L = ((b & 0x3F) << 8) | nextByte` pixels of color 0
 * - `0x00 0b10xxxxxx color`: `L = b & 0x3F` pixels of color `color`
 * - `0x00 0b11xxxxxx nextByte color`: `L = ((b & 0x3F) << 8) | nextByte` pixels of color `color`
 *
 * Bounds-safe: never throws or writes out of bounds on truncated or corrupt streams.
 */
export function decodePgsRle(
  rle: Uint8Array,
  width: number,
  height: number,
  paletteRgba: Uint8ClampedArray,
): Uint8ClampedArray<ArrayBuffer> {
  if (!Number.isFinite(width) || !Number.isFinite(height) || width <= 0 || height <= 0) {
    return new Uint8ClampedArray(0);
  }

  const w = Math.floor(width);
  const h = Math.floor(height);
  if (w > MAX_PGS_DIM || h > MAX_PGS_DIM || w * h > MAX_PGS_PIXELS) {
    return new Uint8ClampedArray(0);
  }
  const out = new Uint8ClampedArray(w * h * 4);
  const paletteLen = paletteRgba.length;

  let x = 0;
  let y = 0;
  let i = 0;
  const rleLen = rle.length;

  const writeRun = (color: number, count: number): void => {
    if (count <= 0 || x >= w || y >= h) return;
    const writable = Math.min(count, w - x);
    const pOff = color * 4;
    if (pOff + 3 < paletteLen) {
      const r = paletteRgba[pOff]!;
      const g = paletteRgba[pOff + 1]!;
      const b = paletteRgba[pOff + 2]!;
      const a = paletteRgba[pOff + 3]!;
      if (r !== 0 || g !== 0 || b !== 0 || a !== 0) {
        let dst = (y * w + x) * 4;
        for (let k = 0; k < writable; k += 1) {
          out[dst] = r;
          out[dst + 1] = g;
          out[dst + 2] = b;
          out[dst + 3] = a;
          dst += 4;
        }
      }
    }
    x += writable;
  };

  while (i < rleLen && y < h) {
    const byte = rle[i++]!;
    if (byte !== 0) {
      writeRun(byte, 1);
      continue;
    }

    if (i >= rleLen) break;
    const flag = rle[i++]!;

    if (flag === 0x00) {
      x = 0;
      y += 1;
      continue;
    }

    const mode = flag & 0xc0;
    if (mode === 0x00) {
      // 0x00 0b00xxxxxx -> L pixels of color 0
      writeRun(0, flag & 0x3f);
    } else if (mode === 0x40) {
      // 0x00 0b01xxxxxx nextByte -> L pixels of color 0
      if (i >= rleLen) break;
      const len = ((flag & 0x3f) << 8) | rle[i++]!;
      writeRun(0, len);
    } else if (mode === 0x80) {
      // 0x00 0b10xxxxxx color -> L pixels of color
      if (i >= rleLen) break;
      const len = flag & 0x3f;
      const color = rle[i++]!;
      writeRun(color, len);
    } else {
      // 0x00 0b11xxxxxx nextByte color -> L pixels of color
      if (i + 1 >= rleLen) break;
      const len = ((flag & 0x3f) << 8) | rle[i++]!;
      const color = rle[i++]!;
      writeRun(color, len);
    }
  }

  return out;
}
