import {
  applyPgsPaletteEntries,
  createEmptyPgsPalette,
  validatePgsDimensions,
} from './pgsRle.ts';
import {
  PGS_HEADER_SIZE,
  PGS_MAGIC_0,
  PGS_MAGIC_1,
  PGS_MAX_PAYLOAD_BYTES,
  PGS_ODS_FIRST_IN_SEQUENCE,
  PGS_ODS_LAST_IN_SEQUENCE,
  PGS_PALETTE_RGBA_BYTES,
  PGS_PTS_WRAP_MODULUS,
  PGS_PTS_WRAP_THRESHOLD,
  PGS_SEGMENT_END,
  PGS_SEGMENT_ODS,
  PGS_SEGMENT_PCS,
  PGS_SEGMENT_PDS,
  PGS_SEGMENT_WDS,
  PGS_STATE_ACQUISITION_POINT,
  PGS_STATE_EPOCH_START,
  PGS_STATE_NORMAL,
  PGS_TICKS_PER_SECOND,
  type PgsClippedRect,
  type PgsCompositionObject,
  type PgsCropRect,
  type PgsDisplaySet,
  type PgsIndex,
  type PgsObjectData,
  type PgsParserOptions,
  type PgsWindow,
} from './pgsTypes.ts';

interface PendingPcs {
  readonly ptsTicks: number;
  readonly startTimeSec: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly compositionNumber: number;
  readonly compositionState: number;
  readonly paletteId: number;
  readonly rawObjects: RawCompositionObject[];
}

interface RawCompositionObject {
  readonly objectId: number;
  readonly windowId: number;
  readonly x: number;
  readonly y: number;
  readonly forced: boolean;
  readonly crop: PgsCropRect | null;
}

interface PendingObjectAssembly {
  readonly id: number;
  readonly version: number;
  readonly width: number;
  readonly height: number;
  readonly expectedBytes: number;
  readonly buffer: Uint8Array;
  writtenBytes: number;
}

interface EpochPaletteState {
  rgba: Uint8ClampedArray;
  shared: boolean;
}

function readUint16BE(data: Uint8Array, offset: number): number {
  return (data[offset] << 8) | data[offset + 1];
}

function readUint24BE(data: Uint8Array, offset: number): number {
  return (data[offset] << 16) | (data[offset + 1] << 8) | data[offset + 2];
}

function readUint32BE(data: Uint8Array, offset: number): number {
  return (
    ((data[offset] << 24) >>> 0) +
    (data[offset + 1] << 16) +
    (data[offset + 2] << 8) +
    data[offset + 3]
  );
}

/**
 * Computes source and destination clipping for a composition object against its
 * optional WDS window and the presentation video bounds.
 */
export function clipPgsObject(
  obj: RawCompositionObject | PgsCompositionObject,
  objectData: PgsObjectData,
  window: PgsWindow | undefined,
  videoWidth: number,
  videoHeight: number,
): PgsClippedRect | null {
  let srcX = 0;
  let srcY = 0;
  let srcW = objectData.width;
  let srcH = objectData.height;

  if (obj.crop !== null) {
    if (
      obj.crop.width <= 0 ||
      obj.crop.height <= 0 ||
      obj.crop.x + obj.crop.width > objectData.width ||
      obj.crop.y + obj.crop.height > objectData.height
    ) {
      throw new Error(`PGS crop rect exceeds object ${objectData.id} dimensions`);
    }
    srcX = obj.crop.x;
    srcY = obj.crop.y;
    srcW = obj.crop.width;
    srcH = obj.crop.height;
  }

  let clipMinX = 0;
  let clipMinY = 0;
  let clipMaxX = videoWidth;
  let clipMaxY = videoHeight;

  if (window !== undefined) {
    clipMinX = Math.max(clipMinX, window.x);
    clipMinY = Math.max(clipMinY, window.y);
    clipMaxX = Math.min(clipMaxX, window.x + window.width);
    clipMaxY = Math.min(clipMaxY, window.y + window.height);
  }

  const destMinX = Math.max(obj.x, clipMinX);
  const destMinY = Math.max(obj.y, clipMinY);
  const destMaxX = Math.min(obj.x + srcW, clipMaxX);
  const destMaxY = Math.min(obj.y + srcH, clipMaxY);

  const width = destMaxX - destMinX;
  const height = destMaxY - destMinY;
  if (width <= 0 || height <= 0) {
    return null;
  }

  return {
    srcX: srcX + (destMinX - obj.x),
    srcY: srcY + (destMinY - obj.y),
    destX: destMinX,
    destY: destMinY,
    width,
    height,
  };
}

/**
 * Binary searches sorted display sets for the active subtitle at timeSec.
 * Returns null outside any [startTimeSec, endTimeSec) display interval.
 */
export function findDisplaySetAt(
  sets: readonly PgsDisplaySet[],
  timeSec: number,
): PgsDisplaySet | null {
  if (!Number.isFinite(timeSec) || timeSec < 0 || sets.length === 0) {
    return null;
  }
  let lo = 0;
  let hi = sets.length - 1;
  let candidate = -1;
  while (lo <= hi) {
    const mid = (lo + hi) >>> 1;
    if (sets[mid].startTimeSec <= timeSec) {
      candidate = mid;
      lo = mid + 1;
    } else {
      hi = mid - 1;
    }
  }
  if (candidate < 0) return null;
  const set = sets[candidate];
  return timeSec < set.endTimeSec ? set : null;
}

/**
 * Incremental streaming parser for Blu-ray HDMV PGS (.sup) subtitle streams.
 */
export class PgsStreamParser {
  private readonly maxPayloadBytes: number;
  private buffer: Uint8Array = new Uint8Array(0);
  private readOffset = 0;
  private writeOffset = 0;

  private lastRawPts: number | null = null;
  private ptsWrapOffset = 0;
  private lastUnwrappedPts = -1;

  private videoWidth = 0;
  private videoHeight = 0;

  private palettes = new Map<number, EpochPaletteState>();
  private objects = new Map<number, PgsObjectData>();
  private pendingObjects = new Map<number, PendingObjectAssembly>();
  private windows = new Map<number, PgsWindow>();
  private pendingPcs: PendingPcs | null = null;

  private displaySets: PgsDisplaySet[] = [];
  private openDisplaySet: PgsDisplaySet | null = null;
  private retainedObjects = new Set<PgsObjectData>();
  private retainedPalettes = new Set<Uint8ClampedArray>();
  private retainedPayloadBytes = 0;
  private epochUnretainedObjectBytes = 0;
  private inflightPayloadBytes = 0;

  constructor(options: PgsParserOptions = {}) {
    const cap = options.maxPayloadBytes ?? PGS_MAX_PAYLOAD_BYTES;
    if (!Number.isFinite(cap) || cap <= 0) {
      throw new Error('PGS maxPayloadBytes must be a positive finite number');
    }
    this.maxPayloadBytes = cap;
  }

  reset(): void {
    this.buffer = new Uint8Array(0);
    this.readOffset = 0;
    this.writeOffset = 0;
    this.lastRawPts = null;
    this.ptsWrapOffset = 0;
    this.lastUnwrappedPts = -1;
    this.videoWidth = 0;
    this.videoHeight = 0;
    this.resetEpoch();
    this.pendingPcs = null;
    this.displaySets = [];
    this.openDisplaySet = null;
    this.retainedObjects.clear();
    this.retainedPalettes.clear();
    this.retainedPayloadBytes = 0;
    this.epochUnretainedObjectBytes = 0;
    this.inflightPayloadBytes = 0;
  }

  getDisplaySets(): readonly PgsDisplaySet[] {
    return this.displaySets;
  }

  getPayloadBytes(): number {
    return this.retainedPayloadBytes + this.epochUnretainedObjectBytes + this.inflightPayloadBytes;
  }

  /**
   * Feeds a chunk of .sup bytes into the parser and returns any newly completed
   * visible display sets emitted during this chunk.
   */
  push(chunk: Uint8Array): PgsDisplaySet[] {
    if (chunk.length > 0) {
      this.appendBytes(chunk);
    }
    const emitted: PgsDisplaySet[] = [];

    while (this.writeOffset - this.readOffset >= PGS_HEADER_SIZE) {
      const base = this.readOffset;
      if (this.buffer[base] !== PGS_MAGIC_0 || this.buffer[base + 1] !== PGS_MAGIC_1) {
        throw new Error(
          `Invalid PGS magic header: 0x${this.buffer[base].toString(16)} 0x${this.buffer[base + 1].toString(16)}`,
        );
      }

      const rawPts = readUint32BE(this.buffer, base + 2);
      const segmentType = this.buffer[base + 10];
      const segmentSize = readUint16BE(this.buffer, base + 11);
      const recordSize = PGS_HEADER_SIZE + segmentSize;

      if (this.writeOffset - base < recordSize) {
        break;
      }

      const payload = this.buffer.subarray(base + PGS_HEADER_SIZE, base + recordSize);
      this.readOffset += recordSize;

      const displaySet = this.handleSegment(segmentType, rawPts, payload);
      if (displaySet !== null) {
        emitted.push(displaySet);
      }
    }

    this.compactBufferIfNeeded();
    return emitted;
  }

  /**
   * Validates that no truncated trailing segment or incomplete display set
   * remains and returns the complete PgsIndex.
   */
  finish(): PgsIndex {
    if (this.writeOffset !== this.readOffset) {
      throw new Error('Truncated PGS segment at end of stream');
    }
    if (this.pendingPcs !== null) {
      throw new Error('Incomplete PGS display set missing END segment');
    }
    if (this.pendingObjects.size > 0) {
      throw new Error('Incomplete PGS object sequence at end of stream');
    }
    return {
      displaySets: this.displaySets,
      totalPayloadBytes: this.retainedPayloadBytes,
      videoWidth: this.videoWidth,
      videoHeight: this.videoHeight,
    };
  }

  private appendBytes(chunk: Uint8Array): void {
    const unread = this.writeOffset - this.readOffset;
    const needed = unread + chunk.length;

    if (needed <= this.buffer.length) {
      if (this.writeOffset + chunk.length > this.buffer.length) {
        this.buffer.copyWithin(0, this.readOffset, this.writeOffset);
        this.readOffset = 0;
        this.writeOffset = unread;
      }
      this.buffer.set(chunk, this.writeOffset);
      this.writeOffset += chunk.length;
      return;
    }

    let nextCapacity = Math.max(4096, this.buffer.length * 2);
    while (nextCapacity < needed) {
      nextCapacity *= 2;
    }
    const next = new Uint8Array(nextCapacity);
    if (unread > 0) {
      next.set(this.buffer.subarray(this.readOffset, this.writeOffset), 0);
    }
    next.set(chunk, unread);
    this.buffer = next;
    this.readOffset = 0;
    this.writeOffset = needed;
  }

  private compactBufferIfNeeded(): void {
    if (this.readOffset === this.writeOffset) {
      this.readOffset = 0;
      this.writeOffset = 0;
    } else if (this.readOffset > 65536 && this.readOffset * 2 >= this.buffer.length) {
      const unread = this.writeOffset - this.readOffset;
      this.buffer.copyWithin(0, this.readOffset, this.writeOffset);
      this.readOffset = 0;
      this.writeOffset = unread;
    }
  }

  private resetEpoch(): void {
    this.palettes.clear();
    this.objects.clear();
    this.windows.clear();
    this.epochUnretainedObjectBytes = 0;
    for (const pending of this.pendingObjects.values()) {
      this.inflightPayloadBytes -= pending.expectedBytes;
    }
    this.pendingObjects.clear();
  }

  private unwrapPts(rawPts: number): number {
    if (this.lastRawPts !== null) {
      if (rawPts < this.lastRawPts && this.lastRawPts - rawPts > PGS_PTS_WRAP_THRESHOLD) {
        this.ptsWrapOffset += PGS_PTS_WRAP_MODULUS;
      }
    }
    const unwrapped = this.ptsWrapOffset + rawPts;
    if (this.lastUnwrappedPts >= 0 && unwrapped < this.lastUnwrappedPts) {
      throw new Error('PGS presentation timestamps moved backwards');
    }
    this.lastRawPts = rawPts;
    this.lastUnwrappedPts = unwrapped;
    return unwrapped;
  }

  private assertPayloadBudget(additionalBytes: number): void {
    if (
      this.retainedPayloadBytes +
        this.epochUnretainedObjectBytes +
        this.inflightPayloadBytes +
        additionalBytes >
      this.maxPayloadBytes
    ) {
      throw new Error(
        `PGS payload exceeds maximum cap of ${this.maxPayloadBytes} bytes`,
      );
    }
  }

  private handleSegment(
    segmentType: number,
    rawPts: number,
    payload: Uint8Array,
  ): PgsDisplaySet | null {
    if (segmentType === PGS_SEGMENT_PCS) {
      this.parsePcs(rawPts, payload);
      return null;
    }
    if (this.pendingPcs === null) {
      throw new Error(`PGS segment 0x${segmentType.toString(16)} received outside a display set`);
    }
    switch (segmentType) {
      case PGS_SEGMENT_WDS:
        this.parseWds(payload);
        return null;
      case PGS_SEGMENT_PDS:
        this.parsePds(payload);
        return null;
      case PGS_SEGMENT_ODS:
        this.parseOds(payload);
        return null;
      case PGS_SEGMENT_END:
        return this.finishDisplaySet(payload);
      default:
        throw new Error(`Unsupported PGS segment type 0x${segmentType.toString(16)}`);
    }
  }

  private parsePcs(rawPts: number, payload: Uint8Array): void {
    if (this.pendingPcs !== null) {
      throw new Error('New PGS PCS received before previous display set ended');
    }
    if (payload.length < 11) {
      throw new Error('Truncated PGS PCS segment');
    }
    const videoWidth = readUint16BE(payload, 0);
    const videoHeight = readUint16BE(payload, 2);
    validatePgsDimensions(videoWidth, videoHeight);

    const compositionNumber = readUint16BE(payload, 5);
    const compositionState = payload[7];
    if (
      compositionState !== PGS_STATE_NORMAL &&
      compositionState !== PGS_STATE_ACQUISITION_POINT &&
      compositionState !== PGS_STATE_EPOCH_START
    ) {
      throw new Error(`Invalid PGS composition state 0x${compositionState.toString(16)}`);
    }

    const paletteUpdateFlag = payload[8];
    if ((paletteUpdateFlag & 0x7f) !== 0) {
      throw new Error('Invalid PGS palette update flag');
    }

    const paletteId = payload[9];
    const objectCount = payload[10];

    const ptsTicks = this.unwrapPts(rawPts);

    if (compositionState === PGS_STATE_EPOCH_START) {
      this.resetEpoch();
    } else if (
      this.videoWidth !== 0 &&
      (this.videoWidth !== videoWidth || this.videoHeight !== videoHeight)
    ) {
      throw new Error('PGS video dimensions changed without an Epoch Start');
    }
    this.videoWidth = videoWidth;
    this.videoHeight = videoHeight;

    const rawObjects: RawCompositionObject[] = [];
    let offset = 11;
    for (let i = 0; i < objectCount; i += 1) {
      if (offset + 8 > payload.length) {
        throw new Error('Truncated PGS composition object');
      }
      const objectId = readUint16BE(payload, offset);
      const windowId = payload[offset + 2];
      const flags = payload[offset + 3];
      if ((flags & 0x3f) !== 0) {
        throw new Error('Invalid PGS composition object flags');
      }
      const cropped = (flags & 0x80) !== 0;
      const forced = (flags & 0x40) !== 0;
      const x = readUint16BE(payload, offset + 4);
      const y = readUint16BE(payload, offset + 6);
      offset += 8;

      let crop: PgsCropRect | null = null;
      if (cropped) {
        if (offset + 8 > payload.length) {
          throw new Error('Truncated PGS composition object crop rectangle');
        }
        const cropX = readUint16BE(payload, offset);
        const cropY = readUint16BE(payload, offset + 2);
        const cropWidth = readUint16BE(payload, offset + 4);
        const cropHeight = readUint16BE(payload, offset + 6);
        if (cropWidth === 0 || cropHeight === 0) {
          throw new Error('Empty PGS composition object crop rectangle');
        }
        crop = { x: cropX, y: cropY, width: cropWidth, height: cropHeight };
        offset += 8;
      }

      rawObjects.push({ objectId, windowId, x, y, forced, crop });
    }

    if (offset !== payload.length) {
      throw new Error('Trailing bytes in PGS PCS segment');
    }

    this.pendingPcs = {
      ptsTicks,
      startTimeSec: ptsTicks / PGS_TICKS_PER_SECOND,
      videoWidth,
      videoHeight,
      compositionNumber,
      compositionState,
      paletteId,
      rawObjects,
    };
  }

  private parseWds(payload: Uint8Array): void {
    if (payload.length < 1) {
      throw new Error('Empty PGS WDS segment');
    }
    const count = payload[0];
    if (payload.length !== 1 + count * 9) {
      throw new Error('Invalid PGS WDS segment length');
    }
    const pcs = this.pendingPcs!;
    const nextWindows = new Map<number, PgsWindow>();
    let offset = 1;
    for (let i = 0; i < count; i += 1) {
      const id = payload[offset];
      const x = readUint16BE(payload, offset + 1);
      const y = readUint16BE(payload, offset + 3);
      const width = readUint16BE(payload, offset + 5);
      const height = readUint16BE(payload, offset + 7);
      offset += 9;

      if (nextWindows.has(id) || width === 0 || height === 0) {
        throw new Error(`Invalid or duplicate PGS window ${id}`);
      }
      if (x + width > pcs.videoWidth || y + height > pcs.videoHeight) {
        throw new Error(`PGS window ${id} exceeds video frame bounds`);
      }
      nextWindows.set(id, { id, x, y, width, height });
    }
    this.windows = nextWindows;
  }

  private parsePds(payload: Uint8Array): void {
    if (payload.length < 2 || (payload.length - 2) % 5 !== 0) {
      throw new Error('Invalid PGS PDS segment length');
    }
    const paletteId = payload[0];
    const pcs = this.pendingPcs!;
    let state = this.palettes.get(paletteId);
    if (!state) {
      state = { rgba: createEmptyPgsPalette(), shared: false };
      this.palettes.set(paletteId, state);
    } else if (state.shared) {
      state = { rgba: new Uint8ClampedArray(state.rgba), shared: false };
      this.palettes.set(paletteId, state);
    }
    applyPgsPaletteEntries(state.rgba, payload, pcs.videoHeight, 2);
  }

  private parseOds(payload: Uint8Array): void {
    if (payload.length < 4) {
      throw new Error('Truncated PGS ODS segment');
    }
    const objectId = readUint16BE(payload, 0);
    const version = payload[2];
    const flags = payload[3];
    if ((flags & 0x3f) !== 0) {
      throw new Error('Invalid PGS ODS sequence flags');
    }
    const isFirst = (flags & PGS_ODS_FIRST_IN_SEQUENCE) !== 0;
    const isLast = (flags & PGS_ODS_LAST_IN_SEQUENCE) !== 0;

    let assembly: PendingObjectAssembly;
    let fragmentOffset: number;

    if (isFirst) {
      if (payload.length < 11) {
        throw new Error('Truncated initial PGS ODS fragment');
      }
      if (this.pendingObjects.has(objectId)) {
        throw new Error(`Unfinished PGS object ${objectId} replaced before completion`);
      }
      const dataLength = readUint24BE(payload, 4);
      const width = readUint16BE(payload, 7);
      const height = readUint16BE(payload, 9);
      validatePgsDimensions(width, height);

      if (dataLength < 4) {
        throw new Error(`Invalid PGS ODS data length ${dataLength}`);
      }
      const expectedRleBytes = dataLength - 4;
      this.assertPayloadBudget(expectedRleBytes);

      assembly = {
        id: objectId,
        version,
        width,
        height,
        expectedBytes: expectedRleBytes,
        buffer: new Uint8Array(expectedRleBytes),
        writtenBytes: 0,
      };
      this.pendingObjects.set(objectId, assembly);
      this.inflightPayloadBytes += expectedRleBytes;
      fragmentOffset = 11;
    } else {
      const existing = this.pendingObjects.get(objectId);
      if (!existing || existing.version !== version) {
        throw new Error(`Unexpected PGS ODS continuation for object ${objectId}`);
      }
      assembly = existing;
      fragmentOffset = 4;
    }

    const fragment = payload.subarray(fragmentOffset);
    if (assembly.writtenBytes + fragment.length > assembly.expectedBytes) {
      throw new Error(`PGS ODS fragment exceeds declared length for object ${objectId}`);
    }
    assembly.buffer.set(fragment, assembly.writtenBytes);
    assembly.writtenBytes += fragment.length;

    if (isLast) {
      if (assembly.writtenBytes !== assembly.expectedBytes) {
        throw new Error(`Final PGS ODS fragment incomplete for object ${objectId}`);
      }
      this.pendingObjects.delete(objectId);
      this.inflightPayloadBytes -= assembly.expectedBytes;
      const previous = this.objects.get(objectId);
      if (previous !== undefined && !this.retainedObjects.has(previous)) {
        this.epochUnretainedObjectBytes -= previous.rle.byteLength;
      }
      const completed: PgsObjectData = {
        id: assembly.id,
        version: assembly.version,
        width: assembly.width,
        height: assembly.height,
        rle: assembly.buffer,
      };
      this.objects.set(objectId, completed);
      this.epochUnretainedObjectBytes += completed.rle.byteLength;
    } else if (assembly.writtenBytes === assembly.expectedBytes) {
      throw new Error(`Complete PGS ODS object ${objectId} missing last-in-sequence flag`);
    }
  }

  private finishDisplaySet(payload: Uint8Array): PgsDisplaySet | null {
    if (payload.length !== 0) {
      throw new Error('PGS END segment must have zero payload bytes');
    }
    if (this.pendingObjects.size > 0) {
      throw new Error('PGS display set ended with incomplete ODS sequence');
    }

    const pcs = this.pendingPcs!;
    this.pendingPcs = null;

    // Close any previously open display set at this PCS's timestamp.
    if (this.openDisplaySet !== null) {
      this.openDisplaySet.endTimeSec = pcs.startTimeSec;
      if (this.openDisplaySet.endTimeSec <= this.openDisplaySet.startTimeSec) {
        // Zero-duration superseded display set at the exact same timestamp.
        this.displaySets.pop();
      }
      this.openDisplaySet = null;
    }

    // Empty PCS clears the screen and does not emit a visible display set.
    if (pcs.rawObjects.length === 0) {
      return null;
    }

    const paletteState = this.palettes.get(pcs.paletteId);
    if (!paletteState) {
      throw new Error(`PGS PCS references undefined palette ${pcs.paletteId}`);
    }

    const referencedObjects = new Map<number, PgsObjectData>();
    const referencedWindows = new Map<number, PgsWindow>();
    const compositionObjects: PgsCompositionObject[] = [];

    for (const raw of pcs.rawObjects) {
      const objectData = this.objects.get(raw.objectId);
      if (!objectData) {
        throw new Error(`PGS PCS references undefined object ${raw.objectId}`);
      }
      const window = this.windows.get(raw.windowId);
      const clippedRect = clipPgsObject(
        raw,
        objectData,
        window,
        pcs.videoWidth,
        pcs.videoHeight,
      );
      referencedObjects.set(raw.objectId, objectData);
      if (window !== undefined) {
        referencedWindows.set(window.id, window);
      }
      compositionObjects.push({
        objectId: raw.objectId,
        windowId: raw.windowId,
        x: raw.x,
        y: raw.y,
        forced: raw.forced,
        crop: raw.crop,
        clippedRect,
      });
    }

    // Account for newly retained palette snapshot against the 64 MiB cap
    // (objects are already accounted in epochUnretainedObjectBytes).
    const paletteBytes = this.retainedPalettes.has(paletteState.rgba)
      ? 0
      : PGS_PALETTE_RGBA_BYTES;
    this.assertPayloadBudget(paletteBytes);

    if (paletteBytes > 0) {
      this.retainedPalettes.add(paletteState.rgba);
      this.retainedPayloadBytes += paletteBytes;
    }
    paletteState.shared = true;

    for (const obj of referencedObjects.values()) {
      if (!this.retainedObjects.has(obj)) {
        this.retainedObjects.add(obj);
        this.retainedPayloadBytes += obj.rle.byteLength;
        this.epochUnretainedObjectBytes -= obj.rle.byteLength;
      }
    }

    const displaySet: PgsDisplaySet = {
      startTimeSec: pcs.startTimeSec,
      endTimeSec: Infinity,
      ptsTicks: pcs.ptsTicks,
      videoWidth: pcs.videoWidth,
      videoHeight: pcs.videoHeight,
      compositionNumber: pcs.compositionNumber,
      compositionState: pcs.compositionState,
      paletteId: pcs.paletteId,
      palette: paletteState.rgba,
      windows: referencedWindows,
      objects: referencedObjects,
      compositionObjects,
    };

    this.displaySets.push(displaySet);
    this.openDisplaySet = displaySet;
    return displaySet;
  }
}

/**
 * Parses a complete .sup binary buffer into a PgsIndex.
 */
export function parsePgsSup(
  data: Uint8Array,
  options?: PgsParserOptions,
): PgsIndex {
  const parser = new PgsStreamParser(options);
  parser.push(data);
  return parser.finish();
}
