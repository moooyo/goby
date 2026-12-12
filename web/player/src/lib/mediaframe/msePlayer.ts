import type { NativeStreamManifestDTO, NativeStreamTrackDTO } from '../../../../shared/nativeSdk.ts';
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
  onFallback?: (reason: string) => void;
  onError?: (message: string) => void;
}

function trackMimeType(kind: 'video' | 'audio', codec: string): string {
  return `${kind}/mp4; codecs="${codec}"`;
}

/**
 * Checks whether the current browser can play every track in the native_stream
 * manifest via Safari ManagedMediaSource (iOS 17.1+ / macOS Safari 17+) or
 * standard MediaSource Extensions. Returns null when HLS fallback should run.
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

interface TrackPipeline {
  kind: 'video' | 'audio';
  track: NativeStreamTrackDTO;
  mimeType: string;
  sourceBuffer: SourceBuffer;
  queue: Uint8Array[];
  eosReceived: boolean;
  abortController: AbortController | null;
  streamingPromise: Promise<void> | null;
  initSent: boolean;
}

/**
 * Lightweight native MSE / Safari ManagedMediaSource player driven directly by
 * Goby's 32-byte mediaframe.v1 progressive CMAF HTTP stream.
 *
 * Eliminates .m3u8 playlist polling, fMP4 box re-parsing, and hls.js bundle
 * overhead on supported browsers while preserving instant epoch-fenced seeking
 * and tight Safari/iOS ManagedMediaSource buffer eviction.
 */
export class NativeMediaFramePlayer {
  private readonly video: HTMLVideoElement;
  private readonly manifest: NativeStreamManifestDTO;
  private readonly resolveUrl: (rawPath: string) => string;
  private readonly startSec: number;
  private readonly onReady?: () => void;
  private readonly onFallback?: (reason: string) => void;
  private readonly onError?: (message: string) => void;
  private readonly engine: DetectedMseEngine;

  private mediaSource: ManagedMediaSourceInstance | MediaSource | null = null;
  private objectUrl: string | null = null;
  private tracks: TrackPipeline[] = [];
  private epoch = 0;
  private destroyed = false;
  private hasPlayedFrame = false;
  private mmsStreamingAllowed = true;
  private backpressureWake: Array<() => void> = [];

  // Tighter buffer bounds for ManagedMediaSource (iOS Safari memory budget).
  private readonly evictBehindSec: number;
  private readonly maxBufferAheadSec: number;
  private readonly resumeBufferAheadSec: number;

  constructor(opts: NativeMediaFramePlayerOptions, engine: DetectedMseEngine) {
    this.video = opts.video;
    this.manifest = opts.manifest;
    this.resolveUrl = opts.resolveUrl;
    this.startSec = Math.max(0, opts.startSec ?? 0);
    this.onReady = opts.onReady;
    this.onFallback = opts.onFallback;
    this.onError = opts.onError;
    this.engine = engine;

    if (engine.kind === 'managed') {
      this.evictBehindSec = 15;
      this.maxBufferAheadSec = 24;
      this.resumeBufferAheadSec = 12;
    } else {
      this.evictBehindSec = 30;
      this.maxBufferAheadSec = 45;
      this.resumeBufferAheadSec = 20;
    }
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
    this.epoch += 1;

    this.video.removeEventListener('seeking', this.handleVideoSeeking);
    this.video.removeEventListener('timeupdate', this.handleVideoTimeUpdate);
    this.video.removeEventListener('playing', this.handleVideoPlaying);

    for (const tp of this.tracks) {
      tp.abortController?.abort();
      tp.abortController = null;
      tp.queue.length = 0;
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

  private handleVideoPlaying = (): void => {
    this.hasPlayedFrame = true;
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
      try {
        this.video.currentTime = this.startSec;
      } catch {
        // Ignore initial seek rejection before first frame.
      }
    }

    this.startEpochAt(Math.round(this.startSec * 1000));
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
      queue: [],
      eosReceived: false,
      abortController: null,
      streamingPromise: null,
      initSent: false,
    };
    sb.addEventListener('updateend', () => {
      this.drainQueue(tp);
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
    if (this.isTimeBufferedInAllTracks(targetSec)) {
      return;
    }
    this.startEpochAt(Math.max(0, Math.round(targetSec * 1000)));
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
        if (targetSec >= br.start(i) - 0.15 && targetSec <= br.end(i) - 0.15) {
          found = true;
          break;
        }
      }
      if (!found) return false;
    }
    return this.tracks.length > 0;
  }

  private startEpochAt(fromMs: number): void {
    this.epoch += 1;
    const myEpoch = this.epoch;
    this.wakeBackpressure();

    for (const tp of this.tracks) {
      tp.abortController?.abort();
      tp.queue.length = 0;
      tp.eosReceived = false;
      tp.initSent = false;
      if (this.mediaSource?.readyState === 'open' && !tp.sourceBuffer.updating) {
        try {
          tp.sourceBuffer.abort();
        } catch {
          // Safe to ignore if SourceBuffer has no active append.
        }
      }
      const ac = new AbortController();
      tp.abortController = ac;
      tp.streamingPromise = this.pumpTrack(tp, fromMs, myEpoch, ac.signal);
    }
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
      if (this.destroyed || myEpoch !== this.epoch) return;
      if (!resp.ok || !resp.body) {
        this.failOrFallback(`Native stream HTTP ${resp.status}`);
        return;
      }

      const reader = resp.body.getReader();
      const parser = new MediaFrameParser();

      while (!this.destroyed && myEpoch === this.epoch) {
        await this.waitForBufferBudget(tp, myEpoch, signal);
        if (this.destroyed || myEpoch !== this.epoch || signal.aborted) {
          void reader.cancel().catch(() => undefined);
          return;
        }

        const { done, value } = await reader.read();
        if (done) break;
        if (!value || value.byteLength === 0) continue;

        const frames = parser.push(value);
        for (const frame of frames) {
          if (this.destroyed || myEpoch !== this.epoch) return;
          if (frame.header.streamEpoch !== myEpoch) continue;

          switch (frame.header.type) {
            case MediaFrameType.Init:
              tp.initSent = true;
              this.enqueueBuffer(tp, frame.payload);
              break;
            case MediaFrameType.Part:
              if (frame.payload.byteLength > 0) {
                this.enqueueBuffer(tp, frame.payload);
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
      if (signal.aborted || this.destroyed || myEpoch !== this.epoch) return;
      const msg = err instanceof Error ? err.message : 'Native stream read failed';
      this.failOrFallback(msg);
    }
  }

  private enqueueBuffer(tp: TrackPipeline, data: Uint8Array): void {
    tp.queue.push(data);
    this.drainQueue(tp);
  }

  private drainQueue(tp: TrackPipeline): void {
    if (this.destroyed || !this.mediaSource || this.mediaSource.readyState !== 'open') return;
    if (tp.sourceBuffer.updating || tp.queue.length === 0) return;

    const next = tp.queue[0];
    try {
      const ab = next.buffer.slice(next.byteOffset, next.byteOffset + next.byteLength) as ArrayBuffer;
      tp.sourceBuffer.appendBuffer(ab);
      tp.queue.shift();
    } catch (err) {
      if (err instanceof DOMException && err.name === 'QuotaExceededError') {
        // Emergency eviction under tight Safari/iOS memory pressure; retry on updateend.
        const nowSec = this.video.currentTime;
        this.evictBehind(tp, nowSec, 3);
        return;
      }
      this.failOrFallback(err instanceof Error ? err.message : 'SourceBuffer append failed');
    }
  }

  private evictBehind(tp: TrackPipeline, nowSec: number, behindWindow = this.evictBehindSec): void {
    if (this.destroyed || !this.mediaSource || this.mediaSource.readyState !== 'open') return;
    if (tp.sourceBuffer.updating) return;
    const br = tp.sourceBuffer.buffered;
    if (br.length === 0) return;
    const start = br.start(0);
    const removeEnd = nowSec - behindWindow;
    if (removeEnd > start + 2) {
      try {
        tp.sourceBuffer.remove(start, removeEnd);
      } catch {
        // Ignore concurrent remove errors.
      }
    }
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
    return this.tracks.some((tp) => this.bufferedAheadSec(tp) < this.resumeBufferAheadSec && tp.queue.length < 4);
  }

  private async waitForBufferBudget(tp: TrackPipeline, myEpoch: number, signal: AbortSignal): Promise<void> {
    while (
      !this.destroyed &&
      myEpoch === this.epoch &&
      !signal.aborted &&
      (!this.mmsStreamingAllowed ||
        tp.queue.length >= 6 ||
        this.bufferedAheadSec(tp) >= this.maxBufferAheadSec)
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
      (tp) => tp.eosReceived && tp.queue.length === 0 && !tp.sourceBuffer.updating,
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
