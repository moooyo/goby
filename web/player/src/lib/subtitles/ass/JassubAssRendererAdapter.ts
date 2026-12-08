// Client-side ASS/SSA WASM renderer adapter backed by bundled jassub (libass).

import type { FontAttachmentRef } from '../../../types.ts';
import type {
  AssRendererAdapter,
  AssRendererInitOptions,
  AssRendererStatus,
} from './AssRendererAdapter.ts';
import type {
  JassubInstanceLike,
  JassubRuntimeBundle,
} from './jassubRuntime.ts';

export const MAX_ASS_SCRIPT_BYTES = 32 * 1024 * 1024; // 32 MiB ceiling for fetched ASS/SSA tracks
const MAX_PREPARING_RETRY_WINDOW_MS = 180_000;
const MIN_RETRY_DELAY_MS = 250;
const DEFAULT_RETRY_DELAY_MS = 1_000;
const MAX_RETRY_DELAY_MS = 5_000;

export interface JassubAdapterDeps {
  readonly loadRuntime?: () => Promise<JassubRuntimeBundle>;
  readonly fetchImpl?: typeof fetch;
  readonly sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
  readonly now?: () => number;
  readonly baseOrigin?: string;
  readonly deviceMemory?: number | undefined;
}

function defaultBaseOrigin(): string | undefined {
  const loc = (globalThis as { location?: { origin?: unknown } }).location;
  return typeof loc?.origin === 'string' && loc.origin !== 'null'
    ? loc.origin
    : undefined;
}

function defaultDeviceMemory(): number | undefined {
  const nav = (globalThis as { navigator?: { deviceMemory?: unknown } }).navigator;
  return typeof nav?.deviceMemory === 'number' && Number.isFinite(nav.deviceMemory)
    ? nav.deviceMemory
    : undefined;
}

function validateSameOriginAssUrl(rawUrl: string, baseOrigin: string | undefined): string {
  const trimmed = rawUrl.trim();
  if (!trimmed) {
    throw new Error('ASS subtitle URL is empty.');
  }
  if (baseOrigin) {
    const parsed = new URL(trimmed, baseOrigin);
    if (
      (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') ||
      parsed.origin !== baseOrigin ||
      parsed.username ||
      parsed.password
    ) {
      throw new Error('ASS subtitle URL must remain on the player origin.');
    }
    return parsed.href;
  }
  if (!trimmed.startsWith('/') || trimmed.startsWith('//')) {
    throw new Error('ASS subtitle URL must be origin-relative.');
  }
  return trimmed;
}

function parseRetryDelayMs(header: string | null): number {
  if (!header) return DEFAULT_RETRY_DELAY_MS;
  const seconds = Number(header.trim());
  if (!Number.isFinite(seconds) || seconds <= 0) return DEFAULT_RETRY_DELAY_MS;
  return Math.max(MIN_RETRY_DELAY_MS, Math.min(Math.round(seconds * 1000), MAX_RETRY_DELAY_MS));
}

function isSubtitlePreparingResponse(response: Response): boolean {
  if (response.status !== 503 && response.status !== 429) return false;
  const retryAfter = response.headers?.get?.('retry-after');
  const subtitleStatus = response.headers?.get?.('x-goby-subtitle-status');
  return Boolean(retryAfter || subtitleStatus?.toLowerCase() === 'preparing');
}

function defaultSleep(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) {
    return Promise.reject(new DOMException('The operation was aborted.', 'AbortError'));
  }
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(new DOMException('The operation was aborted.', 'AbortError'));
    };
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

async function readBoundedText(
  response: Response,
  maxBytes: number,
  signal: AbortSignal,
): Promise<string> {
  const contentLength = response.headers?.get?.('content-length');
  if (contentLength) {
    const declared = Number(contentLength);
    if (Number.isFinite(declared) && declared > maxBytes) {
      void response.body?.cancel?.().catch(() => undefined);
      throw new Error('ASS subtitle exceeds maximum supported size.');
    }
  }
  const buffer = await response.arrayBuffer();
  if (signal.aborted) {
    throw new DOMException('The operation was aborted.', 'AbortError');
  }
  if (buffer.byteLength === 0) {
    throw new Error('ASS subtitle response is empty.');
  }
  if (buffer.byteLength > maxBytes) {
    throw new Error('ASS subtitle exceeds maximum supported size.');
  }
  return new TextDecoder('utf-8').decode(buffer);
}

function toError(value: unknown, fallback: string): Error {
  if (value instanceof Error) return value;
  return new Error(typeof value === 'string' && value ? value : fallback);
}

/**
 * Bundled client-side ASS/SSA canvas renderer powered by jassub (libass WASM).
 * Keeps all assets and font resolution strictly self-hosted (never fetches remote
 * CDN fonts), supports backend 503 Retry-After preparing polls, accepts incremental
 * embedded font injection via `addFont`, and reports fatal errors so the caller's
 * session circuit breaker can fall back cleanly.
 */
export class JassubAssRendererAdapter implements AssRendererAdapter {
  readonly available = true;
  private readonly deps: JassubAdapterDeps;
  private currentStatus: AssRendererStatus = 'idle';
  private initOptions: AssRendererInitOptions | null = null;
  private instance: JassubInstanceLike | null = null;
  private ownedCanvas: HTMLCanvasElement | null = null;
  private lifecycleController = new AbortController();
  private trackFetchController: AbortController | null = null;
  private pendingFonts: Uint8Array[] = [];
  private failed = false;
  private mountGeneration = 0;

  constructor(deps: JassubAdapterDeps = {}) {
    this.deps = deps;
  }

  get status(): AssRendererStatus {
    return this.currentStatus;
  }

  private isDisposed(): boolean {
    return this.currentStatus === 'disposed';
  }

  private setStatus(status: AssRendererStatus): void {
    this.currentStatus = status;
    if (this.ownedCanvas) {
      this.ownedCanvas.dataset.assStatus = status;
    }
    this.initOptions?.onStatus?.(status);
  }

  private reportFatalError(error: unknown, fallbackMessage: string): void {
    if (this.currentStatus === 'disposed' || this.lifecycleController.signal.aborted || this.failed) {
      return;
    }
    this.failed = true;
    const err = toError(error, fallbackMessage);
    this.setStatus('error');
    this.initOptions?.onError?.(err);
  }

  private async fetchTrackContent(rawUrl: string, signal: AbortSignal): Promise<string> {
    const baseOrigin = this.deps.baseOrigin ?? defaultBaseOrigin();
    const safeUrl = validateSameOriginAssUrl(rawUrl, baseOrigin);
    const fetchImpl = this.deps.fetchImpl ?? ((...args: Parameters<typeof fetch>) => globalThis.fetch(...args));
    const sleep = this.deps.sleep ?? defaultSleep;
    const now = this.deps.now ?? Date.now;
    const deadline = now() + MAX_PREPARING_RETRY_WINDOW_MS;

    for (;;) {
      if (signal.aborted) {
        throw new DOMException('The operation was aborted.', 'AbortError');
      }
      const response = await fetchImpl(safeUrl, {
        signal,
        credentials: 'omit',
      });
      if (response.ok) {
        const contentType = response.headers?.get?.('content-type')?.toLowerCase() ?? '';
        if (contentType.includes('text/html')) {
          throw new Error('ASS subtitle endpoint returned unexpected HTML.');
        }
        return await readBoundedText(response, MAX_ASS_SCRIPT_BYTES, signal);
      }
      if (isSubtitlePreparingResponse(response)) {
        const delayMs = parseRetryDelayMs(response.headers?.get?.('retry-after') ?? null);
        if (now() + delayMs > deadline) {
          throw new Error('ASS subtitle extraction timed out.');
        }
        this.setStatus('loading');
        await sleep(delayMs, signal);
        continue;
      }
      throw new Error(`ASS subtitle request failed with HTTP ${response.status}.`);
    }
  }

  private createFreshCanvas(options: AssRendererInitOptions): HTMLCanvasElement | undefined {
    if (options.canvas) {
      this.ownedCanvas = options.canvas;
      options.canvas.dataset.assStatus = 'loading';
      return options.canvas;
    }
    if (typeof document === 'undefined') {
      return undefined;
    }
    const canvas = document.createElement('canvas');
    canvas.className = 'player-subtitle-canvas player-ass-canvas';
    canvas.setAttribute('aria-hidden', 'true');
    canvas.dataset.assStatus = 'loading';
    if (options.container) {
      options.container.replaceChildren(canvas);
    } else {
      options.video.insertAdjacentElement('afterend', canvas);
    }
    this.ownedCanvas = canvas;
    return canvas;
  }

  async mount(options: AssRendererInitOptions): Promise<void> {
    if (this.currentStatus === 'disposed') return;
    this.initOptions = options;
    this.failed = false;
    const gen = ++this.mountGeneration;
    this.setStatus('loading');

    this.trackFetchController?.abort();
    const fetchController = new AbortController();
    this.trackFetchController = fetchController;
    const abortListener = () => fetchController.abort();
    this.lifecycleController.signal.addEventListener('abort', abortListener, { once: true });

    try {
      const loadRuntime =
        this.deps.loadRuntime ??
        (async () => (await import('./jassubRuntime.ts')).loadJassubRuntime());

      const [runtime, content] = await Promise.all([
        loadRuntime(),
        options.subtitleContent !== undefined
          ? Promise.resolve(options.subtitleContent)
          : options.subtitleUrl
            ? this.fetchTrackContent(options.subtitleUrl, fetchController.signal)
            : Promise.reject(new Error('ASS renderer requires subtitleContent or subtitleUrl.')),
      ]);

      if (
        this.isDisposed() ||
        this.lifecycleController.signal.aborted ||
        gen !== this.mountGeneration
      ) {
        return;
      }

      const canvas = this.createFreshCanvas(options);
      const deviceMemory = this.deps.deviceMemory ?? defaultDeviceMemory();
      const lowMemory = deviceMemory !== undefined && deviceMemory <= 2;
      const defaultFontUrl = options.fallbackFontUrl || runtime.assets.defaultFontUrl;

      const instance = runtime.createInstance({
        video: options.video,
        ...(canvas ? { canvas } : {}),
        subContent: content,
        workerUrl: runtime.assets.workerUrl,
        wasmUrl: runtime.assets.wasmUrl,
        modernWasmUrl: runtime.assets.modernWasmUrl,
        wasmWorkerUrl: runtime.assets.wasmWorkerUrl,
        modernWasmWorkerUrl: runtime.assets.modernWasmWorkerUrl,
        availableFonts: {
          'liberation sans': defaultFontUrl,
        },
        defaultFont: 'liberation sans',
        // Never query remote third-party font CDNs; use embedded attachments + bundled fallback + local fonts.
        queryFonts: 'local',
        libassMemoryLimit: lowMemory ? 32 : 128,
        libassGlyphLimit: lowMemory ? 1000 : 3000,
      });

      this.instance = instance;

      instance._worker?.addEventListener('error', (event) => {
        if (this.instance !== instance) return;
        const detail =
          typeof ErrorEvent !== 'undefined' && event instanceof ErrorEvent
            ? (event.error ?? event.message)
            : event;
        this.reportFatalError(detail, 'ASS WASM worker crashed.');
      });

      await instance.ready;
      if (
        this.isDisposed() ||
        this.lifecycleController.signal.aborted ||
        this.instance !== instance ||
        gen !== this.mountGeneration
      ) {
        void instance.destroy().catch(() => undefined);
        return;
      }

      // Flush any fonts delivered while WASM was initializing.
      if (this.pendingFonts.length > 0 && instance.renderer) {
        const queued = this.pendingFonts.splice(0, this.pendingFonts.length);
        await instance.renderer.addFonts(queued);
        if (this.instance === instance && !this.lifecycleController.signal.aborted) {
          await instance.resize(true).catch(() => undefined);
        }
      }

      if (this.instance === instance && !this.lifecycleController.signal.aborted) {
        this.setStatus('ready');
      }
    } catch (error) {
      if (
        this.isDisposed() ||
        this.lifecycleController.signal.aborted ||
        fetchController.signal.aborted ||
        gen !== this.mountGeneration
      ) {
        return;
      }
      this.reportFatalError(error, 'Failed to initialize ASS WASM subtitle renderer.');
    } finally {
      this.lifecycleController.signal.removeEventListener('abort', abortListener);
      if (this.trackFetchController === fetchController) {
        this.trackFetchController = null;
      }
    }
  }

  async setTrackUrl(url: string): Promise<void> {
    if (this.isDisposed() || this.lifecycleController.signal.aborted) return;
    if (!this.instance) {
      if (this.initOptions) {
        await this.mount({ ...this.initOptions, subtitleUrl: url, subtitleContent: undefined });
      }
      return;
    }
    this.trackFetchController?.abort();
    const fetchController = new AbortController();
    this.trackFetchController = fetchController;
    const abortListener = () => fetchController.abort();
    this.lifecycleController.signal.addEventListener('abort', abortListener, { once: true });

    try {
      this.setStatus('loading');
      const content = await this.fetchTrackContent(url, fetchController.signal);
      if (this.isDisposed() || fetchController.signal.aborted) return;
      await this.setTrackContent(content);
    } catch (error) {
      if (
        this.isDisposed() ||
        this.lifecycleController.signal.aborted ||
        fetchController.signal.aborted
      ) {
        return;
      }
      this.reportFatalError(error, 'Failed to switch ASS subtitle track.');
    } finally {
      this.lifecycleController.signal.removeEventListener('abort', abortListener);
      if (this.trackFetchController === fetchController) {
        this.trackFetchController = null;
      }
    }
  }

  async setTrackContent(content: string): Promise<void> {
    if (this.isDisposed() || this.lifecycleController.signal.aborted) return;
    const instance = this.instance;
    if (!instance) {
      if (this.initOptions) {
        await this.mount({ ...this.initOptions, subtitleContent: content, subtitleUrl: undefined });
      }
      return;
    }
    try {
      await instance.ready;
      if (this.instance !== instance || this.lifecycleController.signal.aborted) return;
      await instance.renderer?.setTrack(content);
      await instance.resize(true).catch(() => undefined);
      if (this.instance === instance && !this.lifecycleController.signal.aborted) {
        this.setStatus('ready');
      }
    } catch (error) {
      if (this.isDisposed() || this.lifecycleController.signal.aborted) return;
      this.reportFatalError(error, 'Failed to apply ASS subtitle script.');
    }
  }

  async addFont(bytes: Uint8Array, _attachment: FontAttachmentRef): Promise<void> {
    if (
      this.currentStatus === 'disposed' ||
      this.lifecycleController.signal.aborted ||
      bytes.byteLength === 0
    ) {
      return;
    }
    // Clone so shared cache buffers in AssFontLoader are never detached by worker transfer.
    const copy = new Uint8Array(bytes.byteLength);
    copy.set(bytes);

    const instance = this.instance;
    if (!instance) {
      this.pendingFonts.push(copy);
      return;
    }
    try {
      await instance.ready;
      if (this.instance !== instance || this.lifecycleController.signal.aborted) return;
      await instance.renderer?.addFonts([copy]);
      if (this.instance === instance && !this.lifecycleController.signal.aborted) {
        await instance.resize(true).catch(() => undefined);
      }
    } catch {
      // Individual font attachment failures must not abort ASS playback; libass uses fallback glyphs.
    }
  }

  resize(width: number, height: number): void {
    if (this.currentStatus === 'disposed' || !this.instance) return;
    void this.instance
      .resize(true, width > 0 ? Math.round(width) : 0, height > 0 ? Math.round(height) : 0)
      .catch(() => undefined);
  }

  destroy(): void {
    if (this.currentStatus === 'disposed') return;
    this.currentStatus = 'disposed';
    this.mountGeneration += 1;
    this.trackFetchController?.abort();
    this.trackFetchController = null;
    this.lifecycleController.abort();
    this.pendingFonts.length = 0;

    const instance = this.instance;
    this.instance = null;
    if (instance) {
      void instance.destroy().catch(() => undefined);
    }
    if (this.ownedCanvas && !this.initOptions?.canvas) {
      this.ownedCanvas.remove();
    }
    this.ownedCanvas = null;
    this.initOptions = null;
  }
}
