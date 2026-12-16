import assert from 'node:assert/strict';
import test from 'node:test';
import type { NativeStreamManifestDTO } from '@goby/shared/nativeSdk';
import {
  createDefaultPlaybackAdapter,
  MsePlaybackAdapter,
  WebCodecsPlaybackAdapter,
  type PlaybackAdapterContext,
} from '../../pages/player/playbackAdapter.ts';
import type { PlaybackSessionResponse } from '../api.ts';
import {
  parseCmafFragment,
  parseCmafInit,
  parseCmafInitTracks,
  toAudioDecoderConfig,
  toVideoDecoderConfig,
  type WebCodecsAudioDecoderConfig,
  type WebCodecsVideoDecoderConfig,
} from './cmafDemux.ts';
import {
  PcmAudioEngine,
  type PcmAudioContextLike,
  type PcmGainNodeLike,
  type PcmWorkletNodeLike,
} from './pcmAudioEngine.ts';
import type { PcmWorkletCommand } from './audioWorkletProcessor.ts';
import {
  computeLetterboxRect,
  WebCodecsVideoCompositor,
  type CompositorCanvas2DContext,
  type CompositorDrawRect,
  type EncodedVideoChunkInitLike,
  type EncodedVideoChunkLike,
  type VideoDecoderInitLike,
  type VideoDecoderLike,
  type VideoFrameLike,
} from './webcodecsCompositor.ts';
import {
  type AudioDataLike,
  type AudioDecoderInitLike,
  type AudioDecoderLike,
  type EncodedAudioChunkInitLike,
  type EncodedAudioChunkLike,
} from './webcodecsPlaybackAdapter.ts';

// ---------------------------------------------------------------------------
// Synthetic ISO-BMFF (CMAF) builder helpers
// ---------------------------------------------------------------------------

function concatBytes(...parts: readonly Uint8Array[]): Uint8Array {
  const total = parts.reduce((sum, p) => sum + p.byteLength, 0);
  const out = new Uint8Array(total);
  let offset = 0;
  for (const part of parts) {
    out.set(part, offset);
    offset += part.byteLength;
  }
  return out;
}

function u16be(val: number): Uint8Array {
  const b = new Uint8Array(2);
  new DataView(b.buffer).setUint16(0, val, false);
  return b;
}

function u32be(val: number): Uint8Array {
  const b = new Uint8Array(4);
  new DataView(b.buffer).setUint32(0, val >>> 0, false);
  return b;
}

function i32be(val: number): Uint8Array {
  const b = new Uint8Array(4);
  new DataView(b.buffer).setInt32(0, val | 0, false);
  return b;
}

function u64be(val: number): Uint8Array {
  const hi = Math.floor(val / 0x100000000);
  const lo = val >>> 0;
  return concatBytes(u32be(hi), u32be(lo));
}

function ascii(str: string): Uint8Array {
  const out = new Uint8Array(str.length);
  for (let i = 0; i < str.length; i += 1) {
    out[i] = str.charCodeAt(i);
  }
  return out;
}

function box(type: string, ...payloads: readonly Uint8Array[]): Uint8Array {
  const body = concatBytes(...payloads);
  return concatBytes(u32be(8 + body.byteLength), ascii(type), body);
}

function fullBox(
  type: string,
  version: number,
  flags: number,
  ...payloads: readonly Uint8Array[]
): Uint8Array {
  const vf = (((version & 0xff) << 24) | (flags & 0x00ffffff)) >>> 0;
  return box(type, u32be(vf), ...payloads);
}

function buildVideoInitSegment(opts: {
  trackId: number;
  timescale: number;
  width: number;
  height: number;
  entryType: string;
  configBox: Uint8Array;
  defaultDuration?: number;
  defaultSize?: number;
  defaultFlags?: number;
}): Uint8Array {
  const tkhd = fullBox(
    'tkhd',
    0,
    3,
    u32be(0), // creation
    u32be(0), // mod
    u32be(opts.trackId),
    u32be(0), // reserved
    u32be(0), // duration
  );
  const mdhd = fullBox(
    'mdhd',
    0,
    0,
    u32be(0), // creation
    u32be(0), // mod
    u32be(opts.timescale),
    u32be(0), // duration
  );
  const hdlr = fullBox('hdlr', 0, 0, u32be(0), ascii('vide'), new Uint8Array(12));

  // VisualSampleEntry fixed fields = 78 bytes before child boxes.
  const visualFixed = new Uint8Array(78);
  const dv = new DataView(visualFixed.buffer);
  dv.setUint16(6, 1, false); // data_reference_index
  dv.setUint16(24, opts.width, false);
  dv.setUint16(26, opts.height, false);
  dv.setUint32(28, 0x00480000, false); // horizres
  dv.setUint32(32, 0x00480000, false); // vertres
  dv.setUint16(40, 1, false); // frame_count
  dv.setUint16(74, 0x0018, false); // depth

  const sampleEntry = box(opts.entryType, visualFixed, opts.configBox);
  const stsd = fullBox('stsd', 0, 0, u32be(1), sampleEntry);
  const stbl = box('stbl', stsd);
  const minf = box('minf', stbl);
  const mdia = box('mdia', mdhd, hdlr, minf);
  const trak = box('trak', tkhd, mdia);
  const trex = fullBox(
    'trex',
    0,
    0,
    u32be(opts.trackId),
    u32be(1),
    u32be(opts.defaultDuration ?? 0),
    u32be(opts.defaultSize ?? 0),
    u32be(opts.defaultFlags ?? 0),
  );
  const mvex = box('mvex', trex);
  const ftyp = box('ftyp', ascii('iso6'), u32be(1), ascii('cmfc'));
  const moov = box('moov', trak, mvex);
  return concatBytes(ftyp, moov);
}

function buildAudioInitSegment(opts: {
  trackId: number;
  timescale: number;
  channels: number;
  sampleRate: number;
  entryType: string;
  configBox: Uint8Array;
  defaultDuration?: number;
}): Uint8Array {
  const tkhd = fullBox('tkhd', 0, 3, u32be(0), u32be(0), u32be(opts.trackId), u32be(0), u32be(0));
  const mdhd = fullBox('mdhd', 0, 0, u32be(0), u32be(0), u32be(opts.timescale), u32be(0));
  const hdlr = fullBox('hdlr', 0, 0, u32be(0), ascii('soun'), new Uint8Array(12));

  // AudioSampleEntry v0 fixed fields = 28 bytes.
  const audioFixed = new Uint8Array(28);
  const dv = new DataView(audioFixed.buffer);
  dv.setUint16(6, 1, false);
  dv.setUint16(16, opts.channels, false);
  dv.setUint16(18, 16, false);
  dv.setUint32(24, (opts.sampleRate << 16) >>> 0, false);

  const sampleEntry = box(opts.entryType, audioFixed, opts.configBox);
  const stsd = fullBox('stsd', 0, 0, u32be(1), sampleEntry);
  const stbl = box('stbl', stsd);
  const minf = box('minf', stbl);
  const mdia = box('mdia', mdhd, hdlr, minf);
  const trak = box('trak', tkhd, mdia);
  const trex = fullBox(
    'trex',
    0,
    0,
    u32be(opts.trackId),
    u32be(1),
    u32be(opts.defaultDuration ?? 1024),
    u32be(0),
    u32be(0x02000000),
  );
  const mvex = box('mvex', trex);
  return concatBytes(box('ftyp', ascii('iso6'), u32be(1)), box('moov', trak, mvex));
}

function buildEsdsBox(objectTypeIndication: number, asc: Uint8Array): Uint8Array {
  const decSpecificInfo = concatBytes(new Uint8Array([0x05, asc.byteLength]), asc);
  const decConfigHeader = new Uint8Array([
    objectTypeIndication,
    0x15, // streamType=audio
    0x00,
    0x00,
    0x00, // bufferSizeDB
    0x00,
    0x02,
    0xee,
    0x00, // maxBitrate
    0x00,
    0x02,
    0xee,
    0x00, // avgBitrate
  ]);
  const decConfigBody = concatBytes(decConfigHeader, decSpecificInfo);
  const decConfig = concatBytes(new Uint8Array([0x04, decConfigBody.byteLength]), decConfigBody);
  const esBody = concatBytes(u16be(1), new Uint8Array([0x00]), decConfig);
  const esDescr = concatBytes(new Uint8Array([0x03, esBody.byteLength]), esBody);
  return fullBox('esds', 0, 0, esDescr);
}

interface SyntheticSampleSpec {
  readonly duration: number;
  readonly flags: number;
  readonly cto: number;
  readonly payload: Uint8Array;
}

function buildCmafFragment(opts: {
  trackId: number;
  sequenceNumber: number;
  baseMediaDecodeTime: number;
  tfdtVersion?: 0 | 1;
  trunVersion?: 0 | 1;
  samples: readonly SyntheticSampleSpec[];
}): Uint8Array {
  const tfdtVersion = opts.tfdtVersion ?? 1;
  const trunVersion = opts.trunVersion ?? 1;

  const mfhd = fullBox('mfhd', 0, 0, u32be(opts.sequenceNumber));
  // tfhd flags: 0x020000 = default-base-is-moof
  const tfhd = fullBox('tfhd', 0, 0x020000, u32be(opts.trackId));
  const tfdt =
    tfdtVersion === 1
      ? fullBox('tfdt', 1, 0, u64be(opts.baseMediaDecodeTime))
      : fullBox('tfdt', 0, 0, u32be(opts.baseMediaDecodeTime));

  // trun flags: data-offset(0x1) | duration(0x100) | size(0x200) | flags(0x400) | cto(0x800)
  const trunFlags = 0x000001 | 0x000100 | 0x000200 | 0x000400 | 0x000800;
  const sampleEntries = opts.samples.map((s) =>
    concatBytes(
      u32be(s.duration),
      u32be(s.payload.byteLength),
      u32be(s.flags),
      trunVersion === 1 ? i32be(s.cto) : u32be(s.cto),
    ),
  );

  // Build placeholder trun to measure moof size so data_offset points exactly into mdat payload.
  const makeMoof = (dataOffset: number): Uint8Array => {
    const trun = fullBox(
      'trun',
      trunVersion,
      trunFlags,
      u32be(opts.samples.length),
      i32be(dataOffset),
      ...sampleEntries,
    );
    const traf = box('traf', tfhd, tfdt, trun);
    return box('moof', mfhd, traf);
  };

  const probeMoof = makeMoof(0);
  const dataOffset = probeMoof.byteLength + 8; // moof size + mdat 8-byte header
  const moof = makeMoof(dataOffset);
  const mdat = box('mdat', ...opts.samples.map((s) => s.payload));
  return concatBytes(moof, mdat);
}

// ---------------------------------------------------------------------------
// Mock WebCodecs primitives with leak tracking
// ---------------------------------------------------------------------------

class MockVideoFrame implements VideoFrameLike {
  readonly timestamp: number;
  readonly duration: number | null;
  readonly codedWidth: number;
  readonly codedHeight: number;
  readonly displayWidth: number;
  readonly displayHeight: number;
  closed = false;

  static createdCount = 0;
  static closedCount = 0;

  static resetCounters(): void {
    MockVideoFrame.createdCount = 0;
    MockVideoFrame.closedCount = 0;
  }

  constructor(
    timestamp: number,
    duration: number | null = 40_000,
    width = 1920,
    height = 1080,
  ) {
    this.timestamp = timestamp;
    this.duration = duration;
    this.codedWidth = width;
    this.codedHeight = height;
    this.displayWidth = width;
    this.displayHeight = height;
    MockVideoFrame.createdCount += 1;
  }

  close(): void {
    if (!this.closed) {
      this.closed = true;
      MockVideoFrame.closedCount += 1;
    }
  }
}

class MockEncodedVideoChunk implements EncodedVideoChunkLike {
  readonly type: 'key' | 'delta';
  readonly timestamp: number;
  readonly duration: number | null;
  readonly byteLength: number;
  readonly data: Uint8Array;

  constructor(init: EncodedVideoChunkInitLike) {
    this.type = init.type;
    this.timestamp = init.timestamp;
    this.duration = init.duration ?? null;
    const view =
      init.data instanceof Uint8Array
        ? init.data
        : ArrayBuffer.isView(init.data)
          ? new Uint8Array(init.data.buffer, init.data.byteOffset, init.data.byteLength)
          : new Uint8Array(init.data);
    this.data = view;
    this.byteLength = view.byteLength;
  }
}

class MockVideoDecoder implements VideoDecoderLike {
  state: 'unconfigured' | 'configured' | 'closed' = 'unconfigured';
  decodeQueueSize = 0;
  configs: WebCodecsVideoDecoderConfig[] = [];
  decodedChunks: EncodedVideoChunkLike[] = [];
  resetCount = 0;
  closeCount = 0;
  flushCount = 0;

  private readonly outputCb: (frame: VideoFrameLike) => void;
  private readonly errorCb: (err: Error) => void;
  /** Optional custom emission order/behavior for B-frame or deferred decoding tests. */
  onDecode?: (chunk: EncodedVideoChunkLike, emit: (frame: VideoFrameLike) => void) => void;

  static instances: MockVideoDecoder[] = [];
  static supportedConfig = true;

  static async isConfigSupported(
    config: WebCodecsVideoDecoderConfig,
  ): Promise<{ supported: boolean; config: WebCodecsVideoDecoderConfig }> {
    return { supported: MockVideoDecoder.supportedConfig, config };
  }

  constructor(init: VideoDecoderInitLike) {
    this.outputCb = init.output;
    this.errorCb = init.error;
    MockVideoDecoder.instances.push(this);
  }

  configure(config: WebCodecsVideoDecoderConfig): void {
    this.state = 'configured';
    this.configs.push(config);
  }

  decode(chunk: EncodedVideoChunkLike): void {
    if (this.state !== 'configured') {
      throw new Error('MockVideoDecoder is not configured');
    }
    this.decodedChunks.push(chunk);
    if (this.onDecode) {
      this.onDecode(chunk, (frame) => this.outputCb(frame));
    } else {
      this.outputCb(new MockVideoFrame(chunk.timestamp, chunk.duration));
    }
  }

  emitFrame(frame: VideoFrameLike): void {
    this.outputCb(frame);
  }

  emitError(err: Error): void {
    this.errorCb(err);
  }

  async flush(): Promise<void> {
    this.flushCount += 1;
  }

  reset(): void {
    this.resetCount += 1;
    this.decodeQueueSize = 0;
    this.state = 'unconfigured';
  }

  close(): void {
    this.closeCount += 1;
    this.state = 'closed';
  }
}

class MockAudioData implements AudioDataLike {
  readonly format = 'f32-planar';
  readonly sampleRate: number;
  readonly numberOfFrames: number;
  readonly numberOfChannels: number;
  readonly timestamp: number;
  readonly duration: number;
  closed = false;

  static createdCount = 0;
  static closedCount = 0;

  static resetCounters(): void {
    MockAudioData.createdCount = 0;
    MockAudioData.closedCount = 0;
  }

  constructor(timestampUs: number, frames = 1024, channels = 2, sampleRate = 48_000) {
    this.timestamp = timestampUs;
    this.numberOfFrames = frames;
    this.numberOfChannels = channels;
    this.sampleRate = sampleRate;
    this.duration = Math.round((frames / sampleRate) * 1_000_000);
    MockAudioData.createdCount += 1;
  }

  copyTo(
    destination: BufferSource,
    options: { readonly planeIndex: number; readonly format?: string },
  ): void {
    const out =
      destination instanceof Float32Array
        ? destination
        : new Float32Array(
            ArrayBuffer.isView(destination) ? destination.buffer : destination,
          );
    out.fill(0.25 * (options.planeIndex + 1));
  }

  close(): void {
    if (!this.closed) {
      this.closed = true;
      MockAudioData.closedCount += 1;
    }
  }
}

class MockEncodedAudioChunk implements EncodedAudioChunkLike {
  readonly type: 'key' | 'delta';
  readonly timestamp: number;
  readonly duration: number | null;
  readonly byteLength: number;

  constructor(init: EncodedAudioChunkInitLike) {
    this.type = init.type;
    this.timestamp = init.timestamp;
    this.duration = init.duration ?? null;
    this.byteLength = init.data.byteLength;
  }
}

class MockAudioDecoder implements AudioDecoderLike {
  state: 'unconfigured' | 'configured' | 'closed' = 'unconfigured';
  decodeQueueSize = 0;
  configs: WebCodecsAudioDecoderConfig[] = [];
  decodedChunks: EncodedAudioChunkLike[] = [];
  resetCount = 0;
  closeCount = 0;

  private readonly outputCb: (data: AudioDataLike) => void;

  static instances: MockAudioDecoder[] = [];

  constructor(init: AudioDecoderInitLike) {
    this.outputCb = init.output;
    MockAudioDecoder.instances.push(this);
  }

  configure(config: WebCodecsAudioDecoderConfig): void {
    this.state = 'configured';
    this.configs.push(config);
  }

  decode(chunk: EncodedAudioChunkLike): void {
    this.decodedChunks.push(chunk);
    this.outputCb(new MockAudioData(chunk.timestamp, 1024, 2, 48_000));
  }

  async flush(): Promise<void> {}

  reset(): void {
    this.resetCount += 1;
    this.state = 'unconfigured';
  }

  close(): void {
    this.closeCount += 1;
    this.state = 'closed';
  }
}

async function waitFor(predicate: () => boolean, timeoutMs = 2000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((r) => setTimeout(r, 5));
  }
  assert.fail(`waitFor timed out after ${timeoutMs}ms`);
}

// ---------------------------------------------------------------------------
// 1. CMAF Init Demuxer Tests (AVC, HEVC, AV1, VP9, AAC, Opus, FLAC)
// ---------------------------------------------------------------------------

test('parseCmafInit parses avc1+avcC, hvc1+hvcC, av01+av1C, and vp09+vpcC video tracks zero-copy', () => {
  // AVC High@4.0: profile=0x64, compat=0x00, level=0x28
  const avcCBytes = new Uint8Array([0x01, 0x64, 0x00, 0x28, 0xff, 0xe1, 0x00, 0x02, 0x67, 0x64]);
  const avcInit = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000,
    width: 1920,
    height: 1080,
    entryType: 'avc1',
    configBox: box('avcC', avcCBytes),
    defaultDuration: 3750,
    defaultSize: 0,
    defaultFlags: 0x01010000,
  });

  const avcCfg = parseCmafInit(avcInit, 'video');
  assert.ok(avcCfg);
  assert.equal(avcCfg.kind, 'video');
  assert.equal(avcCfg.trackId, 1);
  assert.equal(avcCfg.timescale, 90_000);
  assert.equal(avcCfg.codec, 'avc1.640028');
  assert.equal(avcCfg.width, 1920);
  assert.equal(avcCfg.height, 1080);
  assert.equal(avcCfg.defaultSampleDuration, 3750);
  assert.equal(avcCfg.defaultSampleFlags, 0x01010000);
  assert.ok(avcCfg.description);
  // Zero-copy subarray backed by the original initBytes ArrayBuffer!
  assert.equal(avcCfg.description.buffer, avcInit.buffer);
  assert.deepEqual(Array.from(avcCfg.description), Array.from(avcCBytes));

  const decCfg = toVideoDecoderConfig(avcCfg);
  assert.equal(decCfg.codec, 'avc1.640028');
  assert.equal(decCfg.codedWidth, 1920);
  assert.equal(decCfg.codedHeight, 1080);
  assert.equal(decCfg.hardwareAcceleration, 'prefer-hardware');

  // HEVC Main@L4.0: profile_space=0, tier=0 (L), profile_idc=1, compat=0x60000000 (-> reversed 6), constraints=[0x90,0,0,0,0,0], level=120
  const hvcCBytes = new Uint8Array([
    0x01, // configurationVersion
    0x01, // profile_space=0, tier=0, profile_idc=1
    0x60,
    0x00,
    0x00,
    0x00, // general_profile_compatibility_flags
    0x90,
    0x00,
    0x00,
    0x00,
    0x00,
    0x00, // general_constraint_indicator_flags
    120, // general_level_idc (4.0)
    0xf0,
    0x00,
    0xfc,
    0xfc,
    0xf8,
    0xf8,
    0x00,
    0x00,
    0x0f,
    0x00,
  ]);
  const hevcInit = buildVideoInitSegment({
    trackId: 2,
    timescale: 24_000,
    width: 3840,
    height: 2160,
    entryType: 'hvc1',
    configBox: box('hvcC', hvcCBytes),
  });
  const hevcCfg = parseCmafInit(hevcInit, 'video');
  assert.ok(hevcCfg);
  assert.equal(hevcCfg.codec, 'hvc1.1.6.L120.90');
  assert.equal(hevcCfg.width, 3840);
  assert.equal(hevcCfg.height, 2160);
  assert.equal(hevcCfg.description?.buffer, hevcInit.buffer);

  // AV1 Main@4.0 8-bit: seq_profile=0, seq_level_idx_0=8 -> b1=0x08; tier=M(0), highBitDepth=0 -> b2=0x00
  const av1CBytes = new Uint8Array([0x81, 0x08, 0x00, 0x00]);
  const av1Init = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000,
    width: 1920,
    height: 1080,
    entryType: 'av01',
    configBox: box('av1C', av1CBytes),
  });
  const av1Cfg = parseCmafInit(av1Init, 'video');
  assert.equal(av1Cfg?.codec, 'av01.0.08M.08');

  // VP9 Profile 0 Level 4.1 8-bit
  const vpcCBox = fullBox('vpcC', 1, 0, new Uint8Array([0, 41, 0x80, 1, 1, 1, 0, 0]));
  const vp9Init = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000,
    width: 1920,
    height: 1080,
    entryType: 'vp09',
    configBox: vpcCBox,
  });
  const vp9Cfg = parseCmafInit(vp9Init, 'video');
  assert.equal(vp9Cfg?.codec, 'vp09.00.41.08');
});

test('parseCmafInit parses mp4a+esds ASC, Opus+dOps, and fLaC+dfLa audio tracks', () => {
  // AAC-LC (AOT=2), 48000 Hz (freqIdx=3), stereo (ch=2) -> 0b00010_001 = 0x11, 0b1_0010_000 = 0x90
  const asc = new Uint8Array([0x11, 0x90]);
  const aacInit = buildAudioInitSegment({
    trackId: 2,
    timescale: 48_000,
    channels: 2,
    sampleRate: 48_000,
    entryType: 'mp4a',
    configBox: buildEsdsBox(0x40, asc),
    defaultDuration: 1024,
  });
  const aacCfg = parseCmafInit(aacInit, 'audio');
  assert.ok(aacCfg);
  assert.equal(aacCfg.kind, 'audio');
  assert.equal(aacCfg.codec, 'mp4a.40.2');
  assert.equal(aacCfg.sampleRate, 48_000);
  assert.equal(aacCfg.numberOfChannels, 2);
  assert.ok(aacCfg.description);
  assert.equal(aacCfg.description.buffer, aacInit.buffer);
  assert.deepEqual(Array.from(aacCfg.description), [0x11, 0x90]);

  // Opus 5.1 (6 channels)
  const dOpsBytes = new Uint8Array([0, 6, 0x01, 0x38, 0x00, 0x00, 0xbb, 0x80, 0, 0, 1]);
  const opusInit = buildAudioInitSegment({
    trackId: 3,
    timescale: 48_000,
    channels: 2,
    sampleRate: 48_000,
    entryType: 'Opus',
    configBox: box('dOps', dOpsBytes),
  });
  const opusCfg = parseCmafInit(opusInit, 'audio');
  assert.ok(opusCfg);
  assert.equal(opusCfg.codec, 'opus');
  assert.equal(opusCfg.numberOfChannels, 6);
  assert.equal(opusCfg.sampleRate, 48_000);

  // FLAC dfLa -> toAudioDecoderConfig prepends 'fLaC' magic per W3C WebCodecs FLAC spec
  const streamInfoBlock = new Uint8Array([0x80, 0x00, 0x00, 0x22, ...new Uint8Array(34)]);
  const flacInit = buildAudioInitSegment({
    trackId: 4,
    timescale: 48_000,
    channels: 2,
    sampleRate: 48_000,
    entryType: 'fLaC',
    configBox: fullBox('dfLa', 0, 0, streamInfoBlock),
  });
  const flacCfg = parseCmafInit(flacInit, 'audio');
  assert.ok(flacCfg);
  assert.equal(flacCfg.codec, 'flac');
  const flacDecCfg = toAudioDecoderConfig(flacCfg);
  assert.equal(flacDecCfg.codec, 'flac');
  assert.ok(flacDecCfg.description);
  assert.equal(
    String.fromCharCode(...flacDecCfg.description.subarray(0, 4)),
    'fLaC',
  );
  assert.equal(flacDecCfg.description.byteLength, 4 + streamInfoBlock.byteLength);

  assert.equal(parseCmafInitTracks(new Uint8Array(0)).length, 0);
});

// ---------------------------------------------------------------------------
// 2. CMAF Fragment Demuxer Tests (tfdt v1 + trun v1 negative/positive CTO)
// ---------------------------------------------------------------------------

test('parseCmafFragment demuxes tfdt v1 + trun v1 B-frame signed CTO, key/delta flags, and zero-copy payloads', () => {
  const avcCBytes = new Uint8Array([0x01, 0x64, 0x00, 0x28]);
  const initBytes = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000, // 1s = 90000 ticks; 24fps frame = 3750 ticks (41667us)
    width: 1920,
    height: 1080,
    entryType: 'avc1',
    configBox: box('avcC', avcCBytes),
  });
  const trackCfg = parseCmafInit(initBytes, 'video');
  assert.ok(trackCfg);

  // Base decode time > 32-bit unsigned max to exercise 64-bit tfdt v1!
  // 5_000_000_000 ticks @ 90kHz = 55_555_555_556 us (~15.4 hours)
  const baseDecodeTicks = 5_000_000_000;
  const p0 = new Uint8Array([0x00, 0x00, 0x00, 0x02, 0x65, 0xaa]); // IDR
  const p1 = new Uint8Array([0x00, 0x00, 0x00, 0x02, 0x41, 0xbb]); // P-frame (future PTS)
  const p2 = new Uint8Array([0x00, 0x00, 0x00, 0x02, 0x01, 0xcc]); // B-frame (negative CTO!)

  const frag = buildCmafFragment({
    trackId: 1,
    sequenceNumber: 7,
    baseMediaDecodeTime: baseDecodeTicks,
    tfdtVersion: 1,
    trunVersion: 1,
    samples: [
      { duration: 3750, flags: 0x02000000, cto: 3750, payload: p0 }, // key, pts = dts + 3750
      { duration: 3750, flags: 0x01010000, cto: 7500, payload: p1 }, // delta, pts = dts + 7500
      { duration: 3750, flags: 0x01010000, cto: -3750, payload: p2 }, // delta, negative CTO!
    ],
  });

  const samples = parseCmafFragment(frag, trackCfg);
  assert.equal(samples.length, 3);

  // Exact key/delta classification
  assert.equal(samples[0]!.isKey, true);
  assert.equal(samples[1]!.isKey, false);
  assert.equal(samples[2]!.isKey, false);

  // Exact DTS / PTS / duration in microseconds
  const baseUs = Math.round((baseDecodeTicks * 1_000_000) / 90_000);
  const frameUs = 41_667; // 3750 / 90000 * 1e6 = 41666.667 -> 41667
  assert.equal(samples[0]!.dtsUs, baseUs);
  assert.equal(samples[0]!.ptsUs, Math.round(((baseDecodeTicks + 3750) * 1_000_000) / 90_000));
  assert.equal(samples[0]!.durationUs, frameUs);

  assert.equal(samples[1]!.dtsUs, Math.round(((baseDecodeTicks + 3750) * 1_000_000) / 90_000));
  assert.equal(samples[1]!.ptsUs, Math.round(((baseDecodeTicks + 11_250) * 1_000_000) / 90_000));

  // B-frame: dts = base + 7500, cto = -3750 -> pts = base + 3750 (strictly earlier than P-frame!)
  assert.equal(samples[2]!.dtsUs, Math.round(((baseDecodeTicks + 7500) * 1_000_000) / 90_000));
  assert.equal(samples[2]!.ptsUs, Math.round(((baseDecodeTicks + 3750) * 1_000_000) / 90_000));
  assert.ok(samples[2]!.ptsUs < samples[1]!.ptsUs);

  // Exact zero-copy payload slicing
  assert.equal(samples[0]!.data.buffer, frag.buffer);
  assert.equal(samples[1]!.data.buffer, frag.buffer);
  assert.equal(samples[2]!.data.buffer, frag.buffer);
  assert.deepEqual(Array.from(samples[0]!.data), Array.from(p0));
  assert.deepEqual(Array.from(samples[1]!.data), Array.from(p1));
  assert.deepEqual(Array.from(samples[2]!.data), Array.from(p2));
});

// ---------------------------------------------------------------------------
// 3. WebCodecsVideoCompositor: Single-Pass Draw, B-Frame Sorting, Seek, Zero Leaks
// ---------------------------------------------------------------------------

test('WebCodecsVideoCompositor sorts B-frames by PTS, composites video+subtitle in single pass, and closes 100% of frames', () => {
  MockVideoFrame.resetCounters();
  MockVideoDecoder.instances = [];

  const drawOps: Array<{ op: string; ptsMs?: number; rect?: CompositorDrawRect }> = [];
  const mockCtx: CompositorCanvas2DContext = {
    clearRect: () => {
      drawOps.push({ op: 'clearRect' });
    },
    drawImage: (img, x, y, width, height) => {
      const f = img as MockVideoFrame;
      drawOps.push({
        op: 'drawImage',
        ptsMs: f.timestamp / 1000,
        rect: { x, y, width, height, canvasWidth: 1280, canvasHeight: 960 },
      });
    },
  };

  let firstFramePts: number | null = null;
  const compositor = new WebCodecsVideoCompositor({
    getContext2d: () => mockCtx,
    getCanvasSize: () => ({ width: 1280, height: 960 }), // 4:3 canvas for 16:9 video -> letterboxed!
    videoDecoderCtor: MockVideoDecoder,
    encodedVideoChunkCtor: MockEncodedVideoChunk,
    maxQueueFrames: 4,
    onDrawSubtitle: (_ctx, ptsMs, rect) => {
      drawOps.push({ op: 'subtitle', ptsMs, rect });
    },
    onFirstFrameRendered: (ptsSec) => {
      firstFramePts = ptsSec;
    },
  });

  compositor.configure({
    codec: 'avc1.640028',
    codedWidth: 1920,
    codedHeight: 1080,
  });

  const dec = MockVideoDecoder.instances[0]!;
  assert.equal(dec.configs[0]!.hardwareAcceleration, 'prefer-hardware');

  // Delta frame before first keyframe must be skipped cleanly.
  assert.equal(
    compositor.decodeSample({
      isKey: false,
      ptsUs: 0,
      dtsUs: 0,
      durationUs: 40_000,
      data: new Uint8Array([1]),
    }),
    false,
  );
  assert.equal(dec.decodedChunks.length, 0);

  // Feed keyframe + out-of-order B-frames (PTS 0ms, 80ms, 40ms, 120ms).
  assert.equal(
    compositor.decodeSample({
      isKey: true,
      ptsUs: 0,
      dtsUs: 0,
      durationUs: 40_000,
      data: new Uint8Array([0x65]),
    }),
    true,
  );
  compositor.decodeSample({
    isKey: false,
    ptsUs: 80_000,
    dtsUs: 40_000,
    durationUs: 40_000,
    data: new Uint8Array([0x41]),
  });
  compositor.decodeSample({
    isKey: false,
    ptsUs: 40_000,
    dtsUs: 80_000,
    durationUs: 40_000,
    data: new Uint8Array([0x01]),
  });
  compositor.decodeSample({
    isKey: false,
    ptsUs: 120_000,
    dtsUs: 120_000,
    durationUs: 40_000,
    data: new Uint8Array([0x01]),
  });

  // Queue is at maxQueueFrames=4 -> backpressure triggers!
  assert.equal(compositor.getQueueLength(), 4);
  assert.equal(compositor.needsMoreFrames(), false);

  // Pushing a 5th frame evicts & closes the oldest (PTS 0ms) immediately!
  compositor.decodeSample({
    isKey: false,
    ptsUs: 160_000,
    dtsUs: 160_000,
    durationUs: 40_000,
    data: new Uint8Array([0x01]),
  });
  assert.equal(compositor.getQueueLength(), 4);
  assert.equal(MockVideoFrame.closedCount, 1);

  // Draw at t=0.095s -> skips & closes 40ms frame, renders 80ms frame + subtitle in ONE pass!
  const drew = compositor.drawFrameAt(0.095);
  assert.equal(drew, true);
  assert.equal(firstFramePts, 0.08);
  assert.equal(compositor.needsMoreFrames(), true);

  // Verify exact single-pass operation order: clearRect -> drawImage(80ms) -> subtitle(80ms).
  assert.deepEqual(
    drawOps.map((o) => o.op),
    ['clearRect', 'drawImage', 'subtitle'],
  );
  assert.equal(drawOps[1]!.ptsMs, 80);
  assert.equal(drawOps[2]!.ptsMs, 80);

  // Verify 16:9 letterbox inside 1280x960 canvas -> 1280x720 centered at y=120!
  const expectedRect = computeLetterboxRect(1920, 1080, 1280, 960);
  assert.equal(expectedRect.x, 0);
  assert.equal(expectedRect.y, 120);
  assert.equal(expectedRect.width, 1280);
  assert.equal(expectedRect.height, 720);
  assert.deepEqual(drawOps[1]!.rect, expectedRect);
  assert.deepEqual(drawOps[2]!.rect, expectedRect);

  // Dispose must close VideoDecoder and 100% of remaining frames (zero GPU VRAM leaks!).
  compositor.dispose();
  assert.equal(dec.closeCount, 1);
  assert.equal(MockVideoFrame.closedCount, MockVideoFrame.createdCount);
  assert.equal(compositor.getQueueLength(), 0);
});

test('WebCodecsVideoCompositor flushAndSeek closes 100% of stale frames, resets decoder, and paints target frame immediately while paused', () => {
  MockVideoFrame.resetCounters();
  MockVideoDecoder.instances = [];

  const renderedPtsMs: number[] = [];
  const subtitlePtsMs: number[] = [];
  const mockCtx: CompositorCanvas2DContext = {
    clearRect: () => {},
    drawImage: (img) => {
      renderedPtsMs.push((img as MockVideoFrame).timestamp / 1000);
    },
  };

  const compositor = new WebCodecsVideoCompositor({
    getContext2d: () => mockCtx,
    getCanvasSize: () => ({ width: 1920, height: 1080 }),
    videoDecoderCtor: MockVideoDecoder,
    encodedVideoChunkCtor: MockEncodedVideoChunk,
    onDrawSubtitle: (_ctx, ptsMs) => {
      subtitlePtsMs.push(ptsMs);
    },
  });

  compositor.configure({ codec: 'hvc1.1.6.L120.90', codedWidth: 1920, codedHeight: 1080 });
  const dec = MockVideoDecoder.instances[0]!;

  // Queue 3 frames at 0ms, 40ms, 80ms and draw 0ms.
  compositor.decodeSample({ isKey: true, ptsUs: 0, dtsUs: 0, durationUs: 40_000, data: new Uint8Array([1]) });
  compositor.decodeSample({ isKey: false, ptsUs: 40_000, dtsUs: 40_000, durationUs: 40_000, data: new Uint8Array([2]) });
  compositor.decodeSample({ isKey: false, ptsUs: 80_000, dtsUs: 80_000, durationUs: 40_000, data: new Uint8Array([3]) });
  compositor.drawFrameAt(0);
  assert.deepEqual(renderedPtsMs, [0]);

  // Scrub/seek to 10.080s!
  compositor.flushAndSeek(10.08);
  assert.equal(dec.resetCount, 1);
  assert.equal(dec.configs.length, 2); // reconfigured immediately after reset!
  assert.equal(compositor.getQueueLength(), 0);
  // Every single pre-seek frame (1 held + 2 queued = 3) MUST be closed right now!
  assert.equal(MockVideoFrame.closedCount, 3);

  // Decode from preceding IDR at 10.000s -> 10.040s -> 10.080s -> 10.120s (while PAUSED: no drawFrameAt call!).
  compositor.decodeSample({ isKey: true, ptsUs: 10_000_000, dtsUs: 10_000_000, durationUs: 40_000, data: new Uint8Array([4]) });
  compositor.decodeSample({ isKey: false, ptsUs: 10_040_000, dtsUs: 10_040_000, durationUs: 40_000, data: new Uint8Array([5]) });
  // Preroll frames (< 10.080s) must be dropped & closed without painting!
  assert.deepEqual(renderedPtsMs, [0]);
  assert.equal(MockVideoFrame.closedCount, 5);

  // Exact target frame at 10.080s paints IMMEDIATELY even while paused, with subtitle!
  compositor.decodeSample({ isKey: false, ptsUs: 10_080_000, dtsUs: 10_080_000, durationUs: 40_000, data: new Uint8Array([6]) });
  assert.deepEqual(renderedPtsMs, [0, 10_080]);
  assert.deepEqual(subtitlePtsMs, [0, 10_080]);

  // Subsequent frame 10.120s queues cleanly for playback resume.
  compositor.decodeSample({ isKey: false, ptsUs: 10_120_000, dtsUs: 10_120_000, durationUs: 40_000, data: new Uint8Array([7]) });
  assert.equal(compositor.getQueueLength(), 1);

  compositor.dispose();
  assert.equal(MockVideoFrame.closedCount, MockVideoFrame.createdCount);
});

// ---------------------------------------------------------------------------
// 4. WebCodecsPlaybackAdapter.isSupported() Capability & HDR Gating
// ---------------------------------------------------------------------------

test('WebCodecsPlaybackAdapter.isSupported gates SDR, HDR10/HLG/Dolby Vision, AirPlay, and missing APIs cleanly', () => {
  const fullRuntime = {
    hasVideoDecoder: true,
    hasEncodedVideoChunk: true,
    hasAudioDecoder: true,
    hasEncodedAudioChunk: true,
    hasPcmAudioEngine: true,
  };

  const sdrManifest: NativeStreamManifestDTO = {
    duration_ms: 120_000,
    grid_duration_ms: 4000,
    video: {
      codec: 'avc1.640028',
      init_url: '/media/v1/video/init.mp4',
      segment_url_template: '/media/v1/video/{index}.m4s',
    },
    audio: {
      codec: 'mp4a.40.2',
      init_url: '/media/v1/audio/init.mp4',
      segment_url_template: '/media/v1/audio/{index}.m4s',
    },
  };

  // Eligible SDR stream with full runtime
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({ manifest: sdrManifest, runtime: fullRuntime }),
    true,
  );

  // Rejects explicit HDR flag / HDR10 / HLG / Dolby Vision labels
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({ manifest: sdrManifest, isHdr: true, runtime: fullRuntime }),
    false,
  );
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({ manifest: sdrManifest, dynamicRange: 'hdr10', runtime: fullRuntime }),
    false,
  );
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({ manifest: sdrManifest, colorTransfer: 'smpte2084', runtime: fullRuntime }),
    false,
  );
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({ manifest: sdrManifest, colorTransfer: 'arib-std-b67', runtime: fullRuntime }),
    false,
  );

  // Rejects Dolby Vision fourCCs (dvh1, dvhe, dav1)
  for (const dvCodec of ['dvh1.05.06', 'dvhe.08.06', 'dav1.00.08']) {
    const dvManifest: NativeStreamManifestDTO = {
      ...sdrManifest,
      video: { ...sdrManifest.video!, codec: dvCodec },
    };
    assert.equal(
      WebCodecsPlaybackAdapter.isSupported({ manifest: dvManifest, runtime: fullRuntime }),
      false,
      `expected Dolby Vision codec ${dvCodec} to defer to MSE`,
    );
  }

  // Rejects AV1 PQ (tc=16) and HLG (tc=18), accepts AV1 SDR (tc=01)
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({
      manifest: { ...sdrManifest, video: { ...sdrManifest.video!, codec: 'av01.0.08M.10.0.110.09.16.09.0' } },
      runtime: fullRuntime,
    }),
    false,
  );
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({
      manifest: { ...sdrManifest, video: { ...sdrManifest.video!, codec: 'av01.0.08M.10.0.110.09.18.09.0' } },
      runtime: fullRuntime,
    }),
    false,
  );
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({
      manifest: { ...sdrManifest, video: { ...sdrManifest.video!, codec: 'av01.0.08M.08.0.110.01.01.01.0' } },
      runtime: fullRuntime,
    }),
    true,
  );

  // Rejects AirPlay
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({ manifest: sdrManifest, isAirPlay: true, runtime: fullRuntime }),
    false,
  );

  // Rejects missing VideoDecoder or AudioWorklet (PcmAudioEngine)
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({
      manifest: sdrManifest,
      runtime: { ...fullRuntime, hasVideoDecoder: false },
    }),
    false,
  );
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({
      manifest: sdrManifest,
      runtime: { ...fullRuntime, hasPcmAudioEngine: false },
    }),
    false,
  );

  // Native CMAF audio requires AudioDecoder, whereas wasm_raw audio works without AudioDecoder!
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({
      manifest: sdrManifest,
      runtime: { ...fullRuntime, hasAudioDecoder: false },
    }),
    false,
  );
  const wasmAudioManifest: NativeStreamManifestDTO = {
    ...sdrManifest,
    audio: { ...sdrManifest.audio!, codec: 'truehd', wasm_raw: true },
  };
  assert.equal(
    WebCodecsPlaybackAdapter.isSupported({
      manifest: wasmAudioManifest,
      runtime: { ...fullRuntime, hasAudioDecoder: false, hasEncodedAudioChunk: false },
    }),
    true,
  );
});

// ---------------------------------------------------------------------------
// 5. End-to-End WebCodecsPlaybackAdapter + createDefaultPlaybackAdapter test
// ---------------------------------------------------------------------------

test('WebCodecsPlaybackAdapter demuxes CMAF video+audio, composites single-pass, seeks, and closes 100% of resources', async () => {
  MockVideoFrame.resetCounters();
  MockAudioData.resetCounters();
  MockVideoDecoder.instances = [];
  MockAudioDecoder.instances = [];
  MockVideoDecoder.supportedConfig = true;

  const avcInit = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000,
    width: 1280,
    height: 720,
    entryType: 'avc1',
    configBox: box('avcC', new Uint8Array([0x01, 0x64, 0x00, 0x1f])),
  });
  const videoSeg0 = buildCmafFragment({
    trackId: 1,
    sequenceNumber: 1,
    baseMediaDecodeTime: 0,
    samples: [
      { duration: 3750, flags: 0x02000000, cto: 0, payload: new Uint8Array([0x65, 0x01]) },
      { duration: 3750, flags: 0x01010000, cto: 0, payload: new Uint8Array([0x41, 0x02]) },
    ],
  });

  const aacInit = buildAudioInitSegment({
    trackId: 2,
    timescale: 48_000,
    channels: 2,
    sampleRate: 48_000,
    entryType: 'mp4a',
    configBox: buildEsdsBox(0x40, new Uint8Array([0x11, 0x90])),
  });
  const audioSeg0 = buildCmafFragment({
    trackId: 2,
    sequenceNumber: 1,
    baseMediaDecodeTime: 0,
    samples: [
      { duration: 1024, flags: 0x02000000, cto: 0, payload: new Uint8Array([0xde, 0xad]) },
    ],
  });

  const urlMap = new Map<string, Uint8Array>([
    ['/media/v1/video/init.mp4', avcInit],
    ['/media/v1/video/0.m4s', videoSeg0],
    ['/media/v1/audio/init.mp4', aacInit],
    ['/media/v1/audio/0.m4s', audioSeg0],
  ]);

  const origFetch = globalThis.fetch;
  globalThis.fetch = (async (input: RequestInfo | URL): Promise<Response> => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    const payload = urlMap.get(url);
    if (!payload) {
      return new Response(null, { status: 404 });
    }
    return new Response(payload.slice(), {
      status: 200,
      headers: { 'X-Goby-Seg-Count': '1' },
    });
  }) as typeof fetch;

  const workletCommands: PcmWorkletCommand[] = [];
  const createMockPcmEngine = (): PcmAudioEngine => {
    const mockGain: PcmGainNodeLike = {
      gain: { value: 1 },
      connect: () => undefined,
      disconnect: () => undefined,
    };
    const mockWorklet: PcmWorkletNodeLike = {
      port: {
        postMessage: (msg) => {
          workletCommands.push(msg);
        },
      },
      connect: () => undefined,
      disconnect: () => undefined,
    };
    const mockAudioCtx: PcmAudioContextLike = {
      sampleRate: 48_000,
      state: 'running',
      currentTime: 0,
      destination: { maxChannelCount: 2 },
      audioWorklet: { addModule: async () => undefined },
      createGain: () => mockGain,
      resume: async () => undefined,
      close: async () => undefined,
    };
    return new PcmAudioEngine({
      createAudioContext: () => mockAudioCtx,
      createWorkletNode: () => mockWorklet,
      resolveWorkletModuleUrl: async () => '/worklet.js',
    });
  };

  try {
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 8000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.64001F',
        init_url: '/media/v1/video/init.mp4',
        segment_url_template: '/media/v1/video/{index}.m4s',
      },
      audio: {
        codec: 'mp4a.40.2',
        channels: 2,
        init_url: '/media/v1/audio/init.mp4',
        segment_url_template: '/media/v1/audio/{index}.m4s',
      },
    };

    const session = {
      playback_id: 'pb-wc-1',
      intent_revision: 1,
      plan_revision: 1,
      session_id: 1,
      item_id: 1,
      asset_id: 1,
      media_revision: 1,
      tier: 'remux',
      profile_hash: 'abc',
      stream_url: '/media/v1/hls/master.m3u8',
      native_stream: manifest,
      ticket: 't',
      expires_at_unix_ms: Date.now() + 60_000,
      duration_ms: 8000,
      position_ms: 0,
      grid_duration_ms: 4000,
      selected_audio_idx: 0,
      selected_sub_idx: -1,
      subtitle_delivery: 'sidecar',
      audio_tracks: [],
      subtitle_tracks: [],
      markers: [],
    } as unknown as PlaybackSessionResponse;

    const fakeVideo = {
      volume: 1,
      muted: false,
      playbackRate: 1,
      currentTime: 0,
      paused: false,
      ended: false,
      readyState: 4,
      canPlayType: () => '',
      addEventListener: () => {},
      removeEventListener: () => {},
    } as unknown as HTMLVideoElement;

    let readyFired = false;
    let metadataHeight = 0;
    let presented = false;
    const drawEvents: string[] = [];

    const ctx: PlaybackAdapterContext = {
      video: fakeVideo,
      session,
      resolvedUrl: '/media/v1/hls/master.m3u8',
      startSec: 0,
      parallelDownloads: 1,
      initialAudioTrackIdx: undefined,
      resolveUrl: (p) => p,
      getPlaybackPrefs: () => ({ volume: 1, muted: false, playbackRate: 1 }),
      isStillCurrent: () => true,
      onBytes: () => {},
      onPresentationConfirmed: () => {
        presented = true;
      },
      onLoadedMetadata: (_dur, h) => {
        metadataHeight = h;
      },
      onReady: () => {
        readyFired = true;
      },
      onVideoVariantChanged: () => {},
      onFallback: (reason) => {
        assert.fail(`unexpected fallback: ${reason}`);
      },
      onError: (msg) => {
        assert.fail(`unexpected error: ${msg}`);
      },
      onUnsupported: (msg) => {
        assert.fail(`unexpected unsupported: ${msg}`);
      },
    };

    // Default factory MUST keep MSE as default when preferWebCodecs is not set!
    const factory = createDefaultPlaybackAdapter(() => ({
      kind: 'standard',
      ctor: {} as typeof MediaSource,
    }));
    const defaultAdapter = factory(ctx);
    assert.equal(defaultAdapter instanceof MsePlaybackAdapter, true);

    const adapter = new WebCodecsPlaybackAdapter(ctx, {
      getContext2d: () => ({
        clearRect: () => drawEvents.push('clear'),
        drawImage: () => drawEvents.push('video'),
      }),
      getCanvasSize: () => ({ width: 1280, height: 720 }),
      onDrawSubtitle: () => drawEvents.push('subtitle'),
      videoDecoderCtor: MockVideoDecoder,
      encodedVideoChunkCtor: MockEncodedVideoChunk,
      audioDecoderCtor: MockAudioDecoder,
      encodedAudioChunkCtor: MockEncodedAudioChunk,
      pcmAudioEngineFactory: createMockPcmEngine,
    });

    adapter.attach();

    await waitFor(
      () =>
        readyFired &&
        MockVideoDecoder.instances.length === 1 &&
        MockVideoDecoder.instances[0]!.decodedChunks.length === 2 &&
        workletCommands.some((c) => c.kind === 'push'),
    );

    assert.equal(metadataHeight, 720);
    // Render frame at t=0 -> fires single-pass video + subtitle + onPresentationConfirmed!
    const compositor = adapter.getCompositor()!;
    assert.equal(compositor.drawFrameAt(0), true);
    assert.equal(presented, true);
    assert.deepEqual(drawEvents, ['clear', 'video', 'subtitle']);

    // Verify 100% of AudioData objects were closed immediately after planar copy!
    assert.ok(MockAudioData.createdCount >= 1);
    assert.equal(MockAudioData.closedCount, MockAudioData.createdCount);

    // Probe helper works directly on init bytes
    const probe = await WebCodecsPlaybackAdapter.probeVideoConfigSupported(
      avcInit,
      MockVideoDecoder,
    );
    assert.equal(probe.supported, true);
    assert.equal(probe.config?.codec, 'avc1.64001F');

    // Exercise instant flushAndSeek() on the adapter: resets both decoders and flushes PcmAudioEngine!
    adapter.flushAndSeek(0.04);
    assert.equal(MockVideoDecoder.instances[0]!.resetCount, 1);
    assert.equal(MockAudioDecoder.instances[0]!.resetCount, 1);
    assert.ok(workletCommands.some((c) => c.kind === 'flush'));
    await waitFor(() => compositor.getCurrentFramePtsSec() !== null);

    // Dispose closes 100% of VideoFrames, VideoDecoder, and AudioDecoder!
    adapter.dispose();
    assert.equal(MockVideoFrame.closedCount, MockVideoFrame.createdCount);
    assert.equal(MockAudioData.closedCount, MockAudioData.createdCount);
    assert.equal(MockVideoDecoder.instances[0]!.closeCount, 1);
    assert.equal(MockAudioDecoder.instances[0]!.closeCount, 1);
  } finally {
    globalThis.fetch = origFetch;
  }
});

test('parseCmafFragment handles multiple moof+mdat pairs and filters traf by trackId', () => {
  const initBytes = buildVideoInitSegment({
    trackId: 1,
    timescale: 1000,
    width: 1280,
    height: 720,
    entryType: 'avc1',
    configBox: box('avcC', new Uint8Array([0x01, 0x64, 0x00, 0x1f])),
  });
  const cfg = parseCmafInit(initBytes, 'video');
  assert.ok(cfg);

  const frag1 = buildCmafFragment({
    trackId: 1,
    sequenceNumber: 1,
    baseMediaDecodeTime: 0,
    samples: [{ duration: 40, flags: 0x02000000, cto: 0, payload: new Uint8Array([0xaa, 0xbb]) }],
  });
  const otherTrackFrag = buildCmafFragment({
    trackId: 99,
    sequenceNumber: 2,
    baseMediaDecodeTime: 0,
    samples: [{ duration: 20, flags: 0x02000000, cto: 0, payload: new Uint8Array([0xff]) }],
  });
  const frag2 = buildCmafFragment({
    trackId: 1,
    sequenceNumber: 3,
    baseMediaDecodeTime: 40,
    samples: [{ duration: 40, flags: 0x01010000, cto: 0, payload: new Uint8Array([0xcc, 0xdd]) }],
  });

  const combined = concatBytes(frag1, otherTrackFrag, frag2);
  const samples = parseCmafFragment(combined, cfg);
  assert.equal(samples.length, 2);
  assert.equal(samples[0]!.ptsUs, 0);
  assert.equal(samples[0]!.isKey, true);
  assert.deepEqual(Array.from(samples[0]!.data), [0xaa, 0xbb]);
  assert.equal(samples[1]!.ptsUs, 40_000);
  assert.equal(samples[1]!.isKey, false);
  assert.deepEqual(Array.from(samples[1]!.data), [0xcc, 0xdd]);
});

// ---------------------------------------------------------------------------
// 6. Regression Tests: External-Clock Audio Sync, >8s Backpressure, Variant Switch
// ---------------------------------------------------------------------------

test('WebCodecsPlaybackAdapter drives AudioWorklet out of silence with unloaded video and unblocks waitForBudget past 8s', async () => {
  MockVideoFrame.resetCounters();
  MockAudioData.resetCounters();
  MockVideoDecoder.instances = [];
  MockAudioDecoder.instances = [];
  MockVideoDecoder.supportedConfig = true;

  const avcInit = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000,
    width: 1280,
    height: 720,
    entryType: 'avc1',
    configBox: box('avcC', new Uint8Array([0x01, 0x64, 0x00, 0x1f])),
  });
  const videoSeg = (seq: number, baseTicks: number) =>
    buildCmafFragment({
      trackId: 1,
      sequenceNumber: seq,
      baseMediaDecodeTime: baseTicks,
      samples: [
        { duration: 3750, flags: 0x02000000, cto: 0, payload: new Uint8Array([0x65, seq]) },
      ],
    });

  const aacInit = buildAudioInitSegment({
    trackId: 2,
    timescale: 48_000,
    channels: 2,
    sampleRate: 48_000,
    entryType: 'mp4a',
    configBox: buildEsdsBox(0x40, new Uint8Array([0x11, 0x90])),
  });
  const audioSeg = (idx: number) =>
    buildCmafFragment({
      trackId: 2,
      sequenceNumber: idx + 1,
      baseMediaDecodeTime: idx * 4 * 48_000,
      samples: [
        {
          duration: 4 * 48_000,
          flags: 0x02000000,
          cto: 0,
          payload: new Uint8Array([0xaa, idx]),
        },
      ],
    });

  // Custom AudioDecoder emitting full 4-second (192,000-frame) AudioData buffers so
  // PcmAudioEngine's 7s forward-buffer backpressure engages right at 8s.
  class FourSecMockAudioDecoder extends MockAudioDecoder {
    override decode(chunk: EncodedAudioChunkLike): void {
      this.decodedChunks.push(chunk);
      const outCb = (this as unknown as { outputCb: (d: AudioDataLike) => void }).outputCb;
      outCb(new MockAudioData(chunk.timestamp, 192_000, 2, 48_000));
    }
  }

  const fetchedAudioUrls: string[] = [];
  const urlMap = new Map<string, Uint8Array>([
    ['/media/v1/ext/video/init.mp4', avcInit],
    ['/media/v1/ext/video/0.m4s', videoSeg(1, 0)],
    ['/media/v1/ext/video/1.m4s', videoSeg(2, 4 * 90_000)],
    ['/media/v1/ext/video/2.m4s', videoSeg(3, 8 * 90_000)],
    ['/media/v1/ext/video/3.m4s', videoSeg(4, 12 * 90_000)],
    ['/media/v1/ext/audio/init.mp4', aacInit],
    ['/media/v1/ext/audio/0.m4s', audioSeg(0)],
    ['/media/v1/ext/audio/1.m4s', audioSeg(1)],
    ['/media/v1/ext/audio/2.m4s', audioSeg(2)],
    ['/media/v1/ext/audio/3.m4s', audioSeg(3)],
  ]);

  const origFetch = globalThis.fetch;
  const origRaf = globalThis.requestAnimationFrame;
  const origCancelRaf = globalThis.cancelAnimationFrame;

  let nextRafId = 1;
  const rafQueue = new Map<number, FrameRequestCallback>();
  globalThis.requestAnimationFrame = ((cb: FrameRequestCallback) => {
    const id = nextRafId++;
    rafQueue.set(id, cb);
    return id;
  }) as typeof requestAnimationFrame;
  globalThis.cancelAnimationFrame = ((id: number) => {
    rafQueue.delete(id);
  }) as typeof cancelAnimationFrame;

  globalThis.fetch = (async (input: RequestInfo | URL): Promise<Response> => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    if (url.includes('/ext/audio/') && url.endsWith('.m4s')) {
      fetchedAudioUrls.push(url);
    }
    const payload = urlMap.get(url);
    if (!payload) {
      return new Response(null, { status: 404 });
    }
    return new Response(payload.slice(), {
      status: 200,
      headers: { 'X-Goby-Seg-Count': '4' },
    });
  }) as typeof fetch;

  const workletCommands: PcmWorkletCommand[] = [];
  const audioState = {
    state: 'suspended' as 'suspended' | 'running',
    currentTime: 0,
    gainValue: 1,
    resumedCount: 0,
  };

  const createMockPcmEngine = (): PcmAudioEngine => {
    const mockGain: PcmGainNodeLike = {
      gain: {
        get value() {
          return audioState.gainValue;
        },
        set value(v: number) {
          audioState.gainValue = v;
        },
      },
      connect: () => undefined,
      disconnect: () => undefined,
    };
    const mockWorklet: PcmWorkletNodeLike = {
      port: {
        postMessage: (msg) => {
          workletCommands.push(msg);
        },
      },
      connect: () => undefined,
      disconnect: () => undefined,
    };
    const mockAudioCtx: PcmAudioContextLike = {
      sampleRate: 48_000,
      get state() {
        return audioState.state;
      },
      get currentTime() {
        return audioState.currentTime;
      },
      destination: { maxChannelCount: 2 },
      audioWorklet: { addModule: async () => undefined },
      createGain: () => mockGain,
      resume: async () => {
        audioState.resumedCount += 1;
        audioState.state = 'running';
      },
      close: async () => undefined,
    };
    return new PcmAudioEngine({
      createAudioContext: () => mockAudioCtx,
      createWorkletNode: () => mockWorklet,
      resolveWorkletModuleUrl: async () => '/worklet.js',
    });
  };

  try {
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 16_000,
      grid_duration_ms: 4000,
      video: {
        codec: 'avc1.64001F',
        init_url: '/media/v1/ext/video/init.mp4',
        segment_url_template: '/media/v1/ext/video/{index}.m4s',
      },
      audio: {
        codec: 'mp4a.40.2',
        channels: 2,
        init_url: '/media/v1/ext/audio/init.mp4',
        segment_url_template: '/media/v1/ext/audio/{index}.m4s',
      },
    };

    const session = {
      playback_id: 'pb-wc-ext-clock',
      intent_revision: 1,
      plan_revision: 1,
      session_id: 1,
      item_id: 1,
      asset_id: 1,
      media_revision: 1,
      tier: 'remux',
      profile_hash: 'abc',
      stream_url: '/media/v1/hls/master.m3u8',
      native_stream: manifest,
      ticket: 't',
      expires_at_unix_ms: Date.now() + 60_000,
      duration_ms: 16_000,
      position_ms: 0,
      grid_duration_ms: 4000,
      selected_audio_idx: 0,
      selected_sub_idx: -1,
      subtitle_delivery: 'sidecar',
      audio_tracks: [],
      subtitle_tracks: [],
      markers: [],
    } as unknown as PlaybackSessionResponse;

    // Realistic unloaded <video> element: paused=true, readyState=0, currentTime=0 forever!
    const unloadedVideo = {
      volume: 1,
      muted: false,
      playbackRate: 1,
      currentTime: 0,
      paused: true,
      ended: false,
      readyState: 0,
      canPlayType: () => '',
      addEventListener: () => {},
      removeEventListener: () => {},
    } as unknown as HTMLVideoElement;

    let readyFired = false;
    const ctx: PlaybackAdapterContext = {
      video: unloadedVideo,
      session,
      resolvedUrl: '/media/v1/hls/master.m3u8',
      startSec: 0,
      parallelDownloads: 1,
      initialAudioTrackIdx: undefined,
      resolveUrl: (p) => p,
      getPlaybackPrefs: () => ({ volume: 0.65, muted: false, playbackRate: 1 }),
      isStillCurrent: () => true,
      onBytes: () => {},
      onPresentationConfirmed: () => {},
      onLoadedMetadata: () => {},
      onReady: () => {
        readyFired = true;
      },
      onVideoVariantChanged: () => {},
      onFallback: (reason) => assert.fail(`unexpected fallback: ${reason}`),
      onError: (msg) => assert.fail(`unexpected error: ${msg}`),
      onUnsupported: (msg) => assert.fail(`unexpected unsupported: ${msg}`),
    };

    const adapter = new WebCodecsPlaybackAdapter(ctx, {
      getContext2d: () => ({ clearRect: () => {}, drawImage: () => {} }),
      getCanvasSize: () => ({ width: 1280, height: 720 }),
      videoDecoderCtor: MockVideoDecoder,
      encodedVideoChunkCtor: MockEncodedVideoChunk,
      audioDecoderCtor: FourSecMockAudioDecoder,
      encodedAudioChunkCtor: MockEncodedAudioChunk,
      pcmAudioEngineFactory: createMockPcmEngine,
    });

    adapter.attach();

    // Wait for initial 2 audio segments (8s buffered) to be pushed and hit forward backpressure.
    await waitFor(
      () =>
        readyFired &&
        workletCommands.filter((c) => c.kind === 'push').length === 2,
    );

    // Must have initialized in external-clock mode, resumed AudioContext, applied volume pref,
    // and posted playing=true sync even though <video> is paused & readyState=0!
    assert.equal(adapter.getPcmAudioEngine()?.isExternalClockMode(), true);
    assert.ok(audioState.resumedCount >= 1);
    assert.equal(audioState.gainValue, 0.65);
    assert.ok(
      workletCommands.some((c) => c.kind === 'sync' && c.playing === true),
      'AudioWorklet must receive playing=true sync from play()',
    );

    // Backpressure pauses at 8s buffered while clockSec=0 -> seg 2 must not be fetched yet.
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(fetchedAudioUrls.length, 2);

    // Helper to step rAF ticks by deltaSec (0.2s per step to stay within 0.25s clamp).
    let wallMs = performance.now();
    const advancePlaybackSec = (totalSec: number) => {
      const steps = Math.ceil(totalSec / 0.2);
      const stepSec = totalSec / steps;
      for (let i = 0; i < steps; i += 1) {
        audioState.currentTime += stepSec;
        wallMs += stepSec * 1000;
        const pending = [...rafQueue.entries()];
        rafQueue.clear();
        for (const [, cb] of pending) {
          cb(wallMs);
        }
      }
    };

    // Advance playback clock to 4.6s -> ahead drops to 3.4s (< 3.5s) -> unblocks seg 2 (8..12s),
    // then pauses again because 12.0 - 4.6 = 7.4s >= 7.0s!
    advancePlaybackSec(4.6);
    await waitFor(() => workletCommands.filter((c) => c.kind === 'push').length === 3);
    assert.equal(fetchedAudioUrls.length, 3);
    assert.ok(
      workletCommands.some((c) => c.kind === 'sync' && c.playing === true && c.videoTimeSec >= 4.5),
      'rAF tick must sync advancing clockSec to AudioWorklet',
    );

    // Advance playback clock past 8s to 9.0s (while unloaded video.currentTime stays 0!)
    // -> ahead drops to 3.0s (< 3.5s) -> unblocks seg 3 (12..16s) with zero 8s deadlock!
    advancePlaybackSec(4.4);
    assert.equal(unloadedVideo.currentTime, 0);
    await waitFor(() => workletCommands.filter((c) => c.kind === 'push').length === 4);
    assert.equal(fetchedAudioUrls.length, 4);

    // Verify volume, mute, playbackRate, and pause sync cleanly.
    adapter.setVolume(0.3, true);
    assert.equal(audioState.gainValue, 0);
    adapter.setVolume(0.3, false);
    assert.equal(audioState.gainValue, 0.3);

    adapter.setPlaybackRate(1.5);
    assert.ok(
      workletCommands.some((c) => c.kind === 'sync' && c.playing === true && c.playbackRate === 1.5),
    );

    adapter.pause();
    const lastSync = [...workletCommands].reverse().find((c) => c.kind === 'sync');
    assert.ok(lastSync && lastSync.kind === 'sync' && lastSync.playing === false);

    adapter.dispose();
  } finally {
    globalThis.fetch = origFetch;
    globalThis.requestAnimationFrame = origRaf;
    globalThis.cancelAnimationFrame = origCancelRaf;
  }
});

test('WebCodecsPlaybackAdapter selectVideoVariant keeps audio pump alive and delivering PCM chunks', async () => {
  MockVideoFrame.resetCounters();
  MockAudioData.resetCounters();
  MockVideoDecoder.instances = [];
  MockAudioDecoder.instances = [];
  MockVideoDecoder.supportedConfig = true;

  const v720Init = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000,
    width: 1280,
    height: 720,
    entryType: 'avc1',
    configBox: box('avcC', new Uint8Array([0x01, 0x64, 0x00, 0x1f])),
  });
  const v1080Init = buildVideoInitSegment({
    trackId: 1,
    timescale: 90_000,
    width: 1920,
    height: 1080,
    entryType: 'avc1',
    configBox: box('avcC', new Uint8Array([0x01, 0x64, 0x00, 0x28])),
  });
  const makeVideoSeg = (seq: number, marker: number) =>
    buildCmafFragment({
      trackId: 1,
      sequenceNumber: seq,
      baseMediaDecodeTime: (seq - 1) * 4 * 90_000,
      samples: [
        { duration: 3750, flags: 0x02000000, cto: 0, payload: new Uint8Array([0x65, marker]) },
      ],
    });

  const aacInit = buildAudioInitSegment({
    trackId: 2,
    timescale: 48_000,
    channels: 2,
    sampleRate: 48_000,
    entryType: 'mp4a',
    configBox: buildEsdsBox(0x40, new Uint8Array([0x11, 0x90])),
  });
  const makeAudioSeg = (idx: number) =>
    buildCmafFragment({
      trackId: 2,
      sequenceNumber: idx + 1,
      baseMediaDecodeTime: idx * 1024,
      samples: [
        { duration: 1024, flags: 0x02000000, cto: 0, payload: new Uint8Array([0xbe, idx]) },
      ],
    });

  const urlMap = new Map<string, Uint8Array>([
    ['/media/v1/var/720/init.mp4', v720Init],
    ['/media/v1/var/720/0.m4s', makeVideoSeg(1, 0x72)],
    ['/media/v1/var/1080/init.mp4', v1080Init],
    ['/media/v1/var/1080/0.m4s', makeVideoSeg(1, 0x10)],
    ['/media/v1/var/audio/init.mp4', aacInit],
    ['/media/v1/var/audio/0.m4s', makeAudioSeg(0)],
    ['/media/v1/var/audio/1.m4s', makeAudioSeg(1)],
    ['/media/v1/var/audio/2.m4s', makeAudioSeg(2)],
  ]);

  // Gate audio segment 1 behind a deferred promise so selectVideoVariant(1) runs
  // deterministically while runAudioPump is active mid-stream.
  let audioSeg1Started = false;
  let audioSeg1Aborted = false;
  let releaseAudioSeg1!: () => void;
  const audioSeg1Gate = new Promise<void>((resolve) => {
    releaseAudioSeg1 = resolve;
  });

  const origFetch = globalThis.fetch;
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    if (url === '/media/v1/var/audio/1.m4s') {
      audioSeg1Started = true;
      const sig = init?.signal;
      if (sig) {
        sig.addEventListener('abort', () => {
          audioSeg1Aborted = true;
        });
      }
      await audioSeg1Gate;
      if (sig?.aborted) {
        throw new DOMException('Aborted', 'AbortError');
      }
    }
    const payload = urlMap.get(url);
    if (!payload) {
      return new Response(null, { status: 404 });
    }
    const segCount = url.includes('/audio/') ? '3' : '1';
    return new Response(payload.slice(), {
      status: 200,
      headers: { 'X-Goby-Seg-Count': segCount },
    });
  }) as typeof fetch;

  const workletCommands: PcmWorkletCommand[] = [];
  const createMockPcmEngine = (): PcmAudioEngine => {
    const mockGain: PcmGainNodeLike = {
      gain: { value: 1 },
      connect: () => undefined,
      disconnect: () => undefined,
    };
    const mockWorklet: PcmWorkletNodeLike = {
      port: {
        postMessage: (msg) => {
          workletCommands.push(msg);
        },
      },
      connect: () => undefined,
      disconnect: () => undefined,
    };
    const mockAudioCtx: PcmAudioContextLike = {
      sampleRate: 48_000,
      state: 'running',
      currentTime: 0,
      destination: { maxChannelCount: 2 },
      audioWorklet: { addModule: async () => undefined },
      createGain: () => mockGain,
      resume: async () => undefined,
      close: async () => undefined,
    };
    return new PcmAudioEngine({
      createAudioContext: () => mockAudioCtx,
      createWorkletNode: () => mockWorklet,
      resolveWorkletModuleUrl: async () => '/worklet.js',
    });
  };

  try {
    const manifest: NativeStreamManifestDTO = {
      duration_ms: 12_000,
      grid_duration_ms: 4000,
      video_variants: [
        {
          id: 'v720',
          label: '720p',
          codec: 'avc1.64001F',
          width: 1280,
          height: 720,
          bitrate_bps: 3_000_000,
          init_url: '/media/v1/var/720/init.mp4',
          segment_url_template: '/media/v1/var/720/{index}.m4s',
        },
        {
          id: 'v1080',
          label: '1080p',
          codec: 'avc1.640028',
          width: 1920,
          height: 1080,
          bitrate_bps: 8_000_000,
          init_url: '/media/v1/var/1080/init.mp4',
          segment_url_template: '/media/v1/var/1080/{index}.m4s',
        },
      ],
      audio: {
        codec: 'mp4a.40.2',
        channels: 2,
        init_url: '/media/v1/var/audio/init.mp4',
        segment_url_template: '/media/v1/var/audio/{index}.m4s',
      },
    };

    const session = {
      playback_id: 'pb-wc-variant-audio',
      intent_revision: 1,
      plan_revision: 1,
      session_id: 1,
      item_id: 1,
      asset_id: 1,
      media_revision: 1,
      tier: 'remux',
      profile_hash: 'abc',
      stream_url: '/media/v1/hls/master.m3u8',
      native_stream: manifest,
      ticket: 't',
      expires_at_unix_ms: Date.now() + 60_000,
      duration_ms: 12_000,
      position_ms: 0,
      grid_duration_ms: 4000,
      selected_audio_idx: 0,
      selected_sub_idx: -1,
      subtitle_delivery: 'sidecar',
      audio_tracks: [],
      subtitle_tracks: [],
      markers: [],
    } as unknown as PlaybackSessionResponse;

    const fakeVideo = {
      volume: 1,
      muted: false,
      playbackRate: 1,
      currentTime: 0,
      paused: true,
      ended: false,
      readyState: 0,
      canPlayType: () => '',
      addEventListener: () => {},
      removeEventListener: () => {},
    } as unknown as HTMLVideoElement;

    const variantChanges: number[] = [];
    const ctx: PlaybackAdapterContext = {
      video: fakeVideo,
      session,
      resolvedUrl: '/media/v1/hls/master.m3u8',
      startSec: 0,
      parallelDownloads: 1,
      initialAudioTrackIdx: undefined,
      resolveUrl: (p) => p,
      getPlaybackPrefs: () => ({ volume: 1, muted: false, playbackRate: 1 }),
      isStillCurrent: () => true,
      onBytes: () => {},
      onPresentationConfirmed: () => {},
      onLoadedMetadata: () => {},
      onReady: () => {},
      onVideoVariantChanged: (_v, idx) => {
        variantChanges.push(idx);
      },
      onFallback: (reason) => assert.fail(`unexpected fallback: ${reason}`),
      onError: (msg) => assert.fail(`unexpected error: ${msg}`),
      onUnsupported: (msg) => assert.fail(`unexpected unsupported: ${msg}`),
    };

    const adapter = new WebCodecsPlaybackAdapter(ctx, {
      getContext2d: () => ({ clearRect: () => {}, drawImage: () => {} }),
      getCanvasSize: () => ({ width: 1920, height: 1080 }),
      videoDecoderCtor: MockVideoDecoder,
      encodedVideoChunkCtor: MockEncodedVideoChunk,
      audioDecoderCtor: MockAudioDecoder,
      encodedAudioChunkCtor: MockEncodedAudioChunk,
      pcmAudioEngineFactory: createMockPcmEngine,
    });

    adapter.attach();

    // Wait until variant 0 video decoded, audio seg 0 pushed, and audio seg 1 is in-flight.
    await waitFor(
      () =>
        MockVideoDecoder.instances.length === 1 &&
        MockVideoDecoder.instances[0]!.decodedChunks.length >= 1 &&
        workletCommands.filter((c) => c.kind === 'push').length === 1 &&
        audioSeg1Started,
    );

    // Switch video variant to 1080p mid-playback!
    assert.equal(adapter.selectVideoVariant(1), true);
    assert.deepEqual(variantChanges, [1]);

    // Wait for video decoder to reconfigure for 1080p and decode variant 1 segment.
    await waitFor(
      () =>
        MockVideoDecoder.instances[0]!.configs.some((c) => c.codedHeight === 1080) &&
        MockVideoDecoder.instances[0]!.decodedChunks.length >= 2,
    );

    // Audio pump MUST NOT have been aborted or flushed by the video variant switch!
    assert.equal(audioSeg1Aborted, false);
    assert.equal(workletCommands.some((c) => c.kind === 'flush'), false);
    assert.equal(MockAudioDecoder.instances[0]!.resetCount, 0);

    // Release audio seg 1 -> audio pump MUST remain alive and push seg 1 AND seg 2!
    releaseAudioSeg1();
    await waitFor(() => workletCommands.filter((c) => c.kind === 'push').length === 3);
    assert.equal(MockAudioDecoder.instances[0]!.decodedChunks.length, 3);

    adapter.dispose();
    assert.equal(MockVideoFrame.closedCount, MockVideoFrame.createdCount);
    assert.equal(MockAudioData.closedCount, MockAudioData.createdCount);
  } finally {
    globalThis.fetch = origFetch;
  }
});
