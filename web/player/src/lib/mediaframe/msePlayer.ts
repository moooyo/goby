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
import {
  buildSegmentUrl,
  computeInitialPullPosition,
  findContiguousBufferedRange,
  isTimeBufferedAcross,
  SeekCoordinator,
} from './seekCoordinator.ts';
import {
  pumpTrackSegments,
  SegmentFetchStore,
  type SegmentPumpSample,
} from './segmentPump.ts';
import {
  BufferBudget,
  SourceBufferQueue,
  type SourceBufferQueueHost,
} from './sourceBufferQueue.ts';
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
  readonly code?: string;
  readonly deterministic?: boolean;
}

type TimelineManifestDTO = NativeStreamManifestDTO & {
  readonly preroll_ms?: number;
  readonly segment_count?: number;
};

type TimelineTrackDTO = NativeStreamTrackDTO & {
  readonly timestamp_offset_ms?: number;
};

type TimelineVideoVariantDTO = NativeStreamVideoVariantDTO & {
  readonly timestamp_offset_ms?: number;
};

type TimelineAudioTrackDTO = NativeStreamAudioTrackDTO & {
  readonly timestamp_offset_ms?: number;
};

export interface NativeMediaFramePlayerOptions {
  video: HTMLVideoElement;
  manifest: NativeStreamManifestDTO;
  resolveUrl: (rawPath: string) => string;
  startSec?: number;
  parallelDownloads?: number;
  onBytes?: (bytes: number) => void;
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
export function detectNativeMseEngine(
  manifest: NativeStreamManifestDTO | undefined,
): DetectedMseEngine | null {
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
      !manifest.video ||
      candidate.ctor.isTypeSupported(trackMimeType('video', manifest.video.codec));
    const audioOk =
      !manifest.audio ||
      candidate.ctor.isTypeSupported(trackMimeType('audio', manifest.audio.codec));
    if (videoOk && audioOk) {
      return candidate;
    }
  }
  return null;
}

interface TrackPipeline {
  readonly kind: 'video' | 'audio';
  track: TimelineTrackDTO;
  readonly queue: SourceBufferQueue;
  epoch: number;
  eosReceived: boolean;
  initSent: boolean;
  pumpActive: boolean;
  supplyCursorSec: number | null;
  knownSegCount: number | null;
  lastCompletedSegEndMs: number | null;
  abortController: AbortController | null;
  streamingPromise: Promise<void> | null;
}

/**
 * Lightweight native MSE / Safari ManagedMediaSource player driven directly by
 * Goby's progressive CMAF HTTP stream.
 *
 * Orchestrates MediaSource / ManagedMediaSource lifecycle, ABR video variant
 * hot-switching, and seamless multi-audio hot-switching while delegating
 * SourceBuffer serialization/eviction (`SourceBufferQueue`), streaming fetch
 * and framing (`pumpTrackSegments`), and seek/gap coordination (`SeekCoordinator`)
 * to focused, independently testable modules.
 */
export class NativeMediaFramePlayer {
  private readonly video: HTMLVideoElement;
  private readonly manifest: TimelineManifestDTO;
  private readonly resolveUrl: (rawPath: string) => string;
  private readonly startSec: number;
  private readonly parallelDownloads: number;
  private readonly onBytes?: (bytes: number) => void;
  private readonly leadSec: number;
  private readonly elementDurationSec: number;
  private readonly onReady?: () => void;
  private readonly onVideoVariantChanged?: (
    variant: NativeStreamVideoVariantDTO,
    index: number,
  ) => void;
  private readonly onAudioTrackChanged?: (track: NativeStreamAudioTrackDTO) => void;
  private readonly onFallback?: (reason: string, detail?: NativeFallbackDetail) => void;
  private readonly onError?: (message: string, detail?: NativeFallbackDetail) => void;
  private wasmAudio: WasmAudioDecoder | null = null;
  private readonly usesPooledWasmAudio: boolean;
  private readonly engine: DetectedMseEngine;

  private readonly videoVariants: TimelineVideoVariantDTO[];
  private readonly audioTracks: TimelineAudioTrackDTO[];
  private readonly initialAudioTrack: TimelineTrackDTO | undefined;
  private readonly abr = new ThroughputAbrController();
  private readonly fetchStore = new SegmentFetchStore();
  private readonly budget: BufferBudget;
  private readonly seekCoordinator: SeekCoordinator;
  private readonly queueHost: SourceBufferQueueHost;

  private mediaSource: ManagedMediaSourceInstance | MediaSource | null = null;
  private objectUrl: string | null = null;
  private tracks: TrackPipeline[] = [];
  private activeVideoVariantIdx = 0;
  private activeAudioTrackIdx = -1;
  private autoQuality = true;
  private destroyed = false;
  private hasPlayedFrame = false;
  private mmsStreamingAllowed = true;

  constructor(opts: NativeMediaFramePlayerOptions, engine: DetectedMseEngine) {
    this.video = opts.video;
    this.manifest = opts.manifest as TimelineManifestDTO;
    this.resolveUrl = opts.resolveUrl;
    this.startSec = Math.max(0, opts.startSec ?? 0);
    this.parallelDownloads = opts.parallelDownloads ?? 1;
    this.onBytes = opts.onBytes;
    const prerollMs = this.manifest.preroll_ms;
    this.leadSec =
      typeof prerollMs === 'number' && Number.isFinite(prerollMs) && prerollMs > 0
        ? prerollMs / 1000
        : 0;
    const logicalDurationSec =
      this.manifest.duration_ms > 0 ? this.manifest.duration_ms / 1000 : 0;
    this.elementDurationSec =
      logicalDurationSec > 0 ? logicalDurationSec + this.leadSec : 0;
    this.onReady = opts.onReady;
    this.onVideoVariantChanged = opts.onVideoVariantChanged;
    this.onAudioTrackChanged = opts.onAudioTrackChanged;
    this.onFallback = opts.onFallback;
    this.onError = opts.onError;
    this.wasmAudio = opts.wasmAudioDecoder ?? null;
    this.usesPooledWasmAudio = !opts.wasmAudioDecoder;
    this.engine = engine;
    this.budget = new BufferBudget(engine.kind);
    this.seekCoordinator = new SeekCoordinator({
      rapidSeekDebounceMs: opts.rapidSeekDebounceMs,
    });

    this.videoVariants = ((opts.manifest.video_variants ?? []) as TimelineVideoVariantDTO[]).filter(
      (v) => engine.ctor.isTypeSupported(trackMimeType('video', v.codec)),
    );
    this.audioTracks = ((opts.manifest.audio_tracks ?? []) as TimelineAudioTrackDTO[]).filter(
      (a) => engine.ctor.isTypeSupported(trackMimeType('audio', a.codec)),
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
          timestamp_offset_ms: requestedAudio.timestamp_offset_ms,
        }
      : (opts.manifest.audio as TimelineTrackDTO | undefined);

    this.queueHost = {
      budget: this.budget,
      isDestroyed: () => this.destroyed,
      getMediaSourceReadyState: () => this.mediaSource?.readyState ?? null,
      getCurrentTime: () => this.video.currentTime,
      isStreamingAllowed: () => this.mmsStreamingAllowed,
      evictSiblingTracksBehind: (exclude, nowSec, behindWindow) => {
        let evicted = false;
        for (const other of this.tracks) {
          if (other.queue !== exclude && other.queue.evictBehind(nowSec, behindWindow)) {
            evicted = true;
          }
        }
        return evicted;
      },
      onForwardEvictionStarted: (queue) => {
        const tp = this.tracks.find((t) => t.queue === queue);
        if (!tp) return;
        tp.epoch += 1;
        tp.abortController?.abort();
        tp.abortController = null;
        tp.pumpActive = false;
        tp.supplyCursorSec = null;
        tp.eosReceived = false;
      },
      onForwardEvictionRewind: (queue, cutoffSec) => {
        const tp = this.tracks.find((t) => t.queue === queue);
        if (tp) {
          this.rewindTrackAfterForwardEviction(tp, cutoffSec);
        }
      },
      onAfterUpdateEnd: () => {
        if (this.seekCoordinator.isStallPendingGapCheck()) {
          this.tryJumpBufferGap();
        }
        this.maybeEndOfStream();
      },
      onFatalError: (msg) => {
        this.failOrFallback(msg);
      },
    };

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
    if (!audioPipeline.queue.canChangeType(nextMime)) {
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
        timestamp_offset_ms: target.timestamp_offset_ms,
      },
      nextMime,
      this.elementSecToLogicalMs(nowSec),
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

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.seekCoordinator.destroy();
    this.fetchStore.abortAllPrefetches();

    this.video.removeEventListener('seeking', this.handleVideoSeeking);
    this.video.removeEventListener('timeupdate', this.handleVideoTimeUpdate);
    this.video.removeEventListener('playing', this.handleVideoPlaying);
    this.video.removeEventListener('waiting', this.handleVideoStall);
    this.video.removeEventListener('stalled', this.handleVideoStall);

    for (const tp of this.tracks) {
      tp.epoch += 1;
      tp.abortController?.abort();
      tp.abortController = null;
      tp.pumpActive = false;
      tp.supplyCursorSec = null;
      tp.queue.destroy();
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
          this.fetchStore.prefetchInit(this.resolveUrl(track.init_url));
        } catch {
          // Defer invalid URL error handling to pumpTrackSegments after sourceopen.
        }
      }

      try {
        const { segIdx, pendingSeekMs } = computeInitialPullPosition(
          this.manifest,
          track,
          startMs,
        );
        const segUrl = buildSegmentUrl(track, segIdx, pendingSeekMs, this.resolveUrl);
        this.fetchStore.prefetchSegment(segUrl);
      } catch {
        // Defer invalid URL error handling to pumpTrackSegments after sourceopen.
      }
    }
  }

  private getWasmAudioDecoder(): WasmAudioDecoder {
    if (!this.wasmAudio) {
      this.wasmAudio = acquireSharedWasmAudioDecoder();
    }
    return this.wasmAudio;
  }

  private elementSecToLogicalMs(elementSec: number): number {
    return Math.max(0, Math.round(Math.max(0, elementSec - this.leadSec) * 1000));
  }

  private trackTimestampOffsetSec(track: TimelineTrackDTO): number {
    const raw = track.timestamp_offset_ms;
    return typeof raw === 'number' && Number.isFinite(raw) ? raw / 1000 : 0;
  }

  private getRemoveForwardEndSec(): number {
    return this.elementDurationSec > 0
      ? this.elementDurationSec + 10
      : Number.POSITIVE_INFINITY;
  }

  private applyVideoVariantIndex(idx: number, isAutoUpgrade = false): boolean {
    const variant = this.videoVariants[idx];
    const videoPipeline = this.tracks.find((t) => t.kind === 'video');
    if (!variant || !videoPipeline) return false;
    if (idx === this.activeVideoVariantIdx) return true;

    const nextMime = trackMimeType('video', variant.codec);
    if (!videoPipeline.queue.canChangeType(nextMime)) {
      return false;
    }

    this.activeVideoVariantIdx = idx;
    this.abr.markSwitched(performance.now());
    const nowSec = Math.max(0, this.video.currentTime);
    const aheadSec = videoPipeline.queue.getBufferedAheadSec();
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
        timestamp_offset_ms: variant.timestamp_offset_ms,
      },
      nextMime,
      this.elementSecToLogicalMs(pullFromSec),
      replaceFromSec,
    );
    this.onVideoVariantChanged?.(variant, idx);
    return true;
  }

  private handleVideoPlaying = (): void => {
    this.hasPlayedFrame = true;
    this.seekCoordinator.onPlaying(this.video.currentTime);
  };

  private handleVideoStall = (): void => {
    if (this.destroyed) return;
    this.seekCoordinator.markStallPendingGapCheck(true);
    this.tryJumpBufferGap();
    if (
      this.tracks.length > 0 &&
      isTimeBufferedAcross(
        this.tracks.map((tp) => tp.queue.sourceBuffer.buffered),
        this.video.currentTime,
      )
    ) {
      this.ensureBufferedSupply(this.video.currentTime);
    }
  };

  private tryJumpBufferGap(): boolean {
    if (this.destroyed || this.tracks.length === 0) return false;
    const buffers = this.tracks.map((tp) => tp.queue.sourceBuffer.buffered);
    return this.seekCoordinator.tryJumpBufferGap(
      buffers,
      this.video.currentTime,
      (targetSec) => {
        this.video.currentTime = targetSec;
      },
    );
  }

  private handleStartStreaming = (): void => {
    this.mmsStreamingAllowed = true;
    if (this.destroyed || this.tracks.length === 0) return;
    const nowSec = Math.max(0, this.video.currentTime);
    for (const tp of this.tracks) {
      const br = tp.queue.sourceBuffer.buffered;
      const span = findContiguousBufferedRange(br, nowSec, 0.5);
      if (!span) {
        if (
          !tp.pumpActive ||
          tp.supplyCursorSec === null ||
          Math.abs(tp.supplyCursorSec - nowSec) > 0.5
        ) {
          this.resumeTrackAtElementSec(tp, nowSec);
        } else {
          tp.queue.wakeBackpressure();
          tp.queue.drain();
        }
        continue;
      }
      const hasTrailingIsland =
        br.length > 0 && br.end(br.length - 1) > span.end + 0.05;
      const reachesEnd =
        !hasTrailingIsland &&
        (this.elementDurationSec <= 0 || span.end >= this.elementDurationSec - 0.5);
      if (
        (tp.eosReceived && !reachesEnd) ||
        !tp.pumpActive ||
        (tp.supplyCursorSec !== null && tp.supplyCursorSec > span.end + 0.5)
      ) {
        this.resumeTrackAtElementSec(tp, span.end);
      } else {
        tp.queue.wakeBackpressure();
        tp.queue.drain();
      }
    }
  };

  private handleEndStreaming = (): void => {
    this.mmsStreamingAllowed = false;
  };

  private handleSourceOpen = (): void => {
    if (this.destroyed || !this.mediaSource) return;
    try {
      if (this.elementDurationSec > 0) {
        this.mediaSource.duration = this.elementDurationSec;
      }
      this.tracks = [];
      if (this.manifest.video) {
        this.tracks.push(
          this.createTrackPipeline('video', this.manifest.video as TimelineTrackDTO),
        );
      }
      if (this.initialAudioTrack) {
        this.tracks.push(this.createTrackPipeline('audio', this.initialAudioTrack));
      }
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to initialize SourceBuffers';
      this.failOrFallback(msg);
      return;
    }

    const initialElementSec = this.startSec + this.leadSec;
    if (initialElementSec > 0) {
      this.seekCoordinator.setPendingInitialSeek(initialElementSec);
      try {
        this.video.currentTime = initialElementSec;
      } catch {
        this.seekCoordinator.setPendingInitialSeek(null);
        // Ignore initial seek rejection before first frame.
      }
    }

    // Enable initial PTS/IDR gap check so non-zero start PTS (e.g. 42ms MKV)
    // nudges cleanly on first updateend even while paused.
    this.seekCoordinator.markStallPendingGapCheck(true);

    // Pump always operates in logical time U; SourceBuffer.timestampOffset maps S -> M.
    const startMs = Math.round(this.startSec * 1000);
    for (const tp of this.tracks) {
      this.restartSingleTrack(tp, tp.track, tp.queue.getMimeType(), startMs, null);
    }
    if (this.videoVariants[0]) {
      this.onVideoVariantChanged?.(this.videoVariants[0], 0);
    }
    this.onReady?.();
  };

  private createTrackPipeline(
    kind: 'video' | 'audio',
    track: TimelineTrackDTO,
  ): TrackPipeline {
    const mimeType = trackMimeType(kind, track.codec);
    const sb = this.mediaSource!.addSourceBuffer(mimeType);
    const queue = new SourceBufferQueue({
      kind,
      mimeType,
      sourceBuffer: sb,
      host: this.queueHost,
      timestampOffsetSec: this.trackTimestampOffsetSec(track),
      appendWindowEndSec: this.elementDurationSec > 0 ? this.elementDurationSec : null,
    });
    return {
      kind,
      track,
      queue,
      epoch: 0,
      eosReceived: false,
      initSent: false,
      pumpActive: false,
      supplyCursorSec: null,
      knownSegCount: null,
      lastCompletedSegEndMs: null,
      abortController: null,
      streamingPromise: null,
    };
  }

  private handleVideoSeeking = (): void => {
    if (this.destroyed || this.tracks.length === 0) return;
    this.seekCoordinator.handleSeeking(this.video.currentTime, {
      isBuffered: (sec) =>
        isTimeBufferedAcross(
          this.tracks.map((tp) => tp.queue.sourceBuffer.buffered),
          sec,
        ),
      onAbortInFlight: () => {
        for (const tp of this.tracks) {
          tp.epoch += 1;
          tp.abortController?.abort();
          tp.abortController = null;
          tp.pumpActive = false;
          tp.supplyCursorSec = null;
        }
      },
      onCommitSeek: (finalTarget) => {
        this.commitUnbufferedSeek(finalTarget);
      },
      onBufferedSeek: (targetSec) => {
        this.ensureBufferedSupply(targetSec);
      },
    });
  };

  /**
   * Verifies that every active track has valid forward supply past the
   * contiguous buffered range covering `targetSec`. Resumes only orphaned or
   * disjoint lanes at their own contiguous buffer end without re-fetching
   * already-buffered segments or disturbing healthy sibling tracks.
   */
  private ensureBufferedSupply(targetSec: number): void {
    if (this.destroyed || this.tracks.length === 0) return;
    for (const tp of this.tracks) {
      const br = tp.queue.sourceBuffer.buffered;
      const span = findContiguousBufferedRange(br, targetSec);
      if (!span) {
        if (!tp.pumpActive && !tp.eosReceived) {
          this.resumeTrackAtElementSec(tp, targetSec);
        }
        continue;
      }

      const hasTrailingIsland =
        br.length > 0 && br.end(br.length - 1) > span.end + 0.05;
      const reachesEnd =
        !hasTrailingIsland &&
        (this.elementDurationSec <= 0 || span.end >= this.elementDurationSec - 0.5);

      if (tp.eosReceived && reachesEnd) {
        continue;
      }

      const hasAlignedActiveSupply =
        tp.pumpActive &&
        tp.abortController !== null &&
        !tp.abortController.signal.aborted &&
        tp.supplyCursorSec !== null &&
        tp.supplyCursorSec >= span.start - 0.5 &&
        tp.supplyCursorSec <= span.end + 0.5;
      if (hasAlignedActiveSupply) {
        tp.queue.wakeBackpressure();
        continue;
      }

      this.resumeTrackAtElementSec(tp, span.end);
    }
  }

  private resumeTrackAtElementSec(tp: TrackPipeline, elementSec: number): void {
    const state = this.mediaSource?.readyState;
    if (this.destroyed || (state !== 'open' && state !== 'ended')) return;
    let fromMs = this.elementSecToLogicalMs(elementSec);
    if (
      tp.lastCompletedSegEndMs !== null &&
      fromMs < tp.lastCompletedSegEndMs &&
      tp.lastCompletedSegEndMs - fromMs <= 80
    ) {
      fromMs = tp.lastCompletedSegEndMs;
    }

    tp.epoch += 1;
    const myEpoch = tp.epoch;
    tp.abortController?.abort();
    tp.eosReceived = false;

    tp.queue.resetForRestart({
      nextMimeType: tp.queue.getMimeType(),
      trackChanged: false,
      removeForwardFromSec: null,
      removeForwardEndSec: this.getRemoveForwardEndSec(),
      evictDisjointAroundSec: null,
      nextTimestampOffsetSec: this.trackTimestampOffsetSec(tp.track),
      appendWindowEndSec: this.elementDurationSec > 0 ? this.elementDurationSec : null,
    });
    tp.initSent = tp.queue.hasInitAppended();

    this.launchSegmentPump(tp, fromMs, myEpoch);
  }

  private commitUnbufferedSeek(targetSec: number): void {
    const targetMs = this.elementSecToLogicalMs(targetSec);
    const hasWasmAudio = this.tracks.some((t) => Boolean(t.track.wasm_raw));
    if (hasWasmAudio) {
      // Bump worker epoch so queued stale GBRA transcodes are skipped immediately.
      this.wasmAudio?.reset();
    }
    for (const tp of this.tracks) {
      this.restartSingleTrack(tp, tp.track, tp.queue.getMimeType(), targetMs, null, targetSec);
    }
  }

  private handleVideoTimeUpdate = (): void => {
    if (this.destroyed) return;
    const nowSec = this.video.currentTime;
    for (const tp of this.tracks) {
      tp.queue.onTimeUpdate(nowSec);
    }
  };

  private restartSingleTrack(
    tp: TrackPipeline,
    nextTrack: TimelineTrackDTO,
    nextMimeType: string,
    fromMs: number,
    removeForwardFromSec: number | null,
    evictDisjointAroundSec: number | null = null,
  ): void {
    const trackChanged =
      nextMimeType !== tp.queue.getMimeType() ||
      nextTrack.init_url !== tp.track.init_url ||
      nextTrack.segment_url_template !== tp.track.segment_url_template ||
      this.trackTimestampOffsetSec(nextTrack) !== this.trackTimestampOffsetSec(tp.track);
    tp.epoch += 1;
    const myEpoch = tp.epoch;
    tp.abortController?.abort();
    tp.eosReceived = false;
    tp.initSent = false;
    if (trackChanged) {
      tp.knownSegCount = null;
      tp.lastCompletedSegEndMs = null;
    }
    tp.track = nextTrack;

    tp.queue.resetForRestart({
      nextMimeType,
      trackChanged,
      removeForwardFromSec,
      removeForwardEndSec: this.getRemoveForwardEndSec(),
      evictDisjointAroundSec,
      nextTimestampOffsetSec: this.trackTimestampOffsetSec(nextTrack),
      appendWindowEndSec: this.elementDurationSec > 0 ? this.elementDurationSec : null,
    });

    this.launchSegmentPump(tp, fromMs, myEpoch);
  }

  private rewindTrackAfterForwardEviction(tp: TrackPipeline, rewindSec: number): void {
    const state = this.mediaSource?.readyState;
    if (this.destroyed || (state !== 'open' && state !== 'ended')) return;
    tp.epoch += 1;
    const myEpoch = tp.epoch;
    tp.abortController?.abort();
    tp.eosReceived = false;

    const targetSec = tp.queue.prepareForRewind(rewindSec);
    tp.initSent = tp.queue.hasInitAppended();
    const fromMs = this.elementSecToLogicalMs(targetSec);
    this.launchSegmentPump(tp, fromMs, myEpoch);
  }

  private launchSegmentPump(tp: TrackPipeline, fromMs: number, myEpoch: number): void {
    const ac = new AbortController();
    tp.abortController = ac;
    tp.pumpActive = true;
    tp.supplyCursorSec = fromMs / 1000 + this.leadSec;
    const isActive = () => !this.destroyed && myEpoch === tp.epoch;
    tp.streamingPromise = pumpTrackSegments({
      manifest: this.manifest,
      track: tp.track,
      fromMs,
      signal: ac.signal,
      store: this.fetchStore,
      resolveUrl: this.resolveUrl,
      isActive,
      isInitSent: () => tp.initSent,
      markInitSent: () => {
        tp.initSent = true;
      },
      waitForBufferBudget: (sig) => tp.queue.waitForBudget(() => !isActive(), sig),
      waitForQueueHeadroom: (sig) =>
        tp.queue.waitForQueueHeadroom(() => !isActive(), sig),
      enqueueAppend: (data, isInit) => tp.queue.enqueueAppend(data, isInit),
      getWasmAudioDecoder: () => this.getWasmAudioDecoder(),
      knownSegmentCount: tp.knownSegCount,
      onBytes: this.onBytes,
      // A future transcode request is a seek to the server scheduler. Only
      // independently remuxed video can be fetched out of playback order.
      downloadWidth: this.parallelDownloads > 1 && tp.kind === 'video' &&
        tp.track.segment_url_template.includes('/remux/video/seg/{index}.m4s')
        ? () => {
            if (!this.mmsStreamingAllowed) return 1;
            const seconds = this.budget.bufferAheadSec - tp.queue.getBufferedAheadSec();
            const slots = Math.floor(seconds * 1000 / (this.manifest.grid_duration_ms || 4000));
            return Math.max(1, Math.min(this.parallelDownloads, slots));
          }
        : undefined,
      onSegmentCompleted: (info) => {
        if (!isActive()) return;
        if (info.segCount !== null && info.segCount > 0) {
          tp.knownSegCount = info.segCount;
        }
        if (info.segEndMs !== null) {
          tp.lastCompletedSegEndMs = info.segEndMs;
          tp.supplyCursorSec = info.segEndMs / 1000 + this.leadSec;
        } else if (this.manifest.grid_duration_ms > 0) {
          tp.supplyCursorSec =
            ((info.segIdx + 1) * this.manifest.grid_duration_ms) / 1000 + this.leadSec;
        }
      },
      onSegmentSample:
        tp.kind === 'video' ? (sample) => this.evaluateVideoAbr(tp, sample) : undefined,
      onEndOfStream: () => {
        tp.eosReceived = true;
        tp.pumpActive = false;
        this.maybeEndOfStream();
      },
      onFatalError: (reason, detail) => {
        this.failOrFallback(reason, detail);
      },
    }).finally(() => {
      if (myEpoch === tp.epoch) {
        tp.pumpActive = false;
      }
    });
  }

  private evaluateVideoAbr(tp: TrackPipeline, sample: SegmentPumpSample): boolean {
    if (tp.kind !== 'video') return false;
    if (sample.bytes > 0 && sample.transferMs > 0) {
      this.abr.recordSample(sample.bytes, sample.transferMs, {
        cached: sample.cached,
        totalMs: sample.totalMs,
        segmentDurationMs: sample.segmentDurationMs,
      });
      if (sample.cached && typeof sessionStorage !== 'undefined') {
        const est = this.abr.getEstimatedBandwidthBps();
        if (est > 0) {
          savePersistedAbrBandwidthBps(est);
        }
      }
    }
    if (this.autoQuality && this.videoVariants.length > 1) {
      const targetIdx = this.abr.chooseVariant(
        this.videoVariants,
        this.activeVideoVariantIdx,
        tp.queue.getBufferedAheadSec(),
        sample.nowMs,
        { cached: sample.cached },
      );
      if (targetIdx !== this.activeVideoVariantIdx) {
        const isAutoUpgrade = targetIdx < this.activeVideoVariantIdx;
        this.applyVideoVariantIndex(targetIdx, isAutoUpgrade);
        return true;
      }
    }
    return false;
  }

  private maybeEndOfStream(): void {
    if (this.destroyed || !this.mediaSource || this.mediaSource.readyState !== 'open') {
      return;
    }
    if (this.tracks.length === 0) return;
    const allDone = this.tracks.every((tp) => tp.eosReceived && tp.queue.isIdle());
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
