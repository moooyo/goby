import type {
  NativeStreamAudioTrackDTO,
  NativeStreamManifestDTO,
  NativeStreamTrackDTO,
  NativeStreamVideoVariantDTO,
} from '../../../../shared/nativeSdk.ts';
import {
  loadPersistedAbrBandwidthBps,
  savePersistedAbrBandwidthBps,
  ThroughputAbrController,
} from './abr.ts';
import { CmafFrameError, CmafFragmentFramer } from './cmafFramer.ts';
import {
  acquireSharedWasmAudioDecoder,
  releaseSharedWasmAudioDecoder,
  type WasmAudioDecoder,
  WasmAudioWorkerClient,
} from './wasmAudioClient.ts';

interface ManagedMediaSourceCtor {
  new (): ManagedMediaSourceInstance;
  isTypeSupported(mimeType: string): boolean;
}

interface ManagedMediaSourceInstance extends MediaSource {
  readonly streaming?: boolean;
}

declare global {
  interface Window {
    ManagedMediaSource?: ManagedMediaSourceCtor;
  }
}

export interface DetectedMseEngine {
  kind: 'managed' | 'standard';
  ctor: typeof MediaSource | ManagedMediaSourceCtor;
}

export interface NativeFallbackDetail {
  readonly httpStatus?: number;
}

export interface NativeMediaFramePlayerOptions {
  video: HTMLVideoElement;
  manifest: NativeStreamManifestDTO;
  resolveUrl: (rawPath: string) => string;
  startSec?: number;
  initialAudioTrackIdx?: number;
  onReady?: () => void;
  onVideoVariantChanged?: (variant: NativeStreamVideoVariantDTO, index: number) => void;
  onAudioTrackChanged?: (track: NativeStreamAudioTrackDTO) => void;
  onFallback?: (reason: string, detail?: NativeFallbackDetail) => void;
  onError?: (message: string, detail?: NativeFallbackDetail) => void;
  wasmAudioDecoder?: WasmAudioDecoder;
  /** Optional debounce window (ms) for coalescing rapid consecutive unbuffered seeks. */
  rapidSeekDebounceMs?: number;
}

function trackMimeType(kind: 'video' | 'audio', codec: string): string {
  return `${kind}/mp4; codecs="${codec}"`;
}

/**
 * Checks whether the current browser can play every primary track in the
 * native_stream manifest via Safari ManagedMediaSource (iOS 17.1+ / Safari 17+)
 * or standard MediaSource Extensions. Returns null when HLS fallback should run.
 */
export function detectNativeMseEngine(manifest: NativeStreamManifestDTO | undefined): DetectedMseEngine | null {
  if (!manifest || (!manifest.video && !manifest.audio)) {
    return null;
  }
  if (typeof window === 'undefined') {
    return null;
  }

  const candidates: DetectedMseEngine[] = [];
  if (typeof window.ManagedMediaSource === 'function') {
    candidates.push({ kind: 'managed', ctor: window.ManagedMediaSource });
  }
  if (typeof window.MediaSource === 'function') {
    candidates.push({ kind: 'standard', ctor: window.MediaSource });
  }

  for (const candidate of candidates) {
    const videoOk =
      !manifest.video || candidate.ctor.isTypeSupported(trackMimeType('video', manifest.video.codec));
    const audioOk =
      !manifest.audio || candidate.ctor.isTypeSupported(trackMimeType('audio', manifest.audio.codec));
    if (videoOk && audioOk) {
      return candidate;
    }
  }
  return null;
}

type SourceBufferOp =
  | { kind: 'abort' }
  | { kind: 'remove'; start: number; end: number }
  | { kind: 'changeType'; mimeType: string }
  | { kind: 'append'; data: Uint8Array; isInit?: boolean };

interface TrackPipeline {
  kind: 'video' | 'audio';
  track: NativeStreamTrackDTO;
  mimeType: string;
  sourceBuffer: SourceBuffer;
  ops: SourceBufferOp[];
  epoch: number;
  eosReceived: boolean;
  abortController: AbortController | null;
  streamingPromise: Promise<void> | null;
  initSent: boolean;
  initAppended: boolean;
  pendingRewindSec: number | null;
  quotaRetries: number;
  quotaRetryTimer: ReturnType<typeof setTimeout> | null;
  pausedForForwardBuffer: boolean;
  backpressureWake: Array<() => void>;
}

interface PrefetchedFetch {
  readonly controller: AbortController;
  readonly promise: Promise<Response>;
}

function isQuotaExceededError(err: unknown): boolean {
  if (typeof DOMException !== 'undefined' && err instanceof DOMException) {
    return err.name === 'QuotaExceededError';
  }
  return typeof err === 'object' && err !== null && (err as { name?: unknown }).name === 'QuotaExceededError';
}

function isNonRetryableHttpStatus(status: number): boolean {
  return (
    status === 400 ||
    status === 401 ||
    status === 403 ||
    status === 404 ||
    status === 410 ||
    status === 422
  );
}

function parseNonNegativeHeaderInt(raw: string | null | undefined): number | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 0) return null;
  return n;
}

class RetryableSegmentError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'RetryableSegmentError';
  }
}

/**
 * Lightweight native MSE / Safari ManagedMediaSource player driven directly by
 * Goby's 32-byte mediaframe.v1 progressive CMAF HTTP stream.
 *
 * Uses 4s grid-segmented progressive pull (`max_segs=1`, `skip_init=1`) so
 * pausing or filling the forward buffer holds zero open HTTP connections or
 * server transcode slots, while preserving sub-100ms progressive part flushing.
 *
 * Supports independent per-track epochs for zero-renegotiation video quality
 * hot-switching (manual + FlagCached-aware EWMA ABR), seamless multi-audio
 * hot-switching, per-segment network retry, and automatic buffer-hole jumping.
 */
export class NativeMediaFramePlayer {
  private static readonly MAX_QUOTA_RETRIES = 6;
  private static readonly QUOTA_RETRY_DELAY_MS = 250;
  private static readonly MAX_SEGMENT_RETRIES = 3;
  private static readonly SEGMENT_RETRY_BACKOFF_MS: readonly number[] = [250, 750, 1500];
  private static readonly MAX_GAP_JUMP_SEC = 1.5;
  private static readonly GAP_JUMP_NUDGE_SEC = 0.01;
  private static readonly GAP_JUMP_COOLDOWN_MS = 500;
  private static readonly RAPID_SEEK_BURST_WINDOW_MS = 180;
  private static readonly DEFAULT_RAPID_SEEK_DEBOUNCE_MS = 90;
  private static readonly ONLINE_WAIT_TIMEOUT_MS = 30_000;

  private readonly video: HTMLVideoElement;
  private readonly manifest: NativeStreamManifestDTO;
  private readonly resolveUrl: (rawPath: string) => string;
  private readonly startSec: number;
  private readonly rapidSeekDebounceMs: number;
  private readonly onReady?: () => void;
  private readonly onVideoVariantChanged?: (variant: NativeStreamVideoVariantDTO, index: number) => void;
  private readonly onAudioTrackChanged?: (track: NativeStreamAudioTrackDTO) => void;
  private readonly onFallback?: (reason: string, detail?: NativeFallbackDetail) => void;
  private readonly onError?: (message: string, detail?: NativeFallbackDetail) => void;
  private wasmAudio: WasmAudioDecoder | null = null;
  private readonly usesPooledWasmAudio: boolean;
  private readonly engine: DetectedMseEngine;

  private readonly videoVariants: NativeStreamVideoVariantDTO[];
  private readonly audioTracks: NativeStreamAudioTrackDTO[];
  private readonly initialAudioTrack: NativeStreamTrackDTO | undefined;
  private readonly abr = new ThroughputAbrController();
  private readonly initCache = new Map<string, Uint8Array>();
  private readonly prefetchedInit = new Map<string, PrefetchedFetch>();
  private readonly prefetchedSeg = new Map<string, PrefetchedFetch>();

  private mediaSource: ManagedMediaSourceInstance | MediaSource | null = null;
  private objectUrl: string | null = null;
  private tracks: TrackPipeline[] = [];
  private activeVideoVariantIdx = 0;
  private activeAudioTrackIdx = -1;
  private autoQuality = true;
  private destroyed = false;
  private hasPlayedFrame = false;
  private pendingInitialSeekSec: number | null = null;
  private lastGapJumpTarget: number | null = null;
  private lastGapJumpAtMs = -Infinity;
  private stallPendingGapCheck = false;
  private mmsStreamingAllowed = true;
  private lastUnbufferedSeekAtMs = -Infinity;
  private seekDebounceTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingDebouncedSeekSec: number | null = null;

  // Tighter buffer bounds for ManagedMediaSource (iOS Safari memory budget).
  // bufferAheadSec shrinks dynamically under QuotaExceededError pressure.
  private readonly evictBehindSec: number;
  private bufferAheadSec: number;
  private resumeBufferAheadSec: number;

  constructor(opts: NativeMediaFramePlayerOptions, engine: DetectedMseEngine) {
    this.video = opts.video;
    this.manifest = opts.manifest;
    this.resolveUrl = opts.resolveUrl;
    this.startSec = Math.max(0, opts.startSec ?? 0);
    this.rapidSeekDebounceMs = Math.max(
      0,
      opts.rapidSeekDebounceMs ?? NativeMediaFramePlayer.DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
    );
    this.onReady = opts.onReady;
    this.onVideoVariantChanged = opts.onVideoVariantChanged;
    this.onAudioTrackChanged = opts.onAudioTrackChanged;
    this.onFallback = opts.onFallback;
    this.onError = opts.onError;
    this.wasmAudio = opts.wasmAudioDecoder ?? null;
    this.usesPooledWasmAudio = !opts.wasmAudioDecoder;
    this.engine = engine;

    this.videoVariants = (opts.manifest.video_variants ?? []).filter((v) =>
      engine.ctor.isTypeSupported(trackMimeType('video', v.codec)),
    );
    this.audioTracks = (opts.manifest.audio_tracks ?? []).filter((a) =>
      engine.ctor.isTypeSupported(trackMimeType('audio', a.codec)),
    );
    const requestedAudio =
      opts.initialAudioTrackIdx !== undefined
        ? this.audioTracks.find((a) => a.index === opts.initialAudioTrackIdx)
        : undefined;
    const defaultAudio =
      requestedAudio ?? this.audioTracks.find((a) => a.is_default) ?? this.audioTracks[0];
    this.activeAudioTrackIdx = defaultAudio ? defaultAudio.index : -1;
    this.initialAudioTrack = requestedAudio
      ? {
          codec: requestedAudio.codec,
          init_url: requestedAudio.init_url,
          segment_url_template: requestedAudio.segment_url_template,
          seek_url_template: requestedAudio.seek_url_template,
          wasm_raw: requestedAudio.wasm_raw,
          channels: requestedAudio.channels,
        }
      : opts.manifest.audio;

    if (engine.kind === 'managed') {
      this.evictBehindSec = 15;
      this.bufferAheadSec = 24;
      this.resumeBufferAheadSec = 12;
    } else {
      this.evictBehindSec = 30;
      this.bufferAheadSec = 45;
      this.resumeBufferAheadSec = 20;
    }

    // Seed ABR with decayed cross-episode EWMA when running in a browser session.
    if (typeof sessionStorage !== 'undefined') {
      const persistedBps = loadPersistedAbrBandwidthBps();
      if (persistedBps > 0) {
        this.abr.seedBandwidthBps(persistedBps);
      }
    }
  }

  getVideoVariants(): readonly NativeStreamVideoVariantDTO[] {
    return this.videoVariants;
  }

  getAudioTracks(): readonly NativeStreamAudioTrackDTO[] {
    return this.audioTracks;
  }

  getActiveVideoVariantIndex(): number {
    return this.activeVideoVariantIdx;
  }

  getActiveAudioTrackIndex(): number {
    return this.activeAudioTrackIdx;
  }

  /**
   * Switches video quality in-place without tearing down the session or
   * interrupting audio playback. Pass 'auto' to re-enable EWMA ABR, or a
   * variant ID / numeric index from `getVideoVariants()`.
   * Returns true if handled via hot-switch, false if caller should renegotiate.
   */
  selectVideoVariant(target: string | number): boolean {
    if (this.destroyed) return false;
    if (target === 'auto') {
      this.autoQuality = true;
      return true;
    }

    const idx =
      typeof target === 'number'
        ? target
        : this.videoVariants.findIndex((v) => v.id === target);
    if (idx < 0 || idx >= this.videoVariants.length) {
      return false;
    }
    this.autoQuality = false;
    return this.applyVideoVariantIndex(idx);
  }

  /**
   * Hot-switches the active audio track in-place without interrupting video
   * playback or renegotiating the session. Returns false if the track is not
   * in the hot-switchable manifest (caller should fall back to renegotiation).
   */
  selectAudioTrack(trackIndex: number): boolean {
    if (this.destroyed) return false;
    const target = this.audioTracks.find((a) => a.index === trackIndex);
    if (!target) {
      return false;
    }
    const audioPipeline = this.tracks.find((t) => t.kind === 'audio');
    if (!audioPipeline) {
      return false;
    }
    if (this.activeAudioTrackIdx === target.index) {
      return true;
    }

    const nextMime = trackMimeType('audio', target.codec);
    if (nextMime !== audioPipeline.mimeType && typeof audioPipeline.sourceBuffer.changeType !== 'function') {
      return false;
    }

    this.activeAudioTrackIdx = target.index;
    const nowSec = Math.max(0, this.video.currentTime);
    this.restartSingleTrack(
      audioPipeline,
      {
        codec: target.codec,
        init_url: target.init_url,
        segment_url_template: target.segment_url_template,
        seek_url_template: target.seek_url_template,
        wasm_raw: target.wasm_raw,
        channels: target.channels,
      },
      nextMime,
      Math.round(nowSec * 1000),
      Math.max(0, nowSec - 0.1),
    );
    this.onAudioTrackChanged?.(target);
    return true;
  }

  attach(): void {
    const ms = new this.engine.ctor();
    this.mediaSource = ms;

    ms.addEventListener('sourceopen', this.handleSourceOpen, { once: true });
    if (this.engine.kind === 'managed') {
      ms.addEventListener('startstreaming', this.handleStartStreaming);
      ms.addEventListener('endstreaming', this.handleEndStreaming);
      this.mmsStreamingAllowed = (ms as ManagedMediaSourceInstance).streaming !== false;
      // Required by Apple ManagedMediaSource spec before attaching srcObject.
      this.video.disableRemotePlayback = true;
      this.video.srcObject = ms as unknown as MediaProvider;
    } else {
      this.objectUrl = URL.createObjectURL(ms);
      this.video.src = this.objectUrl;
    }

    this.video.addEventListener('seeking', this.handleVideoSeeking);
    this.video.addEventListener('timeupdate', this.handleVideoTimeUpdate);
    this.video.addEventListener('playing', this.handleVideoPlaying);
    this.video.addEventListener('waiting', this.handleVideoStall);
    this.video.addEventListener('stalled', this.handleVideoStall);

    // Overlap initial init.mp4 + first segment fetches and WASM audio compilation
    // with MediaSource sourceopen so TTFF does not pay a sequential RTT waterfall.
    this.prefetchInitialTracks();
  }

  private computeInitialPullPosition(
    track: NativeStreamTrackDTO,
    fromMs: number,
  ): { segIdx: number; pendingSeekMs: number | null; knownTotalSegs: number } {
    const gridMs = this.manifest.grid_duration_ms > 0 ? this.manifest.grid_duration_ms : 4000;
    const durationMs = this.manifest.duration_ms > 0 ? this.manifest.duration_ms : 0;
    const defaultTotalSegs =
      durationMs > 0 ? Math.max(1, Math.ceil(durationMs / gridMs)) : Number.POSITIVE_INFINITY;
    const hasVariableGopSeek = Boolean(track.seek_url_template);
    const knownTotalSegs = hasVariableGopSeek ? Number.POSITIVE_INFINITY : defaultTotalSegs;
    let segIdx = Math.max(0, Math.floor(fromMs / gridMs));
    if (!hasVariableGopSeek && Number.isFinite(knownTotalSegs) && segIdx >= knownTotalSegs) {
      segIdx = knownTotalSegs - 1;
    }
    const pendingSeekMs = fromMs > 0 && hasVariableGopSeek ? Math.floor(fromMs) : null;
    return { segIdx, pendingSeekMs, knownTotalSegs };
  }

  private startPrefetch(cache: Map<string, PrefetchedFetch>, url: string): void {
    if (cache.has(url)) return;
    const controller = new AbortController();
    const promise = fetch(url, { signal: controller.signal, credentials: 'omit' });
    // Prevent unhandled rejection if destroyed or aborted before consumption.
    promise.catch(() => undefined);
    cache.set(url, { controller, promise });
  }

  private prefetchInitialTracks(): void {
    const startMs = Math.round(this.startSec * 1000);
    const initialTracks: NativeStreamTrackDTO[] = [];
    if (this.manifest.video) initialTracks.push(this.manifest.video);
    if (this.initialAudioTrack) initialTracks.push(this.initialAudioTrack);

    for (const track of initialTracks) {
      if (track.wasm_raw) {
        this.getWasmAudioDecoder().prewarm?.();
      } else if (track.init_url) {
        try {
          const initUrl = this.resolveUrl(track.init_url);
          if (!this.initCache.has(initUrl)) {
            this.startPrefetch(this.prefetchedInit, initUrl);
          }
        } catch {
          // Defer invalid URL error handling to pumpTrack after sourceopen.
        }
      }

      try {
        const { segIdx, pendingSeekMs } = this.computeInitialPullPosition(track, startMs);
        const segUrl = this.buildSegmentUrl(track, segIdx, pendingSeekMs);
        this.startPrefetch(this.prefetchedSeg, segUrl);
      } catch {
        // Defer invalid URL error handling to pumpTrack after sourceopen.
      }
    }
  }

  private abortAllPrefetches(): void {
    for (const entry of this.prefetchedInit.values()) {
      entry.controller.abort();
    }
    this.prefetchedInit.clear();
    for (const entry of this.prefetchedSeg.values()) {
      entry.controller.abort();
    }
    this.prefetchedSeg.clear();
  }

  private fetchWithPrefetch(
    cache: Map<string, PrefetchedFetch>,
    url: string,
    signal: AbortSignal,
  ): Promise<Response> {
    const prefetched = cache.get(url);
    if (!prefetched) {
      return fetch(url, { signal, credentials: 'omit' });
    }
    cache.delete(url);
    if (signal.aborted) {
      prefetched.controller.abort();
      return Promise.reject(new DOMException('Aborted', 'AbortError'));
    }
    const forwardAbort = () => prefetched.controller.abort();
    signal.addEventListener('abort', forwardAbort, { once: true });
    return prefetched.promise.finally(() => {
      signal.removeEventListener('abort', forwardAbort);
    });
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.pendingInitialSeekSec = null;
    this.lastGapJumpTarget = null;
    this.stallPendingGapCheck = false;
    this.pendingDebouncedSeekSec = null;
    if (this.seekDebounceTimer !== null) {
      clearTimeout(this.seekDebounceTimer);
      this.seekDebounceTimer = null;
    }
    this.abortAllPrefetches();

    this.video.removeEventListener('seeking', this.handleVideoSeeking);
    this.video.removeEventListener('timeupdate', this.handleVideoTimeUpdate);
    this.video.removeEventListener('playing', this.handleVideoPlaying);
    this.video.removeEventListener('waiting', this.handleVideoStall);
    this.video.removeEventListener('stalled', this.handleVideoStall);

    this.wakeAllBackpressure();
    for (const tp of this.tracks) {
      tp.epoch += 1;
      tp.pendingRewindSec = null;
      if (tp.quotaRetryTimer !== null) {
        clearTimeout(tp.quotaRetryTimer);
        tp.quotaRetryTimer = null;
      }
      tp.abortController?.abort();
      tp.abortController = null;
      tp.ops.length = 0;
    }
    this.tracks = [];

    if (this.mediaSource) {
      this.mediaSource.removeEventListener('sourceopen', this.handleSourceOpen);
      if (this.engine.kind === 'managed') {
        this.mediaSource.removeEventListener('startstreaming', this.handleStartStreaming);
        this.mediaSource.removeEventListener('endstreaming', this.handleEndStreaming);
      }
      // Do NOT call mediaSource.endOfStream() during teardown: Chromium treats
      // endOfStream() before HAVE_METADATA as a fatal DEMUXER_ERROR_COULD_NOT_OPEN
      // on <video>, masking real fallback/renegotiation flows (e.g. 422 force_transcode).
      this.mediaSource = null;
    }

    if (this.engine.kind === 'managed') {
      this.video.srcObject = null;
      // Restore remote playback so AirPlay works if caller falls back to native Safari HLS.
      this.video.disableRemotePlayback = false;
    }
    if (this.objectUrl) {
      URL.revokeObjectURL(this.objectUrl);
      this.objectUrl = null;
    }
    if (this.wasmAudio) {
      if (this.usesPooledWasmAudio && this.wasmAudio instanceof WasmAudioWorkerClient) {
        releaseSharedWasmAudioDecoder(this.wasmAudio);
      } else if (this.usesPooledWasmAudio) {
        this.wasmAudio.destroy();
      } else {
        this.wasmAudio.reset();
      }
      this.wasmAudio = null;
    }
  }

  private getWasmAudioDecoder(): WasmAudioDecoder {
    if (!this.wasmAudio) {
      this.wasmAudio = acquireSharedWasmAudioDecoder();
    }
    return this.wasmAudio;
  }

  private applyVideoVariantIndex(idx: number, isAutoUpgrade = false): boolean {
    const variant = this.videoVariants[idx];
    const videoPipeline = this.tracks.find((t) => t.kind === 'video');
    if (!variant || !videoPipeline) return false;
    if (idx === this.activeVideoVariantIdx) return true;

    const nextMime = trackMimeType('video', variant.codec);
    if (nextMime !== videoPipeline.mimeType && typeof videoPipeline.sourceBuffer.changeType !== 'function') {
      return false;
    }

    this.activeVideoVariantIdx = idx;
    this.abr.markSwitched(performance.now());
    const nowSec = Math.max(0, this.video.currentTime);
    const aheadSec = this.bufferedAheadSec(videoPipeline);
    // On conservative ABR upgrades, preserve a 1.2s-3.5s buffered cushion and
    // transition cleanly at the upcoming boundary instead of flushing at +0.4s.
    const replaceFromSec = isAutoUpgrade
      ? nowSec + Math.min(3.5, Math.max(1.2, aheadSec - 0.5))
      : nowSec + 0.4;
    const pullFromSec = isAutoUpgrade ? replaceFromSec : nowSec;
    this.restartSingleTrack(
      videoPipeline,
      {
        codec: variant.codec,
        init_url: variant.init_url,
        segment_url_template: variant.segment_url_template,
        seek_url_template: variant.seek_url_template,
      },
      nextMime,
      Math.round(pullFromSec * 1000),
      replaceFromSec,
    );
    this.onVideoVariantChanged?.(variant, idx);
    return true;
  }

  private handleVideoPlaying = (): void => {
    this.hasPlayedFrame = true;
    this.pendingInitialSeekSec = null;
    this.stallPendingGapCheck = false;
    if (
      this.lastGapJumpTarget !== null &&
      Math.abs(this.video.currentTime - this.lastGapJumpTarget) > 0.25
    ) {
      this.lastGapJumpTarget = null;
    }
  };

  private handleVideoStall = (): void => {
    if (this.destroyed) return;
    this.stallPendingGapCheck = true;
    this.tryJumpBufferGap();
  };

  /**
   * Inspects SourceBuffer buffered ranges across all active tracks and nudges
   * `video.currentTime` across small gaps (<= 1.5s) such as non-zero MKV
   * initial PTS (e.g. 0.042s) or minor IDR seams so playback never deadlocks.
   */
  private tryJumpBufferGap(): boolean {
    if (this.destroyed || this.tracks.length === 0) return false;
    const nowMs = performance.now();
    if (nowMs - this.lastGapJumpAtMs < NativeMediaFramePlayer.GAP_JUMP_COOLDOWN_MS) {
      return false;
    }
    const nowSec = this.video.currentTime;

    type TrackRangeInfo = { inRange: boolean; start: number; end: number };
    const infos: TrackRangeInfo[] = [];
    let anyGap = false;
    let candidateStart = nowSec;

    for (const tp of this.tracks) {
      const info = this.inspectTrackBufferAt(tp, nowSec);
      if (!info) {
        // Track has no data covering or within MAX_GAP_JUMP_SEC ahead; wait for appends.
        return false;
      }
      infos.push(info);
      if (!info.inRange) {
        anyGap = true;
        if (info.start > candidateStart) {
          candidateStart = info.start;
        }
      }
    }

    if (!anyGap || candidateStart <= nowSec) {
      return false;
    }
    if (candidateStart - nowSec > NativeMediaFramePlayer.MAX_GAP_JUMP_SEC) {
      return false;
    }

    // Confirm candidateStart falls within a buffered range on EVERY track.
    let minEnd = Number.POSITIVE_INFINITY;
    for (const tp of this.tracks) {
      const br = tp.sourceBuffer.buffered;
      let coveredEnd: number | null = null;
      for (let i = 0; i < br.length; i += 1) {
        const rs = br.start(i);
        const re = br.end(i);
        if (rs <= candidateStart + 0.001 && re > candidateStart) {
          coveredEnd = re;
          break;
        }
      }
      if (coveredEnd === null) {
        return false;
      }
      if (coveredEnd < minEnd) {
        minEnd = coveredEnd;
      }
    }

    const span = minEnd - candidateStart;
    if (span <= 0) return false;
    const target =
      span > 0.02
        ? candidateStart + NativeMediaFramePlayer.GAP_JUMP_NUDGE_SEC
        : candidateStart + span * 0.5;
    if (target <= nowSec) return false;

    if (this.lastGapJumpTarget !== null && Math.abs(target - this.lastGapJumpTarget) < 0.02) {
      return false;
    }

    this.lastGapJumpTarget = target;
    this.lastGapJumpAtMs = nowMs;
    this.stallPendingGapCheck = false;
    try {
      this.video.currentTime = target;
      return true;
    } catch {
      return false;
    }
  }

  private inspectTrackBufferAt(
    tp: TrackPipeline,
    nowSec: number,
  ): { inRange: boolean; start: number; end: number } | null {
    const br = tp.sourceBuffer.buffered;
    for (let i = 0; i < br.length; i += 1) {
      const s = br.start(i);
      const e = br.end(i);
      if (nowSec >= s && nowSec < e - 0.02) {
        return { inRange: true, start: s, end: e };
      }
      if (nowSec >= s && nowSec <= e) {
        // Sitting right at the end of range i; check for a subsequent range within MAX_GAP_JUMP_SEC.
        if (i + 1 < br.length) {
          const ns = br.start(i + 1);
          const ne = br.end(i + 1);
          if (ns > nowSec && ns - nowSec <= NativeMediaFramePlayer.MAX_GAP_JUMP_SEC) {
            return { inRange: false, start: ns, end: ne };
          }
        }
        return { inRange: true, start: s, end: e };
      }
      if (s > nowSec) {
        if (s - nowSec <= NativeMediaFramePlayer.MAX_GAP_JUMP_SEC) {
          return { inRange: false, start: s, end: e };
        }
        return null;
      }
    }
    return null;
  }

  private handleStartStreaming = (): void => {
    this.mmsStreamingAllowed = true;
    this.wakeAllBackpressure();
  };

  private handleEndStreaming = (): void => {
    this.mmsStreamingAllowed = false;
  };

  private isMediaSourceWritable(): boolean {
    return (
      this.mediaSource !== null &&
      (this.mediaSource.readyState === 'open' || this.mediaSource.readyState === 'ended')
    );
  }

  private handleSourceOpen = (): void => {
    if (this.destroyed || !this.mediaSource) return;
    try {
      if (this.manifest.duration_ms > 0) {
        this.mediaSource.duration = this.manifest.duration_ms / 1000;
      }
      this.tracks = [];
      if (this.manifest.video) {
        this.tracks.push(this.createTrackPipeline('video', this.manifest.video));
      }
      if (this.initialAudioTrack) {
        this.tracks.push(this.createTrackPipeline('audio', this.initialAudioTrack));
      }
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to initialize SourceBuffers';
      this.failOrFallback(msg);
      return;
    }

    if (this.startSec > 0) {
      this.pendingInitialSeekSec = this.startSec;
      try {
        this.video.currentTime = this.startSec;
      } catch {
        this.pendingInitialSeekSec = null;
        // Ignore initial seek rejection before first frame.
      }
    }

    // Enable initial PTS/IDR gap check so non-zero start PTS (e.g. 42ms MKV)
    // nudges cleanly on first updateend even while paused.
    this.stallPendingGapCheck = true;

    const startMs = Math.round(this.startSec * 1000);
    for (const tp of this.tracks) {
      this.restartSingleTrack(tp, tp.track, tp.mimeType, startMs, null);
    }
    if (this.videoVariants[0]) {
      this.onVideoVariantChanged?.(this.videoVariants[0], 0);
    }
    this.onReady?.();
  };

  private createTrackPipeline(kind: 'video' | 'audio', track: NativeStreamTrackDTO): TrackPipeline {
    const mimeType = trackMimeType(kind, track.codec);
    const sb = this.mediaSource!.addSourceBuffer(mimeType);
    sb.mode = 'segments';
    const tp: TrackPipeline = {
      kind,
      track,
      mimeType,
      sourceBuffer: sb,
      ops: [],
      epoch: 0,
      eosReceived: false,
      abortController: null,
      streamingPromise: null,
      initSent: false,
      initAppended: false,
      pendingRewindSec: null,
      quotaRetries: 0,
      quotaRetryTimer: null,
      pausedForForwardBuffer: false,
      backpressureWake: [],
    };
    sb.addEventListener('updateend', () => {
      if (tp.pendingRewindSec !== null && !tp.sourceBuffer.updating) {
        const rewindSec = tp.pendingRewindSec;
        tp.pendingRewindSec = null;
        this.rewindTrackAfterForwardEviction(tp, rewindSec);
      }
      this.drainOps(tp);
      // Wake per-track backpressure as soon as ops drain below threshold so
      // paused pre-buffering never stalls waiting for timeupdate events.
      if (
        this.mmsStreamingAllowed &&
        !tp.pausedForForwardBuffer &&
        tp.ops.length < 4 &&
        this.bufferedAheadSec(tp) < this.bufferAheadSec
      ) {
        this.wakeTrackBackpressure(tp);
      }
      if (this.stallPendingGapCheck) {
        this.tryJumpBufferGap();
      }
      this.maybeEndOfStream();
    });
    sb.addEventListener('error', () => {
      this.failOrFallback(`SourceBuffer error on ${kind} track`);
    });
    return tp;
  }

  private handleVideoSeeking = (): void => {
    if (this.destroyed || this.tracks.length === 0) return;
    const targetSec = this.video.currentTime;
    if (
      this.pendingInitialSeekSec !== null &&
      Math.abs(targetSec - this.pendingInitialSeekSec) < 0.5
    ) {
      this.pendingInitialSeekSec = null;
      return;
    }
    this.pendingInitialSeekSec = null;
    if (
      this.lastGapJumpTarget !== null &&
      Math.abs(targetSec - this.lastGapJumpTarget) < 0.05 &&
      performance.now() - this.lastGapJumpAtMs < NativeMediaFramePlayer.GAP_JUMP_COOLDOWN_MS
    ) {
      return;
    }
    this.lastGapJumpTarget = null;
    this.stallPendingGapCheck = false;
    if (this.isTimeBufferedInAllTracks(targetSec)) {
      if (this.seekDebounceTimer !== null) {
        clearTimeout(this.seekDebounceTimer);
        this.seekDebounceTimer = null;
        this.pendingDebouncedSeekSec = null;
      }
      return;
    }

    const nowMs = performance.now();
    const isRapidBurst =
      this.rapidSeekDebounceMs > 0 &&
      (this.seekDebounceTimer !== null ||
        nowMs - this.lastUnbufferedSeekAtMs < NativeMediaFramePlayer.RAPID_SEEK_BURST_WINDOW_MS);
    this.lastUnbufferedSeekAtMs = nowMs;

    if (isRapidBurst) {
      // Abort in-flight requests immediately so rapid keyboard/skip taps do not
      // pile up redundant server transcode/remux starts, then coalesce onto the final target.
      this.pendingDebouncedSeekSec = targetSec;
      for (const tp of this.tracks) {
        tp.epoch += 1;
        tp.abortController?.abort();
        tp.abortController = null;
      }
      if (this.seekDebounceTimer !== null) {
        clearTimeout(this.seekDebounceTimer);
      }
      this.seekDebounceTimer = setTimeout(() => {
        this.seekDebounceTimer = null;
        const finalTarget = this.pendingDebouncedSeekSec;
        this.pendingDebouncedSeekSec = null;
        if (this.destroyed || finalTarget === null) return;
        if (this.isTimeBufferedInAllTracks(finalTarget)) return;
        this.commitUnbufferedSeek(finalTarget);
      }, this.rapidSeekDebounceMs);
      return;
    }

    this.commitUnbufferedSeek(targetSec);
  };

  private commitUnbufferedSeek(targetSec: number): void {
    // Check for small leading PTS/IDR gaps on updateend even when seeking while paused.
    this.stallPendingGapCheck = true;
    const targetMs = Math.max(0, Math.round(targetSec * 1000));
    const hasWasmAudio = this.tracks.some((t) => Boolean(t.track.wasm_raw));
    if (hasWasmAudio) {
      // Bump worker epoch so queued stale GBRA transcodes are skipped immediately.
      this.wasmAudio?.reset();
    }
    for (const tp of this.tracks) {
      this.restartSingleTrack(tp, tp.track, tp.mimeType, targetMs, null, targetSec);
    }
  }

  private handleVideoTimeUpdate = (): void => {
    if (this.destroyed) return;
    const nowSec = this.video.currentTime;
    for (const tp of this.tracks) {
      this.evictBehind(tp, nowSec);
      if (
        this.mmsStreamingAllowed &&
        tp.ops.length < 4 &&
        this.bufferedAheadSec(tp) < this.resumeBufferAheadSec
      ) {
        tp.pausedForForwardBuffer = false;
        this.wakeTrackBackpressure(tp);
      }
    }
  };

  private isTimeBufferedInAllTracks(targetSec: number): boolean {
    for (const tp of this.tracks) {
      let found = false;
      const br = tp.sourceBuffer.buffered;
      for (let i = 0; i < br.length; i += 1) {
        const start = br.start(i);
        const end = br.end(i);
        if (end - start < 0.2) {
          if (targetSec >= start && targetSec < end) {
            found = true;
            break;
          }
        } else if (targetSec >= start && targetSec <= end - 0.15) {
          found = true;
          break;
        }
      }
      if (!found) return false;
    }
    return this.tracks.length > 0;
  }

  private restartSingleTrack(
    tp: TrackPipeline,
    nextTrack: NativeStreamTrackDTO,
    nextMimeType: string,
    fromMs: number,
    removeForwardFromSec: number | null,
    evictDisjointAroundSec: number | null = null,
  ): void {
    const trackChanged =
      nextMimeType !== tp.mimeType ||
      nextTrack.init_url !== tp.track.init_url ||
      nextTrack.segment_url_template !== tp.track.segment_url_template;
    tp.epoch += 1;
    const myEpoch = tp.epoch;
    tp.pendingRewindSec = null;
    if (tp.quotaRetryTimer !== null) {
      clearTimeout(tp.quotaRetryTimer);
      tp.quotaRetryTimer = null;
    }
    tp.quotaRetries = 0;
    tp.abortController?.abort();
    tp.ops.length = 0;
    tp.eosReceived = false;
    tp.initSent = false;
    if (trackChanged) {
      tp.initAppended = false;
    }
    tp.track = nextTrack;
    tp.pausedForForwardBuffer = false;
    this.wakeTrackBackpressure(tp);

    if (this.mediaSource?.readyState === 'open') {
      if (!tp.sourceBuffer.updating) {
        try {
          tp.sourceBuffer.abort();
        } catch {
          // Safe to ignore when SourceBuffer has no active append.
        }
      } else {
        // Queue abort so stale segment-parser state is flushed as soon as the
        // in-progress SourceBuffer update finishes (critical on Safari MSE).
        tp.ops.push({ kind: 'abort' });
      }
    }

    if (evictDisjointAroundSec !== null) {
      // Evict distant buffered islands outside the new seek window to prevent
      // fragmented SourceBuffer memory accumulation across long-video seeks.
      const keepStart = Math.max(0, evictDisjointAroundSec - this.evictBehindSec);
      const keepEnd = evictDisjointAroundSec + this.bufferAheadSec;
      const br = tp.sourceBuffer.buffered;
      for (let i = 0; i < br.length; i += 1) {
        const rs = br.start(i);
        const re = br.end(i);
        if (re < keepStart - 0.5 || rs > keepEnd + 0.5) {
          tp.ops.push({ kind: 'remove', start: rs, end: re });
        }
      }
    }

    if (removeForwardFromSec !== null) {
      const endSec =
        this.manifest.duration_ms > 0
          ? this.manifest.duration_ms / 1000 + 10
          : Number.POSITIVE_INFINITY;
      tp.ops.push({ kind: 'remove', start: removeForwardFromSec, end: endSec });
    }
    if (nextMimeType !== tp.mimeType) {
      tp.ops.push({ kind: 'changeType', mimeType: nextMimeType });
      tp.mimeType = nextMimeType;
    }
    this.drainOps(tp);

    const ac = new AbortController();
    tp.abortController = ac;
    tp.streamingPromise = this.pumpTrack(tp, fromMs, myEpoch, ac.signal);
  }

  private rewindTrackAfterForwardEviction(tp: TrackPipeline, rewindSec: number): void {
    if (this.destroyed || !this.isMediaSourceWritable()) return;
    tp.epoch += 1;
    const myEpoch = tp.epoch;
    if (tp.quotaRetryTimer !== null) {
      clearTimeout(tp.quotaRetryTimer);
      tp.quotaRetryTimer = null;
    }
    tp.abortController?.abort();
    tp.ops = tp.ops.filter((op) => op.kind === 'changeType');
    tp.eosReceived = false;
    tp.initSent = tp.initAppended;
    tp.pausedForForwardBuffer = false;
    this.wakeTrackBackpressure(tp);

    if (this.mediaSource!.readyState === 'open' && !tp.sourceBuffer.updating) {
      try {
        tp.sourceBuffer.abort();
      } catch {
        // Safe to ignore when SourceBuffer has no active segment parser state.
      }
    }

    const nowSec = Math.max(0, this.video.currentTime);
    let bufferedEnd: number | null = null;
    const br = tp.sourceBuffer.buffered;
    for (let i = 0; i < br.length; i += 1) {
      if (br.start(i) <= nowSec + 0.5 && br.end(i) >= nowSec) {
        bufferedEnd = br.end(i);
        break;
      }
    }
    const targetSec =
      bufferedEnd !== null ? Math.max(nowSec, Math.min(rewindSec, bufferedEnd)) : nowSec;
    const fromMs = Math.max(0, Math.round(targetSec * 1000));

    const ac = new AbortController();
    tp.abortController = ac;
    tp.streamingPromise = this.pumpTrack(tp, fromMs, myEpoch, ac.signal);
  }

  private buildSegmentUrl(
    track: NativeStreamTrackDTO,
    segIdx: number,
    seekFromMs: number | null,
  ): string {
    if (seekFromMs !== null && seekFromMs > 0 && track.seek_url_template) {
      return this.resolveUrl(
        track.seek_url_template.replace('{ms}', String(Math.max(0, Math.floor(seekFromMs)))),
      );
    }
    return this.resolveUrl(
      track.segment_url_template.replace('{index}', String(Math.max(0, Math.floor(segIdx)))),
    );
  }

  private async ensureTrackInit(
    tp: TrackPipeline,
    myEpoch: number,
    signal: AbortSignal,
  ): Promise<boolean> {
    if (tp.initSent || tp.track.wasm_raw) return true;
    const initUrl = this.resolveUrl(tp.track.init_url);
    const cached = this.initCache.get(initUrl);
    if (cached) {
      tp.initSent = true;
      this.enqueueAppend(tp, cached, true);
      return true;
    }

    const resp = await this.fetchWithPrefetch(this.prefetchedInit, initUrl, signal);
    if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) return false;
    if (!resp.ok) {
      if (isNonRetryableHttpStatus(resp.status)) {
        this.failOrFallback(`CMAF init HTTP ${resp.status}`, { httpStatus: resp.status });
        return false;
      }
      throw new RetryableSegmentError(`CMAF init HTTP ${resp.status}`);
    }
    const buf = new Uint8Array(await resp.arrayBuffer());
    if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) return false;
    if (buf.byteLength === 0) {
      throw new RetryableSegmentError('CMAF init empty response body');
    }
    this.initCache.set(initUrl, buf);
    tp.initSent = true;
    this.enqueueAppend(tp, buf, true);
    return true;
  }

  private sleepAbortable(ms: number, signal: AbortSignal): Promise<void> {
    if (signal.aborted || ms <= 0) return Promise.resolve();
    return new Promise<void>((resolve) => {
      const onAbort = () => {
        clearTimeout(timer);
        resolve();
      };
      const timer = setTimeout(() => {
        signal.removeEventListener('abort', onAbort);
        resolve();
      }, ms);
      signal.addEventListener('abort', onAbort, { once: true });
    });
  }

  private waitForOnline(signal: AbortSignal): Promise<void> {
    if (
      signal.aborted ||
      typeof window === 'undefined' ||
      typeof navigator === 'undefined' ||
      navigator.onLine !== false
    ) {
      return Promise.resolve();
    }
    return new Promise<void>((resolve) => {
      const cleanup = () => {
        clearTimeout(timer);
        window.removeEventListener('online', onOnline);
        signal.removeEventListener('abort', onAbort);
      };
      const onOnline = () => {
        cleanup();
        resolve();
      };
      const onAbort = () => {
        cleanup();
        resolve();
      };
      const timer = setTimeout(() => {
        cleanup();
        resolve();
      }, NativeMediaFramePlayer.ONLINE_WAIT_TIMEOUT_MS);
      window.addEventListener('online', onOnline, { once: true });
      signal.addEventListener('abort', onAbort, { once: true });
    });
  }

  private evaluateVideoAbr(
    tp: TrackPipeline,
    segBytes: number,
    transferMs: number,
    cached: boolean,
    nowMs: number,
  ): boolean {
    if (tp.kind !== 'video') return false;
    if (segBytes > 0 && transferMs > 0) {
      this.abr.recordSample(segBytes, transferMs, { cached });
      if (cached && typeof sessionStorage !== 'undefined') {
        const est = this.abr.getEstimatedBandwidthBps();
        if (est > 0) {
          savePersistedAbrBandwidthBps(est);
        }
      }
    }
    // Cold server-side transcode misses are paced by encoder speed rather than
    // client bandwidth; never trigger ABR variant switches on MISS segments so
    // slow software encodes do not spiral into repeated cold down-switches.
    if (!cached) return false;
    if (this.autoQuality && this.videoVariants.length > 1) {
      const targetIdx = this.abr.chooseVariant(
        this.videoVariants,
        this.activeVideoVariantIdx,
        this.bufferedAheadSec(tp),
        nowMs,
      );
      if (targetIdx !== this.activeVideoVariantIdx) {
        const isAutoUpgrade = targetIdx < this.activeVideoVariantIdx;
        this.applyVideoVariantIndex(targetIdx, isAutoUpgrade);
        return true;
      }
    }
    return false;
  }

  private async pumpTrack(
    tp: TrackPipeline,
    fromMs: number,
    myEpoch: number,
    signal: AbortSignal,
  ): Promise<void> {
    const initPos = this.computeInitialPullPosition(tp.track, fromMs);
    let knownTotalSegs = initPos.knownTotalSegs;
    let segIdx = initPos.segIdx;
    let pendingSeekMs: number | null = initPos.pendingSeekMs;
    let segRetries = 0;
    let wasmFirstInEpoch = true;
    const framer = new CmafFragmentFramer();

    while (!this.destroyed && myEpoch === tp.epoch && !signal.aborted) {
      if (pendingSeekMs === null && Number.isFinite(knownTotalSegs) && segIdx >= knownTotalSegs) {
        tp.eosReceived = true;
        this.maybeEndOfStream();
        return;
      }

      // Wait for buffer budget BEFORE opening the next segment request so
      // pausing or filling the forward buffer holds ZERO open HTTP connections.
      await this.waitForBufferBudget(tp, myEpoch, signal);
      if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) return;

      try {
        let url: string;
        try {
          url = this.buildSegmentUrl(tp.track, segIdx, pendingSeekMs);
        } catch (err) {
          this.failOrFallback(err instanceof Error ? err.message : 'Invalid CMAF segment URL');
          return;
        }

        // Launch init.mp4 and the first media segment in parallel on the wire,
        // while keeping SourceBuffer.appendBuffer strictly ordered (init first).
        const initPromise = this.ensureTrackInit(tp, myEpoch, signal);
        const segPromise = this.fetchWithPrefetch(this.prefetchedSeg, url, signal);
        segPromise.catch(() => undefined);

        const initReady = await initPromise;
        if (!initReady || this.destroyed || myEpoch !== tp.epoch || signal.aborted) {
          void segPromise
            .then((r) => r.body?.cancel().catch(() => undefined))
            .catch(() => undefined);
          return;
        }

        framer.reset();
        const resp = await segPromise;
        if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) return;
        if (!resp.ok) {
          // Past-the-end 404 on sequential pull signals clean end-of-stream.
          if (resp.status === 404 && pendingSeekMs === null && segIdx > 0) {
            tp.eosReceived = true;
            this.maybeEndOfStream();
            return;
          }
          if (isNonRetryableHttpStatus(resp.status)) {
            this.failOrFallback(`CMAF segment HTTP ${resp.status}`, { httpStatus: resp.status });
            return;
          }
          throw new RetryableSegmentError(`CMAF segment HTTP ${resp.status}`);
        }

        const cached = (resp.headers?.get('X-Goby-Cache') ?? '').toUpperCase() === 'HIT';
        const hdrSegIdx = parseNonNegativeHeaderInt(resp.headers?.get('X-Goby-Seg-Index'));
        const hdrSegCount = parseNonNegativeHeaderInt(resp.headers?.get('X-Goby-Seg-Count'));
        if (hdrSegCount !== null && hdrSegCount > 0) {
          knownTotalSegs = hdrSegCount;
        }

        if (tp.track.wasm_raw) {
          const rawBuf = new Uint8Array(await resp.arrayBuffer());
          if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) return;
          const resolvedIdx = hdrSegIdx !== null ? hdrSegIdx : segIdx;
          const isLastSeg = Number.isFinite(knownTotalSegs) && resolvedIdx + 1 >= knownTotalSegs;
          const decoded = await this.getWasmAudioDecoder().transcode(rawBuf, {
            sequenceNumber: resolvedIdx + 1,
            targetChannels: tp.track.channels ?? 2,
            reset: wasmFirstInEpoch,
            flushEof: isLastSeg,
            needInit: !tp.initSent,
            transferInput: true,
          });
          wasmFirstInEpoch = false;
          if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) return;
          if (!tp.initSent && decoded.initSegment && decoded.initSegment.byteLength > 0) {
            tp.initSent = true;
            this.enqueueAppend(tp, decoded.initSegment, true);
          }
          if (decoded.mediaSegment && decoded.mediaSegment.byteLength > 0) {
            this.enqueueAppend(tp, decoded.mediaSegment);
          }
          segRetries = 0;
          pendingSeekMs = null;
          segIdx = resolvedIdx + 1;
          continue;
        }

        if (!resp.body) {
          throw new RetryableSegmentError('CMAF segment empty response body');
        }

        const reader = resp.body.getReader();
        const respReceivedAt = performance.now();
        let firstChunkAt: number | null = null;
        let lastChunkAt = respReceivedAt;
        let segBytes = 0;

        try {
          while (!this.destroyed && myEpoch === tp.epoch && !signal.aborted) {
            const { done, value } = await reader.read();
            const readEnd = performance.now();
            if (done) break;
            if (!value || value.byteLength === 0) continue;

            if (firstChunkAt === null) {
              firstChunkAt = readEnd;
            }
            lastChunkAt = readEnd;
            segBytes += value.byteLength;

            let fragments: Uint8Array[];
            try {
              fragments = framer.push(value);
            } catch (ferr) {
              if (ferr instanceof CmafFrameError) {
                throw new RetryableSegmentError(ferr.message);
              }
              throw ferr;
            }
            for (const frag of fragments) {
              if (this.destroyed || myEpoch !== tp.epoch) return;
              this.enqueueAppend(tp, frag);
            }
          }
        } finally {
          try {
            reader.releaseLock();
          } catch {
            // Ignore if lock was already released.
          }
        }

        if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) return;

        let trailing: Uint8Array[];
        try {
          trailing = framer.finish();
        } catch (ferr) {
          if (ferr instanceof CmafFrameError) {
            throw new RetryableSegmentError(ferr.message);
          }
          throw ferr;
        }
        for (const frag of trailing) {
          if (this.destroyed || myEpoch !== tp.epoch) return;
          this.enqueueAppend(tp, frag);
        }

        if (segBytes > 0) {
          const transferMs = cached
            ? lastChunkAt - respReceivedAt
            : firstChunkAt !== null
              ? lastChunkAt - firstChunkAt
              : 0;
          const switched = this.evaluateVideoAbr(
            tp,
            segBytes,
            transferMs,
            cached,
            lastChunkAt,
          );
          if (switched) return;
        }

        segRetries = 0;
        pendingSeekMs = null;
        const resolvedIdx = hdrSegIdx !== null ? hdrSegIdx : segIdx;
        segIdx = resolvedIdx + 1;

        if (Number.isFinite(knownTotalSegs) && segIdx >= knownTotalSegs) {
          tp.eosReceived = true;
          this.maybeEndOfStream();
          return;
        }
      } catch (err) {
        if (signal.aborted || this.destroyed || myEpoch !== tp.epoch) return;
        if (err instanceof Error && err.name === 'AbortError') return;

        // If the browser reports offline (brief Wi-Fi/cellular handoff), wait for
        // the 'online' event before burning the bounded retry budget.
        if (typeof navigator !== 'undefined' && navigator.onLine === false) {
          await this.waitForOnline(signal);
          if (signal.aborted || this.destroyed || myEpoch !== tp.epoch) return;
          continue;
        }

        segRetries += 1;
        const msg = err instanceof Error ? err.message : 'CMAF stream read failed';
        if (segRetries > NativeMediaFramePlayer.MAX_SEGMENT_RETRIES) {
          this.failOrFallback(msg);
          return;
        }
        const delayMs =
          NativeMediaFramePlayer.SEGMENT_RETRY_BACKOFF_MS[segRetries - 1] ??
          NativeMediaFramePlayer.SEGMENT_RETRY_BACKOFF_MS[
            NativeMediaFramePlayer.SEGMENT_RETRY_BACKOFF_MS.length - 1
          ]!;
        await this.sleepAbortable(delayMs, signal);
      }
    }
  }

  private enqueueAppend(tp: TrackPipeline, data: Uint8Array, isInit = false): void {
    tp.ops.push({ kind: 'append', data, isInit });
    this.drainOps(tp);
  }

  private drainOps(tp: TrackPipeline): void {
    // Allow readyState === 'ended' because MSE transitions 'ended' -> 'open'
    // when appendBuffer()/remove() runs (e.g. seeking backward after playback ends).
    if (this.destroyed || !this.isMediaSourceWritable()) return;
    while (!tp.sourceBuffer.updating && tp.ops.length > 0) {
      const next = tp.ops[0]!;
      if (next.kind === 'abort') {
        tp.ops.shift();
        if (this.mediaSource!.readyState === 'open') {
          try {
            tp.sourceBuffer.abort();
          } catch {
            // Safe to ignore when SourceBuffer has no active segment parser state.
          }
        }
        continue;
      }

      if (next.kind === 'changeType') {
        tp.ops.shift();
        try {
          tp.sourceBuffer.changeType?.(next.mimeType);
        } catch (err) {
          this.failOrFallback(err instanceof Error ? err.message : 'SourceBuffer.changeType failed');
          return;
        }
        continue;
      }

      if (next.kind === 'remove') {
        tp.ops.shift();
        const br = tp.sourceBuffer.buffered;
        if (br.length === 0) continue;
        const maxEnd = br.end(br.length - 1);
        const start = Math.max(br.start(0), next.start);
        const end = Math.min(maxEnd + 0.1, next.end);
        if (end > start + 0.05) {
          try {
            tp.sourceBuffer.remove(start, end);
            return; // Wait for updateend before next op.
          } catch {
            continue;
          }
        }
        continue;
      }

      try {
        const ab =
          next.data.byteOffset === 0 &&
          next.data.byteLength === next.data.buffer.byteLength &&
          next.data.buffer instanceof ArrayBuffer
            ? next.data.buffer
            : (next.data.buffer.slice(
                next.data.byteOffset,
                next.data.byteOffset + next.data.byteLength,
              ) as ArrayBuffer);
        tp.sourceBuffer.appendBuffer(ab);
        if (next.isInit) {
          tp.initAppended = true;
        }
        tp.quotaRetries = 0;
        tp.ops.shift();
        return; // Wait for updateend.
      } catch (err) {
        if (isQuotaExceededError(err)) {
          tp.quotaRetries += 1;
          if (tp.quotaRetries > NativeMediaFramePlayer.MAX_QUOTA_RETRIES) {
            this.failOrFallback('SourceBuffer quota exceeded');
            return;
          }
          this.bufferAheadSec = Math.max(8, Math.floor(this.bufferAheadSec * 0.6));
          this.resumeBufferAheadSec = Math.min(
            this.resumeBufferAheadSec,
            Math.max(4, Math.floor(this.bufferAheadSec * 0.5)),
          );
          const nowSec = this.video.currentTime;
          if (this.evictBehind(tp, nowSec, 1)) {
            return; // Wait for updateend from remove().
          }
          // On iOS ManagedMediaSource, video and audio share a single memory pool:
          // if the failing track has nothing behind to evict, trim sibling tracks too.
          let evictedSibling = false;
          for (const other of this.tracks) {
            if (other !== tp && this.evictBehind(other, nowSec, 1)) {
              evictedSibling = true;
            }
          }
          if (evictedSibling) {
            const retryEpoch = tp.epoch;
            if (tp.quotaRetryTimer !== null) {
              clearTimeout(tp.quotaRetryTimer);
            }
            tp.quotaRetryTimer = setTimeout(() => {
              tp.quotaRetryTimer = null;
              if (this.destroyed || tp.epoch !== retryEpoch) return;
              this.drainOps(tp);
            }, 50);
            return;
          }
          const forwardEvictCutoff = this.evictForward(tp, nowSec, 6);
          if (forwardEvictCutoff !== null) {
            // Forward eviction deleted [forwardEvictCutoff, rangeEnd]. Drop
            // stale queued appends and abort the active pull immediately so
            // updateend rewinds this track cleanly to forwardEvictCutoff
            // instead of appending future segments across an unbuffered hole.
            tp.epoch += 1;
            tp.abortController?.abort();
            tp.abortController = null;
            tp.ops = tp.ops.filter((op) => op.kind === 'changeType');
            tp.eosReceived = false;
            tp.pendingRewindSec = forwardEvictCutoff;
            return; // Wait for updateend from remove().
          }
          const retryEpoch = tp.epoch;
          if (tp.quotaRetryTimer !== null) {
            clearTimeout(tp.quotaRetryTimer);
          }
          tp.quotaRetryTimer = setTimeout(() => {
            tp.quotaRetryTimer = null;
            if (this.destroyed || tp.epoch !== retryEpoch) return;
            this.drainOps(tp);
          }, NativeMediaFramePlayer.QUOTA_RETRY_DELAY_MS);
          return;
        }
        this.failOrFallback(err instanceof Error ? err.message : 'SourceBuffer append failed');
        return;
      }
    }
  }

  private evictBehind(tp: TrackPipeline, nowSec: number, behindWindow = this.evictBehindSec): boolean {
    if (this.destroyed || !this.isMediaSourceWritable()) return false;
    if (tp.sourceBuffer.updating) return false;
    const br = tp.sourceBuffer.buffered;
    if (br.length === 0) return false;
    const start = br.start(0);
    const removeEnd = nowSec - behindWindow;
    const minSpan = behindWindow <= 1 ? 0.25 : 2;
    if (removeEnd > start + minSpan) {
      try {
        tp.sourceBuffer.remove(start, removeEnd);
        return true;
      } catch {
        // Ignore concurrent remove errors.
      }
    }
    return false;
  }

  private evictForward(tp: TrackPipeline, nowSec: number, keepAheadSec = 6): number | null {
    if (this.destroyed || !this.isMediaSourceWritable()) return null;
    if (tp.sourceBuffer.updating) return null;
    const br = tp.sourceBuffer.buffered;
    if (br.length === 0) return null;
    const lastIdx = br.length - 1;
    const rangeStart = br.start(lastIdx);
    const rangeEnd = br.end(lastIdx);
    const removeStart = Math.max(nowSec + keepAheadSec, rangeStart);
    if (rangeEnd > removeStart + 0.5) {
      try {
        tp.sourceBuffer.remove(removeStart, rangeEnd);
        return removeStart;
      } catch {
        // Ignore concurrent remove errors.
      }
    }
    return null;
  }

  private bufferedAheadSec(tp: TrackPipeline): number {
    const nowSec = this.video.currentTime;
    const br = tp.sourceBuffer.buffered;
    for (let i = 0; i < br.length; i += 1) {
      if (nowSec >= br.start(i) - 0.5 && nowSec <= br.end(i)) {
        return Math.max(0, br.end(i) - nowSec);
      }
    }
    return 0;
  }

  private async waitForBufferBudget(tp: TrackPipeline, myEpoch: number, signal: AbortSignal): Promise<void> {
    while (!this.destroyed && myEpoch === tp.epoch && !signal.aborted) {
      const ahead = this.bufferedAheadSec(tp);
      if (ahead >= this.bufferAheadSec) {
        tp.pausedForForwardBuffer = true;
      } else if (tp.pausedForForwardBuffer && ahead < this.resumeBufferAheadSec) {
        tp.pausedForForwardBuffer = false;
      }
      if (this.mmsStreamingAllowed && tp.ops.length < 6 && !tp.pausedForForwardBuffer) {
        return;
      }
      await new Promise<void>((resolve) => {
        const onAbort = () => resolve();
        signal.addEventListener('abort', onAbort, { once: true });
        tp.backpressureWake.push(() => {
          signal.removeEventListener('abort', onAbort);
          resolve();
        });
      });
    }
  }

  private wakeTrackBackpressure(tp: TrackPipeline): void {
    if (tp.backpressureWake.length === 0) return;
    const callbacks = tp.backpressureWake.splice(0, tp.backpressureWake.length);
    for (const cb of callbacks) cb();
  }

  private wakeAllBackpressure(): void {
    for (const tp of this.tracks) {
      this.wakeTrackBackpressure(tp);
    }
  }

  private maybeEndOfStream(): void {
    if (this.destroyed || !this.mediaSource || this.mediaSource.readyState !== 'open') return;
    if (this.tracks.length === 0) return;
    const allDone = this.tracks.every(
      (tp) => tp.eosReceived && tp.ops.length === 0 && !tp.sourceBuffer.updating,
    );
    if (!allDone) return;
    try {
      this.mediaSource.endOfStream();
    } catch {
      // Ignore if already ended.
    }
  }

  private failOrFallback(reason: string, detail?: NativeFallbackDetail): void {
    if (this.destroyed) return;
    if ((!this.hasPlayedFrame || detail?.httpStatus === 422) && this.onFallback) {
      this.destroy();
      this.onFallback(reason, detail);
      return;
    }
    // Tear down all active track pipelines before surfacing a fatal error so the
    // healthy sibling track does not keep downloading behind the error screen.
    this.destroy();
    this.onError?.(reason, detail);
  }
}
