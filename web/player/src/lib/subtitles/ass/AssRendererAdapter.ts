// ASS subtitle renderer adapter contract and bundled WASM factory wiring.

import type { FontAttachmentRef } from '../../../types.ts';
import {
  canRenderClientASS,
  type SubtitleCapabilityEnv,
} from '../subtitleCapabilities.ts';
import { JassubAssRendererAdapter } from './JassubAssRendererAdapter.ts';

export type AssRendererStatus =
  | 'idle'
  | 'loading'
  | 'ready'
  | 'unavailable'
  | 'error'
  | 'disposed';

export interface AssRendererInitOptions {
  readonly video: HTMLVideoElement;
  readonly canvas?: HTMLCanvasElement;
  readonly container?: HTMLElement;
  readonly subtitleUrl?: string;
  readonly subtitleContent?: string;
  readonly fallbackFontUrl?: string;
  readonly onStatus?: (status: AssRendererStatus) => void;
  readonly onError?: (error: Error) => void;
}

/**
 * Contract for client-side ASS/SSA canvas renderers (e.g. a future bundled
 * jassub WASM worker). Fonts can be pushed incrementally via `addFont` as
 * `AssFontLoader` resolves attachments so dialogue renders immediately with
 * fallback glyphs and refines dynamically.
 */
export interface AssRendererAdapter {
  readonly available: boolean;
  readonly status: AssRendererStatus;
  mount(options: AssRendererInitOptions): Promise<void>;
  setTrackUrl(url: string): Promise<void>;
  setTrackContent(content: string): Promise<void>;
  addFont(bytes: Uint8Array, attachment: FontAttachmentRef): Promise<void>;
  resize(width: number, height: number): void;
  destroy(): void;
}

export type AssRendererFactory = () => AssRendererAdapter | null;

/**
 * Safe no-op adapter returned when no bundled ASS WASM renderer is available
 * or when client ASS capabilities / circuit breaker forbid client rendering.
 */
export class UnavailableAssRendererAdapter implements AssRendererAdapter {
  readonly available = false;
  private currentStatus: AssRendererStatus = 'unavailable';

  get status(): AssRendererStatus {
    return this.currentStatus;
  }

  async mount(options: AssRendererInitOptions): Promise<void> {
    if (this.currentStatus === 'disposed') return;
    this.currentStatus = 'unavailable';
    options.onStatus?.('unavailable');
  }

  async setTrackUrl(_url: string): Promise<void> {
    // No-op when ASS renderer is unavailable.
  }

  async setTrackContent(_content: string): Promise<void> {
    // No-op when ASS renderer is unavailable.
  }

  async addFont(
    _bytes: Uint8Array,
    _attachment: FontAttachmentRef,
  ): Promise<void> {
    // No-op when ASS renderer is unavailable.
  }

  resize(_width: number, _height: number): void {
    // No-op when ASS renderer is unavailable.
  }

  destroy(): void {
    this.currentStatus = 'disposed';
  }
}

/**
 * Reports whether a bundled client ASS WASM renderer (jassub) is shipped in this build.
 */
export function isBundledAssRendererAvailable(): boolean {
  return true;
}

/**
 * Instantiates a client ASS renderer when runtime capabilities allow it;
 * defaults to the bundled `JassubAssRendererAdapter` unless a custom factory
 * is supplied, otherwise returns `UnavailableAssRendererAdapter`.
 */
export function createAssRendererAdapter(
  factory?: AssRendererFactory,
  capabilityEnv?: SubtitleCapabilityEnv,
): AssRendererAdapter {
  if (!canRenderClientASS(capabilityEnv)) {
    return new UnavailableAssRendererAdapter();
  }
  const adapter = factory ? factory() : new JassubAssRendererAdapter();
  if (!adapter || !adapter.available) {
    return new UnavailableAssRendererAdapter();
  }
  return adapter;
}
