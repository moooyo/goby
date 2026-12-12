// Streaming zero-dependency decoder for Goby's 32-byte mediaframe.v1 protocol.
// Header layout (big-endian, naturally aligned, 32 bytes):
//   0..2   magic ("GF" = 0x47, 0x46)
//   2      (version << 4) | frame_type   (version=1)
//   3      flags
//   4..8   stream_epoch (uint32)
//   8..12  seg_index    (uint32, 0xFFFFFFFF = none)
//   12..14 part_index   (uint16, 0xFFFF = none)
//   14..16 reserved     (uint16 = 0)
//   16..24 start_us     (int64)
//   24..28 duration_us  (uint32)
//   28..32 payload_len  (uint32, <= 32 MiB)

export const MEDIAFRAME_HEADER_SIZE = 32;
export const MEDIAFRAME_MAGIC_0 = 0x47; // 'G'
export const MEDIAFRAME_MAGIC_1 = 0x46; // 'F'
export const MEDIAFRAME_VERSION_1 = 1;
export const MEDIAFRAME_MAX_PAYLOAD = 32 * 1024 * 1024;
export const MEDIAFRAME_NO_SEGMENT = 0xffffffff;
export const MEDIAFRAME_NO_PART = 0xffff;

export const MediaFrameType = {
  Init: 1,
  Part: 2,
  SegDone: 3,
  EOS: 4,
  Error: 5,
  Heartbeat: 6,
} as const;

export type MediaFrameTypeValue = (typeof MediaFrameType)[keyof typeof MediaFrameType];

export const MediaFrameFlag = {
  IDR: 0x01,
  Discontinuity: 0x02,
  Cached: 0x04,
  FinalPart: 0x08,
  Audio: 0x10,
  Video: 0x20,
} as const;

export interface MediaFrameHeader {
  version: number;
  type: MediaFrameTypeValue;
  flags: number;
  streamEpoch: number;
  segIndex: number;
  partIndex: number;
  startUs: number;
  durationUs: number;
  payloadLen: number;
}

export interface MediaFrame {
  header: MediaFrameHeader;
  payload: Uint8Array;
}

export interface MediaFrameErrorPayload {
  code: string;
  message: string;
  retryable: boolean;
}

export function decodeHeader(buf: Uint8Array, offset = 0): MediaFrameHeader {
  if (buf.byteLength - offset < MEDIAFRAME_HEADER_SIZE) {
    throw new Error('mediaframe: truncated header');
  }
  if (buf[offset] !== MEDIAFRAME_MAGIC_0 || buf[offset + 1] !== MEDIAFRAME_MAGIC_1) {
    throw new Error('mediaframe: invalid magic bytes');
  }
  const verType = buf[offset + 2];
  const version = (verType >> 4) & 0x0f;
  const type = (verType & 0x0f) as MediaFrameTypeValue;
  if (version !== MEDIAFRAME_VERSION_1) {
    throw new Error(`mediaframe: unsupported version ${version}`);
  }
  if (type < MediaFrameType.Init || type > MediaFrameType.Heartbeat) {
    throw new Error(`mediaframe: unknown frame type ${type}`);
  }

  const view = new DataView(buf.buffer, buf.byteOffset + offset, MEDIAFRAME_HEADER_SIZE);
  const flags = view.getUint8(3);
  const streamEpoch = view.getUint32(4, false);
  const segIndex = view.getUint32(8, false);
  const partIndex = view.getUint16(12, false);
  // Signed 64-bit microsecond timestamp; safe as IEEE-754 number up to ~285 years.
  const startHi = view.getInt32(16, false);
  const startLo = view.getUint32(20, false);
  const startUs = startHi * 0x100000000 + startLo;
  const durationUs = view.getUint32(24, false);
  const payloadLen = view.getUint32(28, false);
  if (payloadLen > MEDIAFRAME_MAX_PAYLOAD) {
    throw new Error(`mediaframe: payload length ${payloadLen} exceeds limit`);
  }

  return {
    version,
    type,
    flags,
    streamEpoch,
    segIndex,
    partIndex,
    startUs,
    durationUs,
    payloadLen,
  };
}

export function decodeErrorPayload(payload: Uint8Array): MediaFrameErrorPayload {
  const text = new TextDecoder().decode(payload);
  const parsed = JSON.parse(text) as Partial<MediaFrameErrorPayload>;
  return {
    code: typeof parsed.code === 'string' ? parsed.code : 'stream_error',
    message: typeof parsed.message === 'string' ? parsed.message : 'Unknown stream error',
    retryable: Boolean(parsed.retryable),
  };
}

const INITIAL_RING_CAPACITY = 64 * 1024;
const MAX_RETAINED_RING_CAPACITY = 4 * 1024 * 1024;

/**
 * Incremental streaming parser for application/vnd.goby.mediaframe.v1 byte chunks.
 * Uses an amortized O(1) compacting backing buffer so multi-megabyte 4K parts
 * split across arbitrary network chunks never trigger O(N^2) re-allocations.
 */
export class MediaFrameParser {
  private buf: Uint8Array = new Uint8Array(0);
  private readPos = 0;
  private writePos = 0;
  private currentHeader: MediaFrameHeader | null = null;

  get pendingBytes(): number {
    return this.writePos - this.readPos;
  }

  push(chunk: Uint8Array): MediaFrame[] {
    if (chunk.byteLength === 0) return [];

    const frames: MediaFrame[] = [];

    // Fast path: no buffered unread bytes — parse complete frames directly from chunk
    // and only copy any trailing partial frame into the reusable backing buffer.
    if (this.readPos === this.writePos) {
      let pos = 0;
      while (pos < chunk.byteLength) {
        if (this.currentHeader === null) {
          if (chunk.byteLength - pos < MEDIAFRAME_HEADER_SIZE) {
            break;
          }
          this.currentHeader = decodeHeader(chunk, pos);
          pos += MEDIAFRAME_HEADER_SIZE;
        }

        const need = this.currentHeader.payloadLen;
        if (chunk.byteLength - pos < need) {
          break;
        }

        // Slice produces a standalone Uint8Array (byteOffset === 0) ready for appendBuffer.
        const payload = need === 0 ? new Uint8Array(0) : chunk.slice(pos, pos + need);
        pos += need;
        frames.push({ header: this.currentHeader, payload });
        this.currentHeader = null;
      }

      if (pos < chunk.byteLength) {
        this.appendToBuffer(chunk.subarray(pos));
      }
      return frames;
    }

    // Buffered path: append incoming chunk into the compacting backing buffer.
    this.appendToBuffer(chunk);

    while (this.readPos < this.writePos) {
      if (this.currentHeader === null) {
        if (this.writePos - this.readPos < MEDIAFRAME_HEADER_SIZE) {
          break;
        }
        this.currentHeader = decodeHeader(this.buf, this.readPos);
        this.readPos += MEDIAFRAME_HEADER_SIZE;
      }

      const need = this.currentHeader.payloadLen;
      if (this.writePos - this.readPos < need) {
        break;
      }

      // Slice produces a standalone Uint8Array (byteOffset === 0) ready for appendBuffer.
      const payload =
        need === 0 ? new Uint8Array(0) : this.buf.slice(this.readPos, this.readPos + need);
      this.readPos += need;
      frames.push({ header: this.currentHeader, payload });
      this.currentHeader = null;
    }

    if (this.readPos === this.writePos) {
      this.readPos = 0;
      this.writePos = 0;
    }
    return frames;
  }

  reset(): void {
    this.readPos = 0;
    this.writePos = 0;
    this.currentHeader = null;
    if (this.buf.byteLength > MAX_RETAINED_RING_CAPACITY) {
      this.buf = new Uint8Array(0);
    }
  }

  private appendToBuffer(data: Uint8Array): void {
    const addLen = data.byteLength;
    if (addLen === 0) return;

    const unread = this.writePos - this.readPos;
    const tailSpace = this.buf.byteLength - this.writePos;
    if (tailSpace < addLen) {
      const needed = unread + addLen;
      if (needed <= this.buf.byteLength) {
        if (unread > 0 && this.readPos > 0) {
          this.buf.copyWithin(0, this.readPos, this.writePos);
        }
        this.readPos = 0;
        this.writePos = unread;
      } else {
        let nextCap = this.buf.byteLength > 0 ? this.buf.byteLength : INITIAL_RING_CAPACITY;
        while (nextCap < needed) {
          nextCap *= 2;
        }
        const nextBuf = new Uint8Array(nextCap);
        if (unread > 0) {
          nextBuf.set(this.buf.subarray(this.readPos, this.writePos), 0);
        }
        this.buf = nextBuf;
        this.readPos = 0;
        this.writePos = unread;
      }
    }

    this.buf.set(data, this.writePos);
    this.writePos += addLen;
  }
}
