// Streaming zero-dependency ISO BMFF (CMAF / fMP4) box framer for progressive
// HTTP Chunked CMAF delivery into MSE / Safari ManagedMediaSource SourceBuffers.
//
// Groups leading non-media boxes (e.g. styp, sidx, prft) + moof + mdat into
// atomic appendBuffer-ready fragments so 250ms/500ms progressive parts flush
// immediately to the decoder while preserving strict box boundaries.

export const MAX_BOX_BYTES = 32 * 1024 * 1024;
const MAX_RETAINED_BUF_BYTES = 4 * 1024 * 1024;
const FOURCC_MOOF = 0x6d6f6f66; // 'moof'
const FOURCC_MDAT = 0x6d646174; // 'mdat'

function readUint32BE(buf: Uint8Array, offset: number): number {
  return (
    ((buf[offset]! << 24) |
      (buf[offset + 1]! << 16) |
      (buf[offset + 2]! << 8) |
      buf[offset + 3]!) >>>
    0
  );
}

export type CmafFrameErrorCode =
  | 'oversized_box'
  | 'invalid_box'
  | 'unbounded_box'
  | 'truncated';

export interface CmafFrameErrorOptions {
  readonly code?: CmafFrameErrorCode;
  readonly retryable?: boolean;
}

export class CmafFrameError extends Error {
  readonly code: CmafFrameErrorCode;
  readonly retryable: boolean;

  constructor(message: string, opts: CmafFrameErrorOptions = {}) {
    super(message);
    this.name = 'CmafFrameError';
    this.code = opts.code ?? 'invalid_box';
    this.retryable = opts.retryable ?? this.code === 'truncated';
  }
}

/**
 * Incremental streaming ISO BMFF fragment framer over HTTP chunked CMAF bodies.
 *
 * Tracks pending `[styp/sidx...] + moof + mdat` spans by buffer offset so each
 * emitted fragment requires only a single `Uint8Array.slice()` instead of per-box
 * slices followed by concatenation.
 */
export class CmafFragmentFramer {
  private buf: Uint8Array = new Uint8Array(0);
  // Start of the current unemitted fragment (leading styp/sidx/moof boxes).
  private fragStart = 0;
  // Cursor of the next unparsed box header (fragStart <= scanPos <= tail).
  private scanPos = 0;
  // End of valid received bytes in `buf`.
  private tail = 0;
  private sawMoof = false;

  reset(): void {
    this.fragStart = 0;
    this.scanPos = 0;
    this.tail = 0;
    this.sawMoof = false;
    if (this.buf.byteLength > MAX_RETAINED_BUF_BYTES) {
      this.buf = new Uint8Array(0);
    }
  }

  /**
   * Appends a raw network byte chunk and returns all complete atomic CMAF
   * fragments (`[optional styp/sidx] + moof + mdat`) ready for SourceBuffer.appendBuffer.
   */
  push(chunk: Uint8Array): Uint8Array[] {
    if (chunk.byteLength > 0) {
      this.append(chunk);
    }

    const out: Uint8Array[] = [];
    while (this.tail - this.scanPos >= 8) {
      const size32 = readUint32BE(this.buf, this.scanPos);
      const boxType = readUint32BE(this.buf, this.scanPos + 4);

      let boxSize = size32;
      if (size32 === 1) {
        if (this.tail - this.scanPos < 16) break;
        const hi = readUint32BE(this.buf, this.scanPos + 8);
        const lo = readUint32BE(this.buf, this.scanPos + 12);
        boxSize = hi * 0x100000000 + lo;
        if (boxSize < 16) {
          throw new CmafFrameError(`Invalid 64-bit ISO BMFF box size ${boxSize}`, {
            code: 'invalid_box',
            retryable: false,
          });
        }
      } else if (size32 === 0) {
        throw new CmafFrameError(
          'Unsupported unbounded ISO BMFF box (size=0) in chunked CMAF stream',
          { code: 'unbounded_box', retryable: false },
        );
      } else if (size32 < 8) {
        throw new CmafFrameError(`Invalid ISO BMFF box size ${size32}`, {
          code: 'invalid_box',
          retryable: false,
        });
      }

      if (boxSize > MAX_BOX_BYTES) {
        throw new CmafFrameError(
          `ISO BMFF box size ${boxSize} exceeds ${MAX_BOX_BYTES} byte cap`,
          { code: 'oversized_box', retryable: false },
        );
      }
      if (this.tail - this.scanPos < boxSize) {
        break;
      }

      const boxEnd = this.scanPos + boxSize;

      if (boxType === FOURCC_MOOF) {
        // If a previous moof had no mdat (unusual), flush it first.
        if (this.sawMoof && this.scanPos > this.fragStart) {
          out.push(this.buf.slice(this.fragStart, this.scanPos));
          this.fragStart = this.scanPos;
        }
        this.scanPos = boxEnd;
        this.sawMoof = true;
      } else if (boxType === FOURCC_MDAT && this.sawMoof) {
        this.scanPos = boxEnd;
        out.push(this.buf.slice(this.fragStart, this.scanPos));
        this.fragStart = this.scanPos;
        this.sawMoof = false;
      } else {
        this.scanPos = boxEnd;
      }
    }

    if (this.fragStart === this.tail) {
      this.fragStart = 0;
      this.scanPos = 0;
      this.tail = 0;
    } else if (this.fragStart > 0 && this.fragStart >= this.buf.byteLength / 2) {
      this.buf.copyWithin(0, this.fragStart, this.tail);
      this.scanPos -= this.fragStart;
      this.tail -= this.fragStart;
      this.fragStart = 0;
    }

    return out;
  }

  /**
   * Finalizes the segment response at HTTP EOF. Throws CmafFrameError if a box
   * or moof without mdat was truncated mid-transfer so the caller can retry.
   */
  finish(): Uint8Array[] {
    if (this.tail > this.scanPos) {
      throw new CmafFrameError(
        `Truncated ISO BMFF box (${this.tail - this.scanPos} trailing bytes)`,
        { code: 'truncated', retryable: true },
      );
    }
    if (this.sawMoof) {
      throw new CmafFrameError('Truncated CMAF fragment: moof without matching mdat', {
        code: 'truncated',
        retryable: true,
      });
    }
    if (this.scanPos <= this.fragStart) {
      return [];
    }
    const trailing = this.buf.slice(this.fragStart, this.scanPos);
    this.fragStart = 0;
    this.scanPos = 0;
    this.tail = 0;
    return [trailing];
  }

  private append(chunk: Uint8Array): void {
    const avail = this.tail - this.fragStart;
    const needed = avail + chunk.byteLength;
    if (needed > this.buf.byteLength) {
      let nextCap = Math.max(4096, this.buf.byteLength * 2);
      while (nextCap < needed) {
        nextCap *= 2;
      }
      const next = new Uint8Array(nextCap);
      if (avail > 0) {
        next.set(this.buf.subarray(this.fragStart, this.tail), 0);
      }
      this.buf = next;
      this.scanPos -= this.fragStart;
      this.fragStart = 0;
      this.tail = avail;
    } else if (this.tail + chunk.byteLength > this.buf.byteLength) {
      if (avail > 0) {
        this.buf.copyWithin(0, this.fragStart, this.tail);
      }
      this.scanPos -= this.fragStart;
      this.fragStart = 0;
      this.tail = avail;
    }
    this.buf.set(chunk, this.tail);
    this.tail += chunk.byteLength;
  }
}
