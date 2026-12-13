// Streaming zero-dependency ISO BMFF (CMAF / fMP4) box framer for progressive
// HTTP Chunked CMAF delivery into MSE / Safari ManagedMediaSource SourceBuffers.
//
// Groups leading non-media boxes (e.g. styp, sidx, prft) + moof + mdat into
// atomic appendBuffer-ready fragments so 250ms/500ms progressive parts flush
// immediately to the decoder while preserving strict box boundaries.

const MAX_BOX_BYTES = 32 * 1024 * 1024;
const FOURCC_MOOF = 0x6d6f6f66; // 'moof'
const FOURCC_MDAT = 0x6d646174; // 'mdat'

export class CmafFrameError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'CmafFrameError';
  }
}

/**
 * Incremental streaming ISO BMFF fragment framer over HTTP chunked CMAF bodies.
 */
export class CmafFragmentFramer {
  private buf: Uint8Array = new Uint8Array(0);
  private head = 0;
  private tail = 0;
  private pendingBoxes: Uint8Array[] = [];
  private sawMoof = false;

  reset(): void {
    this.head = 0;
    this.tail = 0;
    this.pendingBoxes.length = 0;
    this.sawMoof = false;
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
    while (this.tail - this.head >= 8) {
      const view = new DataView(this.buf.buffer, this.buf.byteOffset + this.head, this.tail - this.head);
      const size32 = view.getUint32(0, false);
      const boxType = view.getUint32(4, false);

      let boxSize = size32;
      if (size32 === 1) {
        if (this.tail - this.head < 16) break;
        const hi = view.getUint32(8, false);
        const lo = view.getUint32(12, false);
        boxSize = hi * 0x100000000 + lo;
        if (boxSize < 16) {
          throw new CmafFrameError(`Invalid 64-bit ISO BMFF box size ${boxSize}`);
        }
      } else if (size32 === 0) {
        throw new CmafFrameError('Unsupported unbounded ISO BMFF box (size=0) in chunked CMAF stream');
      } else if (size32 < 8) {
        throw new CmafFrameError(`Invalid ISO BMFF box size ${size32}`);
      }

      if (boxSize > MAX_BOX_BYTES) {
        throw new CmafFrameError(`ISO BMFF box size ${boxSize} exceeds ${MAX_BOX_BYTES} byte cap`);
      }
      if (this.tail - this.head < boxSize) {
        break;
      }

      const box = this.buf.slice(this.head, this.head + boxSize);
      this.head += boxSize;

      if (boxType === FOURCC_MOOF) {
        // If a previous moof had no mdat (unusual), flush it first.
        if (this.sawMoof && this.pendingBoxes.length > 0) {
          out.push(concatBoxes(this.pendingBoxes));
          this.pendingBoxes.length = 0;
        }
        this.pendingBoxes.push(box);
        this.sawMoof = true;
      } else if (boxType === FOURCC_MDAT && this.sawMoof) {
        this.pendingBoxes.push(box);
        out.push(concatBoxes(this.pendingBoxes));
        this.pendingBoxes.length = 0;
        this.sawMoof = false;
      } else {
        this.pendingBoxes.push(box);
      }
    }

    if (this.head === this.tail) {
      this.head = 0;
      this.tail = 0;
    } else if (this.head > 0 && this.head >= this.buf.byteLength / 2) {
      this.buf.copyWithin(0, this.head, this.tail);
      this.tail -= this.head;
      this.head = 0;
    }

    return out;
  }

  /**
   * Finalizes the segment response at HTTP EOF. Throws CmafFrameError if a box
   * or moof without mdat was truncated mid-transfer so the caller can retry.
   */
  finish(): Uint8Array[] {
    if (this.tail > this.head) {
      throw new CmafFrameError(`Truncated ISO BMFF box (${this.tail - this.head} trailing bytes)`);
    }
    if (this.sawMoof) {
      throw new CmafFrameError('Truncated CMAF fragment: moof without matching mdat');
    }
    if (this.pendingBoxes.length === 0) {
      return [];
    }
    const trailing = concatBoxes(this.pendingBoxes);
    this.pendingBoxes.length = 0;
    return [trailing];
  }

  private append(chunk: Uint8Array): void {
    const avail = this.tail - this.head;
    const needed = avail + chunk.byteLength;
    if (needed > this.buf.byteLength) {
      let nextCap = Math.max(4096, this.buf.byteLength * 2);
      while (nextCap < needed) {
        nextCap *= 2;
      }
      const next = new Uint8Array(nextCap);
      if (avail > 0) {
        next.set(this.buf.subarray(this.head, this.tail), 0);
      }
      this.buf = next;
      this.head = 0;
      this.tail = avail;
    } else if (this.tail + chunk.byteLength > this.buf.byteLength) {
      if (avail > 0) {
        this.buf.copyWithin(0, this.head, this.tail);
      }
      this.head = 0;
      this.tail = avail;
    }
    this.buf.set(chunk, this.tail);
    this.tail += chunk.byteLength;
  }
}

function concatBoxes(boxes: Uint8Array[]): Uint8Array {
  if (boxes.length === 1) return boxes[0];
  let total = 0;
  for (const b of boxes) total += b.byteLength;
  const out = new Uint8Array(total);
  let off = 0;
  for (const b of boxes) {
    out.set(b, off);
    off += b.byteLength;
  }
  return out;
}
