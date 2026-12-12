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

/**
 * Incremental streaming parser for application/vnd.goby.mediaframe.v1 byte chunks.
 * Handles arbitrary chunk boundaries with minimal copying.
 */
export class MediaFrameParser {
  private pending: Uint8Array = new Uint8Array(0);
  private currentHeader: MediaFrameHeader | null = null;

  push(chunk: Uint8Array): MediaFrame[] {
    if (chunk.byteLength === 0) return [];
    let buf: Uint8Array;
    if (this.pending.byteLength === 0) {
      buf = chunk;
    } else {
      buf = new Uint8Array(this.pending.byteLength + chunk.byteLength);
      buf.set(this.pending, 0);
      buf.set(chunk, this.pending.byteLength);
    }

    const frames: MediaFrame[] = [];
    let pos = 0;

    while (pos < buf.byteLength) {
      if (this.currentHeader === null) {
        if (buf.byteLength - pos < MEDIAFRAME_HEADER_SIZE) {
          break;
        }
        this.currentHeader = decodeHeader(buf, pos);
        pos += MEDIAFRAME_HEADER_SIZE;
      }

      const need = this.currentHeader.payloadLen;
      if (buf.byteLength - pos < need) {
        break;
      }

      // Slice copies into a tight standalone ArrayBuffer suitable for SourceBuffer.appendBuffer.
      const payload = need === 0 ? new Uint8Array(0) : buf.slice(pos, pos + need);
      pos += need;
      frames.push({ header: this.currentHeader, payload });
      this.currentHeader = null;
    }

    if (pos < buf.byteLength) {
      this.pending = buf.slice(pos);
    } else {
      this.pending = new Uint8Array(0);
    }
    return frames;
  }

  reset(): void {
    this.pending = new Uint8Array(0);
    this.currentHeader = null;
  }
}
