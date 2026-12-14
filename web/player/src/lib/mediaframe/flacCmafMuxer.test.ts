import assert from 'node:assert/strict';
import test from 'node:test';
import {
  buildFlacInitSegment,
  buildFlacMediaSegment,
  parseGbfoResult,
} from './flacCmafMuxer.ts';

function readFourCC(buf: Uint8Array, off: number): string {
  return String.fromCharCode(buf[off]!, buf[off + 1]!, buf[off + 2]!, buf[off + 3]!);
}

test('parseGbfoResult + buildFlacInitSegment + buildFlacMediaSegment produce valid CMAF boxes', () => {
  // Build a synthetic GBFO v1 buffer with 2 FLAC frames.
  const f0 = new Uint8Array([0xff, 0xf8, 0x69, 0x04, 0x01, 0x02]);
  const f1 = new Uint8Array([0xff, 0xf8, 0x69, 0x04, 0x03, 0x04, 0x05]);
  const gbfo = new Uint8Array(58 + 8 + f0.byteLength + 8 + f1.byteLength);
  const v = new DataView(gbfo.buffer);
  gbfo.set([0x47, 0x42, 0x46, 0x4f], 0); // "GBFO"
  v.setUint32(4, 48000, false);
  v.setUint16(8, 2, false);
  v.setUint16(10, 16, false);
  v.setBigUint64(12, 192000n, false); // 4.0s at 48kHz
  v.setUint32(20, 2, false);
  // 34-byte STREAMINFO placeholder
  gbfo.fill(0x11, 24, 58);
  let p = 58;
  v.setUint32(p, 1152, false);
  v.setUint32(p + 4, f0.byteLength, false);
  gbfo.set(f0, p + 8);
  p += 8 + f0.byteLength;
  v.setUint32(p, 1152, false);
  v.setUint32(p + 4, f1.byteLength, false);
  gbfo.set(f1, p + 8);

  const parsed = parseGbfoResult(gbfo);
  assert.equal(parsed.sampleRate, 48000);
  assert.equal(parsed.channels, 2);
  assert.equal(parsed.baseSamplePts, 192000n);
  assert.equal(parsed.frames.length, 2);
  assert.deepEqual(parsed.frames[0]!.data, f0);

  const init = buildFlacInitSegment(parsed.sampleRate, parsed.channels, parsed.bitsPerSample, parsed.streaminfo);
  const initView = new DataView(init.buffer, init.byteOffset, init.byteLength);
  const ftypLen = initView.getUint32(0, false);
  assert.equal(readFourCC(init, 4), 'ftyp');
  assert.equal(readFourCC(init, ftypLen + 4), 'moov');
  assert.equal(ftypLen + initView.getUint32(ftypLen, false), init.byteLength);

  // Check fLaC and dfLa tags appear inside moov
  const initAscii = Array.from(init, (b) => String.fromCharCode(b)).join('');
  assert.ok(initAscii.includes('fLaC'));
  assert.ok(initAscii.includes('dfLa'));

  const seg = buildFlacMediaSegment(2, parsed.baseSamplePts, parsed.frames);
  const segView = new DataView(seg.buffer, seg.byteOffset, seg.byteLength);
  const moofLen = segView.getUint32(0, false);
  assert.equal(readFourCC(seg, 4), 'moof');
  assert.equal(readFourCC(seg, moofLen + 4), 'mdat');
  assert.equal(moofLen + segView.getUint32(moofLen, false), seg.byteLength);
  assert.deepEqual(seg.subarray(moofLen + 8, moofLen + 8 + f0.byteLength), f0);
  assert.deepEqual(seg.subarray(moofLen + 8 + f0.byteLength), f1);
});

test('buildFlacInitSegment writes 0 in AudioSampleEntry samplerate for >65535Hz (96kHz/192kHz) tracks', () => {
  const streaminfo = new Uint8Array(34).fill(0x22);
  const init96k = buildFlacInitSegment(96_000, 6, 24, streaminfo);
  const view = new DataView(init96k.buffer, init96k.byteOffset, init96k.byteLength);

  // Locate 'fLaC' box inside moov and inspect AudioSampleEntry offset +8+24 (16.16 samplerate).
  let flacBoxOff = -1;
  for (let i = 4; i < init96k.byteLength - 4; i += 1) {
    if (readFourCC(init96k, i) === 'fLaC') {
      flacBoxOff = i - 4;
      break;
    }
  }
  assert.ok(flacBoxOff > 0, 'expected fLaC AudioSampleEntry box');
  assert.equal(view.getUint32(flacBoxOff + 8 + 24, false), 0);

  // 48kHz still encodes 48000 << 16 in 16.16 fixed point.
  const init48k = buildFlacInitSegment(48_000, 2, 16, streaminfo);
  const view48 = new DataView(init48k.buffer, init48k.byteOffset, init48k.byteLength);
  let flac48Off = -1;
  for (let i = 4; i < init48k.byteLength - 4; i += 1) {
    if (readFourCC(init48k, i) === 'fLaC') {
      flac48Off = i - 4;
      break;
    }
  }
  assert.ok(flac48Off > 0);
  assert.equal(view48.getUint32(flac48Off + 8 + 24, false), (48_000 << 16) >>> 0);
});
