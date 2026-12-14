// WebVTT / SRT subtitle adapter: handles local & server text cue loading,
// fast-path in-place VTTCue offset/line mutation, and debounced Blob URL sync.

import { applyVttBottomOffset, shiftVttTimestamps, srtToWebVtt } from '../vtt.ts';
import type {
  SubtitleAdapter,
  SubtitleAdapterMountContext,
  SubtitleAdapterUpdateState,
  VttSubtitleSource,
} from './types.ts';

interface VttCueBaseline {
  readonly cue: VTTCue;
  readonly origStart: number;
  readonly origEnd: number;
  readonly origLine: number | 'auto';
  readonly hadExplicitLine: boolean;
}

export interface VttSubtitleAdapterDeps {
  readonly fetchImpl?: typeof fetch;
  readonly createBlobUrl?: (vttText: string) => string;
  readonly revokeBlobUrl?: (url: string) => void;
  readonly setTimeoutImpl?: (cb: () => void, ms: number) => number;
  readonly clearTimeoutImpl?: (id: number) => void;
  readonly blobSyncDebounceMs?: number;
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

export class VttSubtitleAdapter implements SubtitleAdapter {
  readonly kind = 'vtt' as const;

  private readonly source: VttSubtitleSource;
  private readonly fetchImpl: typeof fetch;
  private readonly createBlobUrl: (vttText: string) => string;
  private readonly revokeBlobUrl: (url: string) => void;
  private readonly setTimeoutImpl: (cb: () => void, ms: number) => number;
  private readonly clearTimeoutImpl: (id: number) => void;
  private readonly blobSyncDebounceMs: number;
  private readonly abortController = new AbortController();

  private ctx: SubtitleAdapterMountContext | null = null;
  private rawVtt = '';
  private blobUrl = '';
  private offsetMs = 0;
  private bottomOffset = 0;
  private appliedOffsetMs = 0;
  private appliedBottomOffset = 0;
  private baseline: { url: string; entries: VttCueBaseline[] } | null = null;
  private blobSyncTimer: number | null = null;
  private destroyed = false;

  constructor(source: VttSubtitleSource, deps: VttSubtitleAdapterDeps = {}) {
    this.source = source;
    this.fetchImpl = deps.fetchImpl ?? ((input, init) => fetch(input, init));
    this.createBlobUrl = deps.createBlobUrl ?? defaultCreateBlobUrl;
    this.revokeBlobUrl = deps.revokeBlobUrl ?? defaultRevokeBlobUrl;
    this.setTimeoutImpl =
      deps.setTimeoutImpl ?? ((cb, ms) => globalThis.setTimeout(cb, ms) as unknown as number);
    this.clearTimeoutImpl =
      deps.clearTimeoutImpl ?? ((id) => globalThis.clearTimeout(id as unknown as ReturnType<typeof setTimeout>));
    this.blobSyncDebounceMs = deps.blobSyncDebounceMs ?? 250;
  }

  mount(ctx: SubtitleAdapterMountContext): void {
    if (this.destroyed) return;
    this.ctx = ctx;
    this.offsetMs = ctx.offsetMs;
    this.bottomOffset = ctx.bottomOffset;
    ctx.assHost?.replaceChildren();

    if (this.source.origin === 'local') {
      this.publishRawVtt(this.source.rawVtt);
      return;
    }

    ctx.onVttBlobUrlChange('');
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
        this.publishRawVtt(srtToWebVtt(raw));
      } catch {
        if (!this.destroyed && !this.abortController.signal.aborted) {
          this.rawVtt = '';
          this.ctx?.onVttBlobUrlChange('');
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
    this.offsetMs = offsetMs;
    if (bottomOffset !== undefined) {
      this.bottomOffset = bottomOffset;
    }

    if (!this.rawVtt || !this.blobUrl || !this.ctx) {
      return;
    }

    // Skip redundant rebuild if the Blob was just created with these exact values.
    if (
      this.offsetMs === this.appliedOffsetMs &&
      this.bottomOffset === this.appliedBottomOffset
    ) {
      return;
    }

    // Fast path: mutate loaded VTTCue instances in-place to avoid remounting
    // <track> and flickering on every slider tick.
    const video = this.ctx.video;
    const activeTrack =
      video?.textTracks && video.textTracks.length > 0
        ? video.textTracks[video.textTracks.length - 1]
        : null;
    const cueList = activeTrack?.cues;

    if (cueList && cueList.length > 0) {
      if (!this.baseline || this.baseline.url !== this.blobUrl) {
        const baseOffsetSec = this.appliedOffsetMs / 1000;
        const baseBottom = this.appliedBottomOffset;
        const entries: VttCueBaseline[] = [];
        for (let i = 0; i < cueList.length; i += 1) {
          const cue = cueList[i] as VTTCue;
          const origLine = cue.line;
          const hadExplicitLine =
            baseBottom > 0
              ? origLine !== 'auto' &&
                origLine !== Math.max(50, Math.min(96, 96 - Math.round(baseBottom)))
              : origLine !== 'auto';
          entries.push({
            cue,
            origStart: Math.max(0, cue.startTime - baseOffsetSec),
            origEnd: Math.max(0.001, cue.endTime - baseOffsetSec),
            origLine: hadExplicitLine ? origLine : 'auto',
            hadExplicitLine,
          });
        }
        this.baseline = { url: this.blobUrl, entries };
      }

      const deltaSec = this.offsetMs / 1000;
      const clampedBottom = Math.round(Math.min(16, Math.max(0, this.bottomOffset)));
      const nextLine: number | 'auto' =
        clampedBottom > 0 ? Math.max(50, Math.min(96, 96 - clampedBottom)) : 'auto';
      for (const entry of this.baseline.entries) {
        const nextStart = Math.max(0, entry.origStart + deltaSec);
        const nextEnd = Math.max(nextStart + 0.001, entry.origEnd + deltaSec);
        entry.cue.startTime = nextStart;
        entry.cue.endTime = nextEnd;
        if (!entry.hadExplicitLine) {
          entry.cue.line = nextLine;
        }
      }
      this.appliedOffsetMs = this.offsetMs;
      this.appliedBottomOffset = this.bottomOffset;

      // Debounce syncing the underlying Blob URL once slider movement settles so
      // native fullscreen / PiP re-reads also observe the finalized VTT payload.
      this.clearBlobSyncTimer();
      const capturedRaw = this.rawVtt;
      const capturedOffset = this.offsetMs;
      const capturedBottom = this.bottomOffset;
      this.blobSyncTimer = this.setTimeoutImpl(() => {
        this.blobSyncTimer = null;
        if (this.destroyed || this.rawVtt !== capturedRaw || !this.rawVtt) return;
        const processed = buildProcessedVtt(capturedRaw, capturedOffset, capturedBottom);
        const nextUrl = this.createBlobUrl(processed);
        if (this.blobUrl) {
          this.revokeBlobUrl(this.blobUrl);
        }
        this.blobUrl = nextUrl;
        this.baseline = null;
        this.ctx?.onVttBlobUrlChange(nextUrl);
      }, this.blobSyncDebounceMs);
      return;
    }

    // Fallback when browser has not yet parsed VTTCue objects: regenerate Blob URL.
    this.clearBlobSyncTimer();
    const processed = buildProcessedVtt(this.rawVtt, this.offsetMs, this.bottomOffset);
    const nextUrl = this.createBlobUrl(processed);
    this.revokeBlobUrl(this.blobUrl);
    this.blobUrl = nextUrl;
    this.appliedOffsetMs = this.offsetMs;
    this.appliedBottomOffset = this.bottomOffset;
    this.baseline = null;
    this.ctx.onVttBlobUrlChange(nextUrl);
  }

  resize(): void {
    // Native WebVTT <track> cues scale automatically with the <video> element.
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.abortController.abort();
    this.clearBlobSyncTimer();
    if (this.blobUrl) {
      this.revokeBlobUrl(this.blobUrl);
      this.blobUrl = '';
    }
    this.baseline = null;
    this.rawVtt = '';
    this.ctx = null;
  }

  private publishRawVtt(rawVtt: string): void {
    if (this.destroyed || !this.ctx) return;
    this.rawVtt = rawVtt;
    const appliedOffset = this.offsetMs;
    const appliedBottom = this.bottomOffset;
    const processed = buildProcessedVtt(rawVtt, appliedOffset, appliedBottom);
    const nextUrl = this.createBlobUrl(processed);
    if (this.blobUrl) {
      this.revokeBlobUrl(this.blobUrl);
    }
    this.blobUrl = nextUrl;
    this.appliedOffsetMs = appliedOffset;
    this.appliedBottomOffset = appliedBottom;
    this.baseline = null;
    this.ctx.onVttBlobUrlChange(nextUrl);
  }

  private clearBlobSyncTimer(): void {
    if (this.blobSyncTimer !== null) {
      this.clearTimeoutImpl(this.blobSyncTimer);
      this.blobSyncTimer = null;
    }
  }
}
