// Pure TypeScript Roku BIF v0 trickplay archive parser
// matching internal/kernel/bif/bif.go.

export const BIF_MAGIC = new Uint8Array([0x89, 0x42, 0x49, 0x46, 0x0d, 0x0a, 0x1a, 0x0a]);
export const BIF_HEADER_SIZE = 64;
export const BIF_INDEX_ENTRY_SIZE = 8;
export const BIF_SENTINEL_TIMESTAMP = 0xffffffff;
export const BIF_DEFAULT_INTERVAL_MS = 1000;
export const BIF_MAX_FRAMES = 100_000;

export interface BifFrame {
  readonly index: number;
  readonly timestamp: number;
  readonly timestampMs: number;
  readonly offset: number;
  readonly length: number;
  readonly data: Uint8Array;
}

export interface BifArchive {
  readonly version: number;
  readonly intervalMs: number;
  readonly frames: readonly BifFrame[];
}

export interface ChapterMarkerLike {
  readonly kind: string;
  readonly start_ms: number;
  readonly end_ms: number;
  readonly title?: string;
}

/**
 * Parse and validate a Roku BIF v0 binary archive.
 */
export function parseBif(input: ArrayBuffer | Uint8Array): BifArchive {
  const bytes = input instanceof Uint8Array ? input : new Uint8Array(input);
  const totalLen = bytes.byteLength;
  if (totalLen < BIF_HEADER_SIZE + BIF_INDEX_ENTRY_SIZE) {
    throw new Error(`bif: truncated header (${totalLen} bytes)`);
  }

  for (let i = 0; i < BIF_MAGIC.length; i += 1) {
    if (bytes[i] !== BIF_MAGIC[i]) {
      throw new Error('bif: invalid magic header');
    }
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const version = view.getUint32(8, true);
  if (version !== 0) {
    throw new Error(`bif: unsupported format version ${version}`);
  }

  const frameCount = view.getUint32(12, true);
  if (frameCount > BIF_MAX_FRAMES) {
    throw new Error(`bif: ${frameCount} frames exceeds max ${BIF_MAX_FRAMES}`);
  }

  const rawInterval = view.getUint32(16, true);
  const intervalMs = rawInterval === 0 ? BIF_DEFAULT_INTERVAL_MS : rawInterval;

  const indexEnd = BIF_HEADER_SIZE + (frameCount + 1) * BIF_INDEX_ENTRY_SIZE;
  if (indexEnd > totalLen) {
    throw new Error(`bif: truncated index table (need ${indexEnd} bytes, have ${totalLen})`);
  }

  const sentinelPos = BIF_HEADER_SIZE + frameCount * BIF_INDEX_ENTRY_SIZE;
  const sentinelTs = view.getUint32(sentinelPos, true);
  const sentinelOffset = view.getUint32(sentinelPos + 4, true);
  if (sentinelTs !== BIF_SENTINEL_TIMESTAMP) {
    throw new Error(`bif: missing 0xFFFFFFFF index sentinel (got 0x${sentinelTs.toString(16)})`);
  }
  if (sentinelOffset < indexEnd || sentinelOffset > totalLen) {
    throw new Error(`bif: sentinel offset ${sentinelOffset} out of bounds [${indexEnd}, ${totalLen}]`);
  }

  const frames: BifFrame[] = new Array(frameCount);
  for (let i = 0; i < frameCount; i += 1) {
    const pos = BIF_HEADER_SIZE + i * BIF_INDEX_ENTRY_SIZE;
    const ts = view.getUint32(pos, true);
    const off = view.getUint32(pos + 4, true);
    const nextOff =
      i + 1 < frameCount
        ? view.getUint32(pos + BIF_INDEX_ENTRY_SIZE + 4, true)
        : sentinelOffset;

    if (off < indexEnd || off > nextOff || nextOff > totalLen) {
      throw new Error(`bif: frame ${i} offset range [${off}, ${nextOff}) out of bounds`);
    }

    frames[i] = {
      index: i,
      timestamp: ts,
      timestampMs: ts * intervalMs,
      offset: off,
      length: nextOff - off,
      data: bytes.subarray(off, nextOff),
    };
  }

  return {
    version,
    intervalMs,
    frames,
  };
}

/**
 * Find the thumbnail frame at or immediately before positionMs via binary search.
 */
export function findBifFrameAtMs(archive: BifArchive, positionMs: number): BifFrame | null {
  const { frames } = archive;
  if (frames.length === 0) return null;
  if (!Number.isFinite(positionMs) || positionMs <= frames[0]!.timestampMs) {
    return frames[0]!;
  }

  let lo = 0;
  let hi = frames.length - 1;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (frames[mid]!.timestampMs <= positionMs) {
      lo = mid;
    } else {
      hi = mid - 1;
    }
  }
  return frames[lo] ?? null;
}

export const BIF_DEFAULT_MAX_CACHED_URLS = 96;

/**
 * Lazily materializes and caches JPEG object URLs for BIF frames with bounded
 * LRU eviction (revoking evicted URLs immediately) and revokes all on dispose.
 */
export class BifThumbnailCache {
  private readonly archive: BifArchive;
  private readonly maxCachedUrls: number;
  private readonly urls = new Map<number, string>();

  constructor(archive: BifArchive, maxCachedUrls = BIF_DEFAULT_MAX_CACHED_URLS) {
    this.archive = archive;
    this.maxCachedUrls = Math.max(1, Math.floor(maxCachedUrls));
  }

  get frameCount(): number {
    return this.archive.frames.length;
  }

  get cachedUrlCount(): number {
    return this.urls.size;
  }

  getUrlAtMs(positionMs: number): string | null {
    const frame = findBifFrameAtMs(this.archive, positionMs);
    if (!frame || frame.length === 0) return null;
    const cached = this.urls.get(frame.index);
    if (cached) {
      // Refresh LRU recency order.
      this.urls.delete(frame.index);
      this.urls.set(frame.index, cached);
      return cached;
    }

    while (this.urls.size >= this.maxCachedUrls) {
      const oldestKey = this.urls.keys().next().value;
      if (oldestKey === undefined) break;
      const oldestUrl = this.urls.get(oldestKey);
      this.urls.delete(oldestKey);
      if (oldestUrl) {
        URL.revokeObjectURL(oldestUrl);
      }
    }

    const blobPart: BlobPart =
      frame.data.buffer instanceof ArrayBuffer
        ? (frame.data as Uint8Array<ArrayBuffer>)
        : new Uint8Array(frame.data);
    const url = URL.createObjectURL(new Blob([blobPart], { type: 'image/jpeg' }));
    this.urls.set(frame.index, url);
    return url;
  }

  dispose(): void {
    for (const url of this.urls.values()) {
      URL.revokeObjectURL(url);
    }
    this.urls.clear();
  }
}

/**
 * Extract sorted chapter markers from a playback session's marker list.
 */
export function extractChapterMarkers<T extends ChapterMarkerLike>(
  markers: readonly T[] | undefined,
): T[] {
  if (!markers || markers.length === 0) return [];
  return markers
    .filter((m) => m.kind === 'chapter' && Number.isFinite(m.start_ms) && m.start_ms >= 0)
    .slice()
    .sort((a, b) => a.start_ms - b.start_ms);
}

/**
 * Find the chapter active at positionMs (the last chapter whose start_ms <= positionMs).
 */
export function findActiveChapter<T extends ChapterMarkerLike>(
  chapters: readonly T[],
  positionMs: number,
): T | null {
  if (chapters.length === 0) return null;
  let active: T | null = null;
  for (const ch of chapters) {
    if (ch.start_ms <= positionMs) {
      active = ch;
    } else {
      break;
    }
  }
  return active;
}
