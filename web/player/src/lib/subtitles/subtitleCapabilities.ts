// Client-side subtitle rendering capability detection and session-scoped circuit breakers.

export const MIN_CLIENT_SUBTITLE_DEVICE_MEMORY_GB = 2;

export interface SubtitleCapabilityEnv {
  readonly hasWebAssembly?: boolean;
  readonly hasWorker?: boolean;
  readonly hasCanvas?: boolean;
  readonly hasTransferControlToOffscreen?: boolean;
  readonly hasCreateImageBitmap?: boolean;
  /** navigator.deviceMemory in GiB when exposed by the browser (undefined on Safari/Firefox). */
  readonly deviceMemory?: number | undefined;
}

export interface SubtitleCapabilities {
  readonly ass: boolean;
  readonly pgs: boolean;
  readonly vobsub: boolean;
}

let clientAssDisabled = false;
let clientPgsDisabled = false;
let clientVobSubDisabled = false;

function hasSufficientMemory(deviceMemory: number | undefined): boolean {
  if (deviceMemory === undefined) {
    return true;
  }
  return Number.isFinite(deviceMemory) && deviceMemory >= MIN_CLIENT_SUBTITLE_DEVICE_MEMORY_GB;
}

/**
 * Probes the live browser/runtime globals to build a SubtitleCapabilityEnv.
 */
export function probeSubtitleCapabilityEnv(): SubtitleCapabilityEnv {
  const globals = globalThis as typeof globalThis & {
    navigator?: { deviceMemory?: unknown };
    document?: { createElement?: (tag: string) => unknown };
    HTMLCanvasElement?: { prototype?: { transferControlToOffscreen?: unknown } };
    OffscreenCanvas?: unknown;
    createImageBitmap?: unknown;
    Worker?: unknown;
    WebAssembly?: { instantiate?: unknown } | null;
  };

  const hasWebAssembly =
    typeof globals.WebAssembly === 'object' &&
    globals.WebAssembly !== null &&
    typeof globals.WebAssembly.instantiate === 'function';

  const hasWorker = typeof globals.Worker === 'function';
  const hasCreateImageBitmap = typeof globals.createImageBitmap === 'function';

  let hasCanvas = typeof globals.OffscreenCanvas === 'function';
  if (!hasCanvas && typeof globals.document?.createElement === 'function') {
    try {
      const canvas = globals.document.createElement('canvas') as
        | { getContext?: (contextId: string) => unknown }
        | null;
      hasCanvas = typeof canvas?.getContext === 'function';
    } catch {
      hasCanvas = false;
    }
  }

  // JASSUB unconditionally calls canvas.transferControlToOffscreen(); check it when
  // HTMLCanvasElement exists in a browser DOM environment.
  const hasTransferControlToOffscreen =
    typeof globals.HTMLCanvasElement === 'function'
      ? typeof globals.HTMLCanvasElement.prototype?.transferControlToOffscreen === 'function'
      : hasCanvas;

  const rawMemory = globals.navigator?.deviceMemory;
  const deviceMemory = typeof rawMemory === 'number' ? rawMemory : undefined;

  return {
    hasWebAssembly,
    hasWorker,
    hasCanvas,
    hasTransferControlToOffscreen,
    hasCreateImageBitmap,
    deviceMemory,
  };
}

/**
 * Permanently disables client-side ASS rendering for the rest of the browser session
 * (e.g., after a WASM/worker crash or OOM fallback).
 */
export function disableClientASS(): void {
  clientAssDisabled = true;
}

/**
 * Permanently disables client-side PGS rendering for the rest of the browser session
 * (e.g., after a decoder/worker crash or canvas failure).
 */
export function disableClientPGS(): void {
  clientPgsDisabled = true;
}

/**
 * Permanently disables client-side DVD VobSub rendering for the rest of the
 * browser session (e.g., after a decoder or canvas failure).
 */
export function disableClientVobSub(): void {
  clientVobSubDisabled = true;
}

export function isClientASSDisabled(): boolean {
  return clientAssDisabled;
}

export function isClientPGSDisabled(): boolean {
  return clientPgsDisabled;
}

export function isClientVobSubDisabled(): boolean {
  return clientVobSubDisabled;
}

/**
 * Resets session-scoped circuit breakers (intended for unit tests).
 */
export function resetClientSubtitleCircuitBreakers(): void {
  clientAssDisabled = false;
  clientPgsDisabled = false;
  clientVobSubDisabled = false;
}

/**
 * Detects whether client-side ASS, PGS, and VobSub subtitle rendering can be
 * used in the given environment (or current runtime globals when omitted),
 * factoring in session-scoped circuit breakers.
 */
export function detectSubtitleCapabilities(
  env: SubtitleCapabilityEnv = probeSubtitleCapabilityEnv(),
): SubtitleCapabilities {
  const memoryOk = hasSufficientMemory(env.deviceMemory);
  const ass =
    !clientAssDisabled &&
    Boolean(env.hasWebAssembly) &&
    Boolean(env.hasWorker) &&
    Boolean(env.hasCanvas) &&
    env.hasTransferControlToOffscreen !== false &&
    memoryOk;
  const pgs =
    !clientPgsDisabled &&
    Boolean(env.hasWorker) &&
    Boolean(env.hasCreateImageBitmap) &&
    Boolean(env.hasCanvas) &&
    memoryOk;
  const vobsub = !clientVobSubDisabled && Boolean(env.hasCanvas) && memoryOk;
  return { ass, pgs, vobsub };
}

export function canRenderClientASS(env?: SubtitleCapabilityEnv): boolean {
  return detectSubtitleCapabilities(env).ass;
}

export function canRenderClientPGS(env?: SubtitleCapabilityEnv): boolean {
  return detectSubtitleCapabilities(env).pgs;
}

export function canRenderClientVobSub(env?: SubtitleCapabilityEnv): boolean {
  return detectSubtitleCapabilities(env).vobsub;
}
