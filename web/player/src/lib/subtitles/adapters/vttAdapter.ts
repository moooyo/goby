// Unified WebVTT / SRT subtitle adapter: parses cues once into ParsedVttCue[]
// and drives primary DOM subtitle rendering via VideoFrameSync (matching the
// secondary subtitle pipeline), eliminating VTTCue baseline mutation and 250ms
// Blob URL rebuild churn. Lazily mounts a native `<track>` Blob ONLY when Safari
// enters native video fullscreen or native video Picture-in-Picture.

import { findActiveVttCues, parseWebVttCues, type ParsedVttCue } from '../dualSubtitle.ts';
import { VideoFrameSync, type VideoFrameSyncEvent } from '../frameSync.ts';
import { applyVttBottomOffset, shiftVttTimestamps, srtToWebVtt } from '../vtt.ts';
import type {
  SubtitleAdapter,
  SubtitleAdapterMountContext,
  SubtitleAdapterUpdateState,
  VttSubtitleSource,
} from './types.ts';

const EMPTY_LINES: readonly string[] = [];

function sameLines(a: readonly string[], b: readonly string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i += 1) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export interface VttSubtitleAdapterDeps {
  readonly fetchImpl?: typeof fetch;
  readonly createBlobUrl?: (vttText: string) => string;
  readonly revokeBlobUrl?: (url: string) => void;
}

function defaultCreateBlobUrl(vttText: string): string {
  return URL.createObjectURL(new Blob([vttText], { type: 'text/vtt' }));
}

function defaultRevokeBlobUrl(url: string): void {
  URL.revokeObjectURL(url);
}

function buildProcessedVtt(rawVtt: string, offsetMs: number, bottomOffset: number): string {
  const shifted = shiftVttTimestamps(rawVtt, offsetMs);
  return applyVttBottomOffset(shifted, bottomOffset);
}

type SafariPresentationVideo = HTMLVideoElement & {
  webkitDisplayingFullscreen?: boolean;
  webkitPresentationMode?: string;
};

function isVideoInNativeSurface(video: HTMLVideoElement): boolean {
  const safariVideo = video as SafariPresentationVideo;
  const webkitFs = Boolean(safariVideo.webkitDisplayingFullscreen);
  const webkitPip = safariVideo.webkitPresentationMode === 'picture-in-picture';
  const nativePip =
    typeof document !== 'undefined' && document.pictureInPictureElement === video;
  return webkitFs || webkitPip || nativePip;
}

export class VttSubtitleAdapter implements SubtitleAdapter {
  readonly kind = 'vtt' as const;

  private readonly source: VttSubtitleSource;
  private readonly fetchImpl: typeof fetch;
  private readonly createBlobUrl: (vttText: string) => string;
  private readonly revokeBlobUrl: (url: string) => void;
  private readonly abortController = new AbortController();

  private ctx: SubtitleAdapterMountContext | null = null;
  private rawVtt = '';
  private cues: readonly ParsedVttCue[] = [];
  private lastLines: readonly string[] = EMPTY_LINES;
  private frameSync: VideoFrameSync | null = null;
  private nativeSurfaceActive = false;
  private blobUrl = '';
  private offsetMs = 0;
  private bottomOffset = 0;
  private destroyed = false;

  constructor(source: VttSubtitleSource, deps: VttSubtitleAdapterDeps = {}) {
    this.source = source;
    this.fetchImpl = deps.fetchImpl ?? ((input, init) => fetch(input, init));
    this.createBlobUrl = deps.createBlobUrl ?? defaultCreateBlobUrl;
    this.revokeBlobUrl = deps.revokeBlobUrl ?? defaultRevokeBlobUrl;
  }

  mount(ctx: SubtitleAdapterMountContext): void {
    if (this.destroyed) return;
    this.ctx = ctx;
    this.offsetMs = ctx.offsetMs;
    this.bottomOffset = ctx.bottomOffset;
    this.nativeSurfaceActive = isVideoInNativeSurface(ctx.video);
    ctx.assHost?.replaceChildren();
    ctx.onVttBlobUrlChange('');
    this.emitLines(EMPTY_LINES);

    this.attachNativeSurfaceListeners(ctx.video);

    if (this.source.origin === 'local') {
      this.activateRawVtt(this.source.rawVtt);
      return;
    }

    const url = this.source.url;
    void (async () => {
      try {
        const resp = await this.fetchImpl(url, {
          signal: this.abortController.signal,
          credentials: 'omit',
        });
        if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
        const raw = await resp.text();
        if (this.destroyed || this.abortController.signal.aborted) return;
        this.activateRawVtt(srtToWebVtt(raw));
      } catch {
        if (!this.destroyed && !this.abortController.signal.aborted) {
          this.rawVtt = '';
          this.cues = [];
          this.emitLines(EMPTY_LINES);
          this.clearNativeBlob();
        }
      }
    })();
  }

  update(state: SubtitleAdapterUpdateState): void {
    if (this.destroyed) return;
    if (state.offsetMs !== undefined || state.bottomOffset !== undefined) {
      this.setOffset(
        state.offsetMs ?? this.offsetMs,
        state.bottomOffset ?? this.bottomOffset,
      );
    }
  }

  setOffset(offsetMs: number, bottomOffset?: number): void {
    if (this.destroyed) return;
    const prevOffset = this.offsetMs;
    const prevBottom = this.bottomOffset;
    this.offsetMs = offsetMs;
    if (bottomOffset !== undefined) {
      this.bottomOffset = bottomOffset;
    }
    if (this.offsetMs === prevOffset && this.bottomOffset === prevBottom) {
      return;
    }
    if (!this.rawVtt || !this.ctx) {
      return;
    }

    if (this.offsetMs !== prevOffset) {
      if (this.frameSync) {
        this.frameSync.requestImmediateRender({ force: true });
      } else {
        this.syncDomCueAt(this.ctx.video.currentTime);
      }
    }

    // Only rebuild a native <track> Blob if Safari native fullscreen / PiP is active.
    if (this.nativeSurfaceActive) {
      this.publishNativeBlob();
    }
  }

  resize(): void {
    // DOM overlay cues scale automatically via CSS tokens.
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.abortController.abort();
    if (this.ctx) {
      this.detachNativeSurfaceListeners(this.ctx.video);
    }
    this.frameSync?.stop();
    this.frameSync = null;
    this.clearNativeBlob();
    this.emitLines(EMPTY_LINES);
    this.cues = [];
    this.rawVtt = '';
    this.ctx = null;
  }

  private activateRawVtt(rawVtt: string): void {
    if (this.destroyed || !this.ctx) return;
    this.rawVtt = rawVtt;
    this.cues = parseWebVttCues(rawVtt);

    this.frameSync?.stop();
    this.frameSync = new VideoFrameSync({
      video: this.ctx.video,
      onFrame: this.handleFrame,
    });
    this.frameSync.start();
    this.syncDomCueAt(this.ctx.video.currentTime);

    if (this.nativeSurfaceActive) {
      this.publishNativeBlob();
    }
  }

  private readonly handleFrame = (event: VideoFrameSyncEvent): void => {
    if (this.destroyed) return;
    this.syncDomCueAt(event.mediaTimeSec);
  };

  private syncDomCueAt(mediaTimeSec: number): void {
    if (this.destroyed) return;
    if (this.nativeSurfaceActive || this.cues.length === 0 || !Number.isFinite(mediaTimeSec)) {
      this.emitLines(EMPTY_LINES);
      return;
    }
    const next = findActiveVttCues(this.cues, mediaTimeSec * 1000, this.offsetMs);
    this.emitLines(next.length === 0 ? EMPTY_LINES : next);
  }

  private emitLines(lines: readonly string[]): void {
    if (sameLines(this.lastLines, lines)) return;
    this.lastLines = lines;
    this.ctx?.onVttLinesChange?.(lines);
  }

  private publishNativeBlob(): void {
    if (this.destroyed || !this.ctx || !this.rawVtt) return;
    const processed = buildProcessedVtt(this.rawVtt, this.offsetMs, this.bottomOffset);
    const nextUrl = this.createBlobUrl(processed);
    if (this.blobUrl) {
      this.revokeBlobUrl(this.blobUrl);
    }
    this.blobUrl = nextUrl;
    this.ctx.onVttBlobUrlChange(nextUrl);
  }

  private clearNativeBlob(): void {
    if (this.blobUrl) {
      this.revokeBlobUrl(this.blobUrl);
      this.blobUrl = '';
    }
    this.ctx?.onVttBlobUrlChange('');
  }

  private readonly onEnterNativeSurface = (): void => {
    if (this.destroyed || this.nativeSurfaceActive) return;
    this.nativeSurfaceActive = true;
    this.emitLines(EMPTY_LINES);
    if (this.rawVtt) {
      this.publishNativeBlob();
    }
  };

  private readonly onExitNativeSurface = (): void => {
    if (this.destroyed || !this.nativeSurfaceActive) return;
    this.nativeSurfaceActive = false;
    this.clearNativeBlob();
    if (this.ctx) {
      this.syncDomCueAt(this.ctx.video.currentTime);
    }
  };

  private readonly onWebkitPresentationModeChanged = (): void => {
    if (this.destroyed || !this.ctx) return;
    if (isVideoInNativeSurface(this.ctx.video)) {
      this.onEnterNativeSurface();
    } else {
      this.onExitNativeSurface();
    }
  };

  private attachNativeSurfaceListeners(video: HTMLVideoElement): void {
    if (typeof video.addEventListener !== 'function') return;
    video.addEventListener('webkitbeginfullscreen', this.onEnterNativeSurface);
    video.addEventListener('webkitendfullscreen', this.onExitNativeSurface);
    video.addEventListener('enterpictureinpicture', this.onEnterNativeSurface);
    video.addEventListener('leavepictureinpicture', this.onExitNativeSurface);
    video.addEventListener('webkitpresentationmodechanged', this.onWebkitPresentationModeChanged);
  }

  private detachNativeSurfaceListeners(video: HTMLVideoElement): void {
    if (typeof video.removeEventListener !== 'function') return;
    video.removeEventListener('webkitbeginfullscreen', this.onEnterNativeSurface);
    video.removeEventListener('webkitendfullscreen', this.onExitNativeSurface);
    video.removeEventListener('enterpictureinpicture', this.onEnterNativeSurface);
    video.removeEventListener('leavepictureinpicture', this.onExitNativeSurface);
    video.removeEventListener('webkitpresentationmodechanged', this.onWebkitPresentationModeChanged);
  }
}
