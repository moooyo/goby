// JASSUB ASS/SSA subtitle adapter: manages fresh OffscreenCanvas mounting,
// embedded font URLs, live time offset, resize, and permanent circuit-breaker fallback.

import type { JassubInstanceLike, JassubRuntimeBundle } from '../ass/jassubRuntime.ts';
import { disableClientASS } from '../subtitleCapabilities.ts';
import {
  isTransientSubtitleFetchError,
  type AssSubtitleSource,
  type SubtitleAdapter,
  type SubtitleAdapterMountContext,
  type SubtitleAdapterUpdateState,
} from './types.ts';

export interface AssSubtitleAdapterDeps {
  readonly loadRuntime: () => Promise<JassubRuntimeBundle>;
  readonly fetchImpl?: typeof fetch;
  readonly mountCanvas?: (host: HTMLDivElement | null) => HTMLCanvasElement | undefined;
  readonly disableAss?: () => void;
}

/**
 * Mounts a fresh <canvas> inside the ASS host container for each JASSUB instance.
 * JASSUB calls transferControlToOffscreen() in its constructor and removes its
 * canvas in destroy(), so reusing a single React-managed <canvas> across track or
 * episode switches throws InvalidStateError on the second instance.
 */
export function mountFreshAssCanvas(host: HTMLDivElement | null): HTMLCanvasElement | undefined {
  if (!host) return undefined;
  host.replaceChildren();
  const canvas = document.createElement('canvas');
  canvas.className = 'player-ass-canvas';
  canvas.dataset.subtitleLayer = 'ass';
  canvas.setAttribute('aria-hidden', 'true');
  host.appendChild(canvas);
  return canvas;
}

export class AssSubtitleAdapter implements SubtitleAdapter {
  readonly kind = 'ass' as const;

  private readonly source: AssSubtitleSource;
  private readonly loadRuntime: () => Promise<JassubRuntimeBundle>;
  private readonly fetchImpl: typeof fetch;
  private readonly mountCanvas: (host: HTMLDivElement | null) => HTMLCanvasElement | undefined;
  private readonly disableAss: () => void;
  private readonly abortController = new AbortController();

  private instance: JassubInstanceLike | null = null;
  private mountedCanvas: HTMLCanvasElement | undefined;
  private offsetMs = 0;
  private destroyed = false;

  constructor(source: AssSubtitleSource, deps: AssSubtitleAdapterDeps) {
    this.source = source;
    this.loadRuntime = deps.loadRuntime;
    this.fetchImpl = deps.fetchImpl ?? ((input, init) => fetch(input, init));
    this.mountCanvas = deps.mountCanvas ?? mountFreshAssCanvas;
    this.disableAss = deps.disableAss ?? disableClientASS;
  }

  mount(ctx: SubtitleAdapterMountContext): void {
    if (this.destroyed) return;
    this.offsetMs = ctx.offsetMs;
    ctx.onVttBlobUrlChange('');

    void (async () => {
      try {
        let scriptText: string;
        if (this.source.origin === 'server') {
          const resp = await this.fetchImpl(this.source.url, {
            signal: this.abortController.signal,
            credentials: 'omit',
          });
          if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
          scriptText = await resp.text();
          if (this.isAborted()) return;
        } else {
          scriptText = this.source.content;
        }

        const bundle = await this.loadRuntime();
        if (this.isAborted()) return;

        const mountedCanvas = this.mountCanvas(ctx.assHost);
        this.mountedCanvas = mountedCanvas;

        const instance = bundle.createInstance({
          video: ctx.video,
          canvas: mountedCanvas,
          subContent: scriptText,
          timeOffset: -(this.offsetMs / 1000),
          workerUrl: bundle.assets.workerUrl,
          wasmUrl: bundle.assets.wasmUrl,
          modernWasmUrl: bundle.assets.modernWasmUrl,
          wasmWorkerUrl: bundle.assets.wasmWorkerUrl,
          modernWasmWorkerUrl: bundle.assets.modernWasmWorkerUrl,
          ...(this.source.fontUrls.length > 0 ? { fonts: [...this.source.fontUrls] } : {}),
          availableFonts: { 'liberation sans': bundle.assets.defaultFontUrl },
          defaultFont: 'liberation sans',
          queryFonts: false,
          libassMemoryLimit: 64,
          libassGlyphLimit: 2048,
        });
        this.instance = instance;
        await instance.ready;
      } catch (err) {
        if (this.isAborted()) return;
        if (this.source.origin === 'local') {
          ctx.onNotify(
            err instanceof Error
              ? `Local ASS render error: ${err.message}`
              : 'Unable to render local ASS subtitle.',
          );
          return;
        }
        if (isTransientSubtitleFetchError(err)) {
          ctx.onNotify(
            err instanceof Error
              ? `Temporary subtitle network error (${err.message}); please retry.`
              : 'Temporary subtitle network error; please retry.',
          );
          return;
        }
        this.disableAss();
        ctx.onNotify(
          err instanceof Error
            ? `Client ASS subtitle fallback: ${err.message}`
            : 'Client ASS subtitle failed; switching to server fallback.',
        );
        ctx.onFallbackRenegotiate();
      }
    })();
  }

  update(state: SubtitleAdapterUpdateState): void {
    if (this.destroyed) return;
    if (state.offsetMs !== undefined) {
      this.setOffset(state.offsetMs);
    }
    if (state.videoFit !== undefined) {
      this.resize(true);
    }
  }

  setOffset(offsetMs: number): void {
    if (this.destroyed) return;
    this.offsetMs = offsetMs;
    const inst = this.instance;
    if (!inst) return;
    inst.timeOffset = -(offsetMs / 1000);
    this.resize(true);
  }

  resize(forceRepaint = true): void {
    if (this.destroyed) return;
    const inst = this.instance;
    if (!inst) return;
    void inst.ready
      .then(() => {
        if (!this.destroyed && this.instance === inst) {
          return inst.resize(forceRepaint);
        }
        return undefined;
      })
      .catch(() => undefined);
  }

  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.abortController.abort();
    const inst = this.instance;
    this.instance = null;
    if (inst) {
      void inst.destroy().catch(() => undefined);
    }
    this.mountedCanvas?.remove();
    this.mountedCanvas = undefined;
  }

  private isAborted(): boolean {
    return this.destroyed || this.abortController.signal.aborted;
  }
}
