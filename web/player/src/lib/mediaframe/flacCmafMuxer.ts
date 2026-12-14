// Pure-TypeScript ISO/IEC 14496-12 + ISO-BMFF-FLAC CMAF segment muxer for
// browser WASM-decoded lossless FLAC audio tracks fed into MSE SourceBuffers.

export interface GbfoFlacFrame {
  readonly nbSamples: number;
  readonly data: Uint8Array;
}

export interface GbfoResult {
  readonly sampleRate: number;
  readonly channels: number;
  readonly bitsPerSample: number;
  readonly baseSamplePts: bigint;
  readonly streaminfo: Uint8Array;
  readonly frames: readonly GbfoFlacFrame[];
}

const GBFO_HEADER_SIZE = 58;

export function parseGbfoResult(buf: Uint8Array): GbfoResult {
  if (buf.byteLength < GBFO_HEADER_SIZE) {
    throw new Error('GBFO buffer truncated');
  }
  if (buf[0] !== 0x47 || buf[1] !== 0x42 || buf[2] !== 0x46 || buf[3] !== 0x4f) {
    throw new Error('Invalid GBFO magic');
  }
  const view = new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
  const sampleRate = view.getUint32(4, false);
  const channels = view.getUint16(8, false);
  const bitsPerSample = view.getUint16(10, false);
  const baseSamplePts = view.getBigUint64(12, false);
  const frameCount = view.getUint32(20, false);
  const streaminfo = buf.subarray(24, 58);

  const frames: GbfoFlacFrame[] = [];
  let pos = GBFO_HEADER_SIZE;
  for (let i = 0; i < frameCount; i += 1) {
    if (pos + 8 > buf.byteLength) {
      throw new Error('GBFO frame header truncated');
    }
    const nbSamples = view.getUint32(pos, false);
    const size = view.getUint32(pos + 4, false);
    pos += 8;
    if (pos + size > buf.byteLength) {
      throw new Error('GBFO frame payload truncated');
    }
    frames.push({ nbSamples, data: buf.subarray(pos, pos + size) });
    pos += size;
  }
  return { sampleRate, channels, bitsPerSample, baseSamplePts, streaminfo, frames };
}

function ascii4(tag: string): Uint8Array {
  return new Uint8Array([
    tag.charCodeAt(0),
    tag.charCodeAt(1),
    tag.charCodeAt(2),
    tag.charCodeAt(3),
  ]);
}

function concatBytes(parts: readonly Uint8Array[]): Uint8Array {
  let total = 0;
  for (const p of parts) total += p.byteLength;
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.byteLength;
  }
  return out;
}

function box(type: string, ...payloads: Uint8Array[]): Uint8Array {
  let size = 8;
  for (const p of payloads) size += p.byteLength;
  const out = new Uint8Array(size);
  const v = new DataView(out.buffer);
  v.setUint32(0, size, false);
  out.set(ascii4(type), 4);
  let off = 8;
  for (const p of payloads) {
    out.set(p, off);
    off += p.byteLength;
  }
  return out;
}

function fullBox(type: string, version: number, flags: number, ...payloads: Uint8Array[]): Uint8Array {
  const hdr = new Uint8Array(4);
  hdr[0] = version & 0xff;
  hdr[1] = (flags >>> 16) & 0xff;
  hdr[2] = (flags >>> 8) & 0xff;
  hdr[3] = flags & 0xff;
  return box(type, hdr, ...payloads);
}

function u32be(v: number): Uint8Array {
  const b = new Uint8Array(4);
  new DataView(b.buffer).setUint32(0, v >>> 0, false);
  return b;
}

/**
 * Builds an ISO-BMFF CMAF audio-only init segment (`ftyp` + `moov`) for an
 * MSE `audio/mp4; codecs="fLaC"` SourceBuffer using the 34-byte FLAC STREAMINFO.
 */
export function buildFlacInitSegment(
  sampleRate: number,
  channels: number,
  bitsPerSample: number,
  streaminfo34: Uint8Array,
): Uint8Array {
  if (streaminfo34.byteLength !== 34) {
    throw new Error(`FLAC STREAMINFO must be 34 bytes, got ${streaminfo34.byteLength}`);
  }

  const ftyp = box('ftyp', ascii4('iso5'), u32be(0x200), ascii4('iso5'), ascii4('iso6'), ascii4('mp41'), ascii4('cmfc'));

  // mvhd v0
  const mvhdBody = new Uint8Array(96);
  const mvhdView = new DataView(mvhdBody.buffer);
  mvhdView.setUint32(8, sampleRate, false); // timescale
  mvhdView.setUint32(16, 0x00010000, false); // rate 1.0
  mvhdView.setUint16(20, 0x0100, false); // volume 1.0
  // identity matrix
  mvhdView.setUint32(32, 0x00010000, false);
  mvhdView.setUint32(48, 0x00010000, false);
  mvhdView.setUint32(64, 0x40000000, false);
  mvhdView.setUint32(92, 2, false); // next_track_ID
  const mvhd = fullBox('mvhd', 0, 0, mvhdBody);

  // tkhd v0 (flags=3: enabled | in_movie)
  const tkhdBody = new Uint8Array(80);
  const tkhdView = new DataView(tkhdBody.buffer);
  tkhdView.setUint32(8, 1, false); // track_ID = 1
  tkhdView.setUint16(32, 0x0100, false); // volume = 1.0
  tkhdView.setUint32(36, 0x00010000, false);
  tkhdView.setUint32(52, 0x00010000, false);
  tkhdView.setUint32(68, 0x40000000, false);
  const tkhd = fullBox('tkhd', 0, 3, tkhdBody);

  // mdhd v0
  const mdhdBody = new Uint8Array(20);
  const mdhdView = new DataView(mdhdBody.buffer);
  mdhdView.setUint32(8, sampleRate, false);
  mdhdView.setUint16(16, 0x55c4, false); // 'und'
  const mdhd = fullBox('mdhd', 0, 0, mdhdBody);

  const hdlr = fullBox(
    'hdlr',
    0,
    0,
    u32be(0),
    ascii4('soun'),
    new Uint8Array(12),
    new TextEncoder().encode('SoundHandler\0'),
  );

  const smhd = fullBox('smhd', 0, 0, new Uint8Array(4));
  const dref = fullBox('dref', 0, 0, u32be(1), fullBox('url ', 0, 1));
  const dinf = box('dinf', dref);

  // dfLa: fullBox v0 + FLAC metadata block header (last=1, type=0 STREAMINFO, len=34 -> 0x80000022) + 34B STREAMINFO
  const dfla = fullBox('dfLa', 0, 0, u32be(0x80000022), streaminfo34);

  // fLaC AudioSampleEntry (28 bytes fixed header + dfLa)
  const ase = new Uint8Array(28);
  const aseView = new DataView(ase.buffer);
  aseView.setUint16(6, 1, false); // data_reference_index = 1
  aseView.setUint16(16, channels, false);
  aseView.setUint16(18, bitsPerSample || 16, false);
  // ISO-BMFF-FLAC: AudioSampleEntry samplerate is 16.16 fixed point; write 0 when
  // sampleRate > 65535 (e.g. 96kHz/192kHz) so decoders read the 20-bit STREAMINFO rate.
  aseView.setUint32(24, sampleRate <= 0xffff ? (sampleRate << 16) >>> 0 : 0, false);
  const flacEntry = box('fLaC', ase, dfla);

  const stsd = fullBox('stsd', 0, 0, u32be(1), flacEntry);
  const stts = fullBox('stts', 0, 0, u32be(0));
  const stsc = fullBox('stsc', 0, 0, u32be(0));
  const stsz = fullBox('stsz', 0, 0, u32be(0), u32be(0));
  const stco = fullBox('stco', 0, 0, u32be(0));
  const stbl = box('stbl', stsd, stts, stsc, stsz, stco);
  const minf = box('minf', smhd, dinf, stbl);
  const mdia = box('mdia', mdhd, hdlr, minf);
  const trak = box('trak', tkhd, mdia);

  const trexBody = concatBytes([u32be(1), u32be(1), u32be(0), u32be(0), u32be(0)]);
  const mvex = box('mvex', fullBox('trex', 0, 0, trexBody));
  const moov = box('moov', mvhd, trak, mvex);

  return concatBytes([ftyp, moov]);
}

/**
 * Builds one CMAF media segment (`moof` + `mdat`) carrying encoded FLAC frames
 * aligned to `baseSamplePts` in the audio sample-rate timescale.
 *
 * Allocates a single output buffer for `moof + mdat` to avoid intermediate
 * placeholder boxes and multi-MB concatenation copies.
 */
export function buildFlacMediaSegment(
  sequenceNumber: number,
  baseSamplePts: bigint,
  rawFrames: readonly GbfoFlacFrame[],
): Uint8Array {
  let validCount = 0;
  let totalPayloadBytes = 0;
  for (let i = 0; i < rawFrames.length; i += 1) {
    const f = rawFrames[i]!;
    if (f.data.byteLength > 0 && f.nbSamples > 0) {
      validCount += 1;
      totalPayloadBytes += f.data.byteLength;
    }
  }
  if (validCount === 0) {
    return new Uint8Array(0);
  }

  // Exact ISO-BMFF box sizes:
  // mfhd: 8(hdr) + 4(ver/flags) + 4(seq) = 16
  // tfhd: 8(hdr) + 4(ver/flags) + 4(track_id) = 16
  // tfdt v1: 8(hdr) + 4(ver/flags) + 8(baseMediaDecodeTime) = 20
  // trun: 8(hdr) + 4(ver/flags) + 4(count) + 4(data_offset) + validCount * 8
  const mfhdSize = 16;
  const tfhdSize = 16;
  const tfdtSize = 20;
  const trunSize = 20 + validCount * 8;
  const trafSize = 8 + tfhdSize + tfdtSize + trunSize;
  const moofSize = 8 + mfhdSize + trafSize;
  const mdatSize = 8 + totalPayloadBytes;
  const dataOffset = moofSize + 8;

  const out = new Uint8Array(moofSize + mdatSize);
  const view = new DataView(out.buffer);
  let off = 0;

  const writeTag = (tag: string, at: number) => {
    out[at] = tag.charCodeAt(0);
    out[at + 1] = tag.charCodeAt(1);
    out[at + 2] = tag.charCodeAt(2);
    out[at + 3] = tag.charCodeAt(3);
  };

  // moof
  view.setUint32(off, moofSize, false);
  writeTag('moof', off + 4);
  off += 8;

  // mfhd v0
  view.setUint32(off, mfhdSize, false);
  writeTag('mfhd', off + 4);
  view.setUint32(off + 8, 0, false);
  view.setUint32(off + 12, sequenceNumber >>> 0, false);
  off += mfhdSize;

  // traf
  view.setUint32(off, trafSize, false);
  writeTag('traf', off + 4);
  off += 8;

  // tfhd v0, flags = 0x020000 (default-base-is-moof)
  view.setUint32(off, tfhdSize, false);
  writeTag('tfhd', off + 4);
  view.setUint32(off + 8, 0x020000, false);
  view.setUint32(off + 12, 1, false); // track_ID = 1
  off += tfhdSize;

  // tfdt v1 (64-bit baseMediaDecodeTime)
  view.setUint32(off, tfdtSize, false);
  writeTag('tfdt', off + 4);
  view.setUint32(off + 8, 0x01000000, false); // version=1, flags=0
  view.setBigUint64(off + 12, baseSamplePts, false);
  off += tfdtSize;

  // trun v0, flags = 0x000301 (data-offset | sample-duration | sample-size)
  view.setUint32(off, trunSize, false);
  writeTag('trun', off + 4);
  view.setUint32(off + 8, 0x000301, false);
  view.setUint32(off + 12, validCount >>> 0, false);
  view.setUint32(off + 16, dataOffset >>> 0, false);
  off += 20;

  for (let i = 0; i < rawFrames.length; i += 1) {
    const f = rawFrames[i]!;
    if (f.data.byteLength > 0 && f.nbSamples > 0) {
      view.setUint32(off, f.nbSamples >>> 0, false);
      view.setUint32(off + 4, f.data.byteLength >>> 0, false);
      off += 8;
    }
  }

  // mdat
  view.setUint32(off, mdatSize, false);
  writeTag('mdat', off + 4);
  off += 8;
  for (let i = 0; i < rawFrames.length; i += 1) {
    const f = rawFrames[i]!;
    if (f.data.byteLength > 0 && f.nbSamples > 0) {
      out.set(f.data, off);
      off += f.data.byteLength;
    }
  }

  return out;
}
