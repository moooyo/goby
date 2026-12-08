import {
  PGS_MAX_PIXELS,
  PGS_PALETTE_RGBA_BYTES,
} from './pgsTypes.ts';

function clampByte(value: number): number {
  if (value <= 0) return 0;
  if (value >= 255) return 255;
  return value;
}

/**
 * Converts limited-range YCbCr + alpha to RGBA using BT.601 (videoHeight <= 576)
 * or BT.709 (videoHeight > 576) 10-bit fixed-point coefficients matching Goby's
 * backend decoder.
 */
export function ycbcrToRgba(
  yRaw: number,
  crRaw: number,
  cbRaw: number,
  alpha: number,
  videoHeight: number,
): [number, number, number, number] {
  const a = clampByte(alpha | 0);
  if (a === 0) {
    return [0, 0, 0, 0];
  }
  const y = (yRaw & 0xff) - 16;
  const cr = (crRaw & 0xff) - 128;
  const cb = (cbRaw & 0xff) - 128;

  let r: number;
  let g: number;
  let b: number;
  if (videoHeight > 576) {
    // Limited-range BT.709 (10 fractional bits)
    r = (1192 * y + 1836 * cr + 512) >> 10;
    g = (1192 * y - 218 * cb - 546 * cr + 512) >> 10;
    b = (1192 * y + 2163 * cb + 512) >> 10;
  } else {
    // Limited-range BT.601 (10 fractional bits)
    r = (1192 * y + 1634 * cr + 512) >> 10;
    g = (1192 * y - 401 * cb - 832 * cr + 512) >> 10;
    b = (1192 * y + 2066 * cb + 512) >> 10;
  }
  return [clampByte(r), clampByte(g), clampByte(b), a];
}

/**
 * Creates a fresh 256-entry RGBA palette initialized to all-transparent
 * (entry 0 and all undefined entries default to [0, 0, 0, 0]).
 */
export function createEmptyPgsPalette(): Uint8ClampedArray {
  return new Uint8ClampedArray(PGS_PALETTE_RGBA_BYTES);
}

/**
 * Applies 5-byte PDS entries (entryId, Y, Cr, Cb, alpha) into a 256-entry RGBA
 * palette buffer.
 */
export function applyPgsPaletteEntries(
  palette: Uint8ClampedArray,
  payload: Uint8Array,
  videoHeight: number,
  offset = 0,
): void {
  if (palette.length < PGS_PALETTE_RGBA_BYTES) {
    throw new Error('PGS palette buffer must be at least 1024 bytes');
  }
  const remaining = payload.length - offset;
  if (remaining < 0 || remaining % 5 !== 0) {
    throw new Error('Truncated PGS palette entries');
  }
  for (let i = offset; i < payload.length; i += 5) {
    const entryId = payload[i];
    const [r, g, b, a] = ycbcrToRgba(
      payload[i + 1],
      payload[i + 2],
      payload[i + 3],
      payload[i + 4],
      videoHeight,
    );
    const base = entryId * 4;
    palette[base] = r;
    palette[base + 1] = g;
    palette[base + 2] = b;
    palette[base + 3] = a;
  }
}

export function validatePgsDimensions(width: number, height: number): number {
  if (!Number.isInteger(width) || !Number.isInteger(height) || width <= 0 || height <= 0) {
    throw new Error(`Invalid PGS object dimensions: ${width}x${height}`);
  }
  const pixels = width * height;
  if (pixels > PGS_MAX_PIXELS) {
    throw new Error(`PGS object pixel count ${pixels} exceeds limit ${PGS_MAX_PIXELS}`);
  }
  return pixels;
}

/**
 * Decodes HDMV PGS RLE bytes into palette indices (1 byte per pixel).
 * Supports all 4 escape codes:
 * - 00 00          : end of line
 * - 00 0L          : L pixels of color 0 (1..63)
 * - 00 4L LL       : ((L & 0x3f) << 8 | LL) pixels of color 0 (1..16383)
 * - 00 8L CC       : (L & 0x3f) pixels of color CC (1..63)
 * - 00 CL LL CC    : ((L & 0x3f) << 8 | LL) pixels of color CC (1..16383)
 * - non-zero CC    : 1 pixel of color CC
 */
export function decodePgsRleToIndices(
  rle: Uint8Array,
  width: number,
  height: number,
): Uint8Array {
  const totalPixels = validatePgsDimensions(width, height);
  const indices = new Uint8Array(totalPixels);

  let x = 0;
  let y = 0;
  let pos = 0;
  const len = rle.length;

  while (pos < len) {
    if (y >= height) {
      throw new Error('PGS RLE data exceeds declared object height');
    }

    let color = rle[pos++];
    let run = 1;

    if (color === 0) {
      if (pos >= len) {
        throw new Error('Truncated PGS RLE escape sequence');
      }
      const ctrl = rle[pos++];
      if (ctrl === 0) {
        x = 0;
        y += 1;
        continue;
      }

      const isLong = (ctrl & 0x40) !== 0;
      const hasColor = (ctrl & 0x80) !== 0;
      run = ctrl & 0x3f;

      if (isLong) {
        if (pos >= len) {
          throw new Error('Truncated PGS RLE long run length');
        }
        run = (run << 8) | rle[pos++];
      }
      if (hasColor) {
        if (pos >= len) {
          throw new Error('Truncated PGS RLE color byte');
        }
        color = rle[pos++];
      }
    }

    if (run === 0 || x + run > width) {
      throw new Error(`PGS RLE run (len=${run} at x=${x}) exceeds row width ${width}`);
    }

    if (color !== 0) {
      const start = y * width + x;
      indices.fill(color, start, start + run);
    }
    x += run;
  }

  return indices;
}

/**
 * Decodes HDMV PGS RLE bytes directly into RGBA pixel bytes (4 bytes per pixel)
 * using the supplied 256-entry RGBA palette. Palette entry 0 is transparent
 * unless explicitly assigned non-zero alpha in the palette; any palette entry
 * with alpha 0 produces transparent [0, 0, 0, 0] pixels.
 */
export function decodePgsRleToRgba(
  rle: Uint8Array,
  width: number,
  height: number,
  palette: Uint8ClampedArray,
): Uint8ClampedArray {
  if (palette.length < PGS_PALETTE_RGBA_BYTES) {
    throw new Error('PGS palette buffer must be at least 1024 bytes');
  }
  const indices = decodePgsRleToIndices(rle, width, height);
  const rgba = new Uint8ClampedArray(indices.length * 4);

  for (let i = 0; i < indices.length; i += 1) {
    const colorIndex = indices[i];
    const palBase = colorIndex * 4;
    const alpha = palette[palBase + 3];
    if (alpha === 0) continue;
    const dst = i * 4;
    rgba[dst] = palette[palBase];
    rgba[dst + 1] = palette[palBase + 1];
    rgba[dst + 2] = palette[palBase + 2];
    rgba[dst + 3] = alpha;
  }

  return rgba;
}
