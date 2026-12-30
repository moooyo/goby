import type { PlaybackSessionResponse } from '../../lib/api.ts';
import type { DetectedMseEngine } from '../../lib/mediaframe/mseDetect.ts';
import type { NativeMediaFramePlayer } from '../../lib/mediaframe/msePlayer.ts';
import { isHlsStream } from './types.ts';

let msePlayerModulePromise: Promise<typeof import('../../lib/mediaframe/msePlayer.ts')> | null =
  null;

/**
 * Starts loading the `msePlayer` JS chunk eagerly (e.g. in parallel with session
 * negotiation) so the module is already warm when `MsePlaybackAdapter.attach()` runs.
 */
export function preloadMsePlayer(): Promise<typeof import('../../lib/mediaframe/msePlayer.ts')> {
  if (!msePlayerModulePromise) {
    msePlayerModulePromise = import('../../lib/mediaframe/msePlayer.ts').catch((err) => {
      msePlayerModulePromise = null;
      throw err;
    });
  }
  return msePlayerModulePromise;
}

export type PlaybackAdapterKind = 'direct' | 'mse' | 'safari_hls';

export interface PlaybackAdapter {
  readonly kind: PlaybackAdapterKind;
  attach(): void;
  selectAudioTrack(trackIndex: number): boolean;
  selectVideoVariant(target: 'auto' | number): boolean;
  setNightMode?(enabled: boolean): boolean | void;
  isDirectPcmActive?(): boolean;
  isDirectPcmPending?(): boolean;
  dispose(): void;
}

export interface PlaybackElementPrefs {
  readonly volume: number;
  readonly muted: boolean;
  readonly playbackRate: number;
  readonly nightMode?: boolean;
}

export interface PlaybackAdapterContext {
  readonly video: HTMLVideoElement;
  readonly session: PlaybackSessionResponse;
  readonly resolvedUrl: string;
  readonly startSec: number;
  readonly parallelDownloads: number;
  readonly initialAudioTrackIdx: number | undefined;
  readonly resolveUrl: (rawPath: string) => string;
  readonly getPlaybackPrefs: () => PlaybackElementPrefs;
  readonly isStillCurrent: () => boolean;
  readonly onBytes: (bytes: number) => void;
  readonly onPresentationConfirmed: () => void;
  readonly onLoadedMetadata: (durationSec: number, videoHeight: number) => void;
  readonly onReady: (
    variants?: readonly { width: number; height: number; bitrate_bps: number }[],
  ) => void;
  readonly onAutoplayBlocked?: () => void;
  readonly onVideoVariantChanged: (variant: { readonly height: number }, index: number) => void;
  readonly onFallback: (
    reason: string,
    detail: { readonly httpStatus?: number; readonly code?: string } | undefined,
    supportsNativeHls: boolean,
  ) => void;
  readonly onError: (
    message: string,
    detail?: { readonly httpStatus?: number; readonly code?: string },
  ) => void;
  readonly onUnsupported: (message: string) => void;
}

export interface PlaybackAdapterFactoryOptions {
  readonly forceSafariHls?: boolean;
}

export type PlaybackAdapterFactory = (
  ctx: PlaybackAdapterContext,
  options?: PlaybackAdapterFactoryOptions,
) => PlaybackAdapter;

abstract class BaseVideoPlaybackAdapter implements PlaybackAdapter {
  abstract readonly kind: PlaybackAdapterKind;
  protected readonly ctx: PlaybackAdapterContext;
  protected attached = false;
  protected disposed = false;
  protected deferAutoplayToMetadata = false;

  private readonly ownsInitialSeek: boolean;
  private frameHandle: number | undefined;

  constructor(ctx: PlaybackAdapterContext, ownsInitialSeek: boolean) {
    this.ctx = ctx;
    this.ownsInitialSeek = ownsInitialSeek;
  }

  abstract attach(): void;

  selectAudioTrack(_trackIndex: number): boolean {
    return false;
  }

  selectVideoVariant(_target: 'auto' | number): boolean {
    return false;
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.deferAutoplayToMetadata = false;
    this.unbindElement();
    this.teardownEngine();
    if (this.attached) {
      this.resetVideoElement();
    }
  }

  protected teardownEngine(): void {
    // Subclasses with an underlying engine override this hook.
  }

  protected bindElement(): void {
    const { video } = this.ctx;
    this.applyPlaybackPrefs();
    video.addEventListener('playing', this.onPlaying, { once: true });
    video.addEventListener('loadedmetadata', this.onLoadedMetadata, { once: true });
    this.attached = true;
  }

  protected unbindElement(): void {
    const { video } = this.ctx;
    video.removeEventListener('playing', this.onPlaying);
    video.removeEventListener('loadedmetadata', this.onLoadedMetadata);
    if (this.frameHandle !== undefined) {
      video.cancelVideoFrameCallback?.(this.frameHandle);
      this.frameHandle = undefined;
    }
  }

  protected resetVideoElement(): void {
    const { video } = this.ctx;
    video.pause();
    video.removeAttribute('src');
    video.load();
  }

  private applyPlaybackPrefs(): void {
    const { video, getPlaybackPrefs } = this.ctx;
    const prefs = getPlaybackPrefs();
    video.volume = prefs.volume;
    video.muted = prefs.muted;
    video.playbackRate = prefs.playbackRate;
  }

  private readonly onPlaying = (): void => {
    if (this.disposed) return;
    const { video, onPresentationConfirmed } = this.ctx;
    if (!video.videoWidth || typeof video.requestVideoFrameCallback !== 'function') {
      onPresentationConfirmed();
      return;
    }
    this.frameHandle = video.requestVideoFrameCallback(() => {
      this.frameHandle = undefined;
      if (!this.disposed) {
        onPresentationConfirmed();
      }
    });
  };

  private readonly onLoadedMetadata = (): void => {
    if (this.disposed) return;
    const { video, startSec, onLoadedMetadata } = this.ctx;
    // NativeMediaFramePlayer owns initial seeking in handleSourceOpen(); setting
    // video.currentTime a second time here can restart MSE pipelines on non-zero PTS.
    if (
      !this.ownsInitialSeek &&
      startSec > 0 &&
      Number.isFinite(video.duration) &&
      startSec < video.duration
    ) {
      video.currentTime = startSec;
    }
    onLoadedMetadata(video.duration, video.videoHeight);
    this.applyPlaybackPrefs();
    if (this.deferAutoplayToMetadata) {
      this.deferAutoplayToMetadata = false;
      this.attemptAutoplay();
    }
  };

  protected attemptAutoplay(): void {
    void this.ctx.video.play().catch((err: unknown) => {
      if (!this.disposed && err instanceof Error && err.name === 'NotAllowedError') {
        this.ctx.onAutoplayBlocked?.();
      }
    });
  }
}

/**
 * Direct progressive playback against `<video src="...">`.
 */
export class DirectPlaybackAdapter extends BaseVideoPlaybackAdapter {
  readonly kind = 'direct' as const;

  constructor(ctx: PlaybackAdapterContext) {
    super(ctx, false);
  }

  attach(): void {
    if (this.disposed || !this.ctx.isStillCurrent()) return;
    this.bindElement();
    if (this.ctx.startSec > 0) {
      this.ctx.video.preload = 'metadata';
      this.deferAutoplayToMetadata = true;
    }
    this.ctx.video.src = this.ctx.resolvedUrl;
    if (!this.deferAutoplayToMetadata) {
      this.attemptAutoplay();
    }
  }
}

/**
 * Native Apple HLS playback against `<video src="...master.m3u8">`.
 */
export class SafariHlsPlaybackAdapter extends BaseVideoPlaybackAdapter {
  readonly kind = 'safari_hls' as const;

  constructor(ctx: PlaybackAdapterContext) {
    super(ctx, false);
  }

  attach(): void {
    if (this.disposed || !this.ctx.isStillCurrent()) return;
    if (!this.ctx.video.canPlayType('application/vnd.apple.mpegurl')) {
      this.ctx.onUnsupported(
        '当前浏览器不支持原生 MSE / ManagedMediaSource 或 HLS 播放。',
      );
      return;
    }
    this.bindElement();
    if (this.ctx.startSec > 0) {
      this.ctx.video.preload = 'metadata';
      this.deferAutoplayToMetadata = true;
    }
    this.ctx.video.src = this.ctx.resolvedUrl;
    if (!this.deferAutoplayToMetadata) {
      this.attemptAutoplay();
    }
  }
}

/**
 * Native mediaframe.v1 MSE / ManagedMediaSource playback wrapping `NativeMediaFramePlayer`.
 */
export class MsePlaybackAdapter extends BaseVideoPlaybackAdapter {
  readonly kind = 'mse' as const;
  private readonly engine: DetectedMseEngine;
  private nativePlayer: NativeMediaFramePlayer | null = null;

  constructor(ctx: PlaybackAdapterContext, engine: DetectedMseEngine) {
    super(ctx, true);
    this.engine = engine;
  }

  attach(): void {
    if (this.disposed || !this.ctx.isStillCurrent()) return;
    const manifest = this.ctx.session.native_stream;
    if (!manifest) {
      this.ctx.onUnsupported('缺少原生 MSE 流清单。');
      return;
    }
    this.bindElement();
    void preloadMsePlayer()
      .then(({ NativeMediaFramePlayer }) => {
        if (this.disposed || !this.ctx.isStillCurrent()) return;
        const player = new NativeMediaFramePlayer(
          {
            video: this.ctx.video,
            manifest,
            resolveUrl: this.ctx.resolveUrl,
            startSec: this.ctx.startSec,
            parallelDownloads: this.ctx.parallelDownloads,
            onBytes: this.ctx.onBytes,
            initialAudioTrackIdx: this.ctx.initialAudioTrackIdx,
            nightMode: this.ctx.getPlaybackPrefs().nightMode,
            onReady: () => {
              if (this.disposed) return;
              this.ctx.onReady(this.nativePlayer?.getVideoVariants());
              this.attemptAutoplay();
            },
            onVideoVariantChanged: (variant, index) => {
              if (this.disposed) return;
              this.ctx.onVideoVariantChanged(variant, index);
            },
            onFallback: (reason, detail) => {
              if (this.disposed) return;
              this.nativePlayer = null;
              this.ctx.onFallback(
                reason,
                detail,
                this.ctx.video.canPlayType('application/vnd.apple.mpegurl') !== '',
              );
            },
            onError: (msg, detail) => {
              if (this.disposed) return;
              this.nativePlayer = null;
              this.ctx.onError(msg, detail);
            },
          },
          this.engine,
        );
        this.nativePlayer = player;
        player.attach();
      })
      .catch((err) => {
        if (this.disposed || !this.ctx.isStillCurrent()) return;
        this.ctx.onError(
          err instanceof Error ? `无法加载 MSE 播放器：${err.message}` : '无法加载 MSE 播放器。',
        );
      });
  }

  override selectAudioTrack(trackIndex: number): boolean {
    return this.nativePlayer?.selectAudioTrack(trackIndex) ?? false;
  }

  override selectVideoVariant(target: 'auto' | number): boolean {
    return this.nativePlayer?.selectVideoVariant(target) ?? false;
  }

  setNightMode(enabled: boolean): boolean {
    return this.nativePlayer?.setNightMode(enabled) ?? true;
  }

  isDirectPcmActive(): boolean {
    return this.nativePlayer?.isDirectPcmActive() ?? false;
  }

  isDirectPcmPending(): boolean {
    const manifest = this.ctx.session.native_stream;
    if (!manifest?.video) return false;
    if (this.nativePlayer) {
      return this.nativePlayer.isDirectPcmPending();
    }
    const requested =
      this.ctx.initialAudioTrackIdx !== undefined
        ? manifest.audio_tracks?.find((a) => a.index === this.ctx.initialAudioTrackIdx)
        : undefined;
    const track = requested ?? manifest.audio;
    return Boolean(track?.wasm_raw);
  }

  protected override teardownEngine(): void {
    if (this.nativePlayer) {
      this.nativePlayer.destroy();
      this.nativePlayer = null;
    }
  }
}

export function createDefaultPlaybackAdapter(
  detectMseEngine: (
    manifest: PlaybackSessionResponse['native_stream'],
  ) => DetectedMseEngine | null,
): PlaybackAdapterFactory {
  return (ctx, options) => {
    if (options?.forceSafariHls) {
      return new SafariHlsPlaybackAdapter(ctx);
    }
    const useHls = isHlsStream(ctx.session, ctx.resolvedUrl);
    if (!useHls) {
      return new DirectPlaybackAdapter(ctx);
    }
    const nativeEngine = detectMseEngine(ctx.session.native_stream);
    if (nativeEngine && ctx.session.native_stream) {
      return new MsePlaybackAdapter(ctx, nativeEngine);
    }
    return new SafariHlsPlaybackAdapter(ctx);
  };
}
