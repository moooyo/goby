import test from 'node:test';
import assert from 'node:assert/strict';
import {
  MEDIAFRAME_HEADER_SIZE,
  MEDIAFRAME_NO_PART,
  MEDIAFRAME_NO_SEGMENT,
  MediaFrameFlag,
  MediaFrameParser,
  MediaFrameType,
  decodeErrorPayload,
  decodeHeader,
} from './parser.ts';

function encodeTestFrame(opts: {
  type: number;
  flags?: number;
  streamEpoch?: number;
  segIndex?: number;
  partIndex?: number;
  startUs?: number;
  durationUs?: number;
  payload?: Uint8Array;
}): Uint8Array {
  const payload = opts.payload ?? new Uint8Array(0);
  const out = new Uint8Array(MEDIAFRAME_HEADER_SIZE + payload.byteLength);
  const view = new DataView(out.buffer);
  out[0] = 0x47; // 'G'
  out[1] = 0x46; // 'F'
  out[2] = (1 << 4) | (opts.type & 0x0f);
  out[3] = opts.flags ?? 0;
  view.setUint32(4, opts.streamEpoch ?? 0, false);
  view.setUint32(8, opts.segIndex ?? MEDIAFRAME_NO_SEGMENT, false);
  view.setUint16(12, opts.partIndex ?? MEDIAFRAME_NO_PART, false);
  view.setUint16(14, 0, false);
  const startUs = opts.startUs ?? 0;
  const hi = Math.floor(startUs / 0x100000000);
  const lo = startUs >>> 0;
  view.setInt32(16, hi, false);
  view.setUint32(20, lo, false);
  view.setUint32(24, opts.durationUs ?? 0, false);
  view.setUint32(28, payload.byteLength, false);
  out.set(payload, MEDIAFRAME_HEADER_SIZE);
  return out;
}

test('decodes golden 32-byte header matching Go and Rust vectors', () => {
  // Exact golden vector shared across Go internal/kernel/mediaframe and Rust cmd/goby-gpu-helper/src/mediaframe.rs
  const golden = new Uint8Array([
    0x47, 0x46, 0x12, 0x21,
    0x00, 0x00, 0x00, 0x07,
    0x00, 0x00, 0x00, 0x2a,
    0x00, 0x03, 0x00, 0x00,
    0x00, 0x00, 0x00, 0x00, 0x01, 0x7d, 0x78, 0x40,
    0x00, 0x07, 0xa1, 0x20,
    0x00, 0x01, 0x00, 0x00,
  ]);
  const hdr = decodeHeader(golden);
  assert.equal(hdr.version, 1);
  assert.equal(hdr.type, MediaFrameType.Part);
  assert.equal(hdr.flags, MediaFrameFlag.IDR | MediaFrameFlag.Video);
  assert.equal(hdr.streamEpoch, 7);
  assert.equal(hdr.segIndex, 42);
  assert.equal(hdr.partIndex, 3);
  assert.equal(hdr.startUs, 25_000_000);
  assert.equal(hdr.durationUs, 500_000);
  assert.equal(hdr.payloadLen, 65536);
});

test('streaming parser reassembles byte-at-a-time and coalesced frames', () => {
  const initPayload = new TextEncoder().encode('ftyp-moov');
  const partPayload = new TextEncoder().encode('moof-mdat-chunk');
  const errPayload = new TextEncoder().encode(
    JSON.stringify({ code: 'transcode_failed', message: 'worker reset', retryable: true }),
  );

  const f1 = encodeTestFrame({
    type: MediaFrameType.Init,
    flags: MediaFrameFlag.Video,
    streamEpoch: 4,
    payload: initPayload,
  });
  const f2 = encodeTestFrame({
    type: MediaFrameType.Part,
    flags: MediaFrameFlag.Video | MediaFrameFlag.IDR,
    streamEpoch: 4,
    segIndex: 2,
    partIndex: 0,
    startUs: 8_000_000,
    durationUs: 250_000,
    payload: partPayload,
  });
  const f3 = encodeTestFrame({
    type: MediaFrameType.SegDone,
    flags: MediaFrameFlag.Video,
    streamEpoch: 4,
    segIndex: 2,
  });
  const f4 = encodeTestFrame({
    type: MediaFrameType.Error,
    streamEpoch: 4,
    payload: errPayload,
  });

  const combined = new Uint8Array(f1.length + f2.length + f3.length + f4.length);
  combined.set(f1, 0);
  combined.set(f2, f1.length);
  combined.set(f3, f1.length + f2.length);
  combined.set(f4, f1.length + f2.length + f3.length);

  // Feed 5 bytes at a time (splitting headers and payloads across chunks).
  const parser = new MediaFrameParser();
  const out = [];
  for (let i = 0; i < combined.length; i += 5) {
    out.push(...parser.push(combined.subarray(i, Math.min(i + 5, combined.length))));
  }

  assert.equal(out.length, 4);
  assert.equal(out[0].header.type, MediaFrameType.Init);
  assert.deepEqual(out[0].payload, initPayload);
  assert.equal(out[1].header.type, MediaFrameType.Part);
  assert.equal(out[1].header.segIndex, 2);
  assert.equal(out[1].header.startUs, 8_000_000);
  assert.deepEqual(out[1].payload, partPayload);
  assert.equal(out[2].header.type, MediaFrameType.SegDone);
  assert.equal(out[2].payload.byteLength, 0);
  const decodedErr = decodeErrorPayload(out[3].payload);
  assert.deepEqual(decodedErr, {
    code: 'transcode_failed',
    message: 'worker reset',
    retryable: true,
  });
});

test('rejects invalid magic bytes and oversized payloads', () => {
  const badMagic = new Uint8Array(MEDIAFRAME_HEADER_SIZE);
  badMagic[0] = 0x58;
  badMagic[1] = 0x59;
  assert.throws(() => decodeHeader(badMagic), /invalid magic/);

  const huge = encodeTestFrame({ type: MediaFrameType.Part });
  new DataView(huge.buffer).setUint32(28, 64 * 1024 * 1024, false);
  assert.throws(() => decodeHeader(huge), /exceeds limit/);
});
