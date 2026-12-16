// Pure TypeScript zero-copy ISO-BMFF (CMAF / fMP4) demuxer for WebCodecs.
//
// Parses Goby's CMAF `init.mp4` (`moov`) into WebCodecs decoder configuration
// (`VideoDecoderConfig` / `AudioDecoderConfig`) and `.m4s` fragments
// (`moof` + `mdat`) into zero-copy `Uint8Array.subarray` encoded samples with
// exact microsecond PTS, DTS, duration, and sync/keyframe flags.

export type CmafTrackKind = 'video' | 'audio';

export type WebCodecsHardwareAcceleration =
  | 'no-preference'
  | 'prefer-hardware'
  | 'prefer-software';

export interface WebCodecsVideoDecoderConfig {
  readonly codec: string;
  readonly codedWidth?: number;
  readonly codedHeight?: number;
  readonly description?: Uint8Array;
  readonly hardwareAcceleration?: WebCodecsHardwareAcceleration;
  readonly optimizeForLatency?: boolean;
}

export interface WebCodecsAudioDecoderConfig {
  readonly codec: string;
  readonly sampleRate: number;
  readonly numberOfChannels: number;
  readonly description?: Uint8Array;
}

export interface CmafTrackConfig {
  readonly kind: CmafTrackKind;
  readonly trackId: number;
  readonly timescale: number;
  /** WebCodecs codec string (e.g. `avc1.640028`, `hvc1.1.6.L120.90`, `av01.0.04M.08`, `mp4a.40.2`, `opus`, `flac`). */
  readonly codec: string;
  /** Raw ISO-BMFF sample-entry fourCC (`avc1`, `hvc1`, `av01`, `vp09`, `mp4a`, `Opus`, `fLaC`, ...). */
  readonly sampleEntryType: string;
  /** Codec configuration record bytes (`avcC`, `hvcC`, `av1C`, `vpcC`, `esds` ASC, `dOps`, `dfLa`). Zero-copy view into `initBytes`. */
  readonly description?: Uint8Array;
  /** Video coded width in pixels (video tracks only). */
  readonly width?: number;
  /** Video coded height in pixels (video tracks only). */
  readonly height?: number;
  /** Audio channel count (audio tracks only). */
  readonly numberOfChannels?: number;
  /** Audio sample rate in Hz (audio tracks only). */
  readonly sampleRate?: number;
  /** Default sample duration from `mvex/trex` in timescale ticks. */
  readonly defaultSampleDuration: number;
  /** Default sample size from `mvex/trex` in bytes. */
  readonly defaultSampleSize: number;
  /** Default sample flags from `mvex/trex`. */
  readonly defaultSampleFlags: number;
}

export interface CmafEncodedSample {
  readonly isKey: boolean;
  /** Presentation timestamp in microseconds. */
  readonly ptsUs: number;
  /** Decode timestamp in microseconds. */
  readonly dtsUs: number;
  /** Sample duration in microseconds. */
  readonly durationUs: number;
  /** Zero-copy `Uint8Array.subarray` view into the source fragment buffer. */
  readonly data: Uint8Array;
}

interface BoxSpan {
  readonly type: string;
  readonly start: number;
  readonly payloadStart: number;
  readonly end: number;
}

interface TrexDefaults {
  readonly defaultSampleDuration: number;
  readonly defaultSampleSize: number;
  readonly defaultSampleFlags: number;
}

const FOURCC_FLAC_MAGIC = new Uint8Array([0x66, 0x4c, 0x61, 0x43]); // 'fLaC'

// MPEG-4 AudioSpecificConfig sampling frequency table (ISO/IEC 14496-3).
const MPEG4_SAMPLE_RATES: readonly number[] = [
  96_000, 88_200, 64_000, 48_000, 44_100, 32_000, 24_000, 22_050, 16_000, 12_000, 11_025, 8_000,
  7_350,
];

function makeView(buf: Uint8Array): DataView {
  return new DataView(buf.buffer, buf.byteOffset, buf.byteLength);
}

function readFourCC(buf: Uint8Array, offset: number): string {
  return String.fromCharCode(
    buf[offset]!,
    buf[offset + 1]!,
    buf[offset + 2]!,
    buf[offset + 3]!,
  );
}

function readUint64(view: DataView, offset: number): number {
  const hi = view.getUint32(offset, false);
  const lo = view.getUint32(offset + 4, false);
  return hi * 0x100000000 + lo;
}

function hex2(val: number): string {
  return (val & 0xff).toString(16).padStart(2, '0').toUpperCase();
}

function hex2Lower(val: number): string {
  return (val & 0xff).toString(16).padStart(2, '0');
}

function pad2(val: number): string {
  return String(val).padStart(2, '0');
}

/**
 * Reverses the 32 bits of an unsigned integer (required for RFC 6381 HEVC
 * `general_profile_compatibility_flags` formatting).
 */
function reverseBits32(val: number): number {
  let v = val >>> 0;
  let out = 0;
  for (let i = 0; i < 32; i += 1) {
    out = ((out << 1) | (v & 1)) >>> 0;
    v >>>= 1;
  }
  return out >>> 0;
}

/**
 * Converts timescale ticks to exact integer microseconds without overflow.
 */
export function ticksToUs(ticks: number, timescale: number): number {
  if (!Number.isFinite(ticks) || !Number.isFinite(timescale) || timescale <= 0) {
    return 0;
  }
  if (Math.abs(ticks) <= 9_000_000_000) {
    return Math.round((ticks * 1_000_000) / timescale);
  }
  const bigTicks = BigInt(Math.trunc(ticks));
  const bigScale = BigInt(Math.trunc(timescale));
  const scaled = bigTicks * 1_000_000n;
  const half = bigScale / 2n;
  const rounded = scaled >= 0n ? (scaled + half) / bigScale : (scaled - half) / bigScale;
  return Number(rounded);
}

function forEachBox(
  buf: Uint8Array,
  view: DataView,
  start: number,
  end: number,
  visitor: (box: BoxSpan) => void,
): void {
  let offset = start;
  while (offset + 8 <= end) {
    const size32 = view.getUint32(offset, false);
    const type = readFourCC(buf, offset + 4);
    let headerSize = 8;
    let boxSize = size32;

    if (size32 === 1) {
      if (offset + 16 > end) break;
      boxSize = readUint64(view, offset + 8);
      headerSize = 16;
    } else if (size32 === 0) {
      boxSize = end - offset;
    }

    if (boxSize < headerSize || offset + boxSize > end) {
      break;
    }

    visitor({
      type,
      start: offset,
      payloadStart: offset + headerSize,
      end: offset + boxSize,
    });
    offset += boxSize;
  }
}

function buildAvcCodecString(sampleEntryType: string, avcC: Uint8Array): string {
  if (avcC.byteLength >= 4) {
    return `${sampleEntryType}.${hex2(avcC[1]!)}${hex2(avcC[2]!)}${hex2(avcC[3]!)}`;
  }
  return sampleEntryType;
}

function buildHevcCodecString(sampleEntryType: string, hvcC: Uint8Array): string {
  if (hvcC.byteLength < 13) {
    return sampleEntryType;
  }
  const profileByte = hvcC[1]!;
  const profileSpace = (profileByte >>> 6) & 0x03;
  const tierFlag = (profileByte >>> 5) & 0x01;
  const profileIdc = profileByte & 0x1f;
  const profileSpaceStr = profileSpace === 1 ? 'A' : profileSpace === 2 ? 'B' : profileSpace === 3 ? 'C' : '';

  const compatView = makeView(hvcC);
  const compatFlags = compatView.getUint32(2, false);
  const compatHex = reverseBits32(compatFlags).toString(16).toUpperCase();

  const levelIdc = hvcC[12]!;
  const tierChar = tierFlag === 1 ? 'H' : 'L';

  // general_constraint_indicator_flags: bytes 6..11, omit trailing zero bytes.
  let lastNonZero = -1;
  for (let i = 5; i >= 0; i -= 1) {
    if (hvcC[6 + i]! !== 0) {
      lastNonZero = i;
      break;
    }
  }
  let constraints = '';
  for (let i = 0; i <= lastNonZero; i += 1) {
    constraints += `.${hvcC[6 + i]!.toString(16).toUpperCase()}`;
  }

  return `${sampleEntryType}.${profileSpaceStr}${profileIdc}.${compatHex}.${tierChar}${levelIdc}${constraints}`;
}

function buildAv1CodecString(av1C: Uint8Array): string {
  if (av1C.byteLength < 4) {
    return 'av01.0.04M.08';
  }
  const b1 = av1C[1]!;
  const b2 = av1C[2]!;
  const seqProfile = (b1 >>> 5) & 0x07;
  const seqLevelIdx0 = b1 & 0x1f;
  const seqTier0 = ((b2 >>> 7) & 0x01) === 1 ? 'H' : 'M';
  const highBitDepth = ((b2 >>> 6) & 0x01) === 1;
  const twelveBit = ((b2 >>> 5) & 0x01) === 1;
  const bitDepth = highBitDepth ? (twelveBit ? 12 : 10) : 8;
  return `av01.${seqProfile}.${pad2(seqLevelIdx0)}${seqTier0}.${pad2(bitDepth)}`;
}

function buildVp9CodecString(vpcCBody: Uint8Array): string {
  if (vpcCBody.byteLength < 3) {
    return 'vp09.00.10.08';
  }
  const profile = vpcCBody[0]!;
  const level = vpcCBody[1]!;
  const bitDepth = (vpcCBody[2]! >>> 4) & 0x0f;
  return `vp09.${pad2(profile)}.${pad2(level)}.${pad2(bitDepth || 8)}`;
}

interface ParsedEsds {
  readonly objectTypeIndication: number;
  readonly asc?: Uint8Array;
  readonly codec: string;
  readonly sampleRate?: number;
  readonly channels?: number;
}

function readMp4DescriptorSize(
  buf: Uint8Array,
  offset: number,
  end: number,
): { readonly size: number; readonly nextOffset: number } | null {
  let size = 0;
  let pos = offset;
  for (let i = 0; i < 4; i += 1) {
    if (pos >= end) return null;
    const b = buf[pos++]!;
    size = (size << 7) | (b & 0x7f);
    if ((b & 0x80) === 0) {
      return { size, nextOffset: pos };
    }
  }
  return { size, nextOffset: pos };
}

function parseEsdsPayload(buf: Uint8Array, payloadStart: number, payloadEnd: number): ParsedEsds | null {
  // FullBox: 4 bytes version + flags.
  let pos = payloadStart + 4;
  if (pos >= payloadEnd) return null;

  let objectTypeIndication = 0x40;
  let asc: Uint8Array | undefined;

  const walkDescriptors = (start: number, end: number): void => {
    let cursor = start;
    while (cursor + 2 <= end) {
      const tag = buf[cursor++]!;
      const lenInfo = readMp4DescriptorSize(buf, cursor, end);
      if (!lenInfo) break;
      cursor = lenInfo.nextOffset;
      const descrEnd = Math.min(end, cursor + lenInfo.size);

      if (tag === 0x03) {
        // ES_Descriptor: ES_ID (2), flags (1), optional fields, then child descriptors.
        if (cursor + 3 > descrEnd) break;
        const flags = buf[cursor + 2]!;
        let childStart = cursor + 3;
        if ((flags & 0x80) !== 0) childStart += 2; // streamDependenceFlag
        if ((flags & 0x40) !== 0) {
          // URL_Flag
          if (childStart < descrEnd) {
            childStart += 1 + buf[childStart]!;
          }
        }
        if ((flags & 0x20) !== 0) childStart += 2; // OCRstreamFlag
        if (childStart < descrEnd) {
          walkDescriptors(childStart, descrEnd);
        }
      } else if (tag === 0x04) {
        // DecoderConfigDescriptor: objectTypeIndication(1) + streamType(1) + bufferSizeDB(3) + maxBitrate(4) + avgBitrate(4) = 13 bytes
        if (cursor + 13 > descrEnd) break;
        objectTypeIndication = buf[cursor]!;
        walkDescriptors(cursor + 13, descrEnd);
      } else if (tag === 0x05) {
        // DecoderSpecificInfo -> AudioSpecificConfig
        asc = buf.subarray(cursor, descrEnd);
      }
      cursor = descrEnd;
    }
  };

  walkDescriptors(pos, payloadEnd);

  let audioObjectType = 2; // default AAC-LC
  let sampleRate: number | undefined;
  let channels: number | undefined;
  if (asc && asc.byteLength >= 2) {
    const b0 = asc[0]!;
    const b1 = asc[1]!;
    let aot = (b0 >>> 3) & 0x1f;
    let bitPos = 5;
    if (aot === 31 && asc.byteLength >= 3) {
      aot = 32 + (((b0 & 0x07) << 3) | ((b1 >>> 5) & 0x07));
      bitPos = 11;
    }
    if (aot > 0) {
      audioObjectType = aot;
    }
    // Extract samplingFrequencyIndex (4 bits) and channelConfiguration (4 bits) for standard 5-bit AOT.
    if (bitPos === 5) {
      const freqIdx = ((b0 & 0x07) << 1) | ((b1 >>> 7) & 0x01);
      if (freqIdx < MPEG4_SAMPLE_RATES.length) {
        sampleRate = MPEG4_SAMPLE_RATES[freqIdx];
        const chCfg = (b1 >>> 3) & 0x0f;
        if (chCfg >= 1 && chCfg <= 6) {
          channels = chCfg;
        } else if (chCfg === 7) {
          channels = 8;
        }
      }
    }
  }

  const codec =
    objectTypeIndication === 0x40
      ? `mp4a.${hex2Lower(objectTypeIndication)}.${audioObjectType}`
      : `mp4a.${hex2Lower(objectTypeIndication)}`;

  return { objectTypeIndication, asc, codec, sampleRate, channels };
}

function parseTrexDefaults(
  buf: Uint8Array,
  view: DataView,
  moovStart: number,
  moovEnd: number,
): Map<number, TrexDefaults> {
  const map = new Map<number, TrexDefaults>();
  forEachBox(buf, view, moovStart, moovEnd, (box) => {
    if (box.type !== 'mvex') return;
    forEachBox(buf, view, box.payloadStart, box.end, (child) => {
      if (child.type !== 'trex') return;
      // FullBox: 4 bytes version+flags, then 5x uint32 (24 bytes total).
      if (child.end - child.payloadStart < 24) return;
      const base = child.payloadStart + 4;
      const trackId = view.getUint32(base, false);
      const defaultSampleDuration = view.getUint32(base + 8, false);
      const defaultSampleSize = view.getUint32(base + 12, false);
      const defaultSampleFlags = view.getUint32(base + 16, false);
      map.set(trackId, {
        defaultSampleDuration,
        defaultSampleSize,
        defaultSampleFlags,
      });
    });
  });
  return map;
}

function parseStsdSampleEntry(
  buf: Uint8Array,
  view: DataView,
  stsd: BoxSpan,
  kind: CmafTrackKind,
  timescale: number,
): {
  readonly sampleEntryType: string;
  readonly codec: string;
  readonly description?: Uint8Array;
  readonly width?: number;
  readonly height?: number;
  readonly numberOfChannels?: number;
  readonly sampleRate?: number;
} | null {
  // FullBox: 4 bytes version+flags + 4 bytes entry_count.
  if (stsd.end - stsd.payloadStart < 8) return null;
  const entryCount = view.getUint32(stsd.payloadStart + 4, false);
  if (entryCount === 0) return null;

  let firstEntry: BoxSpan | null = null;
  forEachBox(buf, view, stsd.payloadStart + 8, stsd.end, (entry) => {
    if (!firstEntry) firstEntry = entry;
  });
  if (!firstEntry) return null;
  const entry: BoxSpan = firstEntry;
  const entryType = entry.type;

  if (kind === 'video') {
    // VisualSampleEntry fixed fields = 78 bytes before child boxes.
    if (entry.end - entry.payloadStart < 78) return null;
    const width = view.getUint16(entry.payloadStart + 24, false);
    const height = view.getUint16(entry.payloadStart + 26, false);

    let codec = entryType;
    let description: Uint8Array | undefined;

    forEachBox(buf, view, entry.payloadStart + 78, entry.end, (child) => {
      if (child.type === 'avcC' && (entryType === 'avc1' || entryType === 'avc3')) {
        description = buf.subarray(child.payloadStart, child.end);
        codec = buildAvcCodecString(entryType, description);
      } else if (
        child.type === 'hvcC' &&
        (entryType === 'hvc1' || entryType === 'hev1' || entryType === 'dvh1' || entryType === 'dvhe')
      ) {
        description = buf.subarray(child.payloadStart, child.end);
        codec = buildHevcCodecString(entryType, description);
      } else if (child.type === 'av1C' && (entryType === 'av01' || entryType === 'dav1')) {
        description = buf.subarray(child.payloadStart, child.end);
        codec = entryType === 'dav1' ? entryType : buildAv1CodecString(description);
      } else if (child.type === 'vpcC' && entryType === 'vp09') {
        // vpcC is a FullBox (4-byte version + flags).
        const bodyStart = Math.min(child.end, child.payloadStart + 4);
        description = buf.subarray(bodyStart, child.end);
        codec = buildVp9CodecString(description);
      }
    });

    return {
      sampleEntryType: entryType,
      codec,
      description,
      width: width > 0 ? width : undefined,
      height: height > 0 ? height : undefined,
    };
  }

  // AudioSampleEntry: minimum 28 bytes (v0). QuickTime v1 = 44 bytes, v2 = 64 bytes.
  if (entry.end - entry.payloadStart < 28) return null;
  const audioEntryVersion = view.getUint16(entry.payloadStart + 8, false);
  let numberOfChannels = view.getUint16(entry.payloadStart + 16, false);
  let sampleRate = view.getUint32(entry.payloadStart + 24, false) >>> 16;
  let childOffset = 28;
  if (audioEntryVersion === 1 && entry.end - entry.payloadStart >= 44) {
    childOffset = 44;
  } else if (audioEntryVersion === 2 && entry.end - entry.payloadStart >= 64) {
    childOffset = 64;
    const srFloat = view.getFloat64(entry.payloadStart + 32, false);
    if (Number.isFinite(srFloat) && srFloat > 0) {
      sampleRate = Math.round(srFloat);
    }
    const chU32 = view.getUint32(entry.payloadStart + 40, false);
    if (chU32 > 0 && chU32 <= 16) {
      numberOfChannels = chU32;
    }
  }

  let codec = entryType;
  let description: Uint8Array | undefined;

  forEachBox(buf, view, entry.payloadStart + childOffset, entry.end, (child) => {
    if (child.type === 'esds' && entryType === 'mp4a') {
      const parsed = parseEsdsPayload(buf, child.payloadStart, child.end);
      if (parsed) {
        codec = parsed.codec;
        description = parsed.asc;
        if (parsed.sampleRate && parsed.sampleRate > 0) {
          sampleRate = parsed.sampleRate;
        }
        if (parsed.channels && parsed.channels > 0) {
          numberOfChannels = parsed.channels;
        }
      }
    } else if (child.type === 'dOps' && entryType === 'Opus') {
      description = buf.subarray(child.payloadStart, child.end);
      codec = 'opus';
      if (description.byteLength >= 2 && description[1]! > 0) {
        numberOfChannels = description[1]!;
      }
      sampleRate = 48_000;
    } else if (child.type === 'dfLa' && entryType === 'fLaC') {
      // dfLa is a FullBox (4-byte version + flags followed by FLAC metadata blocks).
      const bodyStart = Math.min(child.end, child.payloadStart + 4);
      description = buf.subarray(bodyStart, child.end);
      codec = 'flac';
    }
  });

  if (codec === 'Opus') {
    codec = 'opus';
    sampleRate = 48_000;
  } else if (codec === 'fLaC') {
    codec = 'flac';
  }

  if (sampleRate === 0 && timescale > 0) {
    sampleRate = timescale;
  }

  return {
    sampleEntryType: entryType,
    codec,
    description,
    numberOfChannels: numberOfChannels > 0 ? numberOfChannels : 2,
    sampleRate: sampleRate > 0 ? sampleRate : 48_000,
  };
}

/**
 * Parses all supported video and audio tracks from a CMAF `init.mp4` (`moov`) buffer.
 */
export function parseCmafInitTracks(initBytes: Uint8Array): CmafTrackConfig[] {
  if (initBytes.byteLength < 8) return [];
  const view = makeView(initBytes);
  const tracks: CmafTrackConfig[] = [];

  forEachBox(initBytes, view, 0, initBytes.byteLength, (top) => {
    if (top.type !== 'moov') return;
    const trexMap = parseTrexDefaults(initBytes, view, top.payloadStart, top.end);

    forEachBox(initBytes, view, top.payloadStart, top.end, (moovChild) => {
      if (moovChild.type !== 'trak') return;

      let trackId = 0;
      let timescale = 0;
      let kind: CmafTrackKind | null = null;
      let stsdBox: BoxSpan | null = null;

      forEachBox(initBytes, view, moovChild.payloadStart, moovChild.end, (trakChild) => {
        if (trakChild.type === 'tkhd') {
          if (trakChild.end - trakChild.payloadStart < 16) return;
          const version = initBytes[trakChild.payloadStart]!;
          const idOffset = version === 1 ? trakChild.payloadStart + 20 : trakChild.payloadStart + 12;
          if (idOffset + 4 <= trakChild.end) {
            trackId = view.getUint32(idOffset, false);
          }
        } else if (trakChild.type === 'mdia') {
          forEachBox(initBytes, view, trakChild.payloadStart, trakChild.end, (mdiaChild) => {
            if (mdiaChild.type === 'mdhd') {
              if (mdiaChild.end - mdiaChild.payloadStart < 16) return;
              const version = initBytes[mdiaChild.payloadStart]!;
              const tsOffset =
                version === 1 ? mdiaChild.payloadStart + 20 : mdiaChild.payloadStart + 12;
              if (tsOffset + 4 <= mdiaChild.end) {
                timescale = view.getUint32(tsOffset, false);
              }
            } else if (mdiaChild.type === 'hdlr') {
              // FullBox: 4 bytes version+flags + 4 bytes pre_defined + 4 bytes handler_type.
              if (mdiaChild.end - mdiaChild.payloadStart < 12) return;
              const handlerType = readFourCC(initBytes, mdiaChild.payloadStart + 8);
              if (handlerType === 'vide') {
                kind = 'video';
              } else if (handlerType === 'soun') {
                kind = 'audio';
              }
            } else if (mdiaChild.type === 'minf') {
              forEachBox(initBytes, view, mdiaChild.payloadStart, mdiaChild.end, (minfChild) => {
                if (minfChild.type !== 'stbl') return;
                forEachBox(initBytes, view, minfChild.payloadStart, minfChild.end, (stblChild) => {
                  if (stblChild.type === 'stsd') {
                    stsdBox = stblChild;
                  }
                });
              });
            }
          });
        }
      });

      if (!kind || !stsdBox || timescale <= 0) return;
      const sampleEntry = parseStsdSampleEntry(initBytes, view, stsdBox, kind, timescale);
      if (!sampleEntry) return;

      const trex = trexMap.get(trackId);
      tracks.push({
        kind,
        trackId,
        timescale,
        codec: sampleEntry.codec,
        sampleEntryType: sampleEntry.sampleEntryType,
        description: sampleEntry.description,
        width: sampleEntry.width,
        height: sampleEntry.height,
        numberOfChannels: sampleEntry.numberOfChannels,
        sampleRate: sampleEntry.sampleRate,
        defaultSampleDuration: trex?.defaultSampleDuration ?? 0,
        defaultSampleSize: trex?.defaultSampleSize ?? 0,
        defaultSampleFlags: trex?.defaultSampleFlags ?? 0,
      });
    });
  });

  return tracks;
}

/**
 * Parses a CMAF `init.mp4` (`moov`) buffer and returns the first matching track
 * configuration (or `null` when no supported track is present).
 */
export function parseCmafInit(
  initBytes: Uint8Array,
  preferredKind?: CmafTrackKind,
): CmafTrackConfig | null {
  const tracks = parseCmafInitTracks(initBytes);
  if (tracks.length === 0) return null;
  if (preferredKind) {
    return tracks.find((t) => t.kind === preferredKind) ?? null;
  }
  return tracks[0] ?? null;
}

/**
 * Converts a parsed `CmafTrackConfig` for a video track into a WebCodecs
 * `VideoDecoderConfig`.
 */
export function toVideoDecoderConfig(
  cfg: CmafTrackConfig,
  hardwareAcceleration: WebCodecsHardwareAcceleration = 'prefer-hardware',
): WebCodecsVideoDecoderConfig {
  return {
    codec: cfg.codec,
    codedWidth: cfg.width,
    codedHeight: cfg.height,
    description: cfg.description,
    hardwareAcceleration,
  };
}

/**
 * Converts a parsed `CmafTrackConfig` for an audio track into a WebCodecs
 * `AudioDecoderConfig`. For FLAC (`dfLa`), prepends the 4-byte `'fLaC'`
 * signature required by the W3C WebCodecs FLAC codec registration.
 */
export function toAudioDecoderConfig(cfg: CmafTrackConfig): WebCodecsAudioDecoderConfig {
  let description = cfg.description;
  if (cfg.codec === 'flac' && description && description.byteLength > 0) {
    const hasMagic =
      description.byteLength >= 4 &&
      description[0] === 0x66 &&
      description[1] === 0x4c &&
      description[2] === 0x61 &&
      description[3] === 0x43;
    if (!hasMagic) {
      const prefixed = new Uint8Array(4 + description.byteLength);
      prefixed.set(FOURCC_FLAC_MAGIC, 0);
      prefixed.set(description, 4);
      description = prefixed;
    }
  }
  return {
    codec: cfg.codec,
    sampleRate: cfg.sampleRate ?? (cfg.timescale > 0 ? cfg.timescale : 48_000),
    numberOfChannels: cfg.numberOfChannels ?? 2,
    description,
  };
}

function isSampleKeyFrame(flags: number, kind: CmafTrackKind): boolean {
  const sampleDependsOn = (flags >>> 24) & 0x03;
  const isNonSync = ((flags >>> 16) & 0x01) !== 0;
  if (kind === 'audio') {
    return !(isNonSync && sampleDependsOn === 1);
  }
  if (isNonSync) return false;
  if (sampleDependsOn === 1) return false;
  return true;
}

/**
 * Parses one or more CMAF `moof` + `mdat` pairs from a `.m4s` fragment buffer
 * into zero-copy encoded samples with exact microsecond timestamps.
 */
export function parseCmafFragment(
  fragBytes: Uint8Array,
  trackCfg: CmafTrackConfig,
): CmafEncodedSample[] {
  if (fragBytes.byteLength < 8 || trackCfg.timescale <= 0) {
    return [];
  }
  const view = makeView(fragBytes);
  const topBoxes: BoxSpan[] = [];
  forEachBox(fragBytes, view, 0, fragBytes.byteLength, (box) => {
    topBoxes.push(box);
  });

  const samples: CmafEncodedSample[] = [];

  for (let bIdx = 0; bIdx < topBoxes.length; bIdx += 1) {
    const moof = topBoxes[bIdx]!;
    if (moof.type !== 'moof') continue;

    // Locate the immediately following `mdat` (used as fallback when `trun` omits data_offset).
    let matchingMdat: BoxSpan | null = null;
    for (let j = bIdx + 1; j < topBoxes.length; j += 1) {
      const next = topBoxes[j]!;
      if (next.type === 'mdat') {
        matchingMdat = next;
        break;
      }
      if (next.type === 'moof') {
        break;
      }
    }

    forEachBox(fragBytes, view, moof.payloadStart, moof.end, (moofChild) => {
      if (moofChild.type !== 'traf') return;

      let trafTrackId = 0;
      let baseDataOffset = moof.start;
      let hasExplicitBaseDataOffset = false;
      let defaultDuration = trackCfg.defaultSampleDuration;
      let defaultSize = trackCfg.defaultSampleSize;
      let defaultFlags = trackCfg.defaultSampleFlags;
      let durationIsEmpty = false;
      let baseDecodeTimeTicks = 0;

      const trunBoxes: BoxSpan[] = [];

      forEachBox(fragBytes, view, moofChild.payloadStart, moofChild.end, (trafChild) => {
        if (trafChild.type === 'tfhd') {
          if (trafChild.end - trafChild.payloadStart < 8) return;
          const vf = view.getUint32(trafChild.payloadStart, false);
          const flags = vf & 0x00ffffff;
          trafTrackId = view.getUint32(trafChild.payloadStart + 4, false);
          let cursor = trafChild.payloadStart + 8;

          if ((flags & 0x000001) !== 0) {
            if (cursor + 8 > trafChild.end) return;
            baseDataOffset = readUint64(view, cursor);
            hasExplicitBaseDataOffset = true;
            cursor += 8;
          }
          if ((flags & 0x000002) !== 0) {
            cursor += 4; // sample_description_index
          }
          if ((flags & 0x000008) !== 0) {
            if (cursor + 4 > trafChild.end) return;
            defaultDuration = view.getUint32(cursor, false);
            cursor += 4;
          }
          if ((flags & 0x000010) !== 0) {
            if (cursor + 4 > trafChild.end) return;
            defaultSize = view.getUint32(cursor, false);
            cursor += 4;
          }
          if ((flags & 0x000020) !== 0) {
            if (cursor + 4 > trafChild.end) return;
            defaultFlags = view.getUint32(cursor, false);
            cursor += 4;
          }
          if ((flags & 0x010000) !== 0) {
            durationIsEmpty = true;
          }
          if ((flags & 0x020000) !== 0 && !hasExplicitBaseDataOffset) {
            baseDataOffset = moof.start;
          }
        } else if (trafChild.type === 'tfdt') {
          if (trafChild.end - trafChild.payloadStart < 8) return;
          const version = fragBytes[trafChild.payloadStart]!;
          if (version === 1) {
            if (trafChild.end - trafChild.payloadStart < 12) return;
            baseDecodeTimeTicks = readUint64(view, trafChild.payloadStart + 4);
          } else {
            baseDecodeTimeTicks = view.getUint32(trafChild.payloadStart + 4, false);
          }
        } else if (trafChild.type === 'trun') {
          trunBoxes.push(trafChild);
        }
      });

      if (durationIsEmpty) return;
      if (trackCfg.trackId > 0 && trafTrackId > 0 && trafTrackId !== trackCfg.trackId) {
        return;
      }

      let decodeTimeTicks = baseDecodeTimeTicks;
      let runningDataCursor = matchingMdat ? matchingMdat.payloadStart : baseDataOffset;

      for (const trun of trunBoxes) {
        if (trun.end - trun.payloadStart < 8) continue;
        const vf = view.getUint32(trun.payloadStart, false);
        const version = (vf >>> 24) & 0xff;
        const flags = vf & 0x00ffffff;
        const sampleCount = view.getUint32(trun.payloadStart + 4, false);
        let cursor = trun.payloadStart + 8;

        const hasDataOffset = (flags & 0x000001) !== 0;
        const hasFirstSampleFlags = (flags & 0x000004) !== 0;
        const hasSampleDuration = (flags & 0x000100) !== 0;
        const hasSampleSize = (flags & 0x000200) !== 0;
        const hasSampleFlags = (flags & 0x000400) !== 0;
        const hasSampleCto = (flags & 0x000800) !== 0;

        let sampleOffset = runningDataCursor;
        if (hasDataOffset) {
          if (cursor + 4 > trun.end) continue;
          const dataOffset = view.getInt32(cursor, false);
          sampleOffset = baseDataOffset + dataOffset;
          cursor += 4;
        }

        let firstSampleFlags = defaultFlags;
        if (hasFirstSampleFlags) {
          if (cursor + 4 > trun.end) continue;
          firstSampleFlags = view.getUint32(cursor, false);
          cursor += 4;
        }

        for (let i = 0; i < sampleCount; i += 1) {
          let sampleDur = defaultDuration;
          if (hasSampleDuration) {
            if (cursor + 4 > trun.end) break;
            sampleDur = view.getUint32(cursor, false);
            cursor += 4;
          }

          let sampleSize = defaultSize;
          if (hasSampleSize) {
            if (cursor + 4 > trun.end) break;
            sampleSize = view.getUint32(cursor, false);
            cursor += 4;
          }

          let sampleFlags = i === 0 && hasFirstSampleFlags ? firstSampleFlags : defaultFlags;
          if (hasSampleFlags) {
            if (cursor + 4 > trun.end) break;
            sampleFlags = view.getUint32(cursor, false);
            cursor += 4;
          }

          let sampleCto = 0;
          if (hasSampleCto) {
            if (cursor + 4 > trun.end) break;
            sampleCto =
              version === 1 ? view.getInt32(cursor, false) : view.getUint32(cursor, false);
            cursor += 4;
          }

          const dtsTicks = decodeTimeTicks;
          const ptsTicks = decodeTimeTicks + sampleCto;
          decodeTimeTicks += sampleDur;

          if (sampleOffset < 0 || sampleSize < 0 || sampleOffset + sampleSize > fragBytes.byteLength) {
            sampleOffset += Math.max(0, sampleSize);
            continue;
          }

          const data = fragBytes.subarray(sampleOffset, sampleOffset + sampleSize);
          sampleOffset += sampleSize;

          samples.push({
            isKey: isSampleKeyFrame(sampleFlags, trackCfg.kind),
            ptsUs: ticksToUs(ptsTicks, trackCfg.timescale),
            dtsUs: ticksToUs(dtsTicks, trackCfg.timescale),
            durationUs: ticksToUs(sampleDur, trackCfg.timescale),
            data,
          });
        }

        runningDataCursor = sampleOffset;
      }
    });
  }

  return samples;
}
