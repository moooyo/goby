// HDMV PGS (.sup) segment constants and immutable data structures.

export const PGS_MAGIC_0 = 0x50; // 'P'
export const PGS_MAGIC_1 = 0x47; // 'G'
export const PGS_HEADER_SIZE = 13;

export const PGS_SEGMENT_PDS = 0x14; // Palette Definition Segment
export const PGS_SEGMENT_ODS = 0x15; // Object Definition Segment
export const PGS_SEGMENT_PCS = 0x16; // Presentation Composition Segment
export const PGS_SEGMENT_WDS = 0x17; // Window Definition Segment
export const PGS_SEGMENT_END = 0x80; // End of Display Set Segment

export const PGS_STATE_NORMAL = 0x00;
export const PGS_STATE_ACQUISITION_POINT = 0x40;
export const PGS_STATE_EPOCH_START = 0x80;

export const PGS_ODS_LAST_IN_SEQUENCE = 0x40;
export const PGS_ODS_FIRST_IN_SEQUENCE = 0x80;

export const PGS_TICKS_PER_SECOND = 90_000;
export const PGS_PTS_WRAP_MODULUS = 0x1_0000_0000; // 2^32
export const PGS_PTS_WRAP_THRESHOLD = 0x8000_0000; // 2^31

export const PGS_MAX_WIDTH = 3840;
export const PGS_MAX_HEIGHT = 2160;
export const PGS_MAX_PIXELS = PGS_MAX_WIDTH * PGS_MAX_HEIGHT; // 8,294,400 pixels
export const PGS_MAX_PAYLOAD_BYTES = 64 * 1024 * 1024; // 64 MiB compact RLE + palette cap

export const PGS_PALETTE_ENTRIES = 256;
export const PGS_PALETTE_RGBA_BYTES = PGS_PALETTE_ENTRIES * 4;

export interface PgsWindow {
  readonly id: number;
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export interface PgsCropRect {
  readonly x: number;
  readonly y: number;
  readonly width: number;
  readonly height: number;
}

export interface PgsClippedRect {
  readonly srcX: number;
  readonly srcY: number;
  readonly destX: number;
  readonly destY: number;
  readonly width: number;
  readonly height: number;
}

export interface PgsCompositionObject {
  readonly objectId: number;
  readonly windowId: number;
  readonly x: number;
  readonly y: number;
  readonly forced: boolean;
  readonly crop: PgsCropRect | null;
  readonly clippedRect: PgsClippedRect | null;
}

export interface PgsObjectData {
  readonly id: number;
  readonly version: number;
  readonly width: number;
  readonly height: number;
  /** Compact HDMV RLE payload retained without eager RGBA expansion. */
  readonly rle: Uint8Array;
}

export interface PgsDisplaySet {
  readonly startTimeSec: number;
  /** Exclusive end timestamp in seconds, or Infinity if unclosed at EOF. */
  endTimeSec: number;
  readonly ptsTicks: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
  readonly compositionNumber: number;
  readonly compositionState: number;
  readonly paletteId: number;
  /** Immutable 256-entry RGBA palette snapshot (1024 bytes). */
  readonly palette: Uint8ClampedArray;
  readonly windows: ReadonlyMap<number, PgsWindow>;
  readonly objects: ReadonlyMap<number, PgsObjectData>;
  readonly compositionObjects: readonly PgsCompositionObject[];
}

export interface PgsIndex {
  readonly displaySets: readonly PgsDisplaySet[];
  readonly totalPayloadBytes: number;
  readonly videoWidth: number;
  readonly videoHeight: number;
}

export interface PgsParserOptions {
  /** Maximum retained RLE/palette payload bytes before throwing (default 64 MiB). */
  readonly maxPayloadBytes?: number;
}
