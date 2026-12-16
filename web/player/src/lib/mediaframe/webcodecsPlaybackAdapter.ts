// WebCodecs + OffscreenCanvas/Canvas2D single-pass PlaybackAdapter implementation.
//
// Coordinates:
// - Pure-TS CMAF `init.mp4` / `.m4s` demuxing (`cmafDemux.ts` + `CmafFragmentFramer`)
// - Hardware-accelerated `VideoDecoder` + single-pass video/subtitle compositing
//   (`WebCodecsVideoCompositor`)
// - Dual-path planar Float32 audio into `PcmAudioEngine` (AudioWorklet):
//   1. WASM direct PCM (`WasmAudioDecoder.decodePcm`) for TrueHD/MLP/DTS/AC-3/E-AC-3
//   2. Native WebCodecs `AudioDecoder` for AAC/Opus/FLAC
// - Instant continuous-scrubbing `flushAndSeek()` with zero MSE SourceBuffer stall
// - Strict SDR + capability gating that automatically defers HDR10/HLG/Dolby Vision,
//   AirPlay, and unsupported browsers to MSE (`NativeMediaFramePlayer`).

import type {
  NativeStreamAudioTrackDTO,
  NativeStreamManifestDTO,
  NativeStreamTrackDTO,
  NativeStreamVideoVariantDTO,
} from '@goby/shared/nativeSdk';
import type {
  PlaybackAdapter,
  PlaybackAdapterContext,
} from '../../pages/player/playbackAdapter.ts';
import type { PlaybackSessionResponse } from '../api.ts';
import {
  parseCmafFragment,
  parseCmafInit,
  toAudioDecoderConfig,
  toVideoDecoderConfig,
  type CmafTrackConfig,
  type WebCodecsAudioDecoderConfig,
  type WebCodecsVideoDecoderConfig,
} from './cmafDemux.ts';
import { CmafFragmentFramer } from './cmafFramer.ts';
import { MediaTransport } from './mediaTransport.ts';
import { PcmAudioEngine } from './pcmAudioEngine.ts';
import {
  buildSegmentUrl,
  computeInitialPullPosition,
} from './seekCoordinator.ts';
import {
  parseSegmentResponseHeaders,
  readResponseBytesAbortable,
} from './segmentPump.ts';
import {
  acquireSharedWasmAudioDecoder,
  mapAudioCodecToGbraId,
  releaseSharedWasmAudioDecoder,
  WasmAudioWorkerClient,
  type WasmAudioDecoder,
} from './wasmAudioClient.ts';
import {
  WebCodecsVideoCompositor,
  type CompositorCanvas2DContext,
  type CompositorCanvasLike,
  type EncodedVideoChunkCtorLike,
  type SubtitleOverlayCallback,
  type VideoDecoderCtorLike,
} from './webcodecsCompositor.ts';

export interface AudioDataLike {
  readonly format: string | null;
  readonly sampleRate: number;
  readonly numberOfFrames: number;
  readonly numberOfChannels: number;
  readonly timestamp: number; // microseconds
  readonly duration: number; // microseconds
  copyTo(
    destination: BufferSource,
    options: { readonly planeIndex: number; readonly format?: string },
  ): void;
  close(): void;
}

export interface EncodedAudioChunkInitLike {
  readonly type: 'key' | 'delta';
  readonly timestamp: number; // microseconds
  readonly duration?: number; // microseconds
  readonly data: AllowSharedBufferSource;
}

export interface EncodedAudioChunkLike {
  readonly type: 'key' | 'delta';
  readonly timestamp: number;
  readonly duration: number | null;
  readonly byteLength: number;
}

export type EncodedAudioChunkCtorLike = new (
  init: EncodedAudioChunkInitLike,
) => EncodedAudioChunkLike;

export interface AudioDecoderInitLike {
  readonly output: (data: AudioDataLike) => void;
  readonly error: (error: DOMException | Error) => void;
}

export interface AudioDecoderLike {
  readonly state: 'unconfigured' | 'configured' | 'closed';
  readonly decodeQueueSize: number;
  configure(config: WebCodecsAudioDecoderConfig): void;
  decode(chunk: EncodedAudioChunkLike): void;
  flush(): Promise<void>;
  reset(): void;
  close(): void;
}

export interface AudioDecoderCtorLike {
  new (init: AudioDecoderInitLike): AudioDecoderLike;
  isConfigSupported?(
    config: WebCodecsAudioDecoderConfig,
  ): Promise<{ readonly supported?: boolean }>;
}

export interface WebCodecsSupportRuntimeOverrides {
  readonly hasVideoDecoder?: boolean;
  readonly hasEncodedVideoChunk?: boolean;
  readonly hasAudioDecoder?: boolean;
  readonly hasEncodedAudioChunk?: boolean;
  readonly hasPcmAudioEngine?: boolean;
}

export interface WebCodecsSupportOptions {
  readonly session?: PlaybackSessionResponse;
  readonly manifest?: NativeStreamManifestDTO;
  /** True when the source stream is HDR10 / HLG / Dolby Vision (defers to MSE). */
  readonly isHdr?: boolean;
  /** Optional dynamic range label (e.g. `'sdr'`, `'hdr10'`, `'hlg'`, `'dv'`). */
  readonly dynamicRange?: string;
  /** Optional transfer characteristic label (e.g. `'bt709'`, `'smpte2084'`, `'arib-std-b67'`, `'pq'`, `'hlg'`). */
  readonly colorTransfer?: string;
  /** True when AirPlay / remote playback is active (defers to MSE/HLS). */
  readonly isAirPlay?: boolean;
  /** Runtime overrides for deterministic headless unit tests. */
  readonly runtime?: WebCodecsSupportRuntimeOverrides;
}

export interface WebCodecsPlaybackAdapterOptions {
  readonly canvas?: HTMLCanvasElement | OffscreenCanvas | CompositorCanvasLike;
  readonly getContext2d?: () => CompositorCanvas2DContext | null;
  readonly getCanvasSize?: () => { readonly width: number; readonly height: number };
  readonly onDrawSubtitle?: SubtitleOverlayCallback;
  readonly videoDecoderCtor?: VideoDecoderCtorLike;
  readonly encodedVideoChunkCtor?: EncodedVideoChunkCtorLike;
  readonly audioDecoderCtor?: AudioDecoderCtorLike;
  readonly encodedAudioChunkCtor?: EncodedAudioChunkCtorLike;
  readonly pcmAudioEngineFactory?: () => PcmAudioEngine;
  readonly wasmAudioDecoder?: WasmAudioDecoder;
  readonly transport?: MediaTransport;
  readonly maxQueueFrames?: number;
}

const HDR_LABEL_PATTERN = /(hdr|dolby|\bdv\b|\bpq\b|hlg|smpte2084|arib-std-b67|bt2100)/i;
const DOLBY_VISION_CODEC_PREFIXES = ['dvh1', 'dvhe', 'dvav', 'dva1', 'dav1'];

/**
 * Inspects codec strings and metadata hints to detect HDR10, HLG, or Dolby Vision
 * streams that must defer to native MSE/HLS presentation rather than SDR Canvas2D.
 */
export function isHdrVideoCodecOrMeta(opts: {
  readonly codec?: string;
  readonly isHdr?: boolean;
  readonly dynamicRange?: string;
  readonly colorTransfer?: string;
}): boolean {
  if (opts.isHdr) return true;
  if (opts.dynamicRange && HDR_LABEL_PATTERN.test(opts.dynamicRange)) return true;
  if (opts.colorTransfer && HDR_LABEL_PATTERN.test(opts.colorTransfer)) return true;

  const codec = opts.codec?.trim().toLowerCase();
  if (!codec) return false;

  for (const prefix of DOLBY_VISION_CODEC_PREFIXES) {
    if (codec === prefix || codec.startsWith(`${prefix}.`)) {
      return true;
    }
  }

  // AV1 full codec string: av01.P.LLT.DD[.M[.CCC[.cp[.tc[.mc[.F]]]]]]
  // Transfer characteristics (index 7): 16 = PQ (SMPTE 2084), 18 = HLG (ARIB STD-B67).
  if (codec.startsWith('av01.')) {
    const parts = codec.split('.');
    if (parts.length >= 8 && (parts[7] === '16' || parts[7] === '18')) {
      return true;
    }
  }

  // VP9 full codec string: vp09.PP.LL.DD.CC.CP.TC.MC.FR
  // Transfer characteristics (index 6): 16 = PQ, 18 = HLG.
  if (codec.startsWith('vp09.')) {
    const parts = codec.split('.');
    if (parts.length >= 7 && (parts[6] === '16' || parts[6] === '18')) {
      return true;
    }
  }

  return false;
}

function getDefaultAudioDecoderCtor(): AudioDecoderCtorLike | null {
  const ctor = (globalThis as { AudioDecoder?: unknown }).AudioDecoder;
  return typeof ctor === 'function' ? (ctor as AudioDecoderCtorLike) : null;
}

function getDefaultEncodedAudioChunkCtor(): EncodedAudioChunkCtorLike | null {
  const ctor = (globalThis as { EncodedAudioChunk?: unknown }).EncodedAudioChunk;
  return typeof ctor === 'function' ? (ctor as EncodedAudioChunkCtorLike) : null;
}

function extractPlanarPcmFromAudioData(audioData: AudioDataLike): Float32Array[] {
  const frames = audioData.numberOfFrames;
  const chCount = audioData.numberOfChannels;
  if (frames <= 0 || chCount <= 0) return [];

  const planes: Float32Array[] = [];
  let planarOk = true;
  try {
    for (let ch = 0; ch < chCount; ch += 1) {
      const plane = new Float32Array(frames);
      audioData.copyTo(plane, { planeIndex: ch, format: 'f32-planar' });
      planes.push(plane);
    }
  } catch {
    planarOk = false;
  }

  if (planarOk) {
    return planes;
  }

  // Fallback for interleaved-only AudioData implementations: copy f32 interleaved and deinterleave.
  const interleaved = new Float32Array(frames * chCount);
  audioData.copyTo(interleaved, { planeIndex: 0, format: 'f32' });
  const deinterleaved: Float32Array[] = Array.from(
    { length: chCount },
    () => new Float32Array(frames),
  );
  for (let i = 0; i < frames; i += 1) {
    const base = i * chCount;
    for (let ch = 0; ch < chCount; ch += 1) {
      deinterleaved[ch]![i] = interleaved[base + ch]!;
    }
  }
  return deinterleaved;
}

/**
 * First-party WebCodecs `VideoDecoder` + `OffscreenCanvas`/Canvas2D single-pass
 * video & subtitle compositing adapter paired with `PcmAudioEngine`.
 */
export class WebCodecsPlaybackAdapter implements PlaybackAdapter {
  readonly kind = 'webcodecs' as const;

  private readonly ctx: PlaybackAdapterContext;
  private readonly opts: WebCodecsPlaybackAdapterOptions;
  private readonly transport: MediaTransport;
  private readonly videoVariants: NativeStreamVideoVariantDTO[];
  private readonly audioTracks: NativeStreamAudioTrackDTO[];
  private readonly durationSec: number;

  private compositor: WebCodecsVideoCompositor | null = null;
  private pcmAudio: PcmAudioEngine | null = null;
  private wasmAudio: WasmAudioDecoder | null = null;
  private usesPooledWasmAudio = false;
  private audioDecoder: AudioDecoderLike | null = null;
  private audioTrackCfg: CmafTrackConfig | null = null;
  private audioOffsetSec = 0;
  private mountedCanvas: HTMLCanvasElement | null = null;

  private activeVideoTrack: NativeStreamTrackDTO | null = null;
  private activeAudioTrack: NativeStreamTrackDTO | null = null;
  private activeVideoVariantIdx = 0;

  private videoAbort: AbortController | null = null;
  private audioAbort: AbortController | null = null;
  private epoch = 0;
  private videoEpoch = 0;
  private audioEpoch = 0;

  private clockSec = 0;
  private playing = false;
  private playbackRate = 1.0;
  private volume = 1.0;
  private muted = false;
  private lastTickWallMs = 0;
  private lastAudioCtxTimeSec: number | null = null;
  private rafId: number | null = null;
  private attached = false;
  private disposed = false;

  constructor(
    ctx: PlaybackAdapterContext,
    opts: WebCodecsPlaybackAdapterOptions = {},
  ) {
    this.ctx = ctx;
    this.opts = opts;
    this.transport = opts.transport ?? new MediaTransport();

    const manifest = ctx.session.native_stream;
    this.videoVariants = manifest?.video_variants ?? [];
    this.audioTracks = manifest?.audio_tracks ?? [];
    this.durationSec =
      manifest && manifest.duration_ms > 0
        ? manifest.duration_ms / 1000
        : ctx.session.duration_ms > 0
          ? ctx.session.duration_ms / 1000
          : 0;
    this.clockSec = Math.max(0, ctx.startSec || 0);

    if (manifest?.video) {
      this.activeVideoTrack = manifest.video;
    } else if (this.videoVariants.length > 0) {
      this.activeVideoTrack = this.videoVariants[0]!;
    }

    if (this.audioTracks.length > 0) {
      const requestedIdx = ctx.initialAudioTrackIdx;
      const chosen =
        (requestedIdx !== undefined
          ? this.audioTracks.find((t) => t.index === requestedIdx)
          : undefined) ??
        this.audioTracks.find((t) => t.is_default) ??
        this.audioTracks[0]!;
      this.activeAudioTrack = chosen;
    } else if (manifest?.audio) {
      this.activeAudioTrack = manifest.audio;
    }
  }

  /**
   * Strict capability gate for WebCodecs single-pass playback.
   * Automatically returns `false` (deferring to MSE) for HDR10/HLG/Dolby Vision,
   * AirPlay, or runtimes lacking `VideoDecoder` + `PcmAudioEngine` (AudioWorklet).
   */
  static isSupported(opts: WebCodecsSupportOptions = {}): boolean {
    if (opts.isAirPlay) return false;

    const manifest = opts.manifest ?? opts.session?.native_stream;
    const videoCodec = manifest?.video?.codec ?? manifest?.video_variants?.[0]?.codec;

    if (
      isHdrVideoCodecOrMeta({
        codec: videoCodec,
        isHdr: opts.isHdr,
        dynamicRange: opts.dynamicRange,
        colorTransfer: opts.colorTransfer,
      })
    ) {
      return false;
    }

    const rt = opts.runtime;
    const hasVideoDecoder =
      rt?.hasVideoDecoder ??
      typeof (globalThis as { VideoDecoder?: unknown }).VideoDecoder === 'function';
    const hasEncodedVideoChunk =
      rt?.hasEncodedVideoChunk ??
      typeof (globalThis as { EncodedVideoChunk?: unknown }).EncodedVideoChunk === 'function';
    const hasPcmAudio = rt?.hasPcmAudioEngine ?? PcmAudioEngine.isSupported();

    if (!hasVideoDecoder || !hasEncodedVideoChunk || !hasPcmAudio) {
      return false;
    }

    if (manifest) {
      const hasVideoTrack = Boolean(
        manifest.video || (manifest.video_variants && manifest.video_variants.length > 0),
      );
      if (!hasVideoTrack) {
        return false;
      }

      const audioTrack = manifest.audio ?? manifest.audio_tracks?.[0];
      if (audioTrack && !audioTrack.wasm_raw) {
        const hasAudioDecoder =
          rt?.hasAudioDecoder ??
          typeof (globalThis as { AudioDecoder?: unknown }).AudioDecoder === 'function';
        const hasEncodedAudioChunk =
          rt?.hasEncodedAudioChunk ??
          typeof (globalThis as { EncodedAudioChunk?: unknown }).EncodedAudioChunk === 'function';
        if (!hasAudioDecoder || !hasEncodedAudioChunk) {
          return false;
        }
      }
    }

    return true;
  }

  /**
   * Async hardware/codec probe against `VideoDecoder.isConfigSupported` for a
   * fetched CMAF `init.mp4` buffer.
   */
  static async probeVideoConfigSupported(
    initBytes: Uint8Array,
    videoDecoderCtor?: VideoDecoderCtorLike,
  ): Promise<{ readonly supported: boolean; readonly config: WebCodecsVideoDecoderConfig | null }> {
    const trackCfg = parseCmafInit(initBytes, 'video');
    if (!trackCfg) {
      return { supported: false, config: null };
    }
    const config = toVideoDecoderConfig(trackCfg, 'prefer-hardware');
    const ctor =
      videoDecoderCtor ??
      ((globalThis as { VideoDecoder?: VideoDecoderCtorLike }).VideoDecoder ?? null);
    if (!ctor || typeof ctor.isConfigSupported !== 'function') {
      return { supported: false, config };
    }
    try {
      const res = await ctor.isConfigSupported(config);
      return { supported: Boolean(res?.supported), config };
    } catch {
      return { supported: false, config };
    }
  }

  getCompositor(): WebCodecsVideoCompositor | null {
    return this.compositor;
  }

  getPcmAudioEngine(): PcmAudioEngine | null {
    return this.pcmAudio;
  }

  getCurrentTime(): number {
    return this.clockSec;
  }

  getActiveVideoVariantIndex(): number {
    return this.activeVideoVariantIdx;
  }

  isPlaying(): boolean {
    return this.playing;
  }

  setSubtitleOverlay(callback: SubtitleOverlayCallback | undefined): void {
    this.compositor?.setSubtitleOverlay(callback);
  }

  attach(): void {
    if (this.disposed || this.attached || !this.ctx.isStillCurrent()) return;
    const manifest = this.ctx.session.native_stream;
    if (!manifest || !this.activeVideoTrack) {
      this.ctx.onUnsupported('Missing native_stream video track for WebCodecs playback.');
      return;
    }

    this.attached = true;
    const prefs = this.ctx.getPlaybackPrefs();
    this.playbackRate =
      Number.isFinite(prefs.playbackRate) && prefs.playbackRate > 0 ? prefs.playbackRate : 1.0;
    this.volume = Number.isFinite(prefs.volume) ? Math.max(0, Math.min(1, prefs.volume)) : 1.0;
    this.muted = Boolean(prefs.muted);

    const targetCanvas = this.resolveTargetCanvas();
    this.compositor = new WebCodecsVideoCompositor({
      canvas: targetCanvas ?? undefined,
      getContext2d: this.opts.getContext2d,
      getCanvasSize: this.opts.getCanvasSize,
      videoDecoderCtor: this.opts.videoDecoderCtor,
      encodedVideoChunkCtor: this.opts.encodedVideoChunkCtor,
      maxQueueFrames: this.opts.maxQueueFrames,
      hardwareAcceleration: 'prefer-hardware',
      onDrawSubtitle: this.opts.onDrawSubtitle,
      onFirstFrameRendered: () => {
        if (!this.disposed) {
          this.ctx.onPresentationConfirmed();
        }
      },
      onError: (err) => {
        if (!this.disposed) {
          this.triggerFallback(`WebCodecs VideoDecoder error: ${err.message}`);
        }
      },
    });

    this.pcmAudio = this.opts.pcmAudioEngineFactory
      ? this.opts.pcmAudioEngineFactory()
      : new PcmAudioEngine();

    this.bindControlEvents();
    void this.bootstrapPipelines(this.epoch);
  }

  play(): void {
    if (this.disposed || !this.attached) return;
    if (this.playing) return;
    this.playing = true;
    this.lastTickWallMs = performance.now();
    this.lastAudioCtxTimeSec = this.pcmAudio?.getAudioContext()?.currentTime ?? null;
    this.syncPcmExternalState();
    this.startRafLoop();
  }

  pause(): void {
    if (this.disposed) return;
    this.playing = false;
    this.stopRafLoop();
    this.syncPcmExternalState();
  }

  setPlaybackRate(rate: number): void {
    if (this.disposed) return;
    if (!Number.isFinite(rate) || rate <= 0) return;
    this.playbackRate = rate;
    this.syncPcmExternalState();
  }

  setVolume(volume: number, muted?: boolean): void {
    if (this.disposed) return;
    if (Number.isFinite(volume)) {
      this.volume = Math.max(0, Math.min(1, volume));
    }
    if (muted !== undefined) {
      this.muted = Boolean(muted);
    }
    this.pcmAudio?.setVolume(this.volume, this.muted);
  }

  /**
   * Instant continuous-scrubbing seek: aborts obsolete segment fetches, resets
   * and reconfigures `VideoDecoder` + `AudioDecoder` + `PcmAudioEngine`, closes
   * all stale `VideoFrame`s, and decodes the target IDR straight to canvas.
   */
  flushAndSeek(targetSec: number): void {
    if (this.disposed || !this.attached) return;
    const clamped = Math.max(
      0,
      this.durationSec > 0 ? Math.min(this.durationSec, targetSec) : targetSec,
    );

    this.epoch += 1;
    this.videoEpoch += 1;
    this.audioEpoch += 1;
    const seekEpoch = this.epoch;
    const videoRunEpoch = this.videoEpoch;
    const audioRunEpoch = this.audioEpoch;
    this.abortActivePumps();
    this.transport.abortAll();

    this.clockSec = clamped;
    this.lastTickWallMs = performance.now();
    this.lastAudioCtxTimeSec = this.pcmAudio?.getAudioContext()?.currentTime ?? null;

    this.compositor?.flushAndSeek(clamped);
    this.pcmAudio?.flush(clamped);
    this.resetAudioDecoderForSeek();
    this.syncPcmExternalState();

    if (this.activeVideoTrack) {
      this.startVideoPump(this.activeVideoTrack, clamped * 1000, seekEpoch, videoRunEpoch);
    }
    if (this.activeAudioTrack) {
      this.startAudioPump(this.activeAudioTrack, clamped * 1000, seekEpoch, audioRunEpoch);
    }
  }

  selectAudioTrack(trackIndex: number): boolean {
    if (this.disposed || !this.attached) return false;
    const nextTrack = this.audioTracks.find((t) => t.index === trackIndex);
    if (!nextTrack) return false;

    this.activeAudioTrack = nextTrack;
    this.audioEpoch += 1;
    const currentEpoch = this.epoch;
    const switchAudioEpoch = this.audioEpoch;
    this.audioAbort?.abort();
    this.audioAbort = null;
    this.closeAudioDecoder();
    this.audioTrackCfg = null;
    this.pcmAudio?.flush(this.clockSec);
    this.wasmAudio?.reset();
    this.syncPcmExternalState();

    this.startAudioPump(nextTrack, this.clockSec * 1000, currentEpoch, switchAudioEpoch);
    return true;
  }

  selectVideoVariant(target: 'auto' | number): boolean {
    if (this.disposed || !this.attached || this.videoVariants.length === 0) {
      return false;
    }
    const nextIdx =
      target === 'auto'
        ? 0
        : Math.max(0, Math.min(this.videoVariants.length - 1, Math.floor(target)));
    const nextVariant = this.videoVariants[nextIdx];
    if (!nextVariant) return false;

    this.activeVideoVariantIdx = nextIdx;
    this.activeVideoTrack = nextVariant;
    this.ctx.onVideoVariantChanged(nextVariant, nextIdx);

    // Advance only videoEpoch so the independent audio pump stays alive across
    // quality/variant switches.
    this.videoEpoch += 1;
    const sessionEpoch = this.epoch;
    const switchVideoEpoch = this.videoEpoch;
    this.videoAbort?.abort();
    this.videoAbort = null;
    this.compositor?.flushAndSeek(this.clockSec);
    void this.configureAndPumpVideo(
      nextVariant,
      this.clockSec * 1000,
      sessionEpoch,
      switchVideoEpoch,
    );
    return true;
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.playing = false;
    this.epoch += 1;
    this.videoEpoch += 1;
    this.audioEpoch += 1;

    this.stopRafLoop();
    this.unbindControlEvents();
    this.abortActivePumps();
    this.transport.abortAll();

    if (this.compositor) {
      this.compositor.dispose();
      this.compositor = null;
    }
    this.closeAudioDecoder();
    if (this.pcmAudio) {
      this.pcmAudio.dispose();
      this.pcmAudio = null;
    }
    if (this.wasmAudio) {
      if (this.usesPooledWasmAudio && this.wasmAudio instanceof WasmAudioWorkerClient) {
        releaseSharedWasmAudioDecoder(this.wasmAudio);
      } else {
        this.wasmAudio.destroy();
      }
      this.wasmAudio = null;
      this.usesPooledWasmAudio = false;
    }
    if (this.mountedCanvas) {
      this.mountedCanvas.remove();
      this.mountedCanvas = null;
    }
  }

  private resolveTargetCanvas(): HTMLCanvasElement | OffscreenCanvas | CompositorCanvasLike | null {
    if (this.opts.canvas) {
      return this.opts.canvas;
    }
    if (this.opts.getContext2d) {
      return null;
    }
    if (typeof document === 'undefined' || !this.ctx.video?.parentElement) {
      return null;
    }
    const canvas = document.createElement('canvas');
    canvas.style.position = 'absolute';
    canvas.style.inset = '0';
    canvas.style.width = '100%';
    canvas.style.height = '100%';
    canvas.style.pointerEvents = 'none';
    this.ctx.video.parentElement.appendChild(canvas);
    this.mountedCanvas = canvas;
    return canvas;
  }

  private isVideoRunCurrent(sessionEpoch: number, videoEpoch: number): boolean {
    return !this.disposed && sessionEpoch === this.epoch && videoEpoch === this.videoEpoch;
  }

  private isAudioRunCurrent(sessionEpoch: number, audioEpoch: number): boolean {
    return !this.disposed && sessionEpoch === this.epoch && audioEpoch === this.audioEpoch;
  }

  private syncPcmExternalState(): void {
    this.pcmAudio?.setExternalPlaybackState({
      playing: this.playing,
      clockSec: this.clockSec,
      playbackRate: this.playbackRate,
    });
  }

  private readonly handleVideoVolumeChange = (): void => {
    if (this.disposed) return;
    this.setVolume(this.ctx.video.volume, this.ctx.video.muted);
  };

  private readonly handleVideoRateChange = (): void => {
    if (this.disposed) return;
    this.setPlaybackRate(this.ctx.video.playbackRate);
  };

  private bindControlEvents(): void {
    this.ctx.video.addEventListener('volumechange', this.handleVideoVolumeChange);
    this.ctx.video.addEventListener('ratechange', this.handleVideoRateChange);
  }

  private unbindControlEvents(): void {
    this.ctx.video.removeEventListener('volumechange', this.handleVideoVolumeChange);
    this.ctx.video.removeEventListener('ratechange', this.handleVideoRateChange);
  }

  private async bootstrapPipelines(runEpoch: number): Promise<void> {
    const videoTrack = this.activeVideoTrack;
    if (!videoTrack || this.disposed || runEpoch !== this.epoch) return;

    const initialVideoEpoch = this.videoEpoch;
    try {
      const videoCfg = await this.fetchAndConfigureVideoInit(
        videoTrack,
        runEpoch,
        initialVideoEpoch,
      );
      if (!videoCfg || this.disposed || runEpoch !== this.epoch) return;

      if (this.mountedCanvas && videoCfg.width && videoCfg.height) {
        this.mountedCanvas.width = videoCfg.width;
        this.mountedCanvas.height = videoCfg.height;
      }

      if (this.activeAudioTrack && this.pcmAudio) {
        const audioInitSr = 48_000;
        const audioInitCh = this.activeAudioTrack.channels ?? 2;
        await this.pcmAudio.initExternalClock(audioInitSr, audioInitCh, {
          clockSec: this.clockSec,
          playing: this.playing,
          playbackRate: this.playbackRate,
          volume: this.volume,
          muted: this.muted,
        });
      }

      if (this.disposed || runEpoch !== this.epoch) return;

      this.ctx.onLoadedMetadata(this.durationSec, videoCfg.height ?? 0);
      this.ctx.onReady(
        this.videoVariants.length > 0
          ? this.videoVariants
          : videoCfg.width && videoCfg.height
            ? [{ width: videoCfg.width, height: videoCfg.height, bitrate_bps: 0 }]
            : undefined,
      );

      this.play();
      const startMs = this.clockSec * 1000;
      if (this.videoEpoch === initialVideoEpoch) {
        this.startVideoPump(videoTrack, startMs, runEpoch, initialVideoEpoch);
      }
      if (this.activeAudioTrack) {
        this.startAudioPump(this.activeAudioTrack, startMs, runEpoch, this.audioEpoch);
      }
    } catch (err) {
      if (this.disposed || runEpoch !== this.epoch) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      const msg = err instanceof Error ? err.message : String(err);
      this.triggerFallback(`WebCodecs init failed: ${msg}`);
    }
  }

  private async configureAndPumpVideo(
    track: NativeStreamTrackDTO,
    fromMs: number,
    sessionEpoch: number,
    videoEpoch: number,
  ): Promise<void> {
    try {
      const cfg = await this.fetchAndConfigureVideoInit(track, sessionEpoch, videoEpoch);
      if (!cfg || !this.isVideoRunCurrent(sessionEpoch, videoEpoch)) return;
      this.startVideoPump(track, fromMs, sessionEpoch, videoEpoch);
    } catch (err) {
      if (!this.isVideoRunCurrent(sessionEpoch, videoEpoch)) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      this.ctx.onError(
        err instanceof Error
          ? `Failed to switch video variant: ${err.message}`
          : 'Failed to switch video variant.',
      );
    }
  }

  private async fetchInitBytes(initUrl: string, signal: AbortSignal): Promise<Uint8Array> {
    const cached = this.transport.getCachedInit(initUrl);
    if (cached) return cached;

    const resp = await this.transport.fetchInit(initUrl, signal);
    try {
      if (!resp.ok) {
        throw new Error(`HTTP ${resp.status} fetching init segment`);
      }
      const bytes = await readResponseBytesAbortable(resp, signal, this.ctx.onBytes);
      this.transport.releaseResponse(resp);
      this.transport.setCachedInit(initUrl, bytes);
      return bytes;
    } catch (err) {
      this.transport.abortResponse(resp);
      throw err;
    }
  }

  private async fetchAndConfigureVideoInit(
    track: NativeStreamTrackDTO,
    sessionEpoch: number,
    videoEpoch: number,
  ): Promise<CmafTrackConfig | null> {
    const ac = new AbortController();
    this.videoAbort = ac;
    const initUrl = this.ctx.resolveUrl(track.init_url);
    const initBytes = await this.fetchInitBytes(initUrl, ac.signal);
    if (!this.isVideoRunCurrent(sessionEpoch, videoEpoch)) return null;

    const cfg = parseCmafInit(initBytes, 'video');
    if (!cfg) {
      this.triggerFallback('Unable to parse CMAF video init segment.');
      return null;
    }

    const decoderCfg = toVideoDecoderConfig(cfg, 'prefer-hardware');
    const ctor =
      this.opts.videoDecoderCtor ??
      ((globalThis as { VideoDecoder?: VideoDecoderCtorLike }).VideoDecoder ?? null);
    if (ctor && typeof ctor.isConfigSupported === 'function') {
      const support = await ctor.isConfigSupported(decoderCfg);
      if (!this.isVideoRunCurrent(sessionEpoch, videoEpoch)) return null;
      if (!support?.supported) {
        this.triggerFallback(`VideoDecoder does not support codec ${decoderCfg.codec}`);
        return null;
      }
    }

    this.compositor?.configure(decoderCfg);
    return cfg;
  }

  private startVideoPump(
    track: NativeStreamTrackDTO,
    fromMs: number,
    sessionEpoch: number,
    videoEpoch: number,
  ): void {
    this.videoAbort?.abort();
    const ac = new AbortController();
    this.videoAbort = ac;

    void this.runVideoPump(track, fromMs, sessionEpoch, videoEpoch, ac.signal).catch((err) => {
      if (!this.isVideoRunCurrent(sessionEpoch, videoEpoch) || ac.signal.aborted) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      this.ctx.onError(
        err instanceof Error ? `WebCodecs video pump error: ${err.message}` : 'Video pump error.',
      );
    });
  }

  private async runVideoPump(
    track: NativeStreamTrackDTO,
    fromMs: number,
    sessionEpoch: number,
    videoEpoch: number,
    signal: AbortSignal,
  ): Promise<void> {
    const manifest = this.ctx.session.native_stream;
    if (!manifest || !this.compositor) return;

    const initUrl = this.ctx.resolveUrl(track.init_url);
    const initBytes = await this.fetchInitBytes(initUrl, signal);
    const trackCfg = parseCmafInit(initBytes, 'video');
    if (!trackCfg || !this.isVideoRunCurrent(sessionEpoch, videoEpoch) || signal.aborted) return;

    const pos = computeInitialPullPosition(manifest, track, fromMs, null);
    let segIdx = pos.segIdx;
    let pendingSeekMs = pos.pendingSeekMs;
    let knownTotalSegs = pos.knownTotalSegs;
    const framer = new CmafFragmentFramer();

    while (
      this.isVideoRunCurrent(sessionEpoch, videoEpoch) &&
      !signal.aborted &&
      segIdx < knownTotalSegs
    ) {
      await this.compositor.waitForQueueSpace(signal);
      if (!this.isVideoRunCurrent(sessionEpoch, videoEpoch) || signal.aborted) return;

      const url = buildSegmentUrl(track, segIdx, pendingSeekMs, this.ctx.resolveUrl);
      pendingSeekMs = null;

      let resp: Response | null = null;
      try {
        resp = await this.transport.fetchSegment(url, signal);
        if (resp.status === 404) {
          this.transport.releaseResponse(resp);
          break;
        }
        if (!resp.ok) {
          throw new Error(`HTTP ${resp.status} fetching video segment ${segIdx}`);
        }
        const meta = parseSegmentResponseHeaders(resp.headers);
        if (meta.segIdx !== null) segIdx = meta.segIdx;
        if (meta.segCount !== null && meta.segCount > 0) knownTotalSegs = meta.segCount;

        framer.reset();
        const bytes = await readResponseBytesAbortable(resp, signal, this.ctx.onBytes);
        this.transport.releaseResponse(resp);
        resp = null;

        const fragments = [...framer.push(bytes), ...framer.finish()];
        for (const frag of fragments) {
          const samples = parseCmafFragment(frag, trackCfg);
          for (const sample of samples) {
            if (!this.isVideoRunCurrent(sessionEpoch, videoEpoch) || signal.aborted) return;
            await this.compositor.waitForQueueSpace(signal);
            if (!this.isVideoRunCurrent(sessionEpoch, videoEpoch) || signal.aborted) return;
            this.compositor.decodeSample(sample);
          }
        }
        segIdx += 1;
      } catch (err) {
        if (resp) this.transport.abortResponse(resp);
        throw err;
      }
    }

    if (this.isVideoRunCurrent(sessionEpoch, videoEpoch) && !signal.aborted) {
      await this.compositor.flush().catch(() => undefined);
    }
  }

  private startAudioPump(
    track: NativeStreamTrackDTO,
    fromMs: number,
    sessionEpoch: number,
    audioEpoch: number,
  ): void {
    this.audioAbort?.abort();
    const ac = new AbortController();
    this.audioAbort = ac;

    void this.runAudioPump(track, fromMs, sessionEpoch, audioEpoch, ac.signal).catch((err) => {
      if (!this.isAudioRunCurrent(sessionEpoch, audioEpoch) || ac.signal.aborted) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      this.ctx.onError(
        err instanceof Error ? `WebCodecs audio pump error: ${err.message}` : 'Audio pump error.',
      );
    });
  }

  private async runAudioPump(
    track: NativeStreamTrackDTO,
    fromMs: number,
    sessionEpoch: number,
    audioEpoch: number,
    signal: AbortSignal,
  ): Promise<void> {
    const manifest = this.ctx.session.native_stream;
    if (!manifest || !this.pcmAudio) return;

    const pos = computeInitialPullPosition(manifest, track, fromMs, null);
    let segIdx = pos.segIdx;
    let pendingSeekMs = pos.pendingSeekMs;
    let knownTotalSegs = pos.knownTotalSegs;
    const offsetSec = (track.timestamp_offset_ms ?? 0) / 1000;

    if (track.wasm_raw) {
      const wasm = this.ensureWasmAudioDecoder();
      if (!wasm.decodePcm) {
        this.triggerFallback('WASM direct PCM decoding is unavailable for raw audio track.');
        return;
      }
      const codecId = mapAudioCodecToGbraId(track.codec);
      let firstInEpoch = true;

      while (
        this.isAudioRunCurrent(sessionEpoch, audioEpoch) &&
        !signal.aborted &&
        segIdx < knownTotalSegs
      ) {
        await this.pcmAudio.waitForBudget(
          () => !this.isAudioRunCurrent(sessionEpoch, audioEpoch),
          signal,
          () => this.clockSec,
        );
        if (!this.isAudioRunCurrent(sessionEpoch, audioEpoch) || signal.aborted) return;

        const url = buildSegmentUrl(track, segIdx, pendingSeekMs, this.ctx.resolveUrl);
        pendingSeekMs = null;

        let resp: Response | null = null;
        try {
          resp = await this.transport.fetchSegment(url, signal);
          if (resp.status === 404) {
            this.transport.releaseResponse(resp);
            break;
          }
          if (!resp.ok) {
            throw new Error(`HTTP ${resp.status} fetching WASM audio segment ${segIdx}`);
          }
          const meta = parseSegmentResponseHeaders(resp.headers);
          if (meta.segIdx !== null) segIdx = meta.segIdx;
          if (meta.segCount !== null && meta.segCount > 0) knownTotalSegs = meta.segCount;

          const rawBuf = await readResponseBytesAbortable(resp, signal, this.ctx.onBytes);
          this.transport.releaseResponse(resp);
          resp = null;

          const decoded = await wasm.decodePcm(
            rawBuf,
            codecId,
            this.pcmAudio.getMaxChannels(),
            this.pcmAudio.getSampleRate(),
            signal,
            { reset: firstInEpoch, transferInput: true },
          );
          firstInEpoch = false;

          if (!this.isAudioRunCurrent(sessionEpoch, audioEpoch) || signal.aborted) return;
          if (decoded.frames > 0 && decoded.channels.length > 0) {
            this.pcmAudio.appendPcmSegment({
              channels: decoded.channels,
              frames: decoded.frames,
              sampleRate: decoded.sampleRate,
              ptsSec: decoded.firstPtsMs / 1000 + offsetSec,
            });
          }
          segIdx += 1;
        } catch (err) {
          if (resp) this.transport.abortResponse(resp);
          throw err;
        }
      }
      return;
    }

    // Native WebCodecs AudioDecoder path (AAC / Opus / FLAC -> PcmAudioEngine).
    const initUrl = this.ctx.resolveUrl(track.init_url);
    const initBytes = await this.fetchInitBytes(initUrl, signal);
    const audioCfg = parseCmafInit(initBytes, 'audio');
    if (!audioCfg || !this.isAudioRunCurrent(sessionEpoch, audioEpoch) || signal.aborted) return;

    this.audioTrackCfg = audioCfg;
    this.ensureAudioDecoder(audioCfg, offsetSec);

    const chunkCtor = this.opts.encodedAudioChunkCtor ?? getDefaultEncodedAudioChunkCtor();
    const framer = new CmafFragmentFramer();

    while (
      this.isAudioRunCurrent(sessionEpoch, audioEpoch) &&
      !signal.aborted &&
      segIdx < knownTotalSegs
    ) {
      await this.pcmAudio.waitForBudget(
        () => !this.isAudioRunCurrent(sessionEpoch, audioEpoch),
        signal,
        () => this.clockSec,
      );
      if (!this.isAudioRunCurrent(sessionEpoch, audioEpoch) || signal.aborted) return;

      const url = buildSegmentUrl(track, segIdx, pendingSeekMs, this.ctx.resolveUrl);
      pendingSeekMs = null;

      let resp: Response | null = null;
      try {
        resp = await this.transport.fetchSegment(url, signal);
        if (resp.status === 404) {
          this.transport.releaseResponse(resp);
          break;
        }
        if (!resp.ok) {
          throw new Error(`HTTP ${resp.status} fetching audio segment ${segIdx}`);
        }
        const meta = parseSegmentResponseHeaders(resp.headers);
        if (meta.segIdx !== null) segIdx = meta.segIdx;
        if (meta.segCount !== null && meta.segCount > 0) knownTotalSegs = meta.segCount;

        framer.reset();
        const bytes = await readResponseBytesAbortable(resp, signal, this.ctx.onBytes);
        this.transport.releaseResponse(resp);
        resp = null;

        const fragments = [...framer.push(bytes), ...framer.finish()];
        for (const frag of fragments) {
          const samples = parseCmafFragment(frag, audioCfg);
          for (const sample of samples) {
            if (
              !this.isAudioRunCurrent(sessionEpoch, audioEpoch) ||
              signal.aborted ||
              !this.audioDecoder ||
              this.audioDecoder.state !== 'configured'
            ) {
              return;
            }
            const chunkInit: EncodedAudioChunkInitLike = {
              type: sample.isKey ? 'key' : 'delta',
              timestamp: sample.ptsUs,
              duration: sample.durationUs > 0 ? sample.durationUs : undefined,
              data: sample.data,
            };
            const chunk: EncodedAudioChunkLike = chunkCtor
              ? new chunkCtor(chunkInit)
              : {
                  type: chunkInit.type,
                  timestamp: chunkInit.timestamp,
                  duration: chunkInit.duration ?? null,
                  byteLength: sample.data.byteLength,
                };
            this.audioDecoder.decode(chunk);
          }
        }
        segIdx += 1;
      } catch (err) {
        if (resp) this.transport.abortResponse(resp);
        throw err;
      }
    }

    if (
      this.isAudioRunCurrent(sessionEpoch, audioEpoch) &&
      !signal.aborted &&
      this.audioDecoder &&
      this.audioDecoder.state === 'configured'
    ) {
      await this.audioDecoder.flush().catch(() => undefined);
    }
  }

  private ensureWasmAudioDecoder(): WasmAudioDecoder {
    if (this.wasmAudio) return this.wasmAudio;
    if (this.opts.wasmAudioDecoder) {
      this.wasmAudio = this.opts.wasmAudioDecoder;
      this.usesPooledWasmAudio = false;
      return this.wasmAudio;
    }
    this.wasmAudio = acquireSharedWasmAudioDecoder();
    this.usesPooledWasmAudio = true;
    return this.wasmAudio;
  }

  private ensureAudioDecoder(cfg: CmafTrackConfig, offsetSec: number): void {
    const ctor = this.opts.audioDecoderCtor ?? getDefaultAudioDecoderCtor();
    if (!ctor) {
      throw new Error('AudioDecoder is not available in this runtime');
    }
    this.audioOffsetSec = offsetSec;

    if (!this.audioDecoder || this.audioDecoder.state === 'closed') {
      let instance: AudioDecoderLike | null = null;
      instance = new ctor({
        output: (audioData) => {
          try {
            if (this.disposed || this.audioDecoder !== instance || !this.pcmAudio) {
              return;
            }
            const planes = extractPlanarPcmFromAudioData(audioData);
            if (planes.length > 0 && audioData.numberOfFrames > 0) {
              this.pcmAudio.appendPcmSegment({
                channels: planes,
                frames: audioData.numberOfFrames,
                sampleRate: audioData.sampleRate,
                ptsSec: audioData.timestamp / 1_000_000 + this.audioOffsetSec,
              });
            }
          } finally {
            try {
              audioData.close();
            } catch {
              // Ignore double-close errors.
            }
          }
        },
        error: (err) => {
          if (this.disposed || this.audioDecoder !== instance) return;
          const msg = err instanceof Error ? err.message : String(err);
          this.triggerFallback(`WebCodecs AudioDecoder error: ${msg}`);
        },
      });
      this.audioDecoder = instance;
    }

    this.audioDecoder.configure(toAudioDecoderConfig(cfg));
  }

  private resetAudioDecoderForSeek(): void {
    this.wasmAudio?.reset();
    if (this.audioDecoder && this.audioDecoder.state !== 'closed') {
      try {
        this.audioDecoder.reset();
        if (this.audioTrackCfg) {
          this.audioDecoder.configure(toAudioDecoderConfig(this.audioTrackCfg));
        }
      } catch {
        this.closeAudioDecoder();
      }
    }
  }

  private closeAudioDecoder(): void {
    if (!this.audioDecoder) return;
    try {
      if (this.audioDecoder.state !== 'closed') {
        this.audioDecoder.close();
      }
    } catch {
      // Ignore teardown errors.
    }
    this.audioDecoder = null;
  }

  private abortActivePumps(): void {
    if (this.videoAbort) {
      this.videoAbort.abort();
      this.videoAbort = null;
    }
    if (this.audioAbort) {
      this.audioAbort.abort();
      this.audioAbort = null;
    }
  }

  private startRafLoop(): void {
    if (this.rafId !== null || this.disposed) return;
    if (typeof requestAnimationFrame !== 'function') return;

    const tick = (nowMs: number) => {
      this.rafId = null;
      if (this.disposed || !this.playing) return;

      const audioCtx = this.pcmAudio?.getAudioContext();
      let deltaSec = 0;
      if (
        audioCtx &&
        audioCtx.state === 'running' &&
        typeof audioCtx.currentTime === 'number' &&
        Number.isFinite(audioCtx.currentTime)
      ) {
        if (this.lastAudioCtxTimeSec !== null) {
          deltaSec = Math.max(0, audioCtx.currentTime - this.lastAudioCtxTimeSec);
        }
        this.lastAudioCtxTimeSec = audioCtx.currentTime;
      } else {
        deltaSec = Math.max(0, (nowMs - this.lastTickWallMs) / 1000);
        this.lastAudioCtxTimeSec = null;
      }
      this.lastTickWallMs = nowMs;

      // Clamp large timer jumps (e.g. background tab wakeup) to avoid skipping wildly.
      const clampedDelta = Math.min(0.25, deltaSec) * this.playbackRate;
      this.clockSec += clampedDelta;
      if (this.durationSec > 0 && this.clockSec >= this.durationSec) {
        this.clockSec = this.durationSec;
        this.playing = false;
      }

      this.compositor?.drawFrameAt(this.clockSec);
      this.syncPcmExternalState();

      if (this.playing) {
        this.rafId = requestAnimationFrame(tick);
      }
    };

    this.rafId = requestAnimationFrame(tick);
  }

  private stopRafLoop(): void {
    if (this.rafId !== null) {
      if (typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(this.rafId);
      }
      this.rafId = null;
    }
  }

  private triggerFallback(reason: string): void {
    if (this.disposed) return;
    const supportsNativeHls =
      typeof this.ctx.video?.canPlayType === 'function' &&
      this.ctx.video.canPlayType('application/vnd.apple.mpegurl') !== '';
    this.dispose();
    this.ctx.onFallback(reason, { code: 'webcodecs_fallback' }, supportsNativeHls);
  }
}
