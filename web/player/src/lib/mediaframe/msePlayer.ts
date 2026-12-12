import type {
  NativeStreamAudioTrackDTO,
  NativeStreamManifestDTO,
  NativeStreamTrackDTO,
  NativeStreamVideoVariantDTO,
} from '../../../../shared/nativeSdk.ts';
import { ThroughputAbrController } from './abr.ts';
import {
  MediaFrameFlag,
  MediaFrameParser,
  MediaFrameType,
  decodeErrorPayload,
} from './parser.ts';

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

export interface NativeMediaFramePlayerOptions {
  video: HTMLVideoElement;
  manifest: NativeStreamManifestDTO;
  resolveUrl: (rawPath: string) => string;
  startSec?: number;
  onReady?: () => void;
  onVideoVariantChanged?: (variant: NativeStreamVideoVariantDTO, index: number) => void;
  onAudioTrackChanged?: (track: NativeStreamAudioTrackDTO) => void;
  onFallback?: (reason: string) => void;
  onError?: (message: string) => void;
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
  | { kind: 'remove'; start: number; end: number }
  | { kind: 'changeType'; mimeType: string }
  | { kind: 'append'; data: Uint8Array };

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
  quotaRetries: number;
  quotaRetryTimer: ReturnType<typeof setTimeout> | null;
}

function isQuotaExceededError(err: unknown): boolean {
  if (typeof DOMException !== 'undefined' && err instanceof DOMException) {
    return err.name === 'QuotaExceededError';
  }
  return typeof err === 'object' && err !== null && (err as { name?: unknown }).name === 'QuotaExceededError';
}

/**
 * Lightweight native MSE / Safari ManagedMediaSource player driven directly by
 * Goby's 32-byte mediaframe.v1 progressive CMAF HTTP stream.
 *
 * Supports independent per-track epochs for zero-renegotiation video quality
 * hot-switching (manual + EWMA throughput ABR) and seamless multi-audio track
 * hot-switching without interrupting the sibling track.
 */
export class NativeMediaFramePlayer {
  private static readonly MAX_QUOTA_RETRIES = 6;
  private static readonly QUOTA_RETRY_DELAY_MS = 250;

  private readonly video: HTMLVideoElement;
  private readonly manifest: NativeStreamManifestDTO;
  private readonly resolveUrl: (rawPath: string) => string;
  private readonly startSec: number;
  private readonly onReady?: () => void;
  private readonly onVideoVariantChanged?: (variant: NativeStreamVideoVariantDTO, index: number) => void;
  private readonly onAudioTrackChanged?: (track: NativeStreamAudioTrackDTO) => void;
  private readonly onFallback?: (reason: string) => void;
  private readonly onError?: (message: string) => void;
  private readonly engine: DetectedMseEngine;

  private readonly videoVariants: NativeStreamVideoVariantDTO[];
  private readonly audioTracks: NativeStreamAudioTrackDTO[];
  private readonly abr = new ThroughputAbrController();

  private mediaSource: ManagedMediaSourceInstance | MediaSource | null = null;
  private objectUrl: string | null = null;
  private tracks: TrackPipeline[] = [];
  private activeVideoVariantIdx = 0;
  private activeAudioTrackIdx = -1;
  private autoQuality = true;
  private destroyed = false;
  private hasPlayedFrame = false;
  private pendingInitialSeekSec: number | null = null;
  private mmsStreamingAllowed = true;
  private backpressureWake: Array<() => void> = [];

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
    this.onReady = opts.onReady;
    this.onVideoVariantChanged = opts.onVideoVariantChanged;
    this.onAudioTrackChanged = opts.onAudioTrackChanged;
    this.onFallback = opts.onFallback;
    this.onError = opts.onError;
    this.engine = engine;

    this.videoVariants = (opts.manifest.video_variants ?? []).filter((v) =>
      engine.ctor.isTypeSupported(trackMimeType('video', v.codec)),
    );
    this.audioTracks = (opts.manifest.audio_tracks ?? []).filter((a) =>
      engine.ctor.isTypeSupported(trackMimeType('audio', a.codec)),
    );
    const defaultAudio = this.audioTracks.find((a) => a.is_default) ?? this.audioTracks[0];
    this.activeAudioTrackIdx = defaultAudio ? defaultAudio.index : -1;

    if (engine.kind === 'managed') {
      this.evictBehindSec = 15;
      this.bufferAheadSec = 24;
      this.resumeBufferAheadSec = 12;
    } else {
      this.evictBehindSec = 30;
      this.bufferAheadSec = 45;
      this.resumeBufferAheadSec = 20;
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
      { codec: target.codec, stream_url_template: target.stream_url_template },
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
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.pendingInitialSeekSec = null;

    this.video.removeEventListener('seeking', this.handleVideoSeeking);
    this.video.removeEventListener('timeupdate', this.handleVideoTimeUpdate);
    this.video.removeEventListener('playing', this.handleVideoPlaying);

    for (const tp of this.tracks) {
      tp.epoch += 1;
      if (tp.quotaRetryTimer !== null) {
        clearTimeout(tp.quotaRetryTimer);
        tp.quotaRetryTimer = null;
      }
      tp.abortController?.abort();
      tp.abortController = null;
      tp.ops.length = 0;
    }
    this.tracks = [];
    this.wakeBackpressure();

    if (this.mediaSource) {
      this.mediaSource.removeEventListener('sourceopen', this.handleSourceOpen);
      if (this.engine.kind === 'managed') {
        this.mediaSource.removeEventListener('startstreaming', this.handleStartStreaming);
        this.mediaSource.removeEventListener('endstreaming', this.handleEndStreaming);
      }
      if (this.mediaSource.readyState === 'open') {
        try {
          this.mediaSource.endOfStream();
        } catch {
          // Ignore endOfStream race during teardown.
        }
      }
      this.mediaSource = null;
    }

    if (this.engine.kind === 'managed') {
      this.video.srcObject = null;
    }
    if (this.objectUrl) {
      URL.revokeObjectURL(this.objectUrl);
      this.objectUrl = null;
    }
  }

  private applyVideoVariantIndex(idx: number): boolean {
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
    // Keep ~0.4s ahead so playback glides seamlessly into the new rung's IDR.
    const replaceFromSec = nowSec + 0.4;
    this.restartSingleTrack(
      videoPipeline,
      { codec: variant.codec, stream_url_template: variant.stream_url_template },
      nextMime,
      Math.round(nowSec * 1000),
      replaceFromSec,
    );
    this.onVideoVariantChanged?.(variant, idx);
    return true;
  }

  private handleVideoPlaying = (): void => {
    this.hasPlayedFrame = true;
    this.pendingInitialSeekSec = null;
  };

  private handleStartStreaming = (): void => {
    this.mmsStreamingAllowed = true;
    this.wakeBackpressure();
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
      if (this.manifest.audio) {
        this.tracks.push(this.createTrackPipeline('audio', this.manifest.audio));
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
      quotaRetries: 0,
      quotaRetryTimer: null,
    };
    sb.addEventListener('updateend', () => {
      this.drainOps(tp);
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
    if (this.isTimeBufferedInAllTracks(targetSec)) {
      return;
    }
    const targetMs = Math.max(0, Math.round(targetSec * 1000));
    for (const tp of this.tracks) {
      this.restartSingleTrack(tp, tp.track, tp.mimeType, targetMs, null);
    }
  };

  private handleVideoTimeUpdate = (): void => {
    if (this.destroyed) return;
    const nowSec = this.video.currentTime;
    for (const tp of this.tracks) {
      this.evictBehind(tp, nowSec);
    }
    if (this.shouldResumePumping()) {
      this.wakeBackpressure();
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
  ): void {
    tp.epoch += 1;
    const myEpoch = tp.epoch;
    if (tp.quotaRetryTimer !== null) {
      clearTimeout(tp.quotaRetryTimer);
      tp.quotaRetryTimer = null;
    }
    tp.quotaRetries = 0;
    tp.abortController?.abort();
    tp.ops.length = 0;
    tp.eosReceived = false;
    tp.initSent = false;
    tp.track = nextTrack;
    this.wakeBackpressure();

    if (this.mediaSource?.readyState === 'open' && !tp.sourceBuffer.updating) {
      try {
        tp.sourceBuffer.abort();
      } catch {
        // Safe to ignore when SourceBuffer has no active append.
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

  private async pumpTrack(
    tp: TrackPipeline,
    fromMs: number,
    myEpoch: number,
    signal: AbortSignal,
  ): Promise<void> {
    let url: string;
    try {
      const sep = tp.track.stream_url_template.includes('?') ? '&' : '?';
      url = this.resolveUrl(
        `${tp.track.stream_url_template}${sep}from_ms=${Math.max(0, Math.floor(fromMs))}&epoch=${myEpoch}`,
      );
    } catch (err) {
      this.failOrFallback(err instanceof Error ? err.message : 'Invalid native stream URL');
      return;
    }

    try {
      const resp = await fetch(url, { signal, credentials: 'omit' });
      if (this.destroyed || myEpoch !== tp.epoch) return;
      if (!resp.ok || !resp.body) {
        this.failOrFallback(`Native stream HTTP ${resp.status}`);
        return;
      }

      const reader = resp.body.getReader();
      const parser = new MediaFrameParser();
      let lastReadAt = performance.now();

      while (!this.destroyed && myEpoch === tp.epoch) {
        await this.waitForBufferBudget(tp, myEpoch, signal);
        if (this.destroyed || myEpoch !== tp.epoch || signal.aborted) {
          void reader.cancel().catch(() => undefined);
          return;
        }

        const readStart = performance.now();
        const { done, value } = await reader.read();
        const readEnd = performance.now();
        if (done) break;
        if (!value || value.byteLength === 0) continue;

        if (tp.kind === 'video') {
          const dtMs = Math.max(1, readEnd - Math.max(lastReadAt, readStart));
          this.abr.recordSample(value.byteLength, dtMs);
        }
        lastReadAt = readEnd;

        const frames = parser.push(value);
        for (const frame of frames) {
          if (this.destroyed || myEpoch !== tp.epoch) return;
          if (frame.header.streamEpoch !== myEpoch) continue;

          switch (frame.header.type) {
            case MediaFrameType.Init:
              tp.initSent = true;
              this.enqueueAppend(tp, frame.payload);
              break;
            case MediaFrameType.Part:
              if (frame.payload.byteLength > 0) {
                this.enqueueAppend(tp, frame.payload);
              }
              if (tp.kind === 'video' && this.autoQuality && this.videoVariants.length > 1) {
                const targetIdx = this.abr.chooseVariant(
                  this.videoVariants,
                  this.activeVideoVariantIdx,
                  this.bufferedAheadSec(tp),
                  readEnd,
                );
                if (targetIdx !== this.activeVideoVariantIdx) {
                  this.applyVideoVariantIndex(targetIdx);
                  return;
                }
              }
              break;
            case MediaFrameType.SegDone:
            case MediaFrameType.Heartbeat:
              break;
            case MediaFrameType.EOS:
              tp.eosReceived = true;
              this.maybeEndOfStream();
              return;
            case MediaFrameType.Error: {
              const ep = decodeErrorPayload(frame.payload);
              this.failOrFallback(`${ep.code}: ${ep.message}`);
              return;
            }
          }
        }
      }
    } catch (err) {
      if (signal.aborted || this.destroyed || myEpoch !== tp.epoch) return;
      const msg = err instanceof Error ? err.message : 'Native stream read failed';
      this.failOrFallback(msg);
    }
  }

  private enqueueAppend(tp: TrackPipeline, data: Uint8Array): void {
    tp.ops.push({ kind: 'append', data });
    this.drainOps(tp);
  }

  private drainOps(tp: TrackPipeline): void {
    if (this.destroyed || !this.mediaSource || this.mediaSource.readyState !== 'open') return;
    while (!tp.sourceBuffer.updating && tp.ops.length > 0) {
      const next = tp.ops[0]!;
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
        const ab = next.data.buffer.slice(
          next.data.byteOffset,
          next.data.byteOffset + next.data.byteLength,
        ) as ArrayBuffer;
        tp.sourceBuffer.appendBuffer(ab);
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
          if (this.evictForward(tp, nowSec, 6)) {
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
    if (this.destroyed || !this.mediaSource || this.mediaSource.readyState !== 'open') return false;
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

  private evictForward(tp: TrackPipeline, nowSec: number, keepAheadSec = 6): boolean {
    if (this.destroyed || !this.mediaSource || this.mediaSource.readyState !== 'open') return false;
    if (tp.sourceBuffer.updating) return false;
    const br = tp.sourceBuffer.buffered;
    if (br.length === 0) return false;
    const lastIdx = br.length - 1;
    const rangeStart = br.start(lastIdx);
    const rangeEnd = br.end(lastIdx);
    const removeStart = Math.max(nowSec + keepAheadSec, rangeStart);
    if (rangeEnd > removeStart + 0.5) {
      try {
        tp.sourceBuffer.remove(removeStart, rangeEnd);
        return true;
      } catch {
        // Ignore concurrent remove errors.
      }
    }
    return false;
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

  private shouldResumePumping(): boolean {
    if (!this.mmsStreamingAllowed) return false;
    return this.tracks.some((tp) => this.bufferedAheadSec(tp) < this.resumeBufferAheadSec && tp.ops.length < 4);
  }

  private async waitForBufferBudget(tp: TrackPipeline, myEpoch: number, signal: AbortSignal): Promise<void> {
    while (
      !this.destroyed &&
      myEpoch === tp.epoch &&
      !signal.aborted &&
      (!this.mmsStreamingAllowed ||
        tp.ops.length >= 6 ||
        this.bufferedAheadSec(tp) >= this.bufferAheadSec)
    ) {
      await new Promise<void>((resolve) => {
        const onAbort = () => resolve();
        signal.addEventListener('abort', onAbort, { once: true });
        this.backpressureWake.push(() => {
          signal.removeEventListener('abort', onAbort);
          resolve();
        });
      });
    }
  }

  private wakeBackpressure(): void {
    if (this.backpressureWake.length === 0) return;
    const callbacks = this.backpressureWake.splice(0, this.backpressureWake.length);
    for (const cb of callbacks) cb();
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

  private failOrFallback(reason: string): void {
    if (this.destroyed) return;
    if (!this.hasPlayedFrame && this.onFallback) {
      this.destroy();
      this.onFallback(reason);
      return;
    }
    this.onError?.(reason);
  }
}

export { MediaFrameFlag };
