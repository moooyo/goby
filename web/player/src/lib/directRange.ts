// Client bridge for Service Worker-backed bounded parallel HTTP byte-range
// streaming of Goby direct media assets (/media/v1/assets/{id}/direct).

const SW_PATH = '/goby-range-sw.js';
const SW_SCOPE = '/';
const RANGE_QUERY_PARAM = '__goby_range';
const DIRECT_PATH_RE = /^\/media\/v1\/assets\/[^/]+\/direct$/;
const SCHEME_RE = /^[a-zA-Z][a-zA-Z\d+.-]*:/;

const MAX_WIDTH = 4;
const SW_READY_TIMEOUT_MS = 3000;
const HANDSHAKE_TIMEOUT_MS = 2000;

let pendingRegistration: Promise<ServiceWorkerRegistration | null> | null = null;

function clampWidth(width: number): number {
  if (!Number.isFinite(width)) return 1;
  return Math.max(1, Math.min(MAX_WIDTH, Math.floor(width)));
}

function generateSessionId(): string {
  if (typeof crypto !== 'undefined') {
    if (typeof crypto.randomUUID === 'function') {
      return crypto.randomUUID();
    }
    if (typeof crypto.getRandomValues === 'function') {
      const bytes = new Uint8Array(16);
      crypto.getRandomValues(bytes);
      return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
    }
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
}

function isRangeSwScript(scriptURL: string | undefined, origin: string): boolean {
  if (!scriptURL) return false;
  try {
    const parsed = new URL(scriptURL, origin);
    return parsed.origin === origin && parsed.pathname === SW_PATH;
  } catch {
    return false;
  }
}

function isUnrelatedRootRegistration(reg: ServiceWorkerRegistration, origin: string): boolean {
  const rootScope = new URL(SW_SCOPE, origin).href;
  if (reg.scope !== rootScope) return false;
  const workers = [reg.active, reg.waiting, reg.installing];
  return workers.some((w) => w != null && !isRangeSwScript(w.scriptURL, origin));
}

export function supportsDirectRanges(): boolean {
  try {
    return (
      typeof window !== 'undefined' &&
      window.isSecureContext === true &&
      typeof navigator !== 'undefined' &&
      'serviceWorker' in navigator &&
      navigator.serviceWorker != null &&
      typeof ReadableStream === 'function' &&
      typeof TransformStream === 'function' &&
      typeof MessageChannel === 'function' &&
      (!navigator.serviceWorker.controller || isRangeSwScript(navigator.serviceWorker.controller.scriptURL, window.location.origin))
    );
  } catch {
    // A sandbox may expose the Service Worker getter but deny access.
    return false;
  }
}

function buildOptInUrl(originalUrl: string, parsed: URL, sessionId: string): string {
  const rawQuery = parsed.search.startsWith('?') ? parsed.search.slice(1) : '';
  const kept = rawQuery
    .split('&')
    .filter(
      (part) =>
        part.length > 0 &&
        part !== RANGE_QUERY_PARAM &&
        !part.startsWith(`${RANGE_QUERY_PARAM}=`),
    );
  kept.push(`${RANGE_QUERY_PARAM}=${encodeURIComponent(sessionId)}`);
  const search = `?${kept.join('&')}`;
  const isAbsolute = SCHEME_RE.test(originalUrl) || originalUrl.startsWith('//');
  return isAbsolute
    ? `${parsed.origin}${parsed.pathname}${search}${parsed.hash}`
    : `${parsed.pathname}${search}${parsed.hash}`;
}

function waitForController(
  sw: ServiceWorkerContainer,
  reg: ServiceWorkerRegistration,
  origin: string,
  signal: AbortSignal,
): Promise<ServiceWorker | null> {
  if (signal.aborted) return Promise.resolve(null);
  if (sw.controller) {
    return Promise.resolve(isRangeSwScript(sw.controller.scriptURL, origin) ? sw.controller : null);
  }

  // Already activated without controlling this page (e.g. Shift+Reload bypass):
  // clients.claim() will not fire again, so fail fast without waiting.
  if (reg.active && reg.active.state === 'activated' && !reg.installing && !reg.waiting) {
    return Promise.resolve(null);
  }

  return new Promise((resolve) => {
    let settled = false;
    const installing = reg.installing;

    const finish = (worker: ServiceWorker | null) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      sw.removeEventListener('controllerchange', onControllerChange);
      signal.removeEventListener('abort', onAbort);
      installing?.removeEventListener('statechange', onStateChange);
      resolve(worker);
    };

    const onControllerChange = () => {
      const ctrl = sw.controller;
      finish(ctrl && isRangeSwScript(ctrl.scriptURL, origin) ? ctrl : null);
    };

    const onAbort = () => finish(null);

    const onStateChange = () => {
      if (installing?.state === 'redundant') finish(null);
    };

    const timer = setTimeout(() => finish(null), SW_READY_TIMEOUT_MS);
    sw.addEventListener('controllerchange', onControllerChange);
    signal.addEventListener('abort', onAbort, { once: true });
    installing?.addEventListener('statechange', onStateChange);

    // Re-check synchronously in case controller attached before listener registration.
    if (sw.controller) {
      onControllerChange();
    }
  });
}

async function getOrRegisterRangeSw(
  sw: ServiceWorkerContainer,
  origin: string,
): Promise<ServiceWorkerRegistration | null> {
  if (pendingRegistration) return pendingRegistration;

  const task = (async (): Promise<ServiceWorkerRegistration | null> => {
    try {
      const existing = await sw.getRegistration(SW_SCOPE);
      if (existing) {
        if (isUnrelatedRootRegistration(existing, origin)) {
          return null;
        }
        const worker = existing.active ?? existing.waiting ?? existing.installing;
        if (worker && isRangeSwScript(worker.scriptURL, origin)) {
          return existing;
        }
      }
      return await sw.register(SW_PATH, { scope: SW_SCOPE });
    } catch {
      return null;
    } finally {
      pendingRegistration = null;
    }
  })();

  pendingRegistration = task;
  return task;
}

async function ensureRangeController(signal: AbortSignal): Promise<ServiceWorker | null> {
  const sw = navigator.serviceWorker;
  const origin = window.location.origin;

  if (sw.controller) {
    return isRangeSwScript(sw.controller.scriptURL, origin) ? sw.controller : null;
  }

  const reg = await getOrRegisterRangeSw(sw, origin);
  if (!reg || signal.aborted) return null;

  return waitForController(sw, reg, origin, signal);
}

/**
 * Registers a private, client-isolated Service Worker byte-range session for an
 * eligible same-origin Goby `/media/v1/assets/{id}/direct` URL and returns an
 * opted-in URL (distinct from `url`) when bridged, or the original `url` when
 * unavailable or ineligible.
 *
 * Supports `width = 1` as well so callers can observe real network downloaded
 * bytes via `onBytes`. Aborting `signal` disposes the session and cancels any
 * in-flight upstream range requests.
 */
export async function prepareDirectRange(
  url: string,
  width: number,
  signal: AbortSignal,
  onBytes: (bytes: number) => void,
): Promise<string> {
  if (!url || signal.aborted || !supportsDirectRanges()) {
    return url;
  }

  let parsed: URL;
  try {
    parsed = new URL(url, window.location.href);
  } catch {
    return url;
  }

  if (parsed.origin !== window.location.origin || !DIRECT_PATH_RE.test(parsed.pathname)) {
    return url;
  }

  // Registration can stall before the controllerchange timeout even starts.
  const controller = await new Promise<ServiceWorker | null>((resolve) => {
    const finish = (worker: ServiceWorker | null) => {
      clearTimeout(timer);
      signal.removeEventListener('abort', cancel);
      resolve(worker);
    };
    const cancel = () => finish(null);
    const timer = setTimeout(cancel, SW_READY_TIMEOUT_MS);
    signal.addEventListener('abort', cancel, { once: true });
    void ensureRangeController(signal).then(finish, cancel);
  });
  if (!controller || signal.aborted) {
    return url;
  }

  const sessionId = generateSessionId();
  const clampedWidth = clampWidth(width);
  const channel = new MessageChannel();

  let disposed = false;
  const dispose = () => {
    if (disposed) return;
    disposed = true;
    channel.port1.onmessage = null;
    try {
      channel.port1.postMessage({ type: 'dispose' });
    } catch {
      // Ignore closed/disconnected port during teardown.
    }
    setTimeout(() => {
      try {
        channel.port1.close();
      } catch {
        // Ignore already-closed port.
      }
    }, 0);
  };

  signal.addEventListener('abort', dispose, { once: true });

  const acked = await new Promise<boolean>((resolve) => {
    let settled = false;
    const finish = (ok: boolean) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      signal.removeEventListener('abort', onAbort);
      resolve(ok);
    };

    const onAbort = () => finish(false);
    const timer = setTimeout(() => finish(false), HANDSHAKE_TIMEOUT_MS);

    channel.port1.onmessage = (event: MessageEvent) => {
      const msg = event.data;
      if (!msg || typeof msg !== 'object') return;
      if (msg.type === 'ack' && msg.sessionId === sessionId) {
        finish(true);
        return;
      }
      if (msg.type === 'bytes' && !signal.aborted && typeof msg.bytes === 'number' && msg.bytes > 0) {
        onBytes(msg.bytes);
      }
    };

    signal.addEventListener('abort', onAbort, { once: true });

    try {
      controller.postMessage(
        {
          type: 'goby-direct-range:register',
          sessionId,
          width: clampedWidth,
          assetPath: parsed.pathname,
        },
        [channel.port2],
      );
    } catch {
      finish(false);
    }
  });

  if (!acked || signal.aborted) {
    signal.removeEventListener('abort', dispose);
    dispose();
    return url;
  }

  return buildOptInUrl(url, parsed, sessionId);
}
