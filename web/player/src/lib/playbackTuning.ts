import type { HlsConfig } from 'hls.js';

export interface ProgressiveTransmuxerLike {
  push: (
    data: ArrayBuffer,
    initSegmentData: Uint8Array | undefined,
    audioCodec: string | undefined,
    videoCodec: string | undefined,
    frag: unknown,
    part: unknown,
    duration: number,
    accurateTimeOffset: boolean,
    chunkMeta: { id?: number; part?: number } | undefined,
    defaultInitPTS: unknown,
  ) => unknown;
}

type StreamControllerLikeInstance = {
  transmuxer?: ProgressiveTransmuxerLike | null;
  _handleFragmentLoadProgress(data: any): void;
};

type StreamControllerCtor = new (...args: any[]) => StreamControllerLikeInstance;

/**
 * Patches an hls.js TransmuxerInterface instance so progressive continuation
 * chunks (chunkMeta.id > 1) of a standard VOD parent segment (!part) pass
 * accurateTimeOffset = false.
 *
 * Why: hls.js StreamController._handleFragmentLoadProgress passes frag.start
 * together with accurateTimeOffset = true on every progressive chunk. Once a
 * multi-moof 4s CMAF segment streams past frag.start + 1s, PassThroughRemuxer's
 * isInvalidInitPts() misclassifies advancing moof tfdt values as an invalid
 * initPTS and drags SourceBuffer.timestampOffset backward by -1s per second.
 * Keeping accurateTimeOffset = true on chunk 1 anchors initPTS cleanly on cold
 * start and every seek, while clearing it on chunks 2..N lets Chromium decode
 * and paint Goby's 250ms first IDR moof+mdat chunk immediately with zero drift.
 */
export function patchTransmuxerForProgressiveVod(
  transmuxer: ProgressiveTransmuxerLike | null | undefined,
): void {
  if (!transmuxer || typeof transmuxer.push !== 'function') {
    return;
  }
  const tagged = transmuxer as ProgressiveTransmuxerLike & {
    __gobyProgressiveVodPatched?: boolean;
  };
  if (tagged.__gobyProgressiveVodPatched) {
    return;
  }
  tagged.__gobyProgressiveVodPatched = true;

  const origPush = transmuxer.push.bind(transmuxer);
  transmuxer.push = (
    data,
    initSegmentData,
    audioCodec,
    videoCodec,
    frag,
    part,
    duration,
    accurateTimeOffset,
    chunkMeta,
    defaultInitPTS,
  ) => {
    const isVodProgressiveContinuation =
      !part && typeof chunkMeta?.id === 'number' && chunkMeta.id > 1;
    return origPush(
      data,
      initSegmentData,
      audioCodec,
      videoCodec,
      frag,
      part,
      duration,
      isVodProgressiveContinuation ? false : accurateTimeOffset,
      chunkMeta,
      defaultInitPTS,
    );
  };
}

/**
 * Wraps hls.js's StreamController constructor so every lazily created or reset
 * transmuxer receives patchTransmuxerForProgressiveVod() before chunk 2 arrives.
 */
export function createProgressiveVodStreamController<T extends StreamControllerCtor>(
  BaseStreamController: T,
): T {
  class ProgressiveVodStreamController extends BaseStreamController {
    constructor(...args: any[]) {
      super(...args);
    }

    _handleFragmentLoadProgress(data: any): void {
      patchTransmuxerForProgressiveVod(this.transmuxer);
      super._handleFragmentLoadProgress(data);
      patchTransmuxerForProgressiveVod(this.transmuxer);
    }
  }
  return ProgressiveVodStreamController as unknown as T;
}

/**
 * Builds the hls.js configuration tuned for Goby's Step 4 stateful Rust CMAF
 * engine (0.4ms warm init.mp4, 250ms first moof+mdat chunk, 4s deterministic
 * grid, and 24s backend lookahead).
 */
export function buildLowLatencyHlsConfig(
  startSec: number,
  baseStreamController?: HlsConfig['streamController'],
): Partial<HlsConfig> {
  const cfg: Partial<HlsConfig> = {
    autoStartLoad: true,
    // Stream progressive CMAF moof+mdat fragments via FetchLoader so Chromium
    // decodes and renders Goby's 250ms first IDR chunk without waiting for the
    // full 4s parent segment.
    progressive: true,
    // Keep LL-HLS part mode enabled for live/event playlists exposing #EXT-X-PART.
    lowLatencyMode: true,
    // Fetch the initial media segment concurrently with init.mp4.
    startFragPrefetch: true,
    // Align client forward buffer with Goby's 24s lookahead to avoid wasted transcode work.
    maxBufferLength: 20,
    maxMaxBufferLength: 32,
    backBufferLength: 45,
    startPosition: startSec > 0 ? startSec : -1,
  };
  if (baseStreamController) {
    cfg.streamController = createProgressiveVodStreamController(
      baseStreamController as unknown as StreamControllerCtor,
    ) as unknown as HlsConfig['streamController'];
  }
  return cfg;
}

/**
 * Pure state machine for timeline scrubbing:
 * - While a pointer drag is active, move() updates only the visual preview target
 *   (slider thumb + timestamp + BIF thumbnail) without triggering intermediate seeks.
 * - Releasing the pointer commits exactly one clean seek to the final target,
 *   hitting Goby's 0ms isolated-seek fast path.
 * - Non-pointer changes (keyboard arrows, assistive tech, automated fill) commit
 *   immediately for full accessibility parity.
 */
export class ScrubCommitTracker {
  private pointerActive = false;
  private pendingMs: number | null = null;

  beginPointerDrag(currentMs: number): void {
    this.pointerActive = true;
    this.pendingMs = Math.max(0, currentMs);
  }

  /**
   * Handles a slider value change. Returns the target ms to commit immediately
   * for non-pointer interactions, or null when deferring until pointer release.
   */
  handleChange(nextMs: number): number | null {
    const safeMs = Math.max(0, nextMs);
    if (this.pointerActive) {
      this.pendingMs = safeMs;
      return null;
    }
    return safeMs;
  }

  /**
   * Ends an active pointer drag and returns the single target ms to seek to,
   * or null if no drag was active.
   */
  commitPointerDrag(): number | null {
    if (!this.pointerActive) {
      return null;
    }
    this.pointerActive = false;
    const target = this.pendingMs;
    this.pendingMs = null;
    return target;
  }

  isDragging(): boolean {
    return this.pointerActive;
  }

  reset(): void {
    this.pointerActive = false;
    this.pendingMs = null;
  }
}
