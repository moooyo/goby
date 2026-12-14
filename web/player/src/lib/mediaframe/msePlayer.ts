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
  track: NativeStreamTrackDTO;
  readonly queue: SourceBufferQueue;
  epoch: number;
  eosReceived: boolean;
  initSent: boolean;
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
  private readonly manifest: NativeStreamManifestDTO;
  private readonly resolveUrl: (rawPath: string) => string;
  private readonly startSec: number;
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

  private readonly videoVariants: NativeStreamVideoVariantDTO[];
  private readonly audioTracks: NativeStreamAudioTrackDTO[];
  private readonly initialAudioTrack: NativeStreamTrackDTO | undefined;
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
    this.manifest = opts.manifest;
    this.resolveUrl = opts.resolveUrl;
    this.startSec = Math.max(0, opts.startSec ?? 0);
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
    this.seekCoordinator.onPlaying(this.video.currentTime);
  };

  private handleVideoStall = (): void => {
    if (this.destroyed) return;
    this.seekCoordinator.markStallPendingGapCheck(true);
    this.tryJumpBufferGap();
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
    for (const tp of this.tracks) {
      tp.queue.wakeBackpressure();
    }
  };

  private handleEndStreaming = (): void => {
    this.mmsStreamingAllowed = false;
  };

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
      this.seekCoordinator.setPendingInitialSeek(this.startSec);
      try {
        this.video.currentTime = this.startSec;
      } catch {
        this.seekCoordinator.setPendingInitialSeek(null);
        // Ignore initial seek rejection before first frame.
      }
    }

    // Enable initial PTS/IDR gap check so non-zero start PTS (e.g. 42ms MKV)
    // nudges cleanly on first updateend even while paused.
    this.seekCoordinator.markStallPendingGapCheck(true);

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
    track: NativeStreamTrackDTO,
  ): TrackPipeline {
    const mimeType = trackMimeType(kind, track.codec);
    const sb = this.mediaSource!.addSourceBuffer(mimeType);
    const queue = new SourceBufferQueue({
      kind,
      mimeType,
      sourceBuffer: sb,
      host: this.queueHost,
    });
    return {
      kind,
      track,
      queue,
      epoch: 0,
      eosReceived: false,
      initSent: false,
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
        }
      },
      onCommitSeek: (finalTarget) => {
        this.commitUnbufferedSeek(finalTarget);
      },
    });
  };

  private commitUnbufferedSeek(targetSec: number): void {
    const targetMs = Math.max(0, Math.round(targetSec * 1000));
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
    nextTrack: NativeStreamTrackDTO,
    nextMimeType: string,
    fromMs: number,
    removeForwardFromSec: number | null,
    evictDisjointAroundSec: number | null = null,
  ): void {
    const trackChanged =
      nextMimeType !== tp.queue.getMimeType() ||
      nextTrack.init_url !== tp.track.init_url ||
      nextTrack.segment_url_template !== tp.track.segment_url_template;
    tp.epoch += 1;
    const myEpoch = tp.epoch;
    tp.abortController?.abort();
    tp.eosReceived = false;
    tp.initSent = false;
    tp.track = nextTrack;

    const removeForwardEndSec =
      this.manifest.duration_ms > 0
        ? this.manifest.duration_ms / 1000 + 10
        : Number.POSITIVE_INFINITY;
    tp.queue.resetForRestart({
      nextMimeType,
      trackChanged,
      removeForwardFromSec,
      removeForwardEndSec,
      evictDisjointAroundSec,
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
    tp.initSent = tp.queue.hasInitAppended();

    const targetSec = tp.queue.prepareForRewind(rewindSec);
    const fromMs = Math.max(0, Math.round(targetSec * 1000));
    this.launchSegmentPump(tp, fromMs, myEpoch);
  }

  private launchSegmentPump(tp: TrackPipeline, fromMs: number, myEpoch: number): void {
    const ac = new AbortController();
    tp.abortController = ac;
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
      enqueueAppend: (data, isInit) => tp.queue.enqueueAppend(data, isInit),
      getWasmAudioDecoder: () => this.getWasmAudioDecoder(),
      onSegmentSample:
        tp.kind === 'video' ? (sample) => this.evaluateVideoAbr(tp, sample) : undefined,
      onEndOfStream: () => {
        tp.eosReceived = true;
        this.maybeEndOfStream();
      },
      onFatalError: (reason, detail) => {
        this.failOrFallback(reason, detail);
      },
    });
  }

  private evaluateVideoAbr(tp: TrackPipeline, sample: SegmentPumpSample): boolean {
    if (tp.kind !== 'video') return false;
    if (sample.bytes > 0 && sample.transferMs > 0) {
      this.abr.recordSample(sample.bytes, sample.transferMs, { cached: sample.cached });
      if (sample.cached && typeof sessionStorage !== 'undefined') {
        const est = this.abr.getEstimatedBandwidthBps();
        if (est > 0) {
          savePersistedAbrBandwidthBps(est);
        }
      }
    }
    // Cold server-side transcode misses are paced by encoder speed rather than
    // client bandwidth; never trigger ABR variant switches on MISS segments so
    // slow software encodes do not spiral into repeated cold down-switches.
    if (!sample.cached) return false;
    if (this.autoQuality && this.videoVariants.length > 1) {
      const targetIdx = this.abr.chooseVariant(
        this.videoVariants,
        this.activeVideoVariantIdx,
        tp.queue.getBufferedAheadSec(),
        sample.nowMs,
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
