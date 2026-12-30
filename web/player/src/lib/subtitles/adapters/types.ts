// Unified SubtitleAdapter lifecycle contract and source resolution types.

import type { SubtitleVideoFitMode } from '../bitmap/renderer.ts';
import type { LocalSubtitleTrack } from '../localSubtitle.ts';

export type SubtitleAdapterKind = 'vtt' | 'ass' | 'pgs' | 'vobsub';

export interface SubtitleTrackLike {
  readonly index: number;
  readonly codec: string;
  readonly url?: string;
  readonly manifest_url?: string;
  readonly font_urls?: readonly string[];
}

export interface SubtitleSessionLike {
  readonly subtitle_tracks: readonly SubtitleTrackLike[];
  readonly subtitle_delivery?: string;
  readonly font_urls?: readonly string[];
}

export interface SubtitleSelectionInput {
  readonly session: SubtitleSessionLike | null;
  readonly selectedSubIdx: number;
  readonly localSubtitle: LocalSubtitleTrack | null;
  readonly resolveMediaUrl: (rawUrl: string) => string;
  readonly canRenderPgs?: () => boolean;
  readonly canRenderVobSub?: () => boolean;
}

export type VttSubtitleSource =
  | {
      readonly kind: 'vtt';
      readonly origin: 'local';
      readonly rawVtt: string;
    }
  | {
      readonly kind: 'vtt';
      readonly origin: 'server';
      readonly url: string;
    };

export type AssSubtitleSource =
  | {
      readonly kind: 'ass';
      readonly origin: 'local';
      readonly content: string;
      readonly fontUrls: readonly string[];
    }
  | {
      readonly kind: 'ass';
      readonly origin: 'server';
      readonly url: string;
      readonly fontUrls: readonly string[];
    };

export type PgsSubtitleSource =
  | {
      readonly kind: 'pgs';
      readonly origin: 'local';
      readonly url: string;
    }
  | {
      readonly kind: 'pgs';
      readonly origin: 'server';
      readonly url: string;
      readonly manifestUrl?: string;
    };

export interface VobSubSubtitleSource {
  readonly kind: 'vobsub';
  readonly origin: 'server';
  readonly url: string;
}

export type ResolvedSubtitleSource =
  | VttSubtitleSource
  | AssSubtitleSource
  | PgsSubtitleSource
  | VobSubSubtitleSource;

export interface SubtitleAdapterMountContext {
  readonly video: HTMLVideoElement;
  readonly assHost: HTMLDivElement | null;
  readonly bitmapCanvas: HTMLCanvasElement | null;
  readonly initialTimeSec?: number;
  readonly offsetMs: number;
  readonly bottomOffset: number;
  readonly videoFit: SubtitleVideoFitMode;
  readonly onVttBlobUrlChange: (url: string) => void;
  readonly onVttLinesChange?: (lines: readonly string[]) => void;
  readonly onNotify: (message: string) => void;
  readonly onFallbackRenegotiate: () => void;
}

export interface SubtitleAdapterUpdateState {
  readonly offsetMs?: number;
  readonly bottomOffset?: number;
  readonly videoFit?: SubtitleVideoFitMode;
  readonly source?: ResolvedSubtitleSource;
}

export interface SubtitleAdapter {
  readonly kind: SubtitleAdapterKind;
  mount(ctx: SubtitleAdapterMountContext): void;
  update(state: SubtitleAdapterUpdateState): void;
  setOffset(offsetMs: number, bottomOffset?: number): void;
  resize(forceRepaint?: boolean): void;
  destroy(): void;
}

/**
 * Classifies transient network/5xx/429 fetch failures that should notify the user
 * without tripping permanent session-scoped client subtitle circuit breakers.
 */
export function isTransientSubtitleFetchError(err: unknown): boolean {
  if (!(err instanceof Error)) return false;
  if (err.name === 'TypeError') return true; // Network offline / connection reset
  const m = /^HTTP (\d{3})\b/.exec(err.message);
  if (m) {
    const code = Number(m[1]);
    return code === 429 || (code >= 500 && code <= 599);
  }
  return false;
}
