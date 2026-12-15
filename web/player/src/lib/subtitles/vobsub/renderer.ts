// DVD VobSub (GVOB) bitmap subtitle track source and renderer wrapper over the
// shared BitmapSubtitleOverlayRenderer, with off-main-thread Web Worker decoding.

import {
  BitmapSubtitleOverlayRenderer,
  toBitmapTextureSource,
  type BitmapCueResolution,
  type BitmapTrackSource,
  type BitmapTrackSourceContext,
  type SubtitleVideoFitMode,
} from '../bitmap/renderer.ts';
import type { DecodedVobSubTrack } from '../bitmap/worker.ts';
import { BitmapDecodeWorkerClient, disposeDecodedVobSubTrack } from '../bitmap/workerClient.ts';
import type { GpuCompositorBackend, SubtitleBitmapItem } from '../gpuCompositor.ts';
import { findVobSubCueIndexAtTime } from './parser.ts';

export class VobSubTrackSource implements BitmapTrackSource {
  private readonly url: string;
  private readonly workerClient = new BitmapDecodeWorkerClient();
  private track: DecodedVobSubTrack | null = null;
  private disposed = false;

  constructor(url: string) {
    this.url = url;
  }

  getDefaultIntrinsicDimensions(): { readonly width: number; readonly height: number } {
    return {
      width: this.track?.canvasWidth || 720,
      height: this.track?.canvasHeight || 480,
    };
  }

  isReady(): boolean {
    return this.track !== null;
  }

  async load(ctx: BitmapTrackSourceContext): Promise<void> {
    let resp: Response;
    try {
      resp = await fetch(this.url, {
        signal: ctx.signal,
        credentials: 'omit',
      });
    } catch (err) {
      if (this.disposed || ctx.signal.aborted) {
        return;
      }
      throw err;
    }

    if (!resp.ok) {
      throw new Error(`HTTP ${resp.status}`);
    }

    let buffer: ArrayBuffer;
    try {
      buffer = await resp.arrayBuffer();
    } catch (err) {
      if (this.disposed || ctx.signal.aborted) {
        return;
      }
      throw err;
    }

    if (this.disposed || ctx.signal.aborted) {
      return;
    }

    const decoded = await this.workerClient.decodeVobSub(buffer);
    if (this.disposed || ctx.signal.aborted) {
      disposeDecodedVobSubTrack(decoded);
      return;
    }
    this.track = decoded;
  }

  resolveCue(effectiveSec: number, intrinsicW: number, intrinsicH: number): BitmapCueResolution {
    const track = this.track;
    if (!track) {
      return { key: 'vobsub:none', items: [] };
    }

    const cueIdx = findVobSubCueIndexAtTime(track, effectiveSec);
    if (cueIdx < 0) {
      return { key: 'vobsub:-1', items: [] };
    }

    const cue = track.cues[cueIdx]!;
    const vobW = track.canvasWidth > 0 ? track.canvasWidth : intrinsicW;
    const vobH = track.canvasHeight > 0 ? track.canvasHeight : intrinsicH;

    const item: SubtitleBitmapItem = {
      cacheKey: cue,
      sourceWidth: cue.width,
      sourceHeight: cue.height,
      x: cue.x,
      y: cue.y,
      subtitleSpaceWidth: vobW,
      subtitleSpaceHeight: vobH,
      decodeSource: () => toBitmapTextureSource(cue),
    };

    return {
      key: `vobsub:${cueIdx}`,
      items: [item],
      fallbackIntrinsicWidth: track.canvasWidth || undefined,
      fallbackIntrinsicHeight: track.canvasHeight || undefined,
    };
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.workerClient.dispose();
    disposeDecodedVobSubTrack(this.track);
    this.track = null;
  }
}

export interface VobSubCanvasRendererOptions {
  readonly video: HTMLVideoElement;
  readonly canvas: HTMLCanvasElement;
  readonly url: string;
  readonly timeOffsetMs?: number;
  readonly videoFit?: SubtitleVideoFitMode;
  readonly brightness?: number;
}

export class VobSubCanvasRenderer {
  private readonly overlay: BitmapSubtitleOverlayRenderer;

  constructor(options: VobSubCanvasRendererOptions) {
    const source = new VobSubTrackSource(options.url);
    this.overlay = new BitmapSubtitleOverlayRenderer({
      video: options.video,
      canvas: options.canvas,
      source,
      timeOffsetMs: options.timeOffsetMs,
      videoFit: options.videoFit,
      brightness: options.brightness,
    });
  }

  get backend(): GpuCompositorBackend | null {
    return this.overlay.backend;
  }

  setVideoFit(fit: SubtitleVideoFitMode): void {
    this.overlay.setVideoFit(fit);
  }

  setTimeOffsetMs(offsetMs: number): void {
    this.overlay.setTimeOffsetMs(offsetMs);
  }

  setBrightness(brightness: number): void {
    this.overlay.setBrightness(brightness);
  }

  load(): Promise<void> {
    return this.overlay.load();
  }

  dispose(): void {
    this.overlay.dispose();
  }
}
