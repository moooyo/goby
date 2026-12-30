import type {
  NativeStreamAudioTrackDTO,
  NativeStreamManifestDTO,
  NativeStreamTrackDTO,
  NativeStreamVideoVariantDTO,
} from '@goby/shared/nativeSdk';
import {
  loadPersistedAbrBandwidthBps,
  savePersistedAbrBandwidthBps,
  ThroughputAbrController,
} from './abr.ts';
import {
  createInitialMseFsmState,
  isTerminalPhase,
  MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
  transitionMseFsm,
  type MseFallbackDetail,
  type MseFsmEffect,
  type MseFsmEvent,
  type MseFsmState,
  type TrackKind,
} from './mseFsm.ts';
import {
  buildSegmentUrl,
  computeInitialPullPosition,
  findContiguousBufferedRange,
  isTimeBuffered,
  isTimeBufferedAcross,
  SeekCoordinator,
} from './seekCoordinator.ts';
import { MediaTransport } from './mediaTransport.ts';
import { decodeBase64InitMp4 } from './cmafSegmentPump.ts';
import {
  pumpTrackSegments,
  type SegmentPumpSample,
} from './segmentPump.ts';
import { pumpWasmAudioTrack } from './wasmAudioSegmentPump.ts';
import { PCM_BUFFER_AHEAD_SEC, PcmAudioEngine } from './pcmAudioEngine.ts';
import {
  BufferBudget,
  SourceBufferQueue,
  type SourceBufferQueueHost,
} from './sourceBufferQueue.ts';
import {
  detectNativeMseEngine,
  type DetectedMseEngine,
  type ManagedMediaSourceInstance,
} from './mseDetect.ts';
import {
  acquireSharedWasmAudioDecoder,
  releaseSharedWasmAudioDecoder,
  type WasmAudioDecoder,
  WasmAudioWorkerClient,
} from './wasmAudioClient.ts';

export { detectNativeMseEngine, type DetectedMseEngine };

export type NativeFallbackDetail = MseFallbackDetail;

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
  /** Optional factory for injecting a custom PcmAudioEngine (used in unit tests). */
  pcmAudioEngineFactory?: () => PcmAudioEngine;
  /** Initial Night Mode / Dialogue Boost state applied to Direct PCM AudioWorklet graph. */
  nightMode?: boolean;
  /** Optional debounce window (ms) for coalescing rapid consecutive unbuffered seeks. */
  rapidSeekDebounceMs?: number;
}

function trackMimeType(kind: TrackKind, codec: string): string {
  return `${kind}/mp4; codecs="${codec}"`;
}

const RESUME_BOUNDARY_SNAP_MS = 120;
const RESUME_BOUNDARY_NUDGE_MS = 50;
const MAX_RECORDED_SEG_ENDS = 256;

interface TrackPipeline {
  readonly kind: TrackKind;
  track: NativeStreamTrackDTO;
  readonly queue: SourceBufferQueue | null;
  readonly pcmEngine: PcmAudioEngine | null;
  knownSegCount: number | null;
  lastCompletedSegEndMs: number | null;
  readonly completedSegEndsMs: Set<number>;
  abortController: AbortController | null;
  streamingPromise: Promise<void> | null;
}

/**
 * Lightweight native MSE / Safari ManagedMediaSource player driven directly by
 * Goby's progressive CMAF HTTP stream.
 *
 * Acts as a clean side-effect interpreter over the pure lifecycle Finite State
 * Machine (`mseFsm.ts`), delegating SourceBuffer serialization/eviction
 * (`SourceBufferQueue`), streaming fetch/framing (`pumpTrackSegments`), ABR
 * selection (`ThroughputAbrController`), and PTS/IDR gap coordination
 * (`SeekCoordinator`) to focused modules.
 */
export class NativeMediaFramePlayer {
  private readonly video: HTMLVideoElement;
  private readonly manifest: NativeStreamManifestDTO;
  private readonly resolveUrl: (rawPath: string) => string;
  private readonly startSec: number;
  private readonly parallelDownloads: number;
  private readonly onBytes?: (bytes: number) => void;
  private readonly leadSec: number;
  private readonly elementDurationSec: number;
  private readonly rapidSeekDebounceMs: number;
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
  private readonly pcmAudioEngineFactory?: () => PcmAudioEngine;
  private readonly engine: DetectedMseEngine;

  private readonly videoVariants: NativeStreamVideoVariantDTO[];
  private readonly audioTracks: NativeStreamAudioTrackDTO[];
  private readonly initialAudioTrack: NativeStreamTrackDTO | undefined;
  private readonly abr = new ThroughputAbrController();
  private readonly fetchStore = new MediaTransport();
  private readonly budget: BufferBudget;
  private readonly seekCoordinator: SeekCoordinator;
  private readonly queueHost: SourceBufferQueueHost;

  private fsm: MseFsmState;
  private readonly eventQueue: MseFsmEvent[] = [];
  private isDispatching = false;
  private mediaSource: ManagedMediaSourceInstance | MediaSource | null = null;
  private objectUrl: string | null = null;
  private tracks: TrackPipeline[] = [];
  private readonly prefetchedUrls: Record<TrackKind, string[]> = { video: [], audio: [] };
  private seekDebounceTimer: ReturnType<typeof setTimeout> | null = null;
  private autoQuality = true;
  private mmsStreamingAllowed = true;
  private nightMode = false;

  constructor(opts: NativeMediaFramePlayerOptions, engine: DetectedMseEngine) {
    this.video = opts.video;
    this.manifest = opts.manifest;
    this.resolveUrl = opts.resolveUrl;
    this.startSec = Math.max(0, opts.startSec ?? 0);
    this.parallelDownloads = opts.parallelDownloads ?? 1;
    this.onBytes = opts.onBytes;
    this.nightMode = Boolean(opts.nightMode);
    const prerollMs = this.manifest.preroll_ms;
    this.leadSec =
      typeof prerollMs === 'number' && Number.isFinite(prerollMs) && prerollMs > 0
        ? prerollMs / 1000
        : 0;
    const logicalDurationSec =
      this.manifest.duration_ms > 0 ? this.manifest.duration_ms / 1000 : 0;
    this.elementDurationSec =
      logicalDurationSec > 0 ? logicalDurationSec + this.leadSec : 0;
    this.rapidSeekDebounceMs = Math.max(
      0,
      opts.rapidSeekDebounceMs ?? MSE_DEFAULT_RAPID_SEEK_DEBOUNCE_MS,
    );
    this.onReady = opts.onReady;
    this.onVideoVariantChanged = opts.onVideoVariantChanged;
    this.onAudioTrackChanged = opts.onAudioTrackChanged;
    this.onFallback = opts.onFallback;
    this.onError = opts.onError;
    this.wasmAudio = opts.wasmAudioDecoder ?? null;
    this.usesPooledWasmAudio = !opts.wasmAudioDecoder;
    this.pcmAudioEngineFactory = opts.pcmAudioEngineFactory;
    this.engine = engine;
    this.budget = new BufferBudget(engine.kind);
    this.seekCoordinator = new SeekCoordinator();

    this.videoVariants = (opts.manifest.video_variants ?? []).filter(
      (v) => engine.ctor.isTypeSupported(trackMimeType('video', v.codec)),
    );
    this.audioTracks = (opts.manifest.audio_tracks ?? []).filter(
      (a) => engine.ctor.isTypeSupported(trackMimeType('audio', a.codec)),
    );
    const requestedAudio =
      opts.initialAudioTrackIdx !== undefined
        ? this.audioTracks.find((a) => a.index === opts.initialAudioTrackIdx)
        : undefined;
    const defaultAudio =
      requestedAudio ?? this.audioTracks.find((a) => a.is_default) ?? this.audioTracks[0];
    const initialAudioTrackIdx = defaultAudio ? defaultAudio.index : -1;
    this.initialAudioTrack = requestedAudio
      ? {
          codec: requestedAudio.codec,
          init_url: requestedAudio.init_url,
          init_mp4_b64: requestedAudio.init_mp4_b64,
          segment_url_template: requestedAudio.segment_url_template,
          seek_url_template: requestedAudio.seek_url_template,
          wasm_raw: requestedAudio.wasm_raw,
          channels: requestedAudio.channels,
          timestamp_offset_ms: requestedAudio.timestamp_offset_ms,
        }
      : opts.manifest.audio;

    this.fsm = createInitialMseFsmState({
      hasVideo: Boolean(this.manifest.video),
      hasAudio: Boolean(this.initialAudioTrack),
      startSec: this.startSec + this.leadSec,
      initialVideoVariantIdx: 0,
      initialAudioTrackIdx,
    });

    this.queueHost = {
      budget: this.budget,
      isDestroyed: () => this.isTerminal(),
      getMediaSourceReadyState: () => this.mediaSource?.readyState ?? null,
      getCurrentTime: () => this.video.currentTime,
      isStreamingAllowed: () => this.mmsStreamingAllowed,
      evictSiblingTracksBehind: (exclude, nowSec, behindWindow) => {
        let evicted = false;
        for (const other of this.tracks) {
          if (other.queue && other.queue !== exclude && other.queue.evictBehind(nowSec, behindWindow)) {
            evicted = true;
          }
        }
        return evicted;
      },
      evictSiblingTracksForward: (exclude, nowSec, keepAheadSec) => {
        let evicted = false;
        for (const other of this.tracks) {
          if (
            other.queue &&
            other.queue !== exclude &&
            other.queue.evictForwardAndRewind(nowSec, keepAheadSec)
          ) {
            evicted = true;
          }
        }
        return evicted;
      },
      onForwardEvictionStarted: (queue) => {
        const tp = this.tracks.find((t) => t.queue === queue);
        if (!tp || !tp.queue) return;
        this.dispatch({
          type: 'TRACK_ABORT_FOR_EVICTION',
          track: tp.kind,
          resetInit: tp.queue.hasPendingInitOrChangeType(),
        });
      },
      onForwardEvictionRewind: (queue, cutoffSec) => {
        const tp = this.tracks.find((t) => t.queue === queue);
        if (!tp) return;
        this.dispatchTrackResume(tp, cutoffSec, 'rewind');
      },
      onAfterUpdateEnd: (queue) => {
        if (this.seekCoordinator.isStallPendingGapCheck()) {
          this.tryJumpBufferGap();
        }
        const tp = this.tracks.find((t) => t.queue === queue);
        if (tp && tp.queue) {
          this.dispatch({
            type: 'TRACK_QUEUE_IDLE',
            track: tp.kind,
            epoch: this.fsm.tracks[tp.kind].epoch,
            queueIdle: tp.queue.isIdle(),
          });
        }
      },
      onFatalError: (msg) => {
        this.dispatchPlayerFailure(msg);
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
    return this.fsm.activeVideoVariantIdx;
  }

  getActiveAudioTrackIndex(): number {
    return this.fsm.activeAudioTrackIdx;
  }

  /**
   * Switches video quality in-place without tearing down the session or
   * interrupting audio playback. Pass 'auto' to re-enable EWMA ABR, or a
   * variant ID / numeric index from `getVideoVariants()`.
   * Returns true if handled via hot-switch, false if caller should renegotiate.
   */
  selectVideoVariant(target: string | number): boolean {
    if (this.isTerminal()) return false;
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
    if (this.isTerminal() || this.fsm.tracks.audio.phase === 'disabled') {
      return false;
    }
    const target = this.audioTracks.find((a) => a.index === trackIndex);
    if (!target) {
      return false;
    }
    const audioPipeline = this.tracks.find((t) => t.kind === 'audio');
    if (!audioPipeline && this.fsm.phase !== 'opening') {
      return false;
    }
    if (
      this.fsm.activeAudioTrackIdx === target.index &&
      this.fsm.pendingAudioTrackIdx === null
    ) {
      return true;
    }

    const nextMime = trackMimeType('audio', target.codec);
    if (audioPipeline?.pcmEngine) {
      // Direct-PCM pipeline has no MSE audio SourceBuffer; hot-switch only across
      // wasm_raw tracks and let the caller renegotiate when switching to CMAF audio.
      if (!target.wasm_raw) {
        return false;
      }
    } else if (audioPipeline?.queue) {
      if (Boolean(audioPipeline.track.wasm_raw) !== Boolean(target.wasm_raw)) {
        return false;
      }
      if (!audioPipeline.queue.canChangeType(nextMime)) {
        return false;
      }
    } else {
      // While phase === 'opening' (before sourceopen builds TrackPipelines), validate
      // against the initial/pending audio track so cross-pipeline (wasm_raw <-> CMAF)
      // or incompatible CMAF codec switches cleanly renegotiate instead of stalling.
      const baseTrack = this.initialAudioTrack;
      if (!baseTrack) {
        return false;
      }
      const pendingTrack =
        this.fsm.pendingAudioTrackIdx !== null
          ? this.audioTracks.find((a) => a.index === this.fsm.pendingAudioTrackIdx)
          : undefined;
      if (
        Boolean(baseTrack.wasm_raw) !== Boolean(target.wasm_raw) ||
        (pendingTrack && Boolean(pendingTrack.wasm_raw) !== Boolean(target.wasm_raw))
      ) {
        return false;
      }
      if (!baseTrack.wasm_raw) {
        const baseMime = trackMimeType('audio', baseTrack.codec);
        const pendingMime = pendingTrack ? trackMimeType('audio', pendingTrack.codec) : baseMime;
        const supportsChangeType =
          typeof SourceBuffer === 'function' &&
          typeof SourceBuffer.prototype?.changeType === 'function';
        if ((nextMime !== baseMime || nextMime !== pendingMime) && !supportsChangeType) {
          return false;
        }
      }
    }

    if (this.fsm.phase === 'opening') {
      this.abortPrefetchedTrack('audio');
    }

    const nowSec = Math.max(0, this.video.currentTime);
    this.dispatch({
      type: 'SWITCH_AUDIO_TRACK',
      audioTrackIdx: target.index,
      currentTimeSec: nowSec,
      replaceFromSec: Math.max(0, nowSec - 0.1),
    });
    return true;
  }

  attach(): void {
    this.dispatch({ type: 'START' });
  }

  isDirectPcmActive(): boolean {
    return this.tracks.some((tp) => tp.pcmEngine !== null);
  }

  isDirectPcmPending(): boolean {
    return (
      this.fsm.phase === 'opening' &&
      Boolean(
        this.manifest.video &&
          this.initialAudioTrack?.wasm_raw &&
          this.isDirectPcmRuntimeSupported(),
      )
    );
  }

  setNightMode(enabled: boolean): boolean {
    this.nightMode = Boolean(enabled);
    if (this.isTerminal()) return true;
    let ok = true;
    for (const tp of this.tracks) {
      if (tp.pcmEngine && !tp.pcmEngine.setNightMode(this.nightMode)) {
        ok = false;
      }
    }
    return ok;
  }

  destroy(): void {
    this.dispatch({ type: 'DESTROY' });
  }

  private isTerminal(): boolean {
    return isTerminalPhase(this.fsm.phase);
  }

  private dispatch(event: MseFsmEvent): void {
    this.eventQueue.push(event);
    if (this.isDispatching) {
      return;
    }
    this.isDispatching = true;
    try {
      while (this.eventQueue.length > 0) {
        const nextEvent = this.eventQueue.shift()!;
        const { state, effects } = transitionMseFsm(this.fsm, nextEvent);
        this.fsm = state;
        const startingTracks = new Set<TrackKind>();
        for (const effect of effects) {
          if (effect.type === 'START_TRACK_PUMP') {
            startingTracks.add(effect.track);
          }
        }
        for (const effect of effects) {
          this.runEffect(effect, startingTracks);
        }
      }
    } finally {
      this.isDispatching = false;
    }
  }

  private runEffect(effect: MseFsmEffect, startingTracks?: ReadonlySet<TrackKind>): void {
    switch (effect.type) {
      case 'ATTACH_MEDIA_SOURCE': {
        this.attachMediaSource();
        return;
      }

      case 'CLEAR_SEEK_TIMER': {
        this.clearSeekTimer();
        return;
      }

      case 'SCHEDULE_SEEK_TIMER': {
        const { intentId, pendingSec } = this.fsm.seek;
        if (effect.intentId !== intentId || pendingSec === null) return;
        this.seekDebounceTimer = setTimeout(() => {
          if (this.fsm.seek.intentId !== intentId || this.fsm.seek.pendingSec === null) return;
          this.seekDebounceTimer = null;
          this.dispatch({
            type: 'SEEK_TIMER_FIRED',
            intentId,
            buffered: this.isTargetBuffered(pendingSec),
            videoBuffered: this.isVideoTargetBuffered(pendingSec),
            nowMs: performance.now(),
          });
        }, effect.delayMs);
        return;
      }

      case 'ABORT_ACTIVE_PUMPS': {
        for (const kind of effect.tracks) {
          const tp = this.tracks.find((t) => t.kind === kind);
          if (tp) {
            tp.abortController?.abort();
            tp.abortController = null;
          }
        }
        return;
      }

      case 'RESET_BUFFERS_AND_SEEK': {
        if (this.isTerminal() || effect.intentId !== this.fsm.seek.intentId) return;
        this.seekCoordinator.markStallPendingGapCheck(true);
        const hasWasmAudio = this.tracks.some((t) => Boolean(t.track.wasm_raw));
        if (hasWasmAudio) {
          // Bump worker epoch so queued stale GBRA transcodes are skipped immediately.
          this.wasmAudio?.reset();
        }
        for (const tp of this.tracks) {
          if (tp.pcmEngine) {
            tp.pcmEngine.flush(effect.targetSec);
          }
        }
        return;
      }

      case 'VERIFY_BUFFERED_SUPPLY': {
        if (this.isTerminal()) return;
        this.ensureBufferedSupply(effect.targetSec, startingTracks);
        return;
      }

      case 'START_TRACK_PUMP': {
        if (this.isTerminal() || effect.epoch !== this.fsm.tracks[effect.track].epoch) {
          return;
        }
        const tp = this.tracks.find((t) => t.kind === effect.track);
        if (!tp) return;
        this.executeStartTrackPump(tp, effect);
        return;
      }

      case 'FINALIZE_END_OF_STREAM': {
        if (!this.fsm.endOfStreamSignaled) return;
        if (!this.mediaSource || this.mediaSource.readyState !== 'open') return;
        try {
          this.mediaSource.endOfStream();
        } catch {
          // Ignore if already ended.
        }
        return;
      }

      case 'NOTIFY_READY': {
        if (this.isTerminal()) return;
        this.onReady?.();
        return;
      }

      case 'NOTIFY_VIDEO_VARIANT_CHANGED': {
        if (this.isTerminal()) return;
        const variant = this.videoVariants[effect.variantIdx];
        if (variant) {
          this.onVideoVariantChanged?.(variant, effect.variantIdx);
        }
        return;
      }

      case 'NOTIFY_AUDIO_TRACK_CHANGED': {
        if (this.isTerminal()) return;
        const track = this.audioTracks.find((a) => a.index === effect.audioTrackIdx);
        if (track) {
          this.onAudioTrackChanged?.(track);
        }
        return;
      }

      case 'TEARDOWN_RESOURCES': {
        this.teardownResources();
        return;
      }

      case 'NOTIFY_FALLBACK': {
        this.onFallback?.(effect.reason, effect.detail);
        return;
      }

      case 'NOTIFY_ERROR': {
        this.onError?.(effect.message, effect.detail);
        return;
      }
    }
  }

  private attachMediaSource(): void {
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

  private teardownResources(): void {
    this.clearSeekTimer();
    this.seekCoordinator.destroy();
    this.prefetchedUrls.video.length = 0;
    this.prefetchedUrls.audio.length = 0;
    this.fetchStore.abortAllPrefetches();

    this.video.removeEventListener('seeking', this.handleVideoSeeking);
    this.video.removeEventListener('timeupdate', this.handleVideoTimeUpdate);
    this.video.removeEventListener('playing', this.handleVideoPlaying);
    this.video.removeEventListener('waiting', this.handleVideoStall);
    this.video.removeEventListener('stalled', this.handleVideoStall);

    for (const tp of this.tracks) {
      tp.abortController?.abort();
      tp.abortController = null;
      tp.queue?.destroy();
      tp.pcmEngine?.dispose();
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

  private clearSeekTimer(): void {
    if (this.seekDebounceTimer !== null) {
      clearTimeout(this.seekDebounceTimer);
      this.seekDebounceTimer = null;
    }
  }

  private getTrackBuffered(tp: TrackPipeline): TimeRanges {
    return tp.pcmEngine ? tp.pcmEngine.getBufferedTimeRanges() : tp.queue!.sourceBuffer.buffered;
  }

  private isTargetBuffered(targetSec: number): boolean {
    if (this.tracks.length === 0) return false;
    return isTimeBufferedAcross(
      this.tracks.map((tp) => this.getTrackBuffered(tp)),
      targetSec,
    );
  }

  private isVideoTargetBuffered(targetSec: number): boolean {
    const videoTp = this.tracks.find((tp) => tp.kind === 'video');
    if (!videoTp) return false;
    return isTimeBuffered(this.getTrackBuffered(videoTp), targetSec);
  }

  private resolveTrackDtoForEffect(
    kind: TrackKind,
    variantIdx: number | undefined,
    audioTrackIdx: number | undefined,
    fallback: NativeStreamTrackDTO,
  ): NativeStreamTrackDTO {
    if (kind === 'video' && variantIdx !== undefined) {
      const variant = this.videoVariants[variantIdx];
      if (variant) {
        return {
          codec: variant.codec,
          init_url: variant.init_url,
          init_mp4_b64: variant.init_mp4_b64,
          segment_url_template: variant.segment_url_template,
          seek_url_template: variant.seek_url_template,
          timestamp_offset_ms: variant.timestamp_offset_ms,
        };
      }
    }
    if (kind === 'audio' && audioTrackIdx !== undefined) {
      const target = this.audioTracks.find((a) => a.index === audioTrackIdx);
      if (target) {
        return {
          codec: target.codec,
          init_url: target.init_url,
          init_mp4_b64: target.init_mp4_b64,
          segment_url_template: target.segment_url_template,
          seek_url_template: target.seek_url_template,
          wasm_raw: target.wasm_raw,
          channels: target.channels,
          timestamp_offset_ms: target.timestamp_offset_ms,
        };
      }
    }
    return fallback;
  }

  private executeStartTrackPump(
    tp: TrackPipeline,
    effect: Extract<MseFsmEffect, { type: 'START_TRACK_PUMP' }>,
  ): void {
    const state = this.mediaSource?.readyState;
    if (state !== 'open' && state !== 'ended') return;

    switch (effect.mode) {
      case 'initial': {
        const nextTrack = this.resolveTrackDtoForEffect(
          tp.kind,
          effect.variantIdx,
          effect.audioTrackIdx,
          tp.track,
        );
        const nextMime = trackMimeType(tp.kind, nextTrack.codec);
        const startMs = Math.round(this.startSec * 1000);
        this.restartSingleTrack(tp, nextTrack, nextMime, startMs, null, null, effect.epoch);
        return;
      }

      case 'seek': {
        const nextTrack = this.resolveTrackDtoForEffect(
          tp.kind,
          effect.variantIdx,
          effect.audioTrackIdx,
          tp.track,
        );
        const nextMime = trackMimeType(tp.kind, nextTrack.codec);
        const targetMs = this.elementSecToLogicalMs(effect.startSec);
        this.restartSingleTrack(
          tp,
          nextTrack,
          nextMime,
          targetMs,
          null,
          effect.startSec,
          effect.epoch,
        );
        return;
      }

      case 'switch': {
        const nextTrack = this.resolveTrackDtoForEffect(
          tp.kind,
          effect.variantIdx,
          effect.audioTrackIdx,
          tp.track,
        );
        const nextMime = trackMimeType(tp.kind, nextTrack.codec);
        if (tp.kind === 'video') {
          this.abr.markSwitched(performance.now());
        }
        const liveNowSec = Math.max(0, this.video.currentTime);
        const replaceFromSec =
          effect.replaceFromSec !== undefined
            ? effect.replaceFromSec
            : tp.kind === 'video'
              ? liveNowSec + 0.4
              : Math.max(0, liveNowSec - 0.1);
        const pullFromSec =
          effect.replaceFromSec !== undefined ? effect.startSec : liveNowSec;
        this.restartSingleTrack(
          tp,
          nextTrack,
          nextMime,
          this.elementSecToLogicalMs(pullFromSec),
          replaceFromSec,
          null,
          effect.epoch,
        );
        return;
      }

      case 'resume': {
        this.resumeTrackPipeline(tp, effect.startSec, effect.epoch);
        return;
      }

      case 'rewind': {
        this.rewindTrackPipeline(tp, effect.startSec, effect.epoch);
        return;
      }
    }
  }

  private abortPrefetchedTrack(kind: TrackKind): void {
    const urls = this.prefetchedUrls[kind];
    if (urls.length === 0) return;
    for (const url of urls) {
      this.fetchStore.abortPrefetch(url);
    }
    urls.length = 0;
  }

  private prefetchInitialTracks(): void {
    const startMs = Math.round(this.startSec * 1000);
    const initialTracks: Array<{ readonly kind: TrackKind; readonly track: NativeStreamTrackDTO }> =
      [];
    if (this.manifest.video) initialTracks.push({ kind: 'video', track: this.manifest.video });
    if (this.initialAudioTrack) {
      initialTracks.push({ kind: 'audio', track: this.initialAudioTrack });
    }

    for (const { kind, track } of initialTracks) {
      if (track.wasm_raw) {
        this.getWasmAudioDecoder().prewarm?.();
      } else {
        const inlinedInit = decodeBase64InitMp4(track.init_mp4_b64);
        if (inlinedInit) {
          if (track.init_url) {
            try {
              this.fetchStore.setCachedInit(this.resolveUrl(track.init_url), inlinedInit);
            } catch {
              // Ignore invalid init_url when inlined init_mp4_b64 is already present.
            }
          }
        } else if (track.init_url) {
          try {
            const initUrl = this.resolveUrl(track.init_url);
            this.fetchStore.prefetchInit(initUrl);
            this.prefetchedUrls[kind].push(initUrl);
          } catch {
            // Defer invalid URL error handling to pumpTrackSegments after sourceopen.
          }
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
        this.prefetchedUrls[kind].push(segUrl);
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

  private trackTimestampOffsetSec(track: NativeStreamTrackDTO): number {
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
    if (!variant || this.fsm.tracks.video.phase === 'disabled') return false;
    const videoPipeline = this.tracks.find((t) => t.kind === 'video');
    if (!videoPipeline && this.fsm.phase !== 'opening') return false;
    if (
      idx === this.fsm.activeVideoVariantIdx &&
      this.fsm.pendingVideoVariantIdx === null
    ) {
      return true;
    }

    const nextMime = trackMimeType('video', variant.codec);
    if (videoPipeline?.queue && !videoPipeline.queue.canChangeType(nextMime)) {
      return false;
    }

    if (this.fsm.phase === 'opening') {
      this.abortPrefetchedTrack('video');
    }

    const nowSec = Math.max(0, this.video.currentTime);
    const aheadSec = videoPipeline?.queue ? videoPipeline.queue.getBufferedAheadSec() : 0;
    // On conservative ABR upgrades, preserve a 1.2s-3.5s buffered cushion and
    // transition cleanly at the upcoming boundary instead of flushing at +0.4s.
    const replaceFromSec = isAutoUpgrade
      ? nowSec + Math.min(3.5, Math.max(1.2, aheadSec - 0.5))
      : nowSec + 0.4;
    const pullFromSec = isAutoUpgrade ? replaceFromSec : nowSec;
    this.dispatch({
      type: 'SWITCH_VIDEO_VARIANT',
      variantIdx: idx,
      currentTimeSec: nowSec,
      isAutoUpgrade,
      replaceFromSec,
      pullFromSec,
    });
    return true;
  }

  private handleVideoPlaying = (): void => {
    this.dispatch({ type: 'PLAYING' });
    this.seekCoordinator.onPlaying(this.video.currentTime);
  };

  private handleVideoStall = (): void => {
    if (this.isTerminal()) return;
    this.seekCoordinator.markStallPendingGapCheck(true);
    this.tryJumpBufferGap();
    if (this.tracks.length > 0 && this.isTargetBuffered(this.video.currentTime)) {
      this.ensureBufferedSupply(this.video.currentTime);
    }
  };

  private tryJumpBufferGap(): boolean {
    if (this.isTerminal() || this.tracks.length === 0) return false;
    const buffers = this.tracks.map((tp) => this.getTrackBuffered(tp));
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
    if (this.isTerminal() || this.tracks.length === 0) return;
    const nowSec = Math.max(0, this.video.currentTime);
    for (const tp of this.tracks) {
      const trackState = this.fsm.tracks[tp.kind];
      const pumpActive = trackState.phase === 'pumping';
      const eosReceived = trackState.phase === 'eos';
      const supplyCursorSec = trackState.supplyCursorSec;
      const br = this.getTrackBuffered(tp);
      const span = findContiguousBufferedRange(br, nowSec, 0.5);
      if (!span) {
        if (
          !pumpActive ||
          supplyCursorSec === null ||
          Math.abs(supplyCursorSec - nowSec) > 0.5
        ) {
          this.dispatchTrackResume(tp, nowSec, 'resume');
        } else if (tp.pcmEngine) {
          tp.pcmEngine.wakeBackpressure();
        } else if (tp.queue) {
          tp.queue.wakeBackpressure();
          tp.queue.drain();
        }
        continue;
      }
      const effectiveEnd = tp.queue
        ? tp.queue.getContiguousPendingEndSec(span.end)
        : span.end;
      const hasTrailingIsland =
        br.length > 0 && br.end(br.length - 1) > effectiveEnd + 0.05;
      const reachesEnd =
        !hasTrailingIsland &&
        (this.elementDurationSec <= 0 || effectiveEnd >= this.elementDurationSec - 0.5);
      if (
        (eosReceived && !reachesEnd) ||
        !pumpActive ||
        (supplyCursorSec !== null && supplyCursorSec > effectiveEnd + 0.5)
      ) {
        this.dispatchTrackResume(tp, effectiveEnd, 'resume');
      } else if (tp.pcmEngine) {
        tp.pcmEngine.wakeBackpressure();
      } else if (tp.queue) {
        tp.queue.wakeBackpressure();
        tp.queue.drain();
      }
    }
  };

  private handleEndStreaming = (): void => {
    this.mmsStreamingAllowed = false;
  };

  private isDirectPcmRuntimeSupported(): boolean {
    return Boolean(this.pcmAudioEngineFactory) || PcmAudioEngine.isSupported();
  }

  private canUseDirectPcmForTrack(track: NativeStreamTrackDTO): boolean {
    return Boolean(
      this.manifest.video &&
        track.wasm_raw &&
        this.isDirectPcmRuntimeSupported() &&
        this.wasmAudio?.directPcmSupported &&
        typeof this.wasmAudio.decodePcm === 'function',
    );
  }

  private handleSourceOpen = (): void => {
    if (this.isTerminal() || !this.mediaSource) return;

    const audioTrack = this.initialAudioTrack;
    if (this.manifest.video && audioTrack?.wasm_raw && this.isDirectPcmRuntimeSupported()) {
      const decoder = this.getWasmAudioDecoder();
      if (
        !decoder.directPcmSupported &&
        typeof decoder.waitForPrewarm === 'function' &&
        !decoder.isPrewarmSettled?.()
      ) {
        void this.initializeWithAsyncPrewarm(audioTrack);
        return;
      }
      if (this.canUseDirectPcmForTrack(audioTrack)) {
        void this.initializeDirectPcmAndFinishSourceOpen(audioTrack);
        return;
      }
    }

    this.finishSourceOpen(null);
  };

  private async initializeWithAsyncPrewarm(audioTrack: NativeStreamTrackDTO): Promise<void> {
    try {
      await this.wasmAudio?.waitForPrewarm?.(250);
    } catch {
      // Fall back to FLAC-in-MSE if prewarm fails.
    }
    if (this.isTerminal() || !this.mediaSource) return;
    if (this.canUseDirectPcmForTrack(audioTrack)) {
      await this.initializeDirectPcmAndFinishSourceOpen(audioTrack);
      return;
    }
    this.finishSourceOpen(null);
  }

  private async initializeDirectPcmAndFinishSourceOpen(
    audioTrack: NativeStreamTrackDTO,
  ): Promise<void> {
    const engine = this.pcmAudioEngineFactory
      ? this.pcmAudioEngineFactory()
      : new PcmAudioEngine();
    if (this.nightMode) {
      engine.setNightMode(true);
    }
    try {
      await engine.init(this.video, 48_000, audioTrack.channels ?? 2);
    } catch {
      // AudioWorklet initialization failed (e.g. CSP or suspended AudioContext policy);
      // fall back cleanly to FLAC-in-MSE before adding SourceBuffers.
      engine.dispose();
      if (this.isTerminal() || !this.mediaSource) return;
      this.finishSourceOpen(null);
      return;
    }
    if (this.isTerminal() || !this.mediaSource) {
      engine.dispose();
      return;
    }
    this.finishSourceOpen(engine);
  }

  private finishSourceOpen(pcmEngine: PcmAudioEngine | null): void {
    if (this.isTerminal() || !this.mediaSource) {
      pcmEngine?.dispose();
      return;
    }
    try {
      if (this.elementDurationSec > 0) {
        this.mediaSource.duration = this.elementDurationSec;
      }
      this.tracks = [];
      if (this.manifest.video) {
        this.tracks.push(this.createTrackPipeline('video', this.manifest.video));
      }
      if (this.initialAudioTrack) {
        if (pcmEngine) {
          this.tracks.push(
            this.createPcmAudioTrackPipeline(this.initialAudioTrack, pcmEngine),
          );
        } else {
          this.tracks.push(this.createTrackPipeline('audio', this.initialAudioTrack));
        }
      } else {
        pcmEngine?.dispose();
      }
    } catch (err) {
      pcmEngine?.dispose();
      const msg = err instanceof Error ? err.message : 'Failed to initialize SourceBuffers';
      this.dispatchPlayerFailure(msg);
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

    this.dispatch({ type: 'SOURCE_OPEN', audioMseBacked: !pcmEngine });
  }

  private createTrackPipeline(kind: TrackKind, track: NativeStreamTrackDTO): TrackPipeline {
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
      pcmEngine: null,
      knownSegCount: null,
      lastCompletedSegEndMs: null,
      completedSegEndsMs: new Set<number>(),
      abortController: null,
      streamingPromise: null,
    };
  }

  private createPcmAudioTrackPipeline(
    track: NativeStreamTrackDTO,
    pcmEngine: PcmAudioEngine,
  ): TrackPipeline {
    return {
      kind: 'audio',
      track,
      queue: null,
      pcmEngine,
      knownSegCount: null,
      lastCompletedSegEndMs: null,
      completedSegEndsMs: new Set<number>(),
      abortController: null,
      streamingPromise: null,
    };
  }

  private dispatchTrackResume(
    tp: TrackPipeline,
    startSec: number,
    mode: 'resume' | 'rewind',
  ): void {
    this.dispatch({
      type: 'TRACK_RESUME',
      track: tp.kind,
      startSec,
      mode,
      resetInit: tp.queue ? tp.queue.hasPendingInitOrChangeType() : false,
    });
  }

  private handleVideoSeeking = (): void => {
    if (this.isTerminal() || this.tracks.length === 0) return;
    const targetSec = this.video.currentTime;
    if (this.seekCoordinator.shouldIgnoreSeeking(targetSec) !== null) {
      return;
    }
    this.dispatch({
      type: 'SEEK_REQUESTED',
      targetSec,
      nowMs: performance.now(),
      buffered: this.isTargetBuffered(targetSec),
      videoBuffered: this.isVideoTargetBuffered(targetSec),
      debounceMs: this.rapidSeekDebounceMs,
    });
  };

  /**
   * Verifies that every active track has valid forward supply past the
   * contiguous buffered range covering `targetSec`. Resumes only orphaned or
   * disjoint lanes at their own contiguous buffer end without re-fetching
   * already-buffered segments or disturbing healthy sibling tracks.
   */
  private ensureBufferedSupply(
    targetSec: number,
    skipTracks?: ReadonlySet<TrackKind>,
  ): void {
    if (this.isTerminal() || this.tracks.length === 0) return;
    for (const tp of this.tracks) {
      if (skipTracks?.has(tp.kind)) continue;
      const trackState = this.fsm.tracks[tp.kind];
      const pumpActive = trackState.phase === 'pumping';
      const eosReceived = trackState.phase === 'eos';
      const supplyCursorSec = trackState.supplyCursorSec;
      const br = this.getTrackBuffered(tp);
      const span = findContiguousBufferedRange(br, targetSec);
      if (!span) {
        if (!pumpActive && !eosReceived) {
          this.dispatchTrackResume(tp, targetSec, 'resume');
        }
        continue;
      }

      const effectiveEnd = tp.queue
        ? tp.queue.getContiguousPendingEndSec(span.end)
        : span.end;
      const hasTrailingIsland =
        br.length > 0 && br.end(br.length - 1) > effectiveEnd + 0.05;
      const reachesEnd =
        !hasTrailingIsland &&
        (this.elementDurationSec <= 0 || effectiveEnd >= this.elementDurationSec - 0.5);

      if (eosReceived && reachesEnd) {
        continue;
      }

      const hasAlignedActiveSupply =
        pumpActive &&
        tp.abortController !== null &&
        !tp.abortController.signal.aborted &&
        supplyCursorSec !== null &&
        supplyCursorSec >= span.start - 0.5 &&
        supplyCursorSec <= effectiveEnd + 0.5;
      if (hasAlignedActiveSupply) {
        if (tp.pcmEngine) {
          tp.pcmEngine.wakeBackpressure();
        } else {
          tp.queue?.wakeBackpressure();
        }
        continue;
      }

      this.dispatchTrackResume(tp, effectiveEnd, 'resume');
    }
  }

  private resumeTrackPipeline(
    tp: TrackPipeline,
    elementSec: number,
    epoch: number,
  ): void {
    let fromMs = this.elementSecToLogicalMs(elementSec);
    if (fromMs > 0) {
      let snapped = false;
      if (tp.completedSegEndsMs.has(fromMs)) {
        snapped = true;
      } else {
        let bestEndMs: number | null = null;
        for (const segEndMs of tp.completedSegEndsMs) {
          if (
            segEndMs > fromMs &&
            segEndMs - fromMs <= RESUME_BOUNDARY_SNAP_MS &&
            (bestEndMs === null || segEndMs < bestEndMs)
          ) {
            bestEndMs = segEndMs;
          }
        }
        if (bestEndMs !== null) {
          fromMs = bestEndMs;
          snapped = true;
        }
      }
      // If span.end fell slightly short of the last buffered segment's exact end
      // (frame/PTS rounding) and no exact boundary matched, nudge slightly past
      // span.end so `at.m4s?from_ms=` advances to the next segment instead of
      // re-downloading the last already-buffered segment.
      if (!snapped) {
        const gridMs = this.manifest.grid_duration_ms;
        const onGridBoundary = gridMs > 0 && fromMs % gridMs === 0;
        if (!onGridBoundary) {
          const nudged = fromMs + RESUME_BOUNDARY_NUDGE_MS;
          fromMs =
            this.manifest.duration_ms > 0
              ? Math.min(nudged, Math.max(fromMs, this.manifest.duration_ms - 1))
              : nudged;
        }
      }
    }

    if (tp.pcmEngine) {
      tp.pcmEngine.wakeBackpressure();
      this.launchSegmentPump(tp, fromMs, epoch);
      return;
    }

    tp.queue!.resetForRestart({
      nextMimeType: tp.queue!.getMimeType(),
      trackChanged: false,
      removeForwardFromSec: null,
      removeForwardEndSec: this.getRemoveForwardEndSec(),
      evictDisjointAroundSec: null,
      nextTimestampOffsetSec: this.trackTimestampOffsetSec(tp.track),
      appendWindowEndSec: this.elementDurationSec > 0 ? this.elementDurationSec : null,
    });

    this.launchSegmentPump(tp, fromMs, epoch);
  }

  private handleVideoTimeUpdate = (): void => {
    if (this.isTerminal()) return;
    const nowSec = this.video.currentTime;
    for (const tp of this.tracks) {
      // PcmAudioEngine binds its own timeupdate listener; only notify MSE queues here.
      tp.queue?.onTimeUpdate(nowSec);
    }
  };

  private restartSingleTrack(
    tp: TrackPipeline,
    nextTrack: NativeStreamTrackDTO,
    nextMimeType: string,
    fromMs: number,
    removeForwardFromSec: number | null,
    evictDisjointAroundSec: number | null,
    epoch: number,
  ): void {
    const trackChanged =
      (tp.queue ? nextMimeType !== tp.queue.getMimeType() : nextTrack.codec !== tp.track.codec) ||
      nextTrack.init_url !== tp.track.init_url ||
      nextTrack.init_mp4_b64 !== tp.track.init_mp4_b64 ||
      nextTrack.segment_url_template !== tp.track.segment_url_template ||
      this.trackTimestampOffsetSec(nextTrack) !== this.trackTimestampOffsetSec(tp.track);
    tp.abortController?.abort();
    if (trackChanged) {
      tp.knownSegCount = null;
      tp.lastCompletedSegEndMs = null;
      tp.completedSegEndsMs.clear();
    }
    tp.track = nextTrack;

    if (tp.pcmEngine) {
      const targetSec = fromMs / 1000 + this.leadSec;
      const requestedCh = nextTrack.channels ?? 2;
      const reconfigured =
        requestedCh > tp.pcmEngine.getChannels() &&
        tp.pcmEngine.getMaxChannels() > tp.pcmEngine.getChannels() &&
        tp.pcmEngine.reconfigureChannels(requestedCh, targetSec);
      if (!reconfigured) {
        tp.pcmEngine.flush(targetSec);
      }
      if (trackChanged) {
        this.wasmAudio?.reset();
      }
      this.launchSegmentPump(tp, fromMs, epoch);
      return;
    }

    tp.queue!.resetForRestart({
      nextMimeType,
      trackChanged,
      removeForwardFromSec,
      removeForwardEndSec: this.getRemoveForwardEndSec(),
      evictDisjointAroundSec,
      nextTimestampOffsetSec: this.trackTimestampOffsetSec(nextTrack),
      appendWindowEndSec: this.elementDurationSec > 0 ? this.elementDurationSec : null,
    });

    this.launchSegmentPump(tp, fromMs, epoch);
  }

  private rewindTrackPipeline(
    tp: TrackPipeline,
    rewindSec: number,
    epoch: number,
  ): void {
    if (!tp.queue) return;
    const targetSec = tp.queue.prepareForRewind(rewindSec);
    const fromMs = this.elementSecToLogicalMs(targetSec);
    this.launchSegmentPump(tp, fromMs, epoch);
  }

  private launchSegmentPump(tp: TrackPipeline, fromMs: number, myEpoch: number): void {
    const ac = new AbortController();
    tp.abortController = ac;
    const isActive = () =>
      !this.isTerminal() && myEpoch === this.fsm.tracks[tp.kind].epoch;

    const pcmEngine = tp.pcmEngine;
    const baseCtx = {
      manifest: this.manifest,
      track: tp.track,
      fromMs,
      signal: ac.signal,
      store: this.fetchStore,
      resolveUrl: this.resolveUrl,
      isActive,
      isInitSent: () => this.fsm.tracks[tp.kind].initAppended,
      markInitSent: () => {
        if (pcmEngine && isActive()) {
          this.dispatch({
            type: 'TRACK_INIT_APPENDED',
            track: tp.kind,
            epoch: myEpoch,
          });
        }
      },
      waitForBufferBudget: (sig: AbortSignal) =>
        pcmEngine
          ? pcmEngine.waitForBudget(() => !isActive(), sig)
          : tp.queue!.waitForBudget(() => !isActive(), sig),
      hasLookaheadBudget: tp.track.wasm_raw
        ? (curSegDurSec?: number) => {
            if (this.parallelDownloads <= 1) return false;
            const gridSec = (this.manifest.grid_duration_ms || 4000) / 1000;
            const stepSec =
              typeof curSegDurSec === 'number' && Number.isFinite(curSegDurSec) && curSegDurSec > 0
                ? curSegDurSec
                : gridSec;
            if (pcmEngine) {
              return pcmEngine.getBufferedAheadSec() + stepSec < PCM_BUFFER_AHEAD_SEC;
            }
            if (!this.mmsStreamingAllowed || !tp.queue) return false;
            return tp.queue.getBufferedAheadSec() + stepSec < this.budget.bufferAheadSec;
          }
        : undefined,
      waitForQueueHeadroom: pcmEngine
        ? undefined
        : (sig: AbortSignal) => tp.queue!.waitForQueueHeadroom(() => !isActive(), sig),
      enqueueAppend: (
        data: Uint8Array,
        isInit?: boolean,
        range?: { readonly startSec?: number; readonly endSec?: number },
      ) => {
        if (!isActive() || !tp.queue) return;
        const shiftedRange =
          range !== undefined
            ? {
                ...(range.startSec !== undefined ? { startSec: range.startSec + this.leadSec } : {}),
                ...(range.endSec !== undefined ? { endSec: range.endSec + this.leadSec } : {}),
              }
            : undefined;
        tp.queue.enqueueAppend(data, isInit, shiftedRange);
        if (isInit) {
          this.dispatch({
            type: 'TRACK_INIT_APPENDED',
            track: tp.kind,
            epoch: myEpoch,
          });
        }
      },
      getWasmAudioDecoder: () => this.getWasmAudioDecoder(),
      streamWasmAudio: () => Boolean(this.wasmAudio?.supportsStreaming?.()),
      knownSegmentCount: tp.knownSegCount,
      onBytes: this.onBytes,
      // A future transcode request is a seek to the server scheduler. Only
      // independently remuxed video can be fetched out of playback order.
      downloadWidth:
        this.parallelDownloads > 1 &&
        tp.kind === 'video' &&
        tp.queue &&
        tp.track.segment_url_template.includes('/remux/video/seg/{index}.m4s')
          ? () => {
              if (!this.mmsStreamingAllowed || !tp.queue) return 1;
              const seconds =
                this.budget.bufferAheadSec - tp.queue.getBufferedAheadSec();
              const slots = Math.floor(
                (seconds * 1000) / (this.manifest.grid_duration_ms || 4000),
              );
              return Math.max(1, Math.min(this.parallelDownloads, slots));
            }
          : undefined,
      onSegmentCompleted: (info: {
        readonly segIdx: number;
        readonly segCount: number | null;
        readonly segEndMs: number | null;
      }) => {
        if (!isActive()) return;
        if (info.segCount !== null && info.segCount > 0) {
          tp.knownSegCount = info.segCount;
        }
        let nextCursorSec: number | undefined;
        if (info.segEndMs !== null) {
          tp.lastCompletedSegEndMs = info.segEndMs;
          if (!tp.completedSegEndsMs.has(info.segEndMs)) {
            if (tp.completedSegEndsMs.size >= MAX_RECORDED_SEG_ENDS) {
              const oldest = tp.completedSegEndsMs.values().next().value;
              if (oldest !== undefined) tp.completedSegEndsMs.delete(oldest);
            }
            tp.completedSegEndsMs.add(info.segEndMs);
          }
          nextCursorSec = info.segEndMs / 1000 + this.leadSec;
        } else if (this.manifest.grid_duration_ms > 0) {
          nextCursorSec =
            ((info.segIdx + 1) * this.manifest.grid_duration_ms) / 1000 + this.leadSec;
        }
        this.dispatch({
          type: 'TRACK_PROGRESS',
          track: tp.kind,
          epoch: myEpoch,
          ...(nextCursorSec !== undefined ? { supplyCursorSec: nextCursorSec } : {}),
          queueIdle: pcmEngine ? true : tp.queue!.isIdle(),
        });
      },
      onSegmentSample:
        tp.kind === 'video'
          ? (sample: SegmentPumpSample) => this.evaluateVideoAbr(tp, sample, myEpoch)
          : undefined,
      onEndOfStream: () => {
        this.dispatch({
          type: 'TRACK_EOS',
          track: tp.kind,
          epoch: myEpoch,
          queueIdle: pcmEngine ? true : tp.queue!.isIdle(),
        });
      },
      onFatalError: (reason: string, detail?: NativeFallbackDetail) => {
        this.dispatch({
          type: 'TRACK_ERROR',
          track: tp.kind,
          epoch: myEpoch,
          recoverable: false,
          fallbackReason: reason,
          detail,
          canFallback: Boolean(this.onFallback),
        });
      },
    };

    if (pcmEngine) {
      tp.streamingPromise = pumpWasmAudioTrack({
        ...baseCtx,
        directPcmSink: {
          sampleRate: pcmEngine.getSampleRate(),
          maxChannels: pcmEngine.getChannels(),
          timestampOffsetSec: this.trackTimestampOffsetSec(tp.track),
          appendPcmSegment: (seg) => {
            if (!isActive()) return;
            pcmEngine.appendPcmSegment(seg);
            if (this.seekCoordinator.isStallPendingGapCheck()) {
              this.tryJumpBufferGap();
            }
          },
        },
      });
      return;
    }

    tp.streamingPromise = pumpTrackSegments(baseCtx);
  }

  private evaluateVideoAbr(
    tp: TrackPipeline,
    sample: SegmentPumpSample,
    pumpEpoch: number,
  ): boolean {
    if (
      tp.kind !== 'video' ||
      !tp.queue ||
      this.isTerminal() ||
      pumpEpoch !== this.fsm.tracks.video.epoch
    ) {
      return false;
    }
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
      const currentIdx = this.fsm.activeVideoVariantIdx;
      const targetIdx = this.abr.chooseVariant(
        this.videoVariants,
        currentIdx,
        tp.queue.getBufferedAheadSec(),
        sample.nowMs,
        { cached: sample.cached },
      );
      if (targetIdx !== currentIdx) {
        const isAutoUpgrade = targetIdx < currentIdx;
        const prevEpoch = this.fsm.tracks.video.epoch;
        this.applyVideoVariantIndex(targetIdx, isAutoUpgrade);
        return this.fsm.tracks.video.epoch !== prevEpoch;
      }
    }
    return false;
  }

  private dispatchPlayerFailure(reason: string, detail?: NativeFallbackDetail): void {
    if (this.isTerminal()) return;
    if ((!this.fsm.hasPlayedFrame || detail?.httpStatus === 422) && this.onFallback) {
      this.dispatch({ type: 'FALLBACK_TRIGGERED', reason, detail });
      return;
    }
    this.dispatch({ type: 'FATAL_ERROR', message: reason, detail });
  }
}
